package catalog

import (
	"context"
	"database/sql"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/manifests"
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

// Catalog still satisfies the manifest interfaces and GC's catalog, through
// the embedded store.
var (
	_ manifests.Store   = (*Catalog)(nil)
	_ manifests.Index   = (*Catalog)(nil)
	_ integrity.Catalog = (*Catalog)(nil)
)

// The transaction-scoped helper, under the name the rest of this package
// calls it by.

func adoptBlob(ctx context.Context, tx *sql.Tx, hash string, size int64, now string) (bool, error) {
	return corestore.AdoptBlobTx(ctx, tx, hash, size, now)
}
