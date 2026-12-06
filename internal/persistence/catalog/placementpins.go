package catalog

import (
	"context"
	"errors"
	"fmt"
)

// Placement pins (ADR-0096) as the shared catalog reads them.
//
// The pins are written by the placement store (internal/persistence/
// placementstore, Mnemosyne's alone, #958): a device's pin and unpin, a vault
// upload's pin, its confirmation and its expiry. The rows stay in this
// database, because what a pin means to everything else is answered here, by
// SQL in the reader's own query or transaction: convergence unions the pins
// into replication targets (AllPlacementPins), GC counts them as references
// (Blobs, wantedAtReclaim, GuardUnlink), release intent checks them in the
// transaction that removed one (recordReleaseIfUnwanted), and a restricted
// read asks whether a blob is vault ciphertext (IsVaultBlob). A media node's
// legacy purge (purge.go) is the one writer left here, and it only removes
// pins.

// ErrBytesGone is a vault upload (internal/persistence/placementstore) or
// RecordBlobTransferred finding the bytes it was asked to record no longer in
// the store: GC reclaimed a released blob of the same hash between the store
// write and this commit (#779). Nothing was recorded; the upload or transfer
// should be retried.
var ErrBytesGone = errors.New("catalog: the blob's bytes are no longer in the store")

// PlacementPin is one recorded pin: a ciphertext blob a peer should hold
// (ADR-0096). It is the (blob, peer) pair and nothing else — the table carries a
// created_at, but a placement decision does not depend on when the pin was made.
type PlacementPin struct {
	BlobHash string
	PeerID   string
}

// AllPlacementPins is every placement pin, in deterministic order.
//
// It is what convergence unions on top of the canonical-set diff: a pin says a
// blob belongs on a peer even when no live asset does (a vault blob has no
// `assets` row, ADR-0096), so the pins are the second source of "what a peer
// should hold" that PlanPeerConvergence consults after replication.Diff. Ordered
// by blob then peer so the union it feeds stays as deterministic as the diff.
func (c *Catalog) AllPlacementPins(ctx context.Context) ([]PlacementPin, error) {
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT blob_hash, peer_id FROM placement_pins ORDER BY blob_hash, peer_id`)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the placement pins: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []PlacementPin
	for rows.Next() {
		var p PlacementPin
		if err := rows.Scan(&p.BlobHash, &p.PeerID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// IsVaultBlob reports whether a blob is a vault blob: pinned to some peer
// (ADR-0096) or taken from a sibling site (ADR-0114), and referenced by no
// asset and no scanned library file. It is what
// confines a restricted principal's blob reads to ciphertext (ADR-0104): media
// is never a vault blob, even if someone pins its hash, because media is always
// reachable from an `assets` or `scanned_files` row.
func (c *Catalog) IsVaultBlob(ctx context.Context, blobHash string) (bool, error) {
	var ok bool
	err := c.db.Reader().QueryRowContext(ctx, `
		SELECT (EXISTS (SELECT 1 FROM placement_pins WHERE blob_hash = ?)
		        OR EXISTS (SELECT 1 FROM peer_placements WHERE blob_hash = ?))
		   AND NOT EXISTS (SELECT 1 FROM assets WHERE blob_hash = ?)
		   AND NOT EXISTS (SELECT 1 FROM scanned_files WHERE blob_hash = ?)`,
		blobHash, blobHash, blobHash, blobHash).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("catalog: checking whether %s is a vault blob: %w", blobHash, err)
	}
	return ok, nil
}
