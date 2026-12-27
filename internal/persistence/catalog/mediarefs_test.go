package catalog_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/peer/placementwire"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/events"
)

// One definition of "a media record references this blob" (#958, mediarefs.go)
// serves release intent, GC's reclaim and unlink checks, the integrity read and
// the restricted-read check. These drive every one of them with each kind of
// media reference, so dropping a kind from the definition fails a release
// case AND a GC case, rather than quietly splitting the two.

// mediaRef seeds one kind of reference to blob. The blob's `blobs` row
// already exists.
type mediaRef struct {
	name string
	// media is whether the definition counts it. An undecodable thumbnail
	// has no thumbnail bytes to keep, so it does not.
	media bool
	// rowless is whether it can stand without a `blobs` row (an asset or a
	// scanned file cannot: their foreign keys need one).
	rowless bool
	seed    func(t *testing.T, h *harness, blob string)
}

var mediaRefs = []mediaRef{
	{name: "candidate cover", media: true, seed: func(t *testing.T, h *harness, blob string) {
		h.exec(t, `INSERT INTO music_album_candidates VALUES
			('w1','digest',1,'key','asset','embedded','','',0,?,'','',0,0,0,'provisional',0,'tags')`, blob)
	}},
	{name: "override cover", media: true, seed: func(t *testing.T, h *harness, blob string) {
		h.exec(t, `INSERT INTO music_album_overrides VALUES ('w1','digest','asset','manual',1,0,NULL,NULL,?)`, blob)
	}},
	{name: "none", rowless: true, seed: func(*testing.T, *harness, string) {}},
	{name: "asset", media: true, seed: seedAssetOn},
	{name: "scanned file", media: true, seed: seedScannedFileOn},
	{name: "ready thumbnail", media: true, rowless: true, seed: func(t *testing.T, h *harness, blob string) {
		seedThumbnailOf(t, h, blob, "ready")
	}},
	{name: "undecodable thumbnail", rowless: true, seed: func(t *testing.T, h *harness, blob string) {
		seedThumbnailOf(t, h, blob, "undecodable")
	}},
}

func seedAssetOn(t *testing.T, h *harness, blob string) {
	t.Helper()
	h.exec(t, `INSERT INTO libraries (id, name, content_type, created_at) VALUES ('lib-m', 'Media', 'movie', ?)`, stamp)
	h.exec(t, `INSERT INTO works (id, content_type, work_key, title, sort_title, created_at, updated_at)
		VALUES ('work-m', 'movie', 'movie:media:m', 'Media', 'media', ?, ?)`, stamp, stamp)
	h.exec(t, `INSERT INTO editions (id, work_id, edition_key, created_at) VALUES ('edition-m', 'work-m', '', ?)`, stamp)
	h.exec(t, `INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash, source_path,
			role, filename, identification_source, created_at, updated_at)
		VALUES ('asset-m', 'edition-m', 'lib-m', 'managed', ?, '/srv/media/m.mkv', 'primary', 'm.mkv', 'seeded', ?, ?)`,
		blob, stamp, stamp)
}

func seedScannedFileOn(t *testing.T, h *harness, blob string) {
	t.Helper()
	h.exec(t, `INSERT INTO libraries (id, name, content_type, enabled, created_at) VALUES ('lib-s', 'Scanned', 'movie', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO library_roots (id, library_id, path, ingest_mode, enabled, created_at)
		VALUES ('root-s', 'lib-s', '/srv/media', 'link', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO scanned_files (root_id, path, size, mtime_ns, blob_hash, scanned_at)
		VALUES ('root-s', 's.mkv', 1024, 1, ?, ?)`, blob, stamp)
}

// seedThumbnailOf makes blob a derived thumbnail of some other source, in the
// given status. An undecodable row carries no thumb_hash in production; it is
// given one here so the status, not the missing hash, is what is tested.
func seedThumbnailOf(t *testing.T, h *harness, blob, status string) {
	t.Helper()
	h.exec(t, `INSERT INTO derived_thumbnails (source_hash, bucket, recipe, status, thumb_hash, created_at)
		VALUES (?, 1, 1, ?, ?, ?)`, hashOf('0'), status, blob, stamp)
}

