package placementstore_test

import (
	"context"
	"testing"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
)

// releaseOf is what the catalog reports for a blob: its references and the
// release intent GC honours.
func (h *harness) releaseOf(t *testing.T, hash string) integrity.Blob {
	t.Helper()
	parsed, err := hashing.Parse(hash)
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.cat.Blob(context.Background(), parsed)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestPlacementPinCountsAsAReference is the retention that keeps a vault blob
// alive (ADR-0096): a vault blob has no `assets` row, so without a pin GC sees it
// as unreferenced and reclaims it. A placement pin must count as a reference so
// GC keeps it — and drop back to reclaimable when the pin is removed.
func TestPlacementPinCountsAsAReference(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	blob := hashOf('a')
	h.seedBlobs(t, blob) // a blob with NO assets row — a vault blob

	// Unreferenced before any pin: GC would reclaim it.
	if got := refCount(t, h, blob); got != 0 {
		t.Fatalf("an unpinned vault blob should have 0 references, got %d", got)
	}

	// A pin makes it referenced — GC keeps it.
	if err := h.store.PinPlacement(ctx, blob, "peer-self"); err != nil {
		t.Fatalf("PinPlacement: %v", err)
	}
	if got := refCount(t, h, blob); got != 1 {
		t.Fatalf("a pinned vault blob should have 1 reference, got %d", got)
	}

	// A pin for a second peer counts too; re-pinning is idempotent per (blob, peer).
	if err := h.store.PinPlacement(ctx, blob, "peer-b"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PinPlacement(ctx, blob, "peer-b"); err != nil {
		t.Fatal(err)
	}
	if got := refCount(t, h, blob); got != 2 {
		t.Fatalf("two distinct pins should be 2 references (idempotent per peer), got %d", got)
	}

	// Removing the pins returns it to reclaimable.
	if err := h.store.UnpinPlacement(ctx, blob, "peer-self"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UnpinPlacement(ctx, blob, "peer-b"); err != nil {
		t.Fatal(err)
	}
	if got := refCount(t, h, blob); got != 0 {
		t.Fatalf("after unpinning, the blob should be reclaimable again (0 refs), got %d", got)
	}
}

// TestPinPlacementRejectsEmptyArgs: a pin needs both a blob and a peer.
func TestPinPlacementRejectsEmptyArgs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if err := h.store.PinPlacement(ctx, "", "peer"); err == nil {
		t.Fatal("an empty blob hash must be refused")
	}
	if err := h.store.PinPlacement(ctx, hashOf('a'), ""); err == nil {
		t.Fatal("an empty peer id must be refused")
	}
}
