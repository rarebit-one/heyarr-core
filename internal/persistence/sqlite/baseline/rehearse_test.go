package baseline_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// snapshotFile is a checkpointed legacy database file at the adoptable head,
// with a job and a seeded profile, standing in for a copy of a live one.
func snapshotFile(t *testing.T, mutate ...string) string {
	t.Helper()
	path := testdb.MigratedPath(t)
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	stmts := append([]string{
		`INSERT INTO jobs (id, type, run_after, created_at, updated_at) VALUES ('j1', 'replicate_blob', '` + stamp + `', '` + stamp + `', '` + stamp + `')`,
		`INSERT INTO quality_profiles (id, name, seeded, created_at, updated_at) VALUES ('q1', 'any', 1, '` + stamp + `', '` + stamp + `')`,
	}, mutate...)
	for _, q := range stmts {
		mustExec(t, db.Writer(), q)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// 🔴 The rehearsal the director runs on real copies, end to end on a
// synthetic one: the source is only read, the working copy is adopted, and
// the report says so in terms an operator can check.
func TestRehearseAdoptsACopyAndLeavesTheSourceAlone(t *testing.T) {
	src := snapshotFile(t)
	r, err := baseline.Rehearse(t.Context(), src, t.TempDir())
	if err != nil {
		t.Fatalf("Rehearse: %v", err)
	}
	if !r.OK() {
		t.Fatalf("rehearsal did not pass: %+v", r)
	}
	if !r.Source.Untouched || r.Source.SHA256Before == "" {
		t.Errorf("source: %+v", r.Source)
	}
	b := r.Before
	if !b.FingerprintMatches || !b.OwnedMatches {
		t.Errorf("before: fingerprints %s / %s did not match", b.Fingerprint, b.OwnedFingerprint)
	}
	if b.LegacyApplied.Count != 77 || b.LegacyApplied.Max != 81 ||
		len(b.LegacyApplied.Missing)+len(b.LegacyApplied.Extra)+len(b.LegacyApplied.RolledBack) > 0 {
		t.Errorf("legacy applied: %+v", b.LegacyApplied)
	}
	if !slices.Equal(b.IntegrityCheck, []string{"ok"}) || b.ForeignKeyViolations != 0 || b.AutoVacuum != 2 {
		t.Errorf("integrity %v, fk %d, auto_vacuum %d", b.IntegrityCheck, b.ForeignKeyViolations, b.AutoVacuum)
	}
	wantRows := map[string]int64{"assets": 0, "scanned_files": 0, "derived_thumbnails": 0, "derived_thumbnails_ready": 0, "quality_profiles": 1}
	for k, v := range wantRows {
		if b.MediaRows[k] != v {
			t.Errorf("media rows %s = %d, want %d", k, b.MediaRows[k], v)
		}
	}
	if len(b.Jobs) != 1 || b.Jobs[0] != (baseline.JobCount{Type: "replicate_blob", State: "pending", Count: 1}) {
		t.Errorf("jobs: %+v", b.Jobs)
	}
	if r.Adoption.Outcome != "adopted" || r.Adoption.Second != "already adopted" {
		t.Errorf("adoption: %+v", r.Adoption)
	}
	if !slices.Equal(r.After.FabricApplied, []int64{1, 2}) || !slices.Equal(r.After.PersonalApplied, []int64{1}) {
		t.Errorf("after: %+v", r.After)
	}

	// The report is what leaves the machine: the source by base name only.
	out, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), filepath.Dir(src)) {
		t.Errorf("the report names the source's directory: %s", out)
	}
}

// A database adoption refuses is a rehearsal result, not a failure to
// rehearse: the report carries the refusal and no after-section.
func TestRehearseRecordsARefusal(t *testing.T) {
	src := snapshotFile(t, `DROP TABLE cover_extractions`)
	r, err := baseline.Rehearse(t.Context(), src, t.TempDir())
	if err != nil {
		t.Fatalf("Rehearse: %v", err)
	}
	if r.OK() || r.After != nil || !strings.Contains(r.Adoption.Error, "cannot be adopted") {
		t.Errorf("report: %+v", r)
	}
	if r.Before.FingerprintMatches || !r.Before.OwnedMatches {
		t.Errorf("a media-only drift should read as a whole-schema mismatch with owned intact: %+v", r.Before)
	}
	if !r.Source.Untouched {
		t.Error("the source changed")
	}
}

// Rehearse refuses what would rehearse the wrong database or touch the
// source: an uncheckpointed snapshot, a working directory that is the
// source's own, and a working copy that already exists.
func TestRehearseRefusesUnsafeInputs(t *testing.T) {
	t.Run("uncheckpointed", func(t *testing.T) {
		src := snapshotFile(t)
		if err := os.WriteFile(src+"-wal", []byte("frames"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := baseline.Rehearse(t.Context(), src, t.TempDir()); err == nil {
			t.Error("a snapshot with a non-empty -wal was rehearsed")
		}
	})
	t.Run("beside the source", func(t *testing.T) {
		src := snapshotFile(t)
		if _, err := baseline.Rehearse(t.Context(), src, filepath.Dir(src)); err == nil {
			t.Error("the source's own directory was accepted as the working directory")
		}
	})
	t.Run("working copy exists", func(t *testing.T) {
		src := snapshotFile(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, filepath.Base(src)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := baseline.Rehearse(t.Context(), src, work); err == nil {
			t.Error("an existing working copy was overwritten")
		}
	})
}
