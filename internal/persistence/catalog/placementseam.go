package catalog

import (
	"context"
	"database/sql"

	"github.com/rarebit-one/heyarr-core/internal/events"
)

// The catalog's half of a write to placements taken from a sibling (ADR-0114).
//
// The taken placements themselves are the placement store's
// (internal/persistence/placementstore, Mnemosyne's), in the same database. What
// a taken or withdrawn placement does to a blob is the catalog's, because the
// same rules serve placement pins and media references: the blob row, release
// intent and its grace window (#779). The store calls these inside ITS
// transaction, so the placement row, the blob facts, release intent and every
// event they emit commit together or not at all; each returns the events it
// emitted, for the caller to publish after the commit.

// RequirePeerTx fails, wrapping inventory.ErrUnknownPeer, when peerID has no
// catalog row.
func (c *Catalog) RequirePeerTx(ctx context.Context, tx *sql.Tx, peerID string) error {
	return peerExists(ctx, tx, peerID)
}

// TakePlacementTx is a blob newly taken from source: a `blobs` row adopted from
// the size hint when there is none (metadata only: the pull verifies the bytes,
// invariant 1), with blob.created, and the blob wanted again, so any release
// intent is cleared and its grace window starts afresh.
func (c *Catalog) TakePlacementTx(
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
// other taken placement, no asset, no scanned library file), that is release
// intent (#779); the bytes go only by GC and its grace window (invariant 8).
func (c *Catalog) WithdrawPlacementTx(
	ctx context.Context, tx *sql.Tx, source, blobHash, now string,
) ([]events.Event, error) {
	return c.recordReleaseIfUnwanted(ctx, tx, blobHash, releaseWithdrawn, source, now)
}
