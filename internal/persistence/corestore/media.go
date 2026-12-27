package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/events"
)

// The media seam (#958, #975).
//
// The ledger decides release intent and runs GC, and both depend on one thing
// this package cannot know: whether a media record (on a media node, an
// asset, a scanned library file or a ready derived thumbnail) references a
// blob. A media node's catalog has those tables; a personal database on its
// own migration chain has none. So the store is handed a Media, and every
// question that touches media goes through it: inside the transaction that
// decides (release intent, the reclaim, the unlink guard), as SQL in the
// integrity read's own query, and as hooks for the rows a reclaim or a lost
// blob changes on the media side.

// Media is the media side of the ledger. MediaTables answers from the legacy
// shared chain's media tables (heyarr's, and the media catalog builds its
// ledger with it); Mnemosyne's own chains build no media tables and pass
// NoMedia, which the store checks rather than assumes (#975).
type Media interface {
	// ReferencedTx reports whether a media record references blobHash, read
	// inside tx: the transaction that is about to record a release, reclaim a
	// row or unlink bytes, so it sees that transaction's writes and no
	// other's. It is never asked after the commit or on another database.
	//
	// An error refuses: the caller's whole write (an unpin, a withdrawal, an
	// expiry, a reclaim) fails and rolls back with no release row and no
	// event, because an unreadable reference is not evidence that there is
	// none.
	ReferencedTx(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error)

	// ReferencedSQL is the same check as an SQL expression over blob (a
	// column or a parameter), true when a media record references it, for a
	// read that answers many blobs in one query (Blobs).
	ReferencedSQL(blob string) string

	// ReferenceCountSQL is an SQL expression over blob counting the media
	// records that keep its bytes (on a media node, assets and ready
	// thumbnails; a scanned library file is media but keeps no CAS bytes),
	// added to the pins and taken placements in an integrity record's
	// reference count.
	ReferenceCountSQL(blob string) string

	// DesiredBlobsQuery is a SELECT of the canonical blob set (§19): one
	// blob_hash column, distinct, in hash order, of every blob a live media
	// record still accounts for (on a media node, its live assets). It is
	// what peer convergence replicates, unioned with the pins.
	DesiredBlobsQuery() string

	// DesiredSQL is membership of that set as an SQL expression over blob,
	// for the ensure-on-GET gate (IsBlobDesired), so the gate and the set
	// answer out of one predicate.
	DesiredSQL(blob string) string

	// ReclaimedTx runs inside Reclaim's transaction for a tracked blob about
	// to lose its row, and removes the media rows derived from it (on a media
	// node, the thumbnails of that source), returning the events it emitted
	// for the caller to publish after the commit.
	ReclaimedTx(ctx context.Context, tx *sql.Tx, log *events.Log, blobHash string) ([]events.Event, error)

	// MissingTx runs inside MarkMissing's transaction, after this peer's
	// replica was marked missing, and marks the media records the blob's
	// bytes backed (on a media node, its assets) missing at stamp, returning
	// the events it emitted.
	MissingTx(ctx context.Context, tx *sql.Tx, log *events.Log, blobHash, peerID, stamp string) ([]events.Event, error)
}

// NoMedia is the Media of a database whose blobs no media record can reach:
// Mnemosyne's own, where only pins and taken placements want a blob (#975).
// It references nothing, counts nothing, and has no media rows to change. It
// is a choice the caller makes by name; a store is never built with a missing
// Media standing in for it.
//
// "No media" is checked, not assumed, and it is the ROWS that are checked:
// an adopted database may keep the shared chain's media tables, empty and
// inert, and that is no media. A database where assets, scanned_files or
// ready derived_thumbnails hold rows is not: answering "none" there would
// release, and let GC reclaim, a blob a media record reaches. So New refuses
// NoMedia on such a database, and NoMedia checks again inside every
// transaction it is asked in, against that transaction's own snapshot, so a
// wrapped use, or a media row written after the store was built, fails closed
// with ErrMediaRowsPresent. A refusal there fails the whole write that asked:
// the unpin, withdrawal, expiry or reclaim rolls back, not just its release.
type NoMedia struct{}

// noMediaClaim marks NoMedia for New's construction check: a type assertion
// on this, which a struct that embeds NoMedia also satisfies. A Media that
// delegates to NoMedia without embedding it is not recognised at New, and is
// refused at its first transaction instead.
type noMediaClaim interface{ claimsNoMedia() }