// 🔴 Release intent: the last pin or taken placement going releases a blob
// only when the definition finds no media reference. A ready thumbnail now
// counts (#958): before, release intent did not ask, and GC's re-check at
// reclaim was the only thing keeping it.
func TestOnlyABlobNoMediaReachesIsReleased(t *testing.T) {
	t.Parallel()
	for _, ref := range mediaRefs {
		for _, removal := range []string{"unpin", "withdraw"} {
			t.Run(ref.name+"/"+removal, func(t *testing.T) {
				t.Parallel()
				h := newHarness(t)
				ctx := context.Background()
				self := h.seedRemotePeer(t)
				blob := hashOf('a')
				h.seedBlobs(t, blob)
				ref.seed(t, h, blob)
				if removal == "unpin" {
					mustDo(t, h.placements.PinPlacement(ctx, blob, self))
					mustDo(t, h.placements.UnpinPlacement(ctx, blob, self))
				} else {
					take(t, h, blob)
					if _, _, err := h.placements.ReplacePlacements(ctx, remotePeer, all, nil); err != nil {
						t.Fatal(err)
					}
				}
				released := h.countRows(t, `SELECT count(*) FROM blob_releases WHERE blob_hash = ?`, blob) == 1
				if released == ref.media {
					t.Errorf("released = %v with a %s, want %v", released, ref.name, !ref.media)
				}
				if got, want := h.eventsOfType(t, events.TypeBlobReleased), boolCount(!ref.media); got != want {
					t.Errorf("%d blob.released events, want %d", got, want)
				}
			})
		}
	}
}

// 🔴 GC's reclaim re-checks in its own transaction: a blob released while
// nothing reached it, whose reference arrived after the release (a thumbnail
// that became ready, an asset, a scanned file), is refused as wanted again,
// and keeps its row. With no media reference, the same reclaim goes ahead, so
// the reference is what stopped it.
func TestReclaimRefusesABlobMediaReachedAfterItsRelease(t *testing.T) {
	t.Parallel()
	for _, ref := range mediaRefs {
		t.Run(ref.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			ctx := context.Background()
			self := h.seedRemotePeer(t)
			blob := hashOf('b')
			h.seedBlobs(t, blob)
			mustDo(t, h.placements.PinPlacement(ctx, blob, self))
			mustDo(t, h.placements.UnpinPlacement(ctx, blob, self))
			if h.releaseOf(t, blob).ReleasedAt.IsZero() {
				t.Fatal("setup: the unpin recorded no release")
			}
			h.markOnce(t, blob, time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
			at := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
			mustDo(t, h.cat.RecordDurability(ctx, h.releasedEvidence(t, blob, at)))

			ref.seed(t, h, blob)

			err := h.cat.Reclaim(ctx, hashing.MustParse(blob), 1024, true, at)
			rows := h.countRows(t, `SELECT count(*) FROM blobs WHERE hash = ?`, blob)
			if ref.media {
				if !errors.Is(err, integrity.ErrWantedAgain) {
					t.Fatalf("Reclaim with a %s = %v, want ErrWantedAgain", ref.name, err)
				}
				if rows != 1 {
					t.Fatal("the blob's row went though media reached it")
				}
				return
			}
			if err != nil || rows != 0 {
				t.Fatalf("Reclaim with a %s = %v (rows left %d), want it reclaimed", ref.name, err, rows)
			}
		})
	}
}

