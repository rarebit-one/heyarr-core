package controller

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/scanner"
)

// The libraries block did nothing at all until M1-12: it parsed, validated and
// was then ignored. These tests are what stop it going back to that.
func TestTheControllerReconcilesLibrariesAndSchedulesAScan(t *testing.T) {
	cfg := testConfig(t)
	films := filepath.Join(t.TempDir(), "films")
	if err := os.MkdirAll(films, 0o750); err != nil {
		t.Fatalf("creating %s: %v", films, err)
	}
	cfg.Libraries = []config.Library{{Name: "films", ContentType: "movie", Roots: []string{films}}}

	// An already-cancelled context: reconciliation is startup work and must
	// complete, exactly like the migration it follows.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := New(cfg, discard(), testService(cfg)).Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	db := openDB(t, cfg)
	if got := count(t, db, `SELECT count(*) FROM libraries WHERE name = 'films'`); got != 1 {
		t.Fatalf("%d rows in libraries, want 1", got)
	}
	if got := count(t, db, `SELECT count(*) FROM library_roots WHERE path = ?`, films); got != 1 {
		t.Fatalf("%d rows in library_roots for %s, want 1", got, films)
	}
	if got := count(t, db, `SELECT count(*) FROM jobs WHERE type = ?`, scanner.JobType); got != 1 {
		t.Fatalf("%d scan_library jobs after one start, want 1 — nothing would ever scan the root", got)
	}
	_ = db.Close()

	// A second start must not duplicate the rows, and the pending scan from the
	// first start must not become two (ADR-0008).
	if err := New(cfg, discard(), testService(cfg)).Run(ctx); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	db = openDB(t, cfg)
	defer func() { _ = db.Close() }()
	if got := count(t, db, `SELECT count(*) FROM libraries`); got != 1 {
		t.Fatalf("%d libraries after two starts, want 1", got)
	}
	if got := count(t, db, `SELECT count(*) FROM library_roots`); got != 1 {
		t.Fatalf("%d library roots after two starts, want 1", got)
	}
	if got := count(t, db, `SELECT count(*) FROM jobs WHERE type = ?`, scanner.JobType); got != 1 {
		t.Fatalf("%d scan_library jobs after two starts, want 1 — the dedupe key is not holding", got)
	}
}

// Changing a library's content type in place would silently re-identify every
// work under it. Refusing at startup is the difference between an operator
// seeing a message and an operator seeing a rebuilt catalog.
func TestTheControllerRefusesAChangedContentType(t *testing.T) {
	cfg := testConfig(t)
	dir := filepath.Join(t.TempDir(), "media")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("creating %s: %v", dir, err)
	}
	cfg.Libraries = []config.Library{{Name: "mixed", ContentType: "movie", Roots: []string{dir}}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := New(cfg, discard(), testService(cfg)).Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	cfg.Libraries[0].ContentType = "series"
	err := New(cfg, discard(), testService(cfg)).Run(ctx)
	if err == nil {
		t.Fatal("the controller accepted a library whose content type changed under it")
	}
	if !strings.Contains(err.Error(), "content type cannot be changed") {
		t.Fatalf("error = %v, want it to say the content type cannot be changed", err)
	}
}

// A library row whose type predates the gates (#896) is named at start, with or
// without a libraries block — an API-created library has the same history —
// and a correct one is not.
func TestTheControllerWarnsAboutALibraryWithAnUnknownContentType(t *testing.T) {
	cfg := testConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := New(cfg, discard(), testService(cfg)).Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	db := openDB(t, cfg)
	for _, q := range []string{
		`INSERT INTO libraries (id, name, content_type, enabled, created_at)
			VALUES ('lib-tv', 'tv', 'show', 1, '2026-08-01T00:00:00Z')`,
		`INSERT INTO libraries (id, name, content_type, enabled, created_at)
			VALUES ('lib-films', 'films', 'movie', 1, '2026-08-01T00:00:00Z')`,
	} {
		if _, err := db.Writer().ExecContext(context.Background(), q); err != nil {
			t.Fatalf("seeding: %v", err)
		}
	}
	_ = db.Close()

	var buf bytes.Buffer
	if err := New(cfg, slog.New(slog.NewTextHandler(&buf, nil)), testService(cfg)).Run(ctx); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	var warned []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "content type Heyarr does not understand") {
			warned = append(warned, line)
		}
	}
	if len(warned) != 1 {
		t.Fatalf("%d warnings, want exactly one (for tv):\n%s", len(warned), buf.String())
	}
	for _, want := range []string{"level=WARN", "library=tv", "content_type=show", "series", "heyarr library retype tv <type>"} {
		if !strings.Contains(warned[0], want) {
			t.Errorf("warning does not contain %q:\n%s", want, warned[0])
		}
	}
}