func (NoMedia) claimsNoMedia() {}

// ReferencedTx answers no, after refusing a transaction that sees media rows.
func (NoMedia) ReferencedTx(ctx context.Context, tx *sql.Tx, _ string) (bool, error) {
	return false, refuseMediaRows(ctx, tx)
}

// ReferencedSQL is false: the integrity read is a read, and every decision it
// leads to is re-checked through ReferencedTx in the deciding transaction.
func (NoMedia) ReferencedSQL(string) string { return "0" }

// ReferenceCountSQL is zero; see ReferencedSQL.
func (NoMedia) ReferenceCountSQL(string) string { return "0" }

// DesiredBlobsQuery is empty: no media record accounts for a blob.
func (NoMedia) DesiredBlobsQuery() string { return `SELECT '' WHERE 0` }

// DesiredSQL is false; see DesiredBlobsQuery.
func (NoMedia) DesiredSQL(string) string { return "0" }

// ReclaimedTx changes nothing, after refusing a transaction that sees media
// rows. It leaves any undecodable thumbnail rows of the source where they
// are: they reference nothing, keep no bytes, and are inert.
func (NoMedia) ReclaimedTx(ctx context.Context, tx *sql.Tx, _ *events.Log, _ string) ([]events.Event, error) {
	return nil, refuseMediaRows(ctx, tx)
}

// MissingTx changes nothing, after refusing a transaction that sees media
// rows: a lost blob there would leave a media record that is not marked.
func (NoMedia) MissingTx(ctx context.Context, tx *sql.Tx, _ *events.Log, _, _, _ string) ([]events.Event, error) {
	return nil, refuseMediaRows(ctx, tx)
}

var _ Media = NoMedia{}

// The Store enforces the claim too (store.go): for a Media that carries the
// no-media marker but is not NoMedia itself (a struct embedding it, possibly
// overriding a method), it runs the row probe before every media call rather
// than trusting the override, and under any no-media claim the integrity read
// and the desired set probe once per read, so dry-run counts fail closed as
// well.

// ErrMediaRowsPresent is NoMedia on a database where a media table holds rows,
// at New or inside a transaction.
var ErrMediaRowsPresent = errors.New("corestore: NoMedia on a database that has media rows")

// ErrMediaTablesPresent is ErrMediaRowsPresent under the name #985 gave it,
// when the guard refused media tables rather than media rows. The same value,
// so errors.Is holds whichever name a caller uses.
var ErrMediaTablesPresent = ErrMediaRowsPresent

// mediaTablesQuery lists the media tables present in a database.
const mediaTablesQuery = `
	SELECT name FROM sqlite_master
	 WHERE type = 'table' AND name IN ('assets', 'derived_thumbnails', 'music_album_candidates', 'music_album_overrides', 'scanned_files')
	 ORDER BY name`

// mediaRowProbes asks whether each media table holds a row that could be a
// media reference: any asset, any scanned library file, a ready thumbnail or a cached cover.
// This is the condition under which NoMedia's "none" could be wrong for some
// blob (MediaTables reads exactly these), so it is the one checked: an
// undecodable thumbnail row references nothing and does not refuse.
var mediaRowProbes = map[string]string{
	"music_album_candidates": `SELECT EXISTS (SELECT 1 FROM music_album_candidates WHERE cover_hash IS NOT NULL)`,
	"music_album_overrides":  `SELECT EXISTS (SELECT 1 FROM music_album_overrides WHERE cover_hash IS NOT NULL)`,
	"assets":                 `SELECT EXISTS (SELECT 1 FROM assets)`,
	"derived_thumbnails":     `SELECT EXISTS (SELECT 1 FROM derived_thumbnails WHERE status = 'ready')`,
	"scanned_files":          `SELECT EXISTS (SELECT 1 FROM scanned_files)`,
}

// queryer is what a *sql.DB and a *sql.Tx have in common for refuseMediaRows.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// RefuseMediaRows is NoMedia's guard on its own: ErrMediaRowsPresent when
// media references exist, nil otherwise
// (absent and empty media tables both pass). A caller about to commit a
// database to NoMedia — adopting it onto Mnemosyne's chains (#975) — asks
// first, so a database NoMedia would refuse is refused untouched.
func RefuseMediaRows(ctx context.Context, db *sql.DB) error { return refuseMediaRows(ctx, db) }

