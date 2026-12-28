package baseline_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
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
	if !r.Source.Untouched || r.Source.SHA256Before == "" ||
		!r.Source.CopyMatches || r.Source.SHA256Copy != r.Source.SHA256Before {
		t.Errorf("source: %+v", r.Source)
	}
	b := r.Before
	if !b.FingerprintMatches || !b.OwnedMatches {
		t.Errorf("before: fingerprints %s / %s did not match", b.Fingerprint, b.OwnedFingerprint)
	}
	// The private cover migration advances only the legacy chain.
	if b.LegacyApplied.Count != 79 || b.LegacyApplied.Max != 83 ||
		len(b.LegacyApplied.Missing)+len(b.LegacyApplied.Extra)+len(b.LegacyApplied.RolledBack) > 0 {
		t.Errorf("legacy applied: %+v", b.LegacyApplied)
	}
	if !slices.Equal(b.IntegrityCheck, []string{"ok"}) || b.ForeignKeyViolations != 0 || b.AutoVacuum != 2 {
		t.Errorf("integrity %v, fk %d, auto_vacuum %d", b.IntegrityCheck, b.ForeignKeyViolations, b.AutoVacuum)
	}
	wantRows := map[string]int64{"assets": 0, "scanned_files": 0, "derived_thumbnails": 0, "derived_thumbnails_ready": 0, "music_album_candidates": 0, "music_album_overrides": 0, "quality_profiles": 1}
	if !maps.Equal(b.MediaRows, wantRows) || len(b.Unavailable) != 0 {
		t.Errorf("media rows %v (unavailable %q), want %v", b.MediaRows, b.Unavailable, wantRows)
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

func TestRehearseEarlierHeads(t *testing.T) {
	ctx := t.Context()
	db := testdb.Migrated(t)
	// Undo each media-only extension and check the exact earlier head.
	for _, head := range []struct {
		version     int64
		fingerprint string
	}{
		{82, "5af256ada1cda22563b42bb6386b9ebd4bf7e8fdd2931e0be91a931b764065bb"},
		{81, "17489f6ab47422f4642ec3b3381b5b612aff9ce5cf2ef89cc501393911e080e8"},
	} {
		if err := sqlite.MigrateDown(ctx, db); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "legacy.db")
		mustExec(t, db.Writer(), `VACUUM INTO ?`, path)
		r, err := baseline.Rehearse(ctx, path, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if !r.OK() || int64(r.Before.LegacyApplied.Count) != head.version-4 || r.Before.LegacyApplied.Max != head.version ||
			r.Before.Fingerprint != head.fingerprint {
			t.Fatalf("legacy %d rehearsal: %+v", head.version, r)
		}
	}

	// An applied row alone cannot turn the schema at the cut into head 82.
	mustExec(t, db.Writer(), `INSERT INTO goose_db_version (version_id, is_applied) VALUES (82, 1)`)
	if _, err := baseline.Adopt(ctx, db); !errors.Is(err, baseline.ErrNotAdoptable) {
		t.Fatalf("schema 81 claiming version 82: %v", err)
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

// An informational count that the copy cannot answer — a column it reads has
// drifted — is noted in the report, not fatal: the
// adoption refusal and the fingerprints that explain the drift are still
// recorded.
func TestRehearseRecordsADriftedMediaColumnAsUnavailable(t *testing.T) {
	src := snapshotFile(t,
		`ALTER TABLE derived_thumbnails RENAME COLUMN status TO state`,
		`ALTER TABLE jobs RENAME COLUMN type TO kind`,
	)
	r, err := baseline.Rehearse(t.Context(), src, t.TempDir())
	if err != nil {
		t.Fatalf("Rehearse: %v", err)
	}
	if r.OK() || r.After != nil || !strings.Contains(r.Adoption.Error, "cannot be adopted") {
		t.Errorf("adoption: %+v", r.Adoption)
	}
	if r.Before.FingerprintMatches {
		t.Error("the drifted copy matched the legacy head")
	}
	var names []string
	for _, u := range r.Before.Unavailable {
		name, _, _ := strings.Cut(u, ":")
		names = append(names, name)
	}
	if !slices.Equal(names, []string{"media_rows.derived_thumbnails_ready", "jobs"}) {
		t.Errorf("unavailable = %q", r.Before.Unavailable)
	}
	if _, ok := r.Before.MediaRows["derived_thumbnails"]; !ok {
		t.Error("the counts that could be read were dropped")
	}
	if !r.Source.Untouched {
		t.Error("the source changed")
	}
}

// A cancelled context during the informational counts fails them rather than
// being listed as counts the copy could not answer: it says nothing about the
// copy, and recording it would report a drift that is not there.
func TestInformationalCountsFailOnACancelledContext(t *testing.T) {
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: snapshotFile(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	present := []string{"assets", "derived_thumbnails", "jobs", "music_album_candidates", "music_album_overrides", "quality_profiles", "scanned_files"}

	b, err := baseline.CountInformational(t.Context(), db.Reader(), present)
	if err != nil || len(b.Unavailable) != 0 || len(b.MediaRows) != 7 || len(b.Jobs) != 1 {
		t.Fatalf("live context: %+v, %v", b, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b, err = baseline.CountInformational(ctx, db.Reader(), present)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(b.Unavailable) != 0 {
		t.Errorf("a cancelled context was reported as unavailable counts: %q", b.Unavailable)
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
	t.Run("hot journal", func(t *testing.T) {
		src := snapshotFile(t)
		if err := os.WriteFile(src+"-journal", []byte("pages"), 0o600); err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		if _, err := baseline.Rehearse(t.Context(), src, work); err == nil {
			t.Error("a snapshot with a non-empty -journal was rehearsed")
		}
		assertEmpty(t, work)
	})
	t.Run("beside the source through a symlink", func(t *testing.T) {
		src := snapshotFile(t)
		link := filepath.Join(t.TempDir(), "work")
		if err := os.Symlink(filepath.Dir(src), link); err != nil {
			t.Fatal(err)
		}
		_, err := baseline.Rehearse(t.Context(), src, link)
		if err == nil || !strings.Contains(err.Error(), "source's own directory") {
			t.Errorf("a symlink to the source's directory: %v", err)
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

// A leftover sidecar in the working directory would be replayed into the
// working copy when it is opened: a -wal from an earlier run, say, of an
// already adopted database, and the rehearsal would report "already adopted"
// without adopting anything. Rehearse refuses before it copies.
func TestRehearseRefusesALeftoverSidecarInTheWorkingDirectory(t *testing.T) {
	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		t.Run(sidecar, func(t *testing.T) {
			src := snapshotFile(t)
			work := t.TempDir()
			stale := filepath.Join(work, filepath.Base(src)+sidecar)
			if err := os.WriteFile(stale, []byte("left over"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := baseline.Rehearse(t.Context(), src, work); err == nil {
				t.Fatalf("a working directory holding %s was accepted", filepath.Base(stale))
			}
			if _, err := os.Stat(filepath.Join(work, filepath.Base(src))); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a working copy was made beside the stale %s: %v", sidecar, err)
			}
		})
	}
}

// A copy whose integrity_check fails is not a pass, even when it adopts: the
// runbook's table requires ["ok"].
func TestRehearseFailsACopyWhoseIntegrityCheckFails(t *testing.T) {
	src := snapshotFile(t,
		`PRAGMA ignore_check_constraints = ON`,
		`INSERT INTO blob_releases (blob_hash, cause, released_at) VALUES ('blake3:`+strings.Repeat("ab", 32)+`', 'bogus', '`+stamp+`')`,
		`PRAGMA ignore_check_constraints = OFF`,
	)
	r, err := baseline.Rehearse(t.Context(), src, t.TempDir())
	if err != nil {
		t.Fatalf("Rehearse: %v", err)
	}
	if slices.Equal(r.Before.IntegrityCheck, []string{"ok"}) {
		t.Fatalf("integrity_check passed on a CHECK violation: %v", r.Before.IntegrityCheck)
	}
	if r.OK() {
		t.Errorf("a copy failing integrity_check passed: %+v", r)
	}
}

// OK is every row of the runbook's pass table: a passing report fails as
// soon as any one of them does not hold.
func TestReportOKRequiresEveryRow(t *testing.T) {
	pass, err := baseline.Rehearse(t.Context(), snapshotFile(t), t.TempDir())
	if err != nil {
		t.Fatalf("Rehearse: %v", err)
	}
	if !pass.OK() {
		t.Fatalf("the baseline report does not pass: %+v", pass)
	}
	for name, mutate := range map[string]func(*baseline.Report){
		"source changed":         func(r *baseline.Report) { r.Source.Untouched = false },
		"copy differs":           func(r *baseline.Report) { r.Source.CopyMatches = false },
		"legacy version missing": func(r *baseline.Report) { r.Before.LegacyApplied.Missing = []int64{82} },
		// The first unreviewed version follows private covers at 83.
		"legacy version extra":    func(r *baseline.Report) { r.Before.LegacyApplied.Extra = []int64{84} },
		"legacy rolled back":      func(r *baseline.Report) { r.Before.LegacyApplied.RolledBack = []int64{82} },
		"whole fingerprint":       func(r *baseline.Report) { r.Before.FingerprintMatches = false },
		"owned fingerprint":       func(r *baseline.Report) { r.Before.OwnedMatches = false },
		"integrity_check":         func(r *baseline.Report) { r.Before.IntegrityCheck = []string{"row 1 missing from index"} },
		"integrity_check empty":   func(r *baseline.Report) { r.Before.IntegrityCheck = nil },
		"foreign key violation":   func(r *baseline.Report) { r.Before.ForeignKeyViolations = 1 },
		"auto_vacuum":             func(r *baseline.Report) { r.Before.AutoVacuum = 0 },
		"adoption refused":        func(r *baseline.Report) { r.Adoption.Error = "cannot be adopted" },
		"already adopted at once": func(r *baseline.Report) { r.Adoption.Outcome = baseline.AlreadyAdopted.String() },
		"second adoption":         func(r *baseline.Report) { r.Adoption.Second = "error: x" },
		"no after":                func(r *baseline.Report) { r.After = nil },
		"legacy changed":          func(r *baseline.Report) { r.After.LegacyUnchanged = false },
		"not fenced":              func(r *baseline.Report) { r.After.Fenced = false },
		"owned changed":           func(r *baseline.Report) { r.After.OwnedFingerprint = "x" },
		"unapplied":               func(r *baseline.Report) { r.After.Unapplied = []int64{3} },
	} {
		t.Run(name, func(t *testing.T) {
			r := pass
			after := *pass.After
			r.After = &after
			r.Before.IntegrityCheck = slices.Clone(pass.Before.IntegrityCheck)
			mutate(&r)
			if r.OK() {
				t.Errorf("OK with %s", name)
			}
		})
	}
}

// RehearseAndRecord writes the report beside the working copy once the
// rehearsal has run, and nothing at all when it refused to run: one refusal
// is a working directory that is the snapshot's own.
func TestRehearseAndRecordWritesOnlyARehearsalThatRan(t *testing.T) {
	t.Run("refused beside the source", func(t *testing.T) {
		src := snapshotFile(t)
		if _, _, err := baseline.RehearseAndRecord(t.Context(), src, filepath.Dir(src)); err == nil {
			t.Fatal("the source's own directory was accepted")
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(src), baseline.ReportName)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a report was written beside the snapshot: %v", err)
		}
	})
	t.Run("refused over an earlier report", func(t *testing.T) {
		work := t.TempDir()
		earlier := filepath.Join(work, baseline.ReportName)
		if err := os.WriteFile(earlier, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := baseline.RehearseAndRecord(t.Context(), snapshotFile(t), work); err == nil {
			t.Fatal("a working directory holding a report was accepted")
		}
		if b, _ := os.ReadFile(earlier); string(b) != "{}\n" {
			t.Errorf("the earlier report was overwritten: %s", b)
		}
		if entries, _ := os.ReadDir(work); len(entries) != 1 {
			t.Errorf("the refused run left %d entries, want only the earlier report", len(entries))
		}
	})
	t.Run("ran", func(t *testing.T) {
		work := t.TempDir()
		r, out, err := baseline.RehearseAndRecord(t.Context(), snapshotFile(t), work)
		if err != nil {
			t.Fatalf("RehearseAndRecord: %v", err)
		}
		written, err := os.ReadFile(filepath.Join(work, baseline.ReportName))
		if err != nil {
			t.Fatal(err)
		}
		var got baseline.Report
		if err := json.Unmarshal(written, &got); err != nil {
			t.Fatal(err)
		}
		if string(written) != string(out) || !got.OK() || got.Source != r.Source {
			t.Errorf("the written report differs from the rehearsal's: %s", written)
		}
	})
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		t.Errorf("%s holds %d entries, want none", dir, len(entries))
	}
}
