package crdt_test

// album_parity_test.go mints the CROSS-LANGUAGE PARITY VECTORS for the album CRDT
// (#756), on the same discipline parity_test.go documents for the other kinds: the
// exact json.Marshal(change) wire bytes in, the deterministic Albums.Encode() and
// Snapshot() out. The Kotlin twin decodes `changes`, folds them in ANY order, and
// must reproduce `encode` and `snapshot` byte-for-byte.
//
// Regenerate with:  go test ./internal/personalstate/crdt -run TestParityVectors -update

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultcrdt"
)

func vecBlob(pair string) string { return "blake3:" + strings.Repeat(pair, 32) }

func vecPhoto(manifestPair, hashPair string) *vaultcrdt.PhotoManifest {
	return &vaultcrdt.PhotoManifest{
		Manifest: vecBlob(manifestPair), Thumbnail: vecBlob("e" + manifestPair[:1]),
		Sidecar: vecBlob("f" + manifestPair[:1]), PlaintextHash: vecBlob(hashPair),
		Width: 4000, Height: 3000, TakenAt: 1_700_000_000,
	}
}

func albumVectors(t *testing.T) vectorFile {
	t.Helper()
	const step = vaultcrdt.AlbumPosStep
	w := func(at uint64, writer string) (uint64, crdt.PosTag) { return at, crdt.PosTag(writer) }
	ch := func(op vaultcrdt.AlbumOp, album string, at uint64, writer string) vaultcrdt.AlbumChange {
		a, wr := w(at, writer)
		return vaultcrdt.AlbumChange{Op: op, AlbumID: album, At: a, Writer: wr}
	}
	create := func(album, title string, at uint64, writer string) vaultcrdt.AlbumChange {
		c := ch(vaultcrdt.AlbumOpCreate, album, at, writer)
		c.Title = title
		return c
	}
	add := func(album string, p *vaultcrdt.PhotoManifest, pos, at uint64, writer string) vaultcrdt.AlbumChange {
		c := ch(vaultcrdt.AlbumOpAddItem, album, at, writer)
		c.Item, c.Pos = p, pos
		return c
	}
	remove := func(album string, itemAt uint64, itemBy string, at uint64, writer string) vaultcrdt.AlbumChange {
		c := ch(vaultcrdt.AlbumOpRemoveItem, album, at, writer)
		c.Base = vaultcrdt.WriteKey{At: itemAt, Writer: crdt.PosTag(itemBy)}
		return c
	}
	move := func(album string, itemAt uint64, itemBy string, pos, at uint64, writer string) vaultcrdt.AlbumChange {
		c := ch(vaultcrdt.AlbumOpMoveItem, album, at, writer)
		c.Base, c.Pos = vaultcrdt.WriteKey{At: itemAt, Writer: crdt.PosTag(itemBy)}, pos
		return c
	}
	title := func(album, v string, at uint64, writer string) vaultcrdt.AlbumChange {
		c := ch(vaultcrdt.AlbumOpSetTitle, album, at, writer)
		c.Title = v
		return c
	}
	caption := func(album, v string, at uint64, writer string) vaultcrdt.AlbumChange {
		c := ch(vaultcrdt.AlbumOpSetCaption, album, at, writer)
		c.Caption = v
		return c
	}
	cover := func(album, manifest string, at uint64, writer string) vaultcrdt.AlbumChange {
		c := ch(vaultcrdt.AlbumOpSetCover, album, at, writer)
		c.Cover = manifest
		return c
	}
	pA, pB, pC := vecPhoto("a1", "1a"), vecPhoto("b2", "2b"), vecPhoto("c3", "3c")
	pDup := vecPhoto("d4", "1a") // photoA's plaintext under a second manifest

	scenarios := []struct {
		name    string
		changes []vaultcrdt.AlbumChange
	}{
		{"empty", nil},
		{"create-then-add-in-order", []vaultcrdt.AlbumChange{
			create("alb", "Trip", 1, "w1"),
			add("alb", pA, step, 2, "w1"), add("alb", pB, 2*step, 3, "w1"), add("alb", pC, 3*step, 4, "w1"),
		}},
		{"concurrent-adds-tie-by-writer", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pB, step, 2, "w2"), add("alb", pA, step, 2, "w1"), // same pos, same At → w1 before w2
		}},
		{"add-wins-over-concurrent-remove", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"),
			remove("alb", 2, "w1", 3, "w1"), // observed the first add only
			add("alb", pA, step, 3, "w2"),   // concurrent re-add → survives
		}},
		{"remove-tombstones-observed-add", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"), add("alb", pA, step, 2, "w1"), remove("alb", 2, "w1", 3, "w1"),
		}},
		{"move-to-front", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"), add("alb", pB, 2*step, 3, "w1"), add("alb", pC, 3*step, 4, "w1"),
			move("alb", 4, "w1", step/2, 5, "w1"),
		}},
		{"move-to-position-zero-omits-pos", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"), add("alb", pB, 2*step, 3, "w1"),
			move("alb", 3, "w1", 0, 4, "w1"), // pos 0 is omitted on the wire and still means 0
		}},
		{"concurrent-moves-greater-key-wins", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"), add("alb", pB, 2*step, 3, "w1"),
			move("alb", 3, "w1", 1, 4, "w1"), move("alb", 3, "w1", 5*step, 4, "w2"), // w2 > w1 → b stays last
		}},
		{"stale-move-before-add-is-ignored", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			move("alb", 3, "w1", 1, 2, "w1"), // targets an add with a greater key
			add("alb", pA, step, 3, "w1"),
		}},
		{"cover-set", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"), add("alb", pB, 2*step, 3, "w1"),
			cover("alb", pB.Manifest, 4, "w1"),
		}},
		{"cover-falls-back-to-first-item", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"), add("alb", pB, 2*step, 3, "w1"),
			cover("alb", pA.Manifest, 4, "w1"),
			remove("alb", 2, "w1", 5, "w1"), // the cover photo leaves → first item (b)
		}},
		{"title-and-caption-lww-tie-by-writer", []vaultcrdt.AlbumChange{
			create("alb", "Draft", 1, "w1"),
			title("alb", "From w2", 2, "w2"), title("alb", "From w1", 2, "w1"),
			caption("alb", "k1", 3, "w1"), caption("alb", "k2", 2, "w9"), // At 3 beats At 2 whatever the writer
		}},
		{"delete-album", []vaultcrdt.AlbumChange{
			create("alb", "Gone", 1, "w1"), add("alb", pA, step, 2, "w1"), ch(vaultcrdt.AlbumOpDelete, "alb", 3, "w1"),
		}},
		{"recreate-after-delete-starts-clean", []vaultcrdt.AlbumChange{
			create("alb", "Old", 1, "w1"), add("alb", pA, step, 2, "w1"), ch(vaultcrdt.AlbumOpDelete, "alb", 3, "w1"),
			create("alb", "", 4, "w1"), add("alb", pB, step, 5, "w1"),
		}},
		{"add-racing-delete-survives", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"), ch(vaultcrdt.AlbumOpDelete, "alb", 2, "w1"),
			add("alb", pA, step, 2, "w2"), // same At, greater writer → the delete does not cover it
			create("alb", "", 2, "w3"),    // a re-create at the same At with a greater writer beats the delete → live, with a
		}},
		{"dedupe-by-plaintext-hash", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"), add("alb", pDup, 2*step, 3, "w2"), add("alb", pB, 3*step, 4, "w1"),
		}},
		{"two-albums-sorted", []vaultcrdt.AlbumChange{
			create("zeta", "Z", 1, "w1"), create("alpha", "A", 2, "w1"), add("zeta", pC, step, 3, "w1"),
		}},
		{"malformed-changes-are-skipped", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"),
			add("alb", pA, step, 2, "w1"),
			{Op: vaultcrdt.AlbumOpAddItem, AlbumID: "alb", At: 3, Writer: "w1"}, // no item
			{Op: vaultcrdt.AlbumOpAddItem, AlbumID: "alb", Item: &vaultcrdt.PhotoManifest{Manifest: "x", PlaintextHash: "y"}, At: 4, Writer: "w1"},
			{Op: vaultcrdt.AlbumOpRemoveItem, AlbumID: "alb", At: 5, Writer: "w1"},         // no base
			{Op: vaultcrdt.AlbumOpDelete, AlbumID: "alb", Title: "x", At: 6, Writer: "w1"}, // delete carries a title
			{Op: vaultcrdt.AlbumOp(200), AlbumID: "alb", At: 50, Writer: "w1"},             // unknown op
			{Op: vaultcrdt.AlbumOpCreate, AlbumID: "", At: 60, Writer: "w1"},               // no album id
			{Op: vaultcrdt.AlbumOpCreate, AlbumID: "alb", At: 70},                          // no writer
		}},
		{"counter-poison-saturates-at-maxuint64", []vaultcrdt.AlbumChange{
			create("alb", "", 1, "w1"), add("alb", pA, maxU64, maxU64, "w1"),
		}},
	}
	vf := vectorFile{Kind: "album", Note: vectorNote}
	for _, sc := range scenarios {
		a := vaultcrdt.NewAlbums()
		raw := make([]json.RawMessage, 0, len(sc.changes))
		for _, c := range sc.changes {
			raw = append(raw, mustMarshal(t, c))
		}
		a.Apply(sc.changes...)
		vf.Vectors = append(vf.Vectors, wireVector{
			Name: sc.name, Changes: raw, Encode: a.Encode(), Snapshot: mustSnap(t, a.Snapshot),
		})
	}
	return vf
}

