package scanstore_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/scanstore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/scanner"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

type harness struct {
	db     *sqlite.DB
	store  *scanstore.Store
	rootID string
}

func newHarness(t *testing.T) harness {
	t.Helper()
	dir := t.TempDir()
	library := filepath.Join(dir, "library")
	if err := os.MkdirAll(library, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "heyarr.db")
	testdb.WriteMigrated(t, path)
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{DB: db, Events: eventLog, PeerName: "peer-a"})
	if err != nil {
		t.Fatal(err)
	}
	roots, err := cat.ReconcileLibraries(t.Context(), []catalog.LibrarySpec{{
		Name: "films", ContentType: "movie", Roots: []string{library},
	}})
	if err != nil || len(roots) != 1 {
		t.Fatalf("reconciling a library: %v (%d roots)", err, len(roots))
	}
	store, err := scanstore.New(scanstore.Options{DB: db, Events: eventLog, Roots: cat})
	if err != nil {
		t.Fatal(err)
	}
	return harness{db: db, store: store, rootID: roots[0].ID}
}

func (h harness) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.Reader().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// The store refuses to be built without what every call needs, rather than
// failing on the first scan an hour after start.
func TestNewRefusesAMissingDependency(t *testing.T) {
	h := newHarness(t)
	eventLog, err := events.New(events.Options{Writer: h.db.Writer(), Reader: h.db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]scanstore.Options{
		"no database":  {Events: eventLog, Roots: h.store},
		"no event log": {DB: h.db, Roots: h.store},
		"no roots":     {DB: h.db, Events: eventLog},
	} {
		if _, err := scanstore.New(o); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
}

// One scan, end to end through the store alone: the run row opens, the
// fingerprints it records come back from the cache (the M1-12 contract that
// makes a rescan cost a stat per file), a vanished path is forgotten, and the
// run closes with its counters and a progress event per transition.
func TestAScanRoundTripsThroughTheStore(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	root, err := h.store.Root(ctx, h.rootID)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if root.ID != h.rootID {
		t.Fatalf("Root returned %q, want %q (it reads through the catalog)", root.ID, h.rootID)
	}

	runID, err := h.store.BeginScan(ctx, h.rootID, now)
	if err != nil {
		t.Fatalf("BeginScan: %v", err)
	}
	run := scanner.Run{
		ID: runID, RootID: h.rootID, LibraryID: root.LibraryID,
		Progress: scanner.Progress{FilesSeen: 2, FilesEnqueued: 2, BytesSeen: 30},
	}
	seen := []scanner.Fingerprint{
		{RelPath: "a/one.mkv", Size: 10, MtimeNS: 1, Dev: 7, Inode: 70},
		{RelPath: "b/two.mkv", Size: 20, MtimeNS: 2, Dev: 7, Inode: 71},
	}
	if err := h.store.RecordProgress(ctx, run, seen, now.Add(time.Second)); err != nil {
		t.Fatalf("RecordProgress: %v", err)
	}

	cached, err := h.store.Fingerprints(ctx, h.rootID)
	if err != nil {
		t.Fatalf("Fingerprints: %v", err)
	}
	if len(cached) != 2 {
		t.Fatalf("%d cached fingerprints, want 2: %+v", len(cached), cached)
	}
	for _, want := range seen {
		got := cached[want.RelPath]
		if got.Size != want.Size || got.MtimeNS != want.MtimeNS || got.Inode != want.Inode || !want.Unchanged(got) {
			t.Errorf("cached %s = %+v, want %+v", want.RelPath, got, want)
		}
	}

	if _, err := h.store.MarkVanished(ctx, run, []scanner.Vanished{{RelPath: "b/two.mkv"}}, now.Add(2*time.Second)); err != nil {
		t.Fatalf("MarkVanished: %v", err)
	}
	cached, err = h.store.Fingerprints(ctx, h.rootID)
	if err != nil {
		t.Fatal(err)
	}
	if _, still := cached["b/two.mkv"]; still || len(cached) != 1 {
		t.Errorf("after MarkVanished the cache holds %v, want only a/one.mkv", cached)
	}

	if err := h.store.FinishScan(ctx, run, "completed", "", now.Add(3*time.Second)); err != nil {
		t.Fatalf("FinishScan: %v", err)
	}
	if got := h.count(t, `SELECT count(*) FROM scan_runs WHERE id = ? AND state = 'completed'`, runID); got != 1 {
		t.Errorf("%d completed scan_runs rows for the run, want 1", got)
	}
	if got := h.count(t, `SELECT count(*) FROM events WHERE type = ? AND subject_id = ?`, string(events.TypeScanProgress), runID); got < 3 {
		t.Errorf("%d scan progress events, want one per transition (begin, progress, finish) — Invariant 7", got)
	}
}

// The rows are what they were when this code lived in the catalog: a
// timestamp column is RFC3339Nano with trailing zeros trimmed, so a database
// written before the move and one written after it read the same.
func TestScanRowsKeepTheCatalogsTimestampFormat(t *testing.T) {
	h := newHarness(t)
	at := time.Date(2026, 12, 6, 12, 0, 0, 500_000_000, time.UTC)
	runID, err := h.store.BeginScan(t.Context(), h.rootID, at)
	if err != nil {
		t.Fatal(err)
	}
	var started string
	if err := h.db.Reader().QueryRowContext(t.Context(),
		`SELECT started_at FROM scan_runs WHERE id = ?`, runID).Scan(&started); err != nil {
		t.Fatal(err)
	}
	if want := at.Format(time.RFC3339Nano); started != want {
		t.Errorf("started_at = %q, want %q (the catalog's RFC3339Nano)", started, want)
	}
}