func openDB(t *testing.T, cfg config.Config) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(context.Background(), sqlite.Options{Path: cfg.Database.Path})
	if err != nil {
		t.Fatalf("opening the database: %v", err)
	}
	return db
}

func count(t *testing.T, db *sqlite.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Reader().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("counting (%s): %v", query, err)
	}
	return n
}

// Library reconcile and quality-profile seeding are heyarr's (owner decision,
// #961): a Mnemosyne start seeds no profile, creates no library and queues no
// scan. Rows an earlier release DID put into a Mnemosyne database — when the
// core ran both on every profile — are left exactly as they were: inert, not
// cleaned up, and not re-scanned.
func TestMnemosyneNeitherReconcilesLibrariesNorSeedsProfiles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	personal := func(cfg config.Config) config.Config {
		cfg.Profile = config.ProfilePersonal
		cfg.Vault.Enabled = true
		cfg.Libraries = nil
		return cfg
	}

	// A fresh Mnemosyne database.
	fresh := personal(testConfig(t))
	if err := New(fresh, discard(), testService(fresh)).Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	db := openDB(t, fresh)
	// Its own fabric and personal chains build no media tables at all (#975),
	// which is stronger than leaving them empty.
	for _, table := range []string{"quality_profiles", "libraries", "library_roots"} {
		if got := count(t, db, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table); got != 0 {
			t.Errorf("a fresh Mnemosyne database has a %s table; its chains build no media tables", table)
		}
	}
	if got := count(t, db, `SELECT count(*) FROM jobs WHERE type = ?`, scanner.JobType); got != 0 {
		t.Errorf("%d scan jobs on a fresh Mnemosyne database, want 0 — no Mnemosyne worker runs them", got)
	}
	_ = db.Close()

	// A database an earlier release left behind: the core seeded profiles and
	// reconciled a library on whatever profile it ran. Make one the same way —
	// a media start on the same file — then start it as Mnemosyne.
	legacy := testConfig(t)
	films := filepath.Join(t.TempDir(), "films")
	if err := os.MkdirAll(films, 0o750); err != nil {
		t.Fatalf("creating %s: %v", films, err)
	}
	legacy.Libraries = []config.Library{{Name: "films", ContentType: "movie", Roots: []string{films}}}
	if err := New(legacy, discard(), testService(legacy)).Run(ctx); err != nil {
		t.Fatalf("Run (media): %v", err)
	}
	db = openDB(t, legacy)
	profiles := count(t, db, `SELECT count(*) FROM quality_profiles`)
	scans := count(t, db, `SELECT count(*) FROM jobs WHERE type = ?`, scanner.JobType)
	if profiles == 0 || scans != 1 {
		t.Fatalf("the legacy fixture has %d profiles and %d scans, want some and 1", profiles, scans)
	}
	_ = db.Close()

	upgraded := personal(legacy)
	if err := New(upgraded, discard(), testService(upgraded)).Run(ctx); err != nil {
		t.Fatalf("Run (personal, over a legacy database): %v", err)
	}
	db = openDB(t, upgraded)
	defer func() { _ = db.Close() }()
	if got := count(t, db, `SELECT count(*) FROM quality_profiles`); got != profiles {
		t.Errorf("%d quality profiles after a Mnemosyne start, want the %d left behind, untouched", got, profiles)
	}
	if got := count(t, db, `SELECT count(*) FROM libraries WHERE name = 'films'`); got != 1 {
		t.Errorf("%d 'films' libraries after a Mnemosyne start, want the 1 left behind", got)
	}
	if got := count(t, db, `SELECT count(*) FROM library_roots WHERE path = ?`, films); got != 1 {
		t.Errorf("%d library roots after a Mnemosyne start, want the 1 left behind", got)
	}
	if got := count(t, db, `SELECT count(*) FROM jobs WHERE type = ?`, scanner.JobType); got != scans {
		t.Errorf("%d scan jobs after a Mnemosyne start, want the %d left behind and no new one", got, scans)
	}
}