func foldAlbum(t *testing.T, v wireVector) (string, string) {
	t.Helper()
	a := vaultcrdt.NewAlbums()
	for _, r := range v.Changes {
		var c vaultcrdt.AlbumChange
		mustUnmarshal(t, r, &c)
		a.Apply(c)
	}
	return a.Encode(), mustSnap(t, a.Snapshot)
}

// TestAlbumParityFoldIsOrderFree proves, against the committed vectors, that the
// fold is order-independent: every vector's changes reversed, and in 20 random
// permutations, reproduce the same `encode` and `snapshot` — the property the
// Kotlin twin must hold too, so a port may shuffle the same file to prove itself.
func TestAlbumParityFoldIsOrderFree(t *testing.T) {
	vf := loadVectorFile(t, "album.json")
	for _, v := range vf.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			perms := [][]json.RawMessage{reversed(v.Changes)}
			src := rand.New(rand.NewSource(int64(len(v.Name)))) //nolint:gosec // deterministic test shuffle
			for i := 0; i < 20; i++ {
				p := append([]json.RawMessage(nil), v.Changes...)
				src.Shuffle(len(p), func(a, b int) { p[a], p[b] = p[b], p[a] })
				perms = append(perms, p)
			}
			for i, p := range perms {
				enc, snap := foldAlbum(t, wireVector{Changes: p})
				if enc != v.Encode || snap != v.Snapshot {
					t.Fatalf("permutation %d of %q diverged from the vector:\n--- want ---\n%s\n--- got ---\n%s", i, v.Name, v.Encode, enc)
				}
			}
		})
	}
}

func reversed(in []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, len(in))
	for i, r := range in {
		out[len(in)-1-i] = r
	}
	return out
}
