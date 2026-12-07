package catalog

import "github.com/rarebit-one/heyarr-core/internal/persistence/corestore"

// Placement pins (ADR-0096) as the media catalog reads them.
//
// The pins are written by the placement store (internal/persistence/
// placementstore, Mnemosyne's alone, #958), and read, with the taken
// placements, by the shared ledger (corestore): convergence's pin union
// (PinGaps, AllPlacementPins) and the restricted-read check (IsVaultBlob).
// The rows stay in this database, because GC counts them as references here
// (Blobs, wantedAtReclaim, GuardUnlink), by SQL in its own query or
// transaction. The catalog writes none of them: a media node's legacy purge,
// the last writer that did, is internal/persistence/vaultpurge, heyarr's
// alone, over the ledger's seams (#958).

// ErrBytesGone is corestore.ErrBytesGone, the same value, so errors.Is holds
// across the move (#958).
var ErrBytesGone = corestore.ErrBytesGone

// PlacementPin is corestore.PlacementPin.
type PlacementPin = corestore.PlacementPin
