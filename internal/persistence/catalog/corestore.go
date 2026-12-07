package catalog

import (
	"context"
	"database/sql"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/manifests"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
)

// The shared ledger — blob transfer and adoption, chunk manifests, peer
// snapshots and inventory reports, durability evidence and management grants —
// lives in internal/persistence/corestore (#959), and so, since #958, do the
// placement-pin and taken-placement seams and release intent. Catalog embeds a
// *corestore.Store, so its methods are still Catalog's; the names below keep
// every catalog.X its callers use.

type (
	// ManagementGrant is corestore.ManagementGrant.
	ManagementGrant = corestore.ManagementGrant
	// SnapshotRecord is corestore.SnapshotRecord.
	SnapshotRecord = corestore.SnapshotRecord
	// SnapshotRequest is corestore.SnapshotRequest.
	SnapshotRequest = corestore.SnapshotRequest
	// BlobTransfer is corestore.BlobTransfer.
	BlobTransfer = corestore.BlobTransfer
)

// The same error values, so errors.Is holds across the move.
var (
	ErrManifestBlobUnknown = corestore.ErrManifestBlobUnknown
	ErrNoPeerSnapshot      = corestore.ErrNoPeerSnapshot
	ErrBlobSizeUnknown     = corestore.ErrBlobSizeUnknown
)

// Catalog still satisfies the manifest interfaces, through the embedded store.
var (
	_ manifests.Store = (*Catalog)(nil)
	_ manifests.Index = (*Catalog)(nil)
)

// The transaction-scoped helpers, under the names the rest of this package
// (and the placement and purge code) calls them by.

func adoptBlob(ctx context.Context, tx *sql.Tx, hash string, size int64, now string) (bool, error) {
	return corestore.AdoptBlobTx(ctx, tx, hash, size, now)
}

func hasDurabilityEvidence(ctx context.Context, tx *sql.Tx, hash string) (bool, error) {
	return corestore.HasDurabilityEvidenceTx(ctx, tx, hash)
}

func (c *Catalog) clearRelease(ctx context.Context, tx *sql.Tx, hash, why string) ([]events.Event, error) {
	return c.ClearReleaseTx(ctx, tx, hash, why)
}

func deleteRelease(ctx context.Context, tx *sql.Tx, hash string) (int64, error) {
	return corestore.DeleteReleaseTx(ctx, tx, hash)
}