// 🔴 GuardUnlink, the last check before a released blob's bytes go: with no
// `blobs` row left, a media reference alone still stops the unlink.
func TestGuardUnlinkRefusesBytesMediaReaches(t *testing.T) {
	t.Parallel()
	for _, ref := range mediaRefs {
		if !ref.rowless {
			continue
		}
		t.Run(ref.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			blob := hashOf('c')
			ref.seed(t, h, blob)
			called := false
			err := h.cat.GuardUnlink(context.Background(), hashing.MustParse(blob), func() error { called = true; return nil })
			if ref.media {
				if !errors.Is(err, integrity.ErrWantedAgain) || called {
					t.Fatalf("GuardUnlink with a %s = %v (unlinked %v), want ErrWantedAgain and no unlink", ref.name, err, called)
				}
				return
			}
			if err != nil || !called {
				t.Fatalf("GuardUnlink with a %s = %v (unlinked %v), want the unlink", ref.name, err, called)
			}
		})
	}
}

// 🔴 The restricted-read check: a pinned blob is vault ciphertext only when no
// media reaches it.
func TestAPinnedBlobMediaReachesIsNotAVaultBlob(t *testing.T) {
	t.Parallel()
	for _, ref := range mediaRefs {
		t.Run(ref.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			ctx := context.Background()
			self := h.seedRemotePeer(t)
			blob := hashOf('d')
			h.seedBlobs(t, blob)
			ref.seed(t, h, blob)
			mustDo(t, h.placements.PinPlacement(ctx, blob, self))
			vault, err := h.cat.IsVaultBlob(ctx, blob)
			if err != nil || vault == ref.media {
				t.Fatalf("IsVaultBlob with a %s = %v, %v; want %v", ref.name, vault, err, !ref.media)
			}
		})
	}
}

// 🔴 The integrity read GC sweeps by: a release on an unreferenced blob a
// scanned library file reaches is never read (library media is never
// released); on any other blob it is, including a referenced one, so the sweep
// that finds it referenced clears it.
func TestTheIntegrityReadHidesOnlyAReleaseMediaAloneReaches(t *testing.T) {
	t.Parallel()
	for _, ref := range mediaRefs {
		t.Run(ref.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			blob := hashOf('e')
			h.seedBlobs(t, blob)
			ref.seed(t, h, blob)
			h.exec(t, `INSERT INTO blob_releases (blob_hash, cause, released_at) VALUES (?, 'unpinned', ?)`, blob, stamp)
			b := h.releaseOf(t, blob)
			hidden := ref.media && b.References == 0
			if b.ReleasedAt.IsZero() != hidden {
				t.Errorf("with a %s (references %d): release read = %v, want %v",
					ref.name, b.References, !b.ReleasedAt.IsZero(), !hidden)
			}
			if ref.name == "scanned file" && !hidden {
				t.Error("a scanned library file alone did not hide the release")
			}
		})
	}
}