// refuseMediaRows fails, wrapping ErrMediaRowsPresent and naming the tables,
// when a media table in the database q reads holds a row that could be a
// media reference, and fails when it cannot tell. Media tables that are
// absent, or present and empty, pass. On a *sql.Tx it reads that
// transaction's snapshot.
func refuseMediaRows(ctx context.Context, q queryer) error {
	tables, err := presentMediaTables(ctx, q)
	if err != nil {
		return err
	}
	var holding []string
	for _, table := range tables {
		var has bool
		if err := q.QueryRowContext(ctx, mediaRowProbes[table]).Scan(&has); err != nil {
			return fmt.Errorf("corestore: checking %s for media rows: %w", table, err)
		}
		if has {
			holding = append(holding, table)
		}
	}
	if len(holding) > 0 {
		return fmt.Errorf("%w (%s): a media record there could reference a blob the ledger would "+
			"release or reclaim; build the store with MediaTables instead",
			ErrMediaRowsPresent, strings.Join(holding, ", "))
	}
	return nil
}

// presentMediaTables is which media tables the database q reads has.
func presentMediaTables(ctx context.Context, q queryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, mediaTablesQuery)
	if err != nil {
		return nil, fmt.Errorf("corestore: checking the database for media tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var present []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("corestore: checking the database for media tables: %w", err)
		}
		present = append(present, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("corestore: checking the database for media tables: %w", err)
	}
	return present, nil
}

// MediaReferencedTx asks the store's Media about blobHash inside tx: the same
// check release intent makes, for a caller that must predict it. A media
// node's legacy vault purge (internal/persistence/vaultpurge) counts what its
// dry run would release with it, so the count and the purge agree.
func (c *Store) MediaReferencedTx(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	return c.mediaReferencedTx(ctx, tx, blobHash)
}

// isNilMedia reports a missing Media, including a typed nil (a nil pointer in
// a non-nil interface), which would otherwise pass New and panic on first
// use.
func isNilMedia(m Media) bool {
	if m == nil {
		return true
	}
	v := reflect.ValueOf(m)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Slice, reflect.Chan, reflect.Interface:
		return v.IsNil()
	}
	return false
}

// isNoMediaItself reports whether m is NoMedia (or a pointer to it), whose
// own methods probe for media rows, rather than a type that embeds it.
func isNoMediaItself(m Media) bool {
	switch m.(type) {
	case NoMedia, *NoMedia:
		return true
	}
	return false
}

// The store's own media calls. Every media question the store asks goes
// through these, so a Media that claims no media without being NoMedia is
// probed for media rows before each call, inside the same transaction.

func (c *Store) mediaReferencedTx(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	if c.guardNoMedia {
		if err := refuseMediaRows(ctx, tx); err != nil {
			return false, err
		}
	}
	return c.media.ReferencedTx(ctx, tx, blobHash)
}

func (c *Store) mediaReclaimedTx(ctx context.Context, tx *sql.Tx, blobHash string) ([]events.Event, error) {
	if c.guardNoMedia {
		if err := refuseMediaRows(ctx, tx); err != nil {
			return nil, err
		}
	}
	return c.media.ReclaimedTx(ctx, tx, c.events, blobHash)
}

func (c *Store) mediaMissingTx(ctx context.Context, tx *sql.Tx, blobHash, peerID, stamp string) ([]events.Event, error) {
	if c.guardNoMedia {
		if err := refuseMediaRows(ctx, tx); err != nil {
			return nil, err
		}
	}
	return c.media.MissingTx(ctx, tx, c.events, blobHash, peerID, stamp)
}

// probeNoMediaRead refuses a read that answers from a no-media claim's SQL
// fragments (the integrity read, the desired set) on a database with media
// rows, so a dry run's counts fail closed too. It is one probe per read.
func (c *Store) probeNoMediaRead(ctx context.Context) error {
	if !c.claimsNoMedia {
		return nil
	}
	return refuseMediaRows(ctx, c.db.Reader())
}

// errMediaRequired is New refusing a store with no Media.
var errMediaRequired = errors.New("corestore: Media is required (NoMedia on a database with no media rows)")
