// Package corestore is the part of the control-plane catalog both services
// read and write: blob transfer and adoption, chunk manifests, peer catalog
// snapshots and inventory reports, durability evidence and session management
// grants, and what a placement pin or a taken placement does to a blob (its
// row, release intent and grace window). It is the storage fabric's and the
// peer fabric's ledger, with no works, editions, libraries, wants or
// providers in it.
//
// It left persistence/catalog (#959, #757) so that the personal service can be
// built on it without linking the media catalog: the placement store's writes
// need only a *Store (#958). Where release intent must weigh media references,
// the store asks the Media it was built with, in the same
// transaction. persistence/catalog embeds a *Store and keeps every name it
// had, so no caller changes: the same database, the same event log and the
// same transactions.
package corestore

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
)

// timestampFormat is the catalog's, kept identical so rows written here are
// byte for byte what they were when this code lived in persistence/catalog:
// RFC3339Nano, trailing zeros trimmed. A column that SQL compares or sorts by
// is written with sqlite.FormatTimestamp instead; both parse with either
// layout.
const timestampFormat = time.RFC3339Nano

// Clock is the catalog's source of "now". A test injects one; production uses
// the system clock in UTC.
type Clock interface{ Now() time.Time }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

// Options configures a Store. DB, Events, SelfPeer and Media are required.
type Options struct {
	DB     *sqlite.DB
	Events *events.Log
	// SelfPeer returns this node's peer id, creating the self row on first
	// use. The media catalog passes its own SelfPeer; a ledger built without
	// the catalog passes a SelfPeerSource's (#975). The store asks rather
	// than keeping a second copy.
	SelfPeer func(context.Context) (string, error)
	// Media is the media side of release intent and GC (media.go): whether a
	// media record references a blob, as a transaction check and as SQL, and
	// the media rows a reclaim or a lost blob changes. Any database still on
	// the shared migration chain passes MediaTables (the media catalog's
	// Media is that type); a database with no media rows passes NoMedia,
	// which New refuses on a database that has them. It is required: a
	// missing one is refused, never read as "none".
	Media Media
	// Clock defaults to the system clock.
	Clock Clock
	// Logger defaults to discarding.
	Logger *slog.Logger

	// LocalStore, when set, lets peer convergence check whether this node's
	// content store holds a blob whose blobs row is missing. Without it a
	// self-pin for an unknown, unheld blob is planned (the adoption path,
	// #658); with it such a pin is skipped and counted as Missing (#720).
	LocalStore LocalHolder
	// PlacementSiblings is this node's placement.siblings (ADR-0114): the
	// peers its uploads are offered to. Peer convergence chunks an upload a
	// sibling lacks, since that sibling is about to pull it from here.
	PlacementSiblings []string
}

// ErrBytesGone is a vault upload (internal/persistence/placementstore) or
// RecordBlobTransferred finding the bytes it was asked to record no longer in
// the store: GC reclaimed a released blob of the same hash between the store
// write and this commit (#779). Nothing was recorded; the upload or transfer
// should be retried. persistence/catalog's ErrBytesGone is this value, and the
// text is unchanged from when it was defined there.
var ErrBytesGone = errors.New("catalog: the blob's bytes are no longer in the store")

// Store is the shared ledger. Its methods are the ones persistence/catalog's
// Catalog exposed for the same tables; Catalog embeds a *Store.
type Store struct {
	db       *sqlite.DB
	events   *events.Log
	clock    Clock
	selfPeer func(context.Context) (string, error)
	media    Media
	log      *slog.Logger
	// localStore and placementSiblings are peer convergence's (Options).
	localStore        LocalHolder
	placementSiblings []string
	// blobRecordsQuery is the integrity read over this store's Media (gc.go).
	blobRecordsQuery string
	// claimsNoMedia is a Media carrying the no-media marker: reads that
	// answer from its SQL fragments probe for media rows first.
	claimsNoMedia bool
	// guardNoMedia is a Media that claims no media but is not NoMedia itself
	// (a struct embedding it): the store probes before each of its media
	// calls rather than trusting its overrides. NoMedia probes itself.
	guardNoMedia bool
}

// New returns a Store. It refuses a missing database, event log, self-peer
// source or Media rather than failing on the first write, and NoMedia on a
// database that has media rows.
func New(o Options) (*Store, error) {
	if o.DB == nil || o.Events == nil || o.SelfPeer == nil {
		return nil, errors.New("corestore: DB, Events and SelfPeer are required")
	}
	if isNilMedia(o.Media) {
		return nil, errMediaRequired
	}
	_, claims := o.Media.(noMediaClaim)
	if claims {
		// Refused at startup rather than at the first release: a store that
		// would answer "no media" on a database with media rows is a wiring
		// mistake, and it is cheapest to name before anything is written.
		// New takes no context, so this one read uses its own.
		if err := refuseMediaRows(context.Background(), o.DB.Reader()); err != nil {
			return nil, err
		}
	}
	clock := o.Clock
	if clock == nil {
		clock = systemClock{}
	}
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Store{
		db: o.DB, events: o.Events, clock: clock, selfPeer: o.SelfPeer, media: o.Media, log: logger,
		blobRecordsQuery: blobRecordsQuery(o.Media),
		claimsNoMedia:    claims,
		localStore:       o.LocalStore, placementSiblings: o.PlacementSiblings,
		guardNoMedia: claims && !isNoMediaItself(o.Media),
	}, nil
}

// The transaction-scoped helper the rest of the catalog runs inside its own
// transactions. Exported so persistence/catalog can keep calling it by its old
// name (it wraps it), and so the legacy vault purge
// (internal/persistence/vaultpurge) can — a placement, purge or thumbnail
// write adopts a blob in the same transaction as the rest of its rows.

// AdoptBlobTx records that a blob exists, inside tx; see adoptBlob.
func AdoptBlobTx(ctx context.Context, tx *sql.Tx, hash string, size int64, now string) (bool, error) {
	return adoptBlob(ctx, tx, hash, size, now)
}
