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
// the store asks the MediaReferences it was built with, in the same
// transaction. persistence/catalog embeds a *Store and keeps every name it
// had, so no caller changes: the same database, the same event log and the
// same transactions.
package corestore

import (
	"context"
	"database/sql"
	"errors"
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

// Options configures a Store. Every field but Clock is required.
type Options struct {
	DB     *sqlite.DB
	Events *events.Log
	// SelfPeer returns this node's peer id, creating the self row on first
	// use. The media catalog passes its own SelfPeer; a ledger built without
	// the catalog passes a SelfPeerSource's (#975). The store asks rather
	// than keeping a second copy.
	SelfPeer func(context.Context) (string, error)
	// MediaReferences is asked, inside the releasing transaction, whether a
	// media record still references a blob that lost its last pin or taken
	// placement. A media catalog checks its assets, scanned library files and
	// ready thumbnails; a database with no media tables passes
	// NoMediaReferences, which New refuses on a database that has them. It is
	// required: a missing one is refused, never read as "none".
	MediaReferences MediaReferences
	// Clock defaults to the system clock.
	Clock Clock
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
	db        *sqlite.DB
	events    *events.Log
	clock     Clock
	selfPeer  func(context.Context) (string, error)
	mediaRefs MediaReferences
}

// New returns a Store. It refuses a missing database, event log, self-peer
// source or media-reference check rather than failing on the first write, and
// NoMediaReferences on a database that has media tables.
func New(o Options) (*Store, error) {
	if o.DB == nil || o.Events == nil || o.SelfPeer == nil {
		return nil, errors.New("corestore: DB, Events and SelfPeer are required")
	}
	if o.MediaReferences == nil {
		return nil, errMediaReferencesRequired
	}
	if isNoMediaReferences(o.MediaReferences) {
		// Refused at startup rather than at the first release: a store that
		// would answer "no media" on a database that has media tables is a
		// wiring mistake, and it is cheapest to name before anything is
		// written. New takes no context, so this one read uses its own.
		if err := refuseMediaTables(context.Background(), o.DB.Reader()); err != nil {
			return nil, err
		}
	}
	clock := o.Clock
	if clock == nil {
		clock = systemClock{}
	}
	return &Store{db: o.DB, events: o.Events, clock: clock, selfPeer: o.SelfPeer, mediaRefs: o.MediaReferences}, nil
}

// The transaction-scoped helpers the rest of the catalog runs inside its own
// transactions. Exported so persistence/catalog can keep calling them by
// their old names (it wraps each), and so the legacy vault purge
// (internal/persistence/vaultpurge) can — a placement, purge or thumbnail
// write adopts a blob in the same transaction as the rest of its rows.

// AdoptBlobTx records that a blob exists, inside tx; see adoptBlob.
func AdoptBlobTx(ctx context.Context, tx *sql.Tx, hash string, size int64, now string) (bool, error) {
	return adoptBlob(ctx, tx, hash, size, now)
}

// HasDurabilityEvidenceTx reports whether a blob has durability evidence,
// inside tx; see hasDurabilityEvidence.
func HasDurabilityEvidenceTx(ctx context.Context, tx *sql.Tx, hash string) (bool, error) {
	return hasDurabilityEvidence(ctx, tx, hash)
}