// 🔴 Every GC path fails closed when the media definition cannot be read: on
// a database missing one of its tables, the sweep's read, the reclaim and the
// unlink each return an error and change nothing.
func TestGCFailsClosedWhenTheMediaCheckCannotAnswer(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"scanned_files", "derived_thumbnails", "music_album_candidates", "music_album_overrides"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			ctx := context.Background()
			self := h.seedRemotePeer(t)
			blob := hashOf('f')
			h.seedBlobs(t, blob)
			mustDo(t, h.placements.PinPlacement(ctx, blob, self))
			mustDo(t, h.placements.UnpinPlacement(ctx, blob, self))
			h.markOnce(t, blob, time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
			at := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
			mustDo(t, h.cat.RecordDurability(ctx, h.releasedEvidence(t, blob, at)))
			// A dropped table is how "the check cannot answer" is reached
			// without a fault hook in production code.
			h.exec(t, `DROP TABLE `+table)
			evidence := h.countRows(t, `SELECT count(*) FROM durability_evidence WHERE blob_hash = ?`, blob)

			if _, err := h.cat.Blobs(ctx); err == nil {
				t.Error("Blobs answered without its media check")
			}
			if err := h.cat.Reclaim(ctx, hashing.MustParse(blob), 1024, true, at); err == nil || errors.Is(err, integrity.ErrWantedAgain) {
				t.Errorf("Reclaim = %v, want an error from the media check", err)
			}
			if got := h.countRows(t, `SELECT count(*) FROM blobs WHERE hash = ?`, blob); got != 1 {
				t.Error("the reclaim deleted the blob's row without its media check")
			}
			if got := h.countRows(t, `SELECT count(*) FROM durability_evidence WHERE blob_hash = ?`, blob); got != evidence {
				t.Errorf("durability evidence %d → %d: the failed reclaim changed it", evidence, got)
			}
			called := false
			gone := hashOf('9')
			if err := h.cat.GuardUnlink(ctx, hashing.MustParse(gone), func() error { called = true; return nil }); err == nil || called {
				t.Errorf("GuardUnlink = %v (unlinked %v), want an error and no unlink", err, called)
			}
			if _, err := h.cat.IsVaultBlob(ctx, blob); err != nil {
				// Unpinned: not placed, so the media check is never asked.
				t.Errorf("IsVaultBlob of an unpinned blob = %v, want no error", err)
			}
			mustDo(t, h.placements.PinPlacement(ctx, blob, self))
			if vault, err := h.cat.IsVaultBlob(ctx, blob); err == nil || vault {
				t.Errorf("IsVaultBlob of a pinned blob = %v, %v; want an error, never a yes", vault, err)
			}
		})
	}
}

func take(t *testing.T, h *harness, blob string) {
	t.Helper()
	entries := []placementwire.Entry{{BlobHash: blob, Size: 1024, Held: true}}
	if _, _, err := h.placements.ReplacePlacements(context.Background(), remotePeer, all, entries); err != nil {
		t.Fatal(err)
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (h *harness) countRows(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.Reader().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("counting (%s): %v", query, err)
	}
	return n
}

// 🔴 Reclaiming a source blob removes the thumbnails derived from it, in the
// reclaim's transaction (the media hook, Media.ReclaimedTx, ADR-0109), with
// one thumbnail.deleted per row; a refused reclaim removes nothing.
func TestReclaimingASourceRemovesItsThumbnails(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	source, thumb, other := hashOf('5'), hashOf('6'), hashOf('7')
	h.seedBlobs(t, source, thumb, other)
	for _, row := range []struct {
		src    string
		bucket int
		status string
		thumb  any
	}{{source, 1, "ready", thumb}, {source, 2, "undecodable", nil}, {other, 1, "ready", hashOf('8')}} {
		h.exec(t, `INSERT INTO derived_thumbnails (source_hash, bucket, recipe, status, thumb_hash, created_at)
			VALUES (?, ?, 1, ?, ?, ?)`, row.src, row.bucket, row.status, row.thumb, stamp)
	}
	at := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	mustDo(t, h.cat.RecordDurability(ctx, integrity.Evidence{
		BlobHash: hashing.MustParse(source), Size: 1024, Basis: integrity.BasisSolePeer, RecordedAt: at,
	}))
	mustDo(t, h.cat.Reclaim(ctx, hashing.MustParse(source), 1024, true, at))

	if n := h.countRows(t, `SELECT count(*) FROM derived_thumbnails WHERE source_hash = ?`, source); n != 0 {
		t.Fatalf("%d thumbnail rows of the reclaimed source left, want 0", n)
	}
	if n := h.countRows(t, `SELECT count(*) FROM derived_thumbnails WHERE source_hash = ?`, other); n != 1 {
		t.Fatalf("%d thumbnail rows of another source left, want 1", n)
	}
	if got := h.eventsOfType(t, events.TypeThumbnailDeleted); got != 2 {
		t.Fatalf("%d thumbnail.deleted events, want 2 (one per row of the source)", got)
	}
	if n := h.countRows(t, `SELECT count(*) FROM blobs WHERE hash = ?`, source); n != 0 {
		t.Fatal("the source's row survived its reclaim")
	}
}
