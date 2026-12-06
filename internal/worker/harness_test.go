package worker

// The ingest harness the fabric handlers' tests build blobs with: a migrated
// database, a CAS and the ingest pipeline over it. heyarr's media handler
// tests (internal/app/heyarr/mediaworker) carry the same harness in
// ingest_test.go; tests cannot share unexported helpers across packages.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
	"github.com/rarebit-one/heyarr-core/internal/domain/ingest"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// harness is a real database, a real CAS and a real pipeline. Storage tests use
// real filesystems here rather than mocks, because every interesting property
// of ingest is a property of what actually lands on disk.
type harness struct {
	t        *testing.T
	db       *sqlite.DB
	cas      *cas.FS
	catalog  *catalog.Catalog
	events   *events.Log
	pipeline *ingest.Pipeline
	rootDir  string
	rootID   string
	libID    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()

	db := testdb.Migrated(t)

	store, err := cas.OpenFS(filepath.Join(dir, "cas"))
	if err != nil {
		t.Fatalf("opening cas: %v", err)
	}
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{
		DB: db, Events: eventLog, PeerName: "test-peer", PeerSite: "test-site",
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := ingest.New(ingest.Options{
		Store:      NewCASByteStore(store),
		Catalog:    cat,
		Identifier: identification.Default(),
	})
	if err != nil {
		t.Fatal(err)
	}

	h := &harness{
		t: t, db: db, cas: store, catalog: cat, events: eventLog,
		pipeline: pipeline, rootDir: filepath.Join(dir, "library"),
	}
	if err := os.MkdirAll(h.rootDir, 0o750); err != nil {
		t.Fatal(err)
	}
	h.libID, h.rootID = h.addLibrary("movies", identification.Movie, h.rootDir, "copy")
	return h
}

// addLibrary writes the library and root rows directly. Creating them through
// the API is issue #15's job; this test needs them to exist, not to exercise
// how they got there.
func (h *harness) addLibrary(name, contentType, path, mode string) (libID, rootID string) {
	h.t.Helper()
	libID = uuid.Must(uuid.NewV7()).String()
	rootID = uuid.Must(uuid.NewV7()).String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := h.db.Writer().ExecContext(h.t.Context(),
		`INSERT INTO libraries (id, name, content_type, created_at) VALUES (?, ?, ?, ?)`,
		libID, name, contentType, now); err != nil {
		h.t.Fatalf("creating library: %v", err)
	}
	if _, err := h.db.Writer().ExecContext(h.t.Context(),
		`INSERT INTO library_roots (id, library_id, path, ingest_mode, created_at) VALUES (?, ?, ?, ?, ?)`,
		rootID, libID, path, mode, now); err != nil {
		h.t.Fatalf("creating library root: %v", err)
	}
	return libID, rootID
}

func (h *harness) write(relPath, contents string) {
	h.t.Helper()
	full := filepath.Join(h.rootDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(contents), 0o640); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) ingest(relPath string) ingest.Result {
	h.t.Helper()
	res, err := h.pipeline.Ingest(h.t.Context(), ingest.Request{
		RootID:     h.rootID,
		SourcePath: filepath.Join(h.rootDir, filepath.FromSlash(relPath)),
		RelPath:    relPath,
	})
	if err != nil {
		h.t.Fatalf("ingesting %s: %v", relPath, err)
	}
	return res
}

func (h *harness) count(table string) int {
	h.t.Helper()
	var n int
	// #nosec G202 -- table is a constant supplied by the test, never input.
	if err := h.db.Reader().QueryRowContext(h.t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		h.t.Fatalf("counting %s: %v", table, err)
	}
	return n
}

func (h *harness) eventsOfType(eventType string) []events.Event {
	h.t.Helper()
	got, err := h.events.Since(h.t.Context(), 0, []string{eventType}, 1000)
	if err != nil {
		h.t.Fatal(err)
	}
	return got
}

func payloadField(t *testing.T, e events.Event, key string) any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.Payload, &m); err != nil {
		t.Fatalf("decoding %s payload: %v", e.Type, err)
	}
	return m[key]
}
