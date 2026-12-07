package corestore

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/events"
)

// The shared ledger's half of a write to placements taken from a sibling
// (ADR-0114).
//
// The taken placements themselves are the placement store's
// (internal/persistence/placementstore, Mnemosyne's), in the same database. What
// a taken or withdrawn placement does to a blob is the ledger's, because the
// same rules serve placement pins and media references: the blob row, release
// intent and its grace window (#779). They left the media catalog (#958) so
// the placement store can be built on this package alone; the media references
// they weigh are the store's MediaReferences. The placement store calls these
// inside ITS transaction, so the placement row, the blob facts, release intent
// and every event they emit commit together or not at all; each returns the
// events it emitted, for the caller to publish after the commit.

// SelfPeer returns this node's peer id, from the source the store was built
// with.
func (c *Store) SelfPeer(ctx context.Context) (string, error) { return c.selfPeer(ctx) }

// RequirePeerTx fails, wrapping inventory.ErrUnknownPeer, when peerID has no
// peers row.
func (c *Store) RequirePeerTx(ctx context.Context, tx *sql.Tx, peerID string) error {
	return peerExists(ctx, tx, peerID)
}

// TakePlacementTx is a blob newly taken from source: a `blobs` row adopted from
// the size hint when there is none (metadata only: the pull verifies the bytes,
// invariant 1), with blob.created, and the blob wanted again, so any release
// intent is cleared and its grace window starts afresh.
func (c *Store) TakePlacementTx(
	ctx context.Context, tx *sql.Tx, source, blobHash string, size int64, now string,
) ([]events.Event, error) {
	var pending []events.Event
	adopted, err := adoptBlob(ctx, tx, blobHash, size, now)
	if err != nil {
		return nil, err
	}
	if adopted {
		ev, err := c.events.EmitTx(ctx, tx, events.TypeBlobCreated, "blob", blobHash, map[string]any{
			"size": size, "vault": true, "placed_by": source,
		})
		if err != nil {
			return nil, err
		}
		pending = append(pending, ev)
	}
	wanted, err := c.markWanted(ctx, tx, blobHash, wantedByPlacement)
	if err != nil {
		return nil, err
	}
	return append(pending, wanted...), nil
}

// WithdrawPlacementTx is a placement source withdrew, called after the caller
// deleted its row in the same transaction so the check sees the removal: the
// owner letting the blob go there. If nothing else here wants it (no pin, no
// other taken placement, no media reference), that is release intent (#779);
// the bytes go only by GC and its grace window (invariant 8).
func (c *Store) WithdrawPlacementTx(
	ctx context.Context, tx *sql.Tx, source, blobHash, now string,
) ([]events.Event, error) {
	return c.recordReleaseIfUnwanted(ctx, tx, blobHash, releaseWithdrawn, source, now)
}

// The ledger's half of a placement pin write (ADR-0096, #714). The pins
// themselves are the placement store's, like the taken placements above, and
// these run inside its transaction for the same reason: a pin, the blob facts
// it retains and the release it records or clears commit together.

// HoldVaultBlobTx records a vault blob this node has stored and verified: its
// `blobs` row (with blob.created when it is new) and peerID's `present`
// replica (with replica.present when that changed). It writes nothing that is
// already so, so a re-upload emits nothing (invariant 9).
func (c *Store) HoldVaultBlobTx(
	ctx context.Context, tx *sql.Tx, blobHash string, size int64, peerID, now string,
) ([]events.Event, error) {
	var pending []events.Event
	adopted, err := adoptBlob(ctx, tx, blobHash, size, now)
	if err != nil {
		return nil, err
	}
	if adopted {
		ev, err := c.events.EmitTx(ctx, tx, events.TypeBlobCreated, "blob", blobHash, map[string]any{
			"size": size, "vault": true,
		})
		if err != nil {
			return nil, err
		}
		pending = append(pending, ev)
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, verified_at, updated_at)
		VALUES (?, ?, 'present', ?, ?, ?)
		ON CONFLICT (blob_hash, peer_id) DO UPDATE SET
			state = 'present', bytes_present = excluded.bytes_present,
			verified_at = excluded.verified_at, updated_at = excluded.updated_at
		WHERE replicas.state <> 'present' OR replicas.bytes_present <> excluded.bytes_present`,
		blobHash, peerID, size, now, now)
	if err != nil {
		return nil, fmt.Errorf("catalog: recording the vault replica of %s on peer %s: %w", blobHash, peerID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("catalog: recording the vault replica of %s on peer %s: %w", blobHash, peerID, err)
	}
	if n == 1 {
		ev, err := c.events.EmitTx(ctx, tx, events.TypeReplicaPresent, "blob", blobHash, map[string]any{
			"peer_id": peerID, "bytes_present": size,
		})
		if err != nil {
			return nil, err
		}
		pending = append(pending, ev)
	}
	return pending, nil
}

// PinTx is a blob pinned (again): whatever release it carried no longer
// stands, and its grace window starts afresh the next time it goes
// unreferenced (#779).
func (c *Store) PinTx(ctx context.Context, tx *sql.Tx, blobHash string) ([]events.Event, error) {
	return c.markWanted(ctx, tx, blobHash, wantedByPin)
}

// UnpinTx is a pin removed, called after the caller deleted its row in the
// same transaction so the check sees the removal. If nothing else here wants
// the blob (no other pin, no taken placement, no media reference), that is
// release intent (#779); the bytes go only by GC and its grace window
// (invariant 8).
func (c *Store) UnpinTx(ctx context.Context, tx *sql.Tx, blobHash, now string) ([]events.Event, error) {
	return c.recordReleaseIfUnwanted(ctx, tx, blobHash, releaseUnpinned, "", now)
}
