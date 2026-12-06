package catalog_test

import (
	"context"
	"testing"
)

// refCount finds a blob in a Blobs() listing and returns its reference count.
func refCount(t *testing.T, h *harness, hash string) int {
	t.Helper()
	blobs, err := h.cat.Blobs(context.Background())
	if err != nil {
		t.Fatalf("Blobs: %v", err)
	}
	for _, b := range blobs {
		if b.Hash.String() == hash {
			return b.References
		}
	}
	t.Fatalf("blob %s not listed", hash)
	return -1
}

// TestIsVaultBlobExcludesMedia is what confines a restricted principal's blob
// reads (ADR-0104): a pinned blob nothing else references is a vault blob; an
// unpinned one is not; and media stays media even when someone pins its hash.
func TestIsVaultBlobExcludesMedia(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	vault, loose, media := hashOf('a'), hashOf('b'), hashOf('c')
	h.seedBlobs(t, vault, loose)
	h.seedAsset(t, media, "e-media", "file", 1080)
	for _, b := range []string{vault, media} {
		if err := h.placements.PinPlacement(ctx, b, "peer-self"); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		hash string
		want bool
	}{{vault, true}, {loose, false}, {media, false}} {
		got, err := h.cat.IsVaultBlob(ctx, c.hash)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("IsVaultBlob(%s) = %v, want %v", c.hash, got, c.want)
		}
	}
}
