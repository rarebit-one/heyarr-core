package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/events"
)

// Release intent for vault blobs (#779, ADR-0114).
//
// A vault blob is wanted by placement pins (its owner's devices, ADR-0096) and
// by placements taken from a sibling (ADR-0114). When the last of those goes,
// because the owner unpinned it or the sibling it came from withdrew it, nobody
// wants the bytes any more. On a two-site fabric GC's last-copy rule (ADR-0018)
// would still spare them forever at whichever site reclaims second, because no
// other peer claims them. The release row is the record that lets the personal
// profile's GC reclaim that last copy after the grace window (basis `released`).
//
// The row is written only for a vault blob: one no media record reaches.
// What counts as a media record is not this package's to know (#958): a media
// node's catalog has assets and scanned library files, a personal database on
// its own migration chain has neither (#975). So the store is handed a
// MediaReferences, and asks it inside the same transaction as the pin, taken
// placement and release rows. Both transitions are events (blob.released,
// blob.release_cleared), so the log says why a blob became reclaimable and why
// it stopped being.

// MediaReferences reports whether a media record still references blobHash,
// read inside tx: the transaction that is about to record a release, so it
// sees that transaction's writes and no other's. It is never asked after the
// commit or on another database.
//
// An error refuses the release and fails the caller's write, which rolls back
// with no release row and no event: an unreadable reference is not evidence
// that there is none.
type MediaReferences func(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error)

// NoMediaReferences is the MediaReferences of a database with no media tables:
// Mnemosyne's own, whose blobs are wanted only by pins and taken placements
// (#975). It is a choice the caller makes by name; a store is never built
// with a missing MediaReferences standing in for it.
func NoMediaReferences(context.Context, *sql.Tx, string) (bool, error) { return false, nil }

// MediaReferencedTx asks the store's MediaReferences about blobHash inside
// tx: the same check release intent makes, for a caller that must predict it.
// A media node's legacy vault purge (internal/persistence/vaultpurge) counts
// what its dry run would release with it, so the count and the purge agree.
func (c *Store) MediaReferencedTx(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	return c.mediaRefs(ctx, tx, blobHash)
}

// errMediaReferencesRequired is New refusing a store with no MediaReferences.
var errMediaReferencesRequired = errors.New(
	"corestore: MediaReferences is required (NoMediaReferences on a database with no media tables)")

// Release causes, matching blob_releases.cause.
const (
	releaseUnpinned  = "unpinned"
	releaseWithdrawn = "withdrawn"
)

// Why a release was cleared, as blob.release_cleared names it.
const (
	wantedByPin       = "pinned"
	wantedByPlacement = "placement_taken"
)

// recordReleaseIfUnwanted records release intent for blobHash when nothing
// wants it any more: no placement pin, no taken placement and no media
// reference. It is called in the same transaction that removed a pin or a
// taken placement, so the check sees the removal. A blob something still
// wants records nothing.
//
// A recorded release also resets any older grace-window mark, so the window a
// release is honoured after always starts from the release.
func (c *Store) recordReleaseIfUnwanted(
	ctx context.Context, tx *sql.Tx, blobHash, cause, source, now string,
) ([]events.Event, error) {
	referenced, err := c.mediaRefs(ctx, tx, blobHash)
	if err != nil {
		return nil, fmt.Errorf("catalog: checking %s for media references before releasing it: %w", blobHash, err)
	}
	if referenced {
		return nil, nil
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO blob_releases (blob_hash, cause, source_peer_id, released_at)
		SELECT ?, ?, ?, ?
		 WHERE NOT EXISTS (SELECT 1 FROM placement_pins WHERE blob_hash = ?)
		   AND NOT EXISTS (SELECT 1 FROM peer_placements WHERE blob_hash = ?)
		ON CONFLICT (blob_hash) DO UPDATE SET
		   cause = excluded.cause, source_peer_id = excluded.source_peer_id,
		   released_at = excluded.released_at`,
		blobHash, cause, source, now, blobHash, blobHash)
	if err != nil {
		return nil, fmt.Errorf("catalog: recording the release of %s: %w", blobHash, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE blobs SET unreferenced_since = NULL WHERE hash = ? AND unreferenced_since IS NOT NULL`,
		blobHash); err != nil {
		return nil, fmt.Errorf("catalog: restarting the grace window on %s: %w", blobHash, err)
	}
	payload := map[string]any{"cause": cause, "released_at": now}
	if source != "" {
		payload["source_peer_id"] = source
	}
	ev, err := c.events.EmitTx(ctx, tx, events.TypeBlobReleased, "blob", blobHash, payload)
	if err != nil {
		return nil, err
	}
	return []events.Event{ev}, nil
}

// markWanted is a blob wanted again by a new pin or taken placement: its
// release no longer stands, and its grace window starts afresh the next time it
// goes unreferenced, rather than resuming a mark from before (#779).
func (c *Store) markWanted(ctx context.Context, tx *sql.Tx, blobHash, why string) ([]events.Event, error) {
	if _, err := tx.ExecContext(ctx,
		`UPDATE blobs SET unreferenced_since = NULL WHERE hash = ? AND unreferenced_since IS NOT NULL`,
		blobHash); err != nil {
		return nil, fmt.Errorf("catalog: restarting the grace window on %s: %w", blobHash, err)
	}
	return c.ClearReleaseTx(ctx, tx, blobHash, why)
}

// ClearReleaseTx forgets release intent for a blob that is wanted again, and
// emits blob.release_cleared, naming why, when there was one to forget. GC
// calls it too, for a blob a sweep found referenced again.
func (c *Store) ClearReleaseTx(ctx context.Context, tx *sql.Tx, blobHash, why string) ([]events.Event, error) {
	n, err := DeleteReleaseTx(ctx, tx, blobHash)
	if err != nil || n == 0 {
		return nil, err
	}
	ev, err := c.events.EmitTx(ctx, tx, events.TypeBlobReleaseCleared, "blob", blobHash, map[string]any{"why": why})
	if err != nil {
		return nil, err
	}
	return []events.Event{ev}, nil
}

// DeleteReleaseTx removes a release row inside tx, reporting how many went.
// It emits nothing: GC calls it for a blob it reclaimed, whose own event
// says so.
func DeleteReleaseTx(ctx context.Context, tx *sql.Tx, blobHash string) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM blob_releases WHERE blob_hash = ?`, blobHash)
	if err != nil {
		return 0, fmt.Errorf("catalog: clearing the release of %s: %w", blobHash, err)
	}
	return res.RowsAffected()
}
