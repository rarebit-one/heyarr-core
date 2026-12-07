package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// Media is the media side of the ledger. The media catalog supplies heyarr's
// (catalog.Media); a database with no media tables passes NoMedia, which the
// store checks rather than assumes.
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

// ReclaimedTx changes nothing, after refusing a transaction that sees media
// rows.
func (NoMedia) ReclaimedTx(ctx context.Context, tx *sql.Tx, _ *events.Log, _ string) ([]events.Event, error) {
	return nil, refuseMediaRows(ctx, tx)
}

// MissingTx changes nothing, after refusing a transaction that sees media
// rows: a lost blob there would leave a media record that is not marked.
func (NoMedia) MissingTx(ctx context.Context, tx *sql.Tx, _ *events.Log, _, _, _ string) ([]events.Event, error) {
	return nil, refuseMediaRows(ctx, tx)
}

var _ Media = NoMedia{}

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
	 WHERE type = 'table' AND name IN ('assets', 'derived_thumbnails', 'scanned_files')
	 ORDER BY name`

// mediaRowProbes asks whether each media table holds a row that could be a
// media reference: any asset, any scanned library file, a ready thumbnail.
// This is the condition under which NoMedia's "none" could be wrong for some
// blob (catalog.Media reads exactly these), so it is the one checked: an
// undecodable thumbnail row references nothing and does not refuse.
var mediaRowProbes = map[string]string{
	"assets":             `SELECT EXISTS (SELECT 1 FROM assets)`,
	"derived_thumbnails": `SELECT EXISTS (SELECT 1 FROM derived_thumbnails WHERE status = 'ready')`,
	"scanned_files":      `SELECT EXISTS (SELECT 1 FROM scanned_files)`,
}

// queryer is what a *sql.DB and a *sql.Tx have in common for refuseMediaRows.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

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
			"release or reclaim; build the store with the media catalog's Media instead",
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
	return c.media.ReferencedTx(ctx, tx, blobHash)
}

// errMediaRequired is New refusing a store with no Media.
var errMediaRequired = errors.New("corestore: Media is required (NoMedia on a database with no media rows)")
