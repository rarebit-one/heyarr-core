package vaultpurge_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/vaultpurge"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

const (
	stamp = "2026-08-01T00:00:00Z"
	// remotePeer is a peer that is emphatically not this node.
	remotePeer = "01990000-0000-7000-8000-0000000remot"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// harness is the purge over a media catalog's database: the catalog (whose
// embedded ledger carries the media check), the placement store that writes
// the legacy pins being purged, and the purger.
type harness struct {
	db         *sqlite.DB
	cat        *catalog.Catalog
	events     *events.Log
	placements *placementstore.Store
	purge      *vaultpurge.Purger
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, nil)
}

// newHarnessWith builds the harness with a fault hook on the purge's
// transactions.
func newHarnessWith(t *testing.T, fault func(stage string) error) *harness {
	t.Helper()
	db := testdb.Migrated(t)
	clock := fixedClock{t: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{DB: db, Events: eventLog, PeerName: "test", PeerSite: "test-site", Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	placements, err := placementstore.New(placementstore.Options{DB: db, Events: eventLog, Ledger: cat, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	purge, err := vaultpurge.New(vaultpurge.Options{DB: db, Events: eventLog, Ledger: cat, Clock: clock, Fault: fault})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{db: db, cat: cat, events: eventLog, placements: placements, purge: purge}
}

func (h *harness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := h.db.Writer().Exec(query, args...); err != nil {
		t.Fatalf("seeding (%s): %v", query, err)
	}
}

// seedRemotePeer enrols a second peer, and returns the self peer.
func (h *harness) seedRemotePeer(t *testing.T) string {
	t.Helper()
	h.exec(t, `INSERT INTO peers (id, name, site, mode, is_self, created_at, enrolled_at)
		VALUES (?, 'remote-peer', 'site-b', 'full', 0, ?, ?)`, remotePeer, stamp, stamp)
	self, err := h.cat.SelfPeer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if self == remotePeer {
		t.Fatalf("the fixture's remote peer IS the self peer (%s)", self)
	}
	return self
}

func (h *harness) seedBlobs(t *testing.T, hashes ...string) {
	t.Helper()
	for _, hash := range hashes {
		h.exec(t, `INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, 1024, ?)`, hash, stamp)
	}
}

func hashOf(c byte) string { return "blake3:" + strings.Repeat(string(c), 64) }

// releaseOf is what the catalog reports for a blob: its references and the
// release intent GC honours.
func (h *harness) releaseOf(t *testing.T, hash string) integrity.Blob {
	t.Helper()
	b, err := h.cat.Blob(context.Background(), hashing.MustParse(hash))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Purging a media node's legacy vault data (#823): a preview changes nothing, a
// purge unpins everything, retires every taken placement and releases what
// nothing else wants, a second purge is a no-op, and library media is unpinned
// but never released.
func TestPurgingPlacementPinsReleasesLegacyVaultOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)

	vaultA, vaultB, media, taken, takenOnly := hashOf('a'), hashOf('b'), hashOf('e'), hashOf('f'), hashOf('9')
	h.seedBlobs(t, vaultA, vaultB, media, taken, takenOnly)
	// Legacy vault: vaultA pinned on two peers, vaultB on one.
	for _, pin := range [][2]string{{vaultA, self}, {vaultA, remotePeer}, {vaultB, self}, {media, self}, {taken, self}} {
		if err := h.placements.PinPlacement(ctx, pin[0], pin[1]); err != nil {
			t.Fatal(err)
		}
	}
	// Library media that also carries a stray pin.
	h.exec(t, `INSERT INTO libraries (id, name, content_type, enabled, created_at)
		VALUES ('lib-1', 'Films', 'movie', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO library_roots (id, library_id, path, ingest_mode, enabled, created_at)
		VALUES ('root-1', 'lib-1', '/srv/films', 'link', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO scanned_files (root_id, path, size, mtime_ns, blob_hash, scanned_at)
		VALUES ('root-1', 'film.mkv', 1024, 1, ?, ?)`, media, stamp)
	// Blobs taken from two siblings, one also pinned here: a media node runs no
	// placement exchange, so nothing else would ever withdraw them.
	const otherSibling = "01990000-0000-7000-8000-0000000other"
	h.exec(t, `INSERT INTO peers (id, name, site, mode, is_self, created_at, enrolled_at)
		VALUES (?, 'other-peer', 'site-c', 'full', 0, ?, ?)`, otherSibling, stamp, stamp)
	for _, tp := range [][2]string{{remotePeer, taken}, {remotePeer, takenOnly}, {otherSibling, takenOnly}} {
		h.exec(t, `INSERT INTO peer_placements (source_peer_id, blob_hash, size, received_at) VALUES (?, ?, 1024, ?)`,
			tp[0], tp[1], stamp)
	}

	preview, err := h.purge.Preview(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := vaultpurge.PinPurge{Pins: 5, Taken: 3, Blobs: 5, Bytes: 5 * 1024, Releasable: 4, StillWanted: 1}
	if preview != want {
		t.Fatalf("preview = %+v, want %+v", preview, want)
	}
	pins, err := h.cat.AllPlacementPins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != 5 {
		t.Fatalf("the preview changed the pins: %d left, want 5", len(pins))
	}
	for _, blob := range []string{vaultA, vaultB, media, taken, takenOnly} {
		if b := h.releaseOf(t, blob); !b.ReleasedAt.IsZero() {
			t.Fatalf("the preview released %s", blob)
		}
	}

	got, err := h.purge.Purge(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("purge = %+v, want %+v", got, want)
	}
	if pins, err = h.cat.AllPlacementPins(ctx); err != nil || len(pins) != 0 {
		t.Fatalf("pins left after the purge: %d (%v)", len(pins), err)
	}
	if n := h.countRows(t, `SELECT COUNT(*) FROM peer_placements`); n != 0 {
		t.Fatalf("taken placements left after the purge: %d", n)
	}
	// One exchange event per source for what was retired from it, never one
	// per blob.
	for source, removed := range map[string]int{remotePeer: 2, otherSibling: 1} {
		if n := h.countRows(t, `SELECT COUNT(*) FROM events WHERE type = ? AND subject_id = ?
			AND json_extract(payload, '$.removed') = ?`, events.TypeSyncPlacementsExchanged, source, removed); n != 1 {
			t.Fatalf("%d %s events for %s removing %d, want 1", n, events.TypeSyncPlacementsExchanged, source, removed)
		}
	}
	if n := h.countRows(t, `SELECT COUNT(*) FROM events WHERE type = ?`, events.TypeSyncPlacementsExchanged); n != 2 {
		t.Fatalf("%d %s events, want one per source (2)", n, events.TypeSyncPlacementsExchanged)
	}
	for blob, cause := range map[string]string{vaultA: "unpinned", vaultB: "unpinned", taken: "unpinned", takenOnly: "withdrawn"} {
		if b := h.releaseOf(t, blob); b.ReleasedAt.IsZero() || b.ReleaseCause != cause {
			t.Fatalf("legacy vault blob %s: release %+v, want cause %q", blob, b, cause)
		}
	}
	if b := h.releaseOf(t, media); !b.ReleasedAt.IsZero() {
		t.Fatal("the purge released library media")
	}

	again, err := h.purge.Purge(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again != (vaultpurge.PinPurge{}) {
		t.Fatalf("a second purge = %+v, want a no-op", again)
	}
}

// A pre-#659 upload left bytes and a pin but no blobs row. The purge adopts
// those bytes before it releases them, so GC waits out the grace window instead
// of judging them as untracked by their age (#823). A pin whose bytes never
// arrived is removed with nothing to adopt.
func TestPurgingPlacementPinsAdoptsPinnedUntrackedBytes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)

	untracked, missing := hashOf('c'), hashOf('d')
	for _, blob := range []string{untracked, missing} {
		if err := h.placements.PinPlacement(ctx, blob, self); err != nil {
			t.Fatal(err)
		}
	}
	held := func(_ context.Context, hash string) (int64, bool, error) {
		return 2048, hash == untracked, nil
	}

	preview, err := h.purge.Preview(ctx, held)
	if err != nil {
		t.Fatal(err)
	}
	want := vaultpurge.PinPurge{Pins: 2, Blobs: 2, Bytes: 2048, Adopted: 1, Releasable: 2}
	if preview != want {
		t.Fatalf("preview = %+v, want %+v", preview, want)
	}
	if n := h.countRows(t, `SELECT COUNT(*) FROM blobs`); n != 0 {
		t.Fatalf("the preview adopted %d blobs", n)
	}

	got, err := h.purge.Purge(ctx, held)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("purge = %+v, want %+v", got, want)
	}
	b := h.releaseOf(t, untracked)
	if b.Size != 2048 || b.ReleasedAt.IsZero() {
		t.Fatalf("the untracked bytes were not adopted and released: %+v", b)
	}
	if n := h.countRows(t, `SELECT COUNT(*) FROM blobs WHERE hash = ?`, missing); n != 0 {
		t.Fatal("the purge adopted bytes this node does not hold")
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

// 🔴 The dry run and the purge agree, because the dry run asks the ledger's
// own media check (#958): a pinned blob only a READY thumbnail reaches is
// counted still wanted by the preview and is not released by the purge. An
// undecodable thumbnail keeps nothing, so its blob is releasable in both.
func TestPreviewAndPurgeAgreeOnAThumbnail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	vault, ready, undecodable := hashOf('a'), hashOf('b'), hashOf('c')
	h.seedBlobs(t, vault, ready, undecodable)
	for i, x := range []struct{ blob, status string }{{ready, "ready"}, {undecodable, "undecodable"}} {
		h.exec(t, `INSERT INTO derived_thumbnails (source_hash, bucket, recipe, status, thumb_hash, created_at)
			VALUES (?, 1, 1, ?, ?, ?)`, hashOf(byte('0'+i)), x.status, x.blob, stamp)
	}
	for _, blob := range []string{vault, ready, undecodable} {
		if err := h.placements.PinPlacement(ctx, blob, self); err != nil {
			t.Fatal(err)
		}
	}

	want := vaultpurge.PinPurge{Pins: 3, Blobs: 3, Bytes: 3 * 1024, Releasable: 2, StillWanted: 1}
	preview, err := h.purge.Preview(ctx, nil)
	if err != nil || preview != want {
		t.Fatalf("preview = %+v, %v; want %+v", preview, err, want)
	}
	got, err := h.purge.Purge(ctx, nil)
	if err != nil || got != want {
		t.Fatalf("purge = %+v, %v; want the preview's %+v", got, err, want)
	}
	if b := h.releaseOf(t, ready); !b.ReleasedAt.IsZero() {
		t.Error("the purge released a blob a ready thumbnail reaches")
	}
	for _, blob := range []string{vault, undecodable} {
		if b := h.releaseOf(t, blob); b.ReleasedAt.IsZero() {
			t.Errorf("the purge did not release %s", blob[:9])
		}
	}
}

// errFault is the fault a test injects before a purge step commits.
var errFault = errors.New("injected fault")

// faultOnce fails the next purge transaction at stage, once.
type faultOnce struct{ armed string }

func (f *faultOnce) hook(stage string) error {
	if stage != f.armed {
		return nil
	}
	f.armed = ""
	return errFault
}

// dump is every row a purge step can touch, and the event count, as one
// string, so "nothing changed" is a comparison.
func (h *harness) dump(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT blob_hash || ' ' || peer_id FROM placement_pins ORDER BY 1`,
		`SELECT source_peer_id || ' ' || blob_hash FROM peer_placements ORDER BY 1`,
		`SELECT hash || ' ' || size || ' ' || coalesce(unreferenced_since, '-') FROM blobs ORDER BY 1`,
		`SELECT blob_hash || ' ' || cause || ' ' || released_at FROM blob_releases ORDER BY 1`,
		`SELECT CAST(count(*) AS TEXT) FROM events`,
	} {
		rows, err := h.db.Reader().Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		b.WriteString("--\n")
	}
	return b.String()
}

// 🔴 Each purge step is one transaction with the ledger's part of it (#958):
// the removed rows, an adoption, release intent and every event commit
// together or not at all. A step failed just before its commit leaves the
// database exactly as it was, and the retry then applies once.
func TestAFailedPurgeStepLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"retire", "unpin"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			fault := &faultOnce{}
			h := newHarnessWith(t, fault.hook)
			ctx := context.Background()
			self := h.seedRemotePeer(t)
			// An untracked blob (no row, bytes held) so the step adopts it,
			// and a tracked one, so it releases it.
			untracked, tracked := hashOf('a'), hashOf('b')
			h.seedBlobs(t, tracked)
			if stage == "retire" {
				for _, blob := range []string{untracked, tracked} {
					h.exec(t, `INSERT INTO peer_placements (source_peer_id, blob_hash, size, received_at)
						VALUES (?, ?, 1024, ?)`, remotePeer, blob, stamp)
				}
			} else {
				for _, blob := range []string{untracked, tracked} {
					if err := h.placements.PinPlacement(ctx, blob, self); err != nil {
						t.Fatal(err)
					}
				}
			}
			held := func(_ context.Context, hash string) (int64, bool, error) { return 2048, hash == untracked, nil }

			before := h.dump(t)
			fault.armed = stage
			if _, err := h.purge.Purge(ctx, held); !errors.Is(err, errFault) {
				t.Fatalf("purge with a fault before the %s commit: err = %v, want the fault", stage, err)
			}
			if fault.armed != "" {
				t.Fatalf("the %s step never reached its fault hook", stage)
			}
			if after := h.dump(t); after != before {
				t.Fatalf("a failed %s step changed the database:\nbefore:\n%s\nafter:\n%s", stage, before, after)
			}

			got, err := h.purge.Purge(ctx, held)
			if err != nil {
				t.Fatal(err)
			}
			if got.Releasable != 2 || got.Adopted != 1 {
				t.Fatalf("the retried purge = %+v, want 2 released and 1 adopted", got)
			}
			if again, err := h.purge.Purge(ctx, held); err != nil || again != (vaultpurge.PinPurge{}) {
				t.Fatalf("a third purge = %+v, %v; want a no-op", again, err)
			}
		})
	}
}

// New refuses to build a purger without the ledger that decides releases.
func TestNewRefusesAMissingDependency(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for name, o := range map[string]vaultpurge.Options{
		"no database":  {Events: h.events, Ledger: h.cat},
		"no event log": {DB: h.db, Ledger: h.cat},
		"no ledger":    {DB: h.db, Events: h.events},
	} {
		if _, err := vaultpurge.New(o); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
}

// The dry run fails closed: when the media check cannot answer (here, a
// database missing one of its tables), it reports an error, never a count.
func TestPreviewFailsClosedWhenTheMediaCheckCannotAnswer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	blob := hashOf('a')
	h.seedBlobs(t, blob)
	if err := h.placements.PinPlacement(ctx, blob, self); err != nil {
		t.Fatal(err)
	}
	h.exec(t, `DROP TABLE derived_thumbnails`)
	if got, err := h.purge.Preview(ctx, nil); err == nil {
		t.Fatalf("preview = %+v without its media check, want an error", got)
	}
}
