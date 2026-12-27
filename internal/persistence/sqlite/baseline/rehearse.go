package baseline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
)

// Report is what a rehearsal found, as JSON. It names the source by its base
// name only and carries no row contents: counts, version numbers, job types
// and fingerprints.
type Report struct {
	Source   SourceReport   `json:"source"`
	Before   BeforeReport   `json:"before"`
	Adoption AdoptionReport `json:"adoption"`
	After    *AfterReport   `json:"after,omitempty"`
}

// SourceReport proves the source copy was only read, and that the working
// copy holds exactly its bytes.
type SourceReport struct {
	Name         string `json:"name"`
	SHA256Before string `json:"sha256_before"`
	SHA256Copy   string `json:"sha256_copy"`
	CopyMatches  bool   `json:"copy_matches"`
	SHA256After  string `json:"sha256_after"`
	Untouched    bool   `json:"untouched"`
}

// BeforeReport is the working copy as it arrived.
type BeforeReport struct {
	LegacyApplied        AppliedSummary   `json:"legacy_applied"`
	Fingerprint          string           `json:"fingerprint"`
	FingerprintMatches   bool             `json:"fingerprint_matches_legacy_head"`
	OwnedFingerprint     string           `json:"owned_fingerprint"`
	OwnedMatches         bool             `json:"owned_matches"`
	FabricFingerprint    string           `json:"fabric_fingerprint"`
	PersonalFingerprint  string           `json:"personal_fingerprint"`
	IntegrityCheck       []string         `json:"integrity_check"`
	ForeignKeyViolations int              `json:"foreign_key_violations"`
	AutoVacuum           int              `json:"auto_vacuum"`
	MediaRows            map[string]int64 `json:"media_rows"`
	Jobs                 []JobCount       `json:"jobs"`
	// Unavailable names each informational count (media_rows, jobs) the copy
	// could not answer, with why. Those counts assume the legacy head's
	// columns, so on a copy whose schema drifted one may fail; the rehearsal
	// records that and carries on, because the refusal and fingerprints it
	// goes on to report are what explain the drift.
	Unavailable []string `json:"unavailable"`
}

// AppliedSummary describes the legacy chain's applied set against
// the corresponding reviewed head.
type AppliedSummary struct {
	Count      int     `json:"count"`
	Max        int64   `json:"max"`
	Missing    []int64 `json:"missing"`
	Extra      []int64 `json:"extra"`
	RolledBack []int64 `json:"rolled_back"`
}

// JobCount is one job type in one state.
type JobCount struct {
	Type  string `json:"type"`
	State string `json:"state"`
	Count int64  `json:"count"`
}

// AdoptionReport is what Adopt said, the first time and the second.
type AdoptionReport struct {
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
	Second  string `json:"second,omitempty"`
}

// AfterReport is the working copy after a successful adoption.
type AfterReport struct {
	LegacyFingerprint string `json:"legacy_fingerprint"`
	LegacyUnchanged   bool   `json:"legacy_unchanged"`
	// Fenced is whether the legacy chain's table records FenceVersion, which
	// keeps every legacy binary from opening the adopted database.
	Fenced           bool    `json:"fenced"`
	OwnedFingerprint string  `json:"owned_fingerprint"`
	FabricApplied    []int64 `json:"fabric_applied"`
	PersonalApplied  []int64 `json:"personal_applied"`
	Unapplied        []int64 `json:"unapplied"`
}

// OK reports whether the rehearsal is a pass, which is every row of the table
// in docs/deploy/schema-adoption-rehearsal.md: the source untouched and the
// copy its exact bytes; the copy at the adoptable legacy head, intact, with
// no foreign key violations and incremental auto_vacuum; adopted by this run
// and then already adopted; the legacy objects unchanged, the database
// fenced against legacy binaries, and both chains fully applied.
func (r Report) OK() bool {
	s, b, a := r.Source, r.Before, r.After
	return s.Untouched && s.CopyMatches &&
		len(b.LegacyApplied.Missing)+len(b.LegacyApplied.Extra)+len(b.LegacyApplied.RolledBack) == 0 &&
		b.FingerprintMatches && b.OwnedMatches &&
		slices.Equal(b.IntegrityCheck, []string{"ok"}) &&
		b.ForeignKeyViolations == 0 && b.AutoVacuum == 2 &&
		r.Adoption.Error == "" && r.Adoption.Outcome == Adopted.String() &&
		r.Adoption.Second == AlreadyAdopted.String() &&
		a != nil && a.LegacyUnchanged && a.Fenced && a.OwnedFingerprint == OwnedFingerprint &&
		len(a.Unapplied) == 0
}

// The media tables whose rows a rehearsal counts: those the no-media
// guard reads, and the seeded profiles a fresh database lacks.
var rehearsedMediaRows = map[string]string{
	"assets":                   `SELECT count(*) FROM assets`,
	"scanned_files":            `SELECT count(*) FROM scanned_files`,
	"derived_thumbnails":       `SELECT count(*) FROM derived_thumbnails`,
	"derived_thumbnails_ready": `SELECT count(*) FROM derived_thumbnails WHERE status = 'ready'`,
	"music_album_candidates":   `SELECT count(*) FROM music_album_candidates WHERE cover_hash IS NOT NULL`,
	"music_album_overrides":    `SELECT count(*) FROM music_album_overrides WHERE cover_hash IS NOT NULL`,
	"quality_profiles":         `SELECT count(*) FROM quality_profiles`,
}

// Rehearse adopts a copy of the database at src without touching src: it
// hashes src, copies it into workDir, reports the copy, adopts it, adopts it
// again, reports the result and hashes src once more.
//
// src should be a consistent snapshot, checkpointed: a non-empty src-wal or
// src-journal means the main file alone is not the database (a WAL holds
// newer pages, a hot rollback journal the pages to restore), and Rehearse
// refuses it rather than rehearse an older or torn one. workDir must not be
// src's own directory, and must hold neither a file of src's name nor one of
// its sidecars (-wal, -shm, -journal): SQLite would replay a leftover WAL or
// journal into the working copy, and the rehearsal would then describe some
// other database.
//
// An adoption refusal is a result, recorded in the report; the error is for a
// rehearsal that could not run.
func Rehearse(ctx context.Context, src, workDir string) (Report, error) {
	var r Report
	for _, sidecar := range []string{"-wal", "-journal"} {
		if fi, err := os.Stat(src + sidecar); err == nil && fi.Size() > 0 {
			return r, fmt.Errorf("baseline: %s%s holds %d bytes, so the main file alone is not the database; take a checkpointed snapshot", filepath.Base(src), sidecar, fi.Size())
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return r, err
		}
	}
	srcDir, err := filepath.EvalSymlinks(filepath.Dir(src))
	if err != nil {
		return r, err
	}
	workReal, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return r, err
	}
	if srcDir == workReal {
		return r, errors.New("baseline: the working directory is the source's own directory; use another")
	}
	r.Source.Name = filepath.Base(src)
	work := filepath.Join(workDir, r.Source.Name)
	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(work + sidecar); err == nil {
			return r, fmt.Errorf("baseline: the working directory already holds %s%s, which would be replayed into the copy; use an empty directory", r.Source.Name, sidecar)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return r, err
		}
	}
	if r.Source.SHA256Before, err = hashFile(src); err != nil {
		return r, err
	}
	if r.Source.SHA256Copy, err = copyFile(src, work); err != nil {
		return r, err
	}
	r.Source.CopyMatches = r.Source.SHA256Copy == r.Source.SHA256Before

	db, err := sqlite.Open(ctx, sqlite.Options{Path: work})
	if err != nil {
		return r, err
	}
	defer func() { _ = db.Close() }()

	if r.Before, err = describeBefore(ctx, db.Reader()); err != nil {
		return r, err
	}
	outcome, err := Adopt(ctx, db)
	if err != nil {
		r.Adoption.Error = err.Error()
	} else {
		r.Adoption.Outcome = outcome.String()
		if r.After, err = describeAfter(ctx, db, r.Before.Fingerprint); err != nil {
			return r, err
		}
		second, err := Adopt(ctx, db)
		if err != nil {
			r.Adoption.Second = "error: " + err.Error()
		} else {
			r.Adoption.Second = second.String()
		}
	}

	if r.Source.SHA256After, err = hashFile(src); err != nil {
		return r, err
	}
	r.Source.Untouched = r.Source.SHA256After == r.Source.SHA256Before
	return r, nil
}

// ReportName is the file RehearseAndRecord writes the report to, in the
// working directory.
const ReportName = "rehearsal-report.json"

// RehearseAndRecord runs Rehearse and, only once it has run, writes the
// report as indented JSON to ReportName in workDir, refusing to overwrite an
// existing one. A rehearsal that could not run writes nothing: its refusal may
// be that workDir is the snapshot's own directory, which is exactly where
// nothing may be written.
func RehearseAndRecord(ctx context.Context, src, workDir string) (Report, []byte, error) {
	path := filepath.Join(workDir, ReportName)
	if _, err := os.Lstat(path); err == nil {
		return Report{}, nil, fmt.Errorf("baseline: the working directory already holds %s; use an empty directory", ReportName)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Report{}, nil, err
	}
	r, err := Rehearse(ctx, src, workDir)
	if err != nil {
		return r, nil, err
	}
	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return r, nil, err
	}
	out = append(out, '\n')
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- inside the operator's working directory
	if err != nil {
		return r, out, fmt.Errorf("baseline: writing the report: %w", err)
	}
	if _, err := f.Write(out); err != nil {
		_ = f.Close()
		return r, out, fmt.Errorf("baseline: writing the report: %w", err)
	}
	return r, out, f.Close()
}

func describeBefore(ctx context.Context, q *sql.DB) (BeforeReport, error) {
	var b BeforeReport
	var err error
	if b.LegacyApplied, err = summariseLegacy(ctx, q); err != nil {
		return b, err
	}
	for _, f := range []struct {
		dst    *string
		tables []string
	}{{&b.Fingerprint, nil}, {&b.OwnedFingerprint, OwnedTables()}, {&b.FabricFingerprint, FabricTables}, {&b.PersonalFingerprint, PersonalTables}} {
		if *f.dst, err = Fingerprint(ctx, q, f.tables); err != nil {
			return b, err
		}
	}
	_, fingerprint := legacyTarget(b.LegacyApplied.Max)
	b.FingerprintMatches = b.Fingerprint == fingerprint
	b.OwnedMatches = b.OwnedFingerprint == OwnedFingerprint

	if b.IntegrityCheck, err = integrityCheck(ctx, q); err != nil {
		return b, err
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&b.ForeignKeyViolations); err != nil {
		return b, fmt.Errorf("baseline: foreign_key_check: %w", err)
	}
	if err := q.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&b.AutoVacuum); err != nil {
		return b, fmt.Errorf("baseline: auto_vacuum: %w", err)
	}

	present, err := tablesExcept(ctx, q)
	if err != nil {
		return b, err
	}
	return b, countInformational(ctx, q, present, &b)
}

// countInformational fills b's media row and job counts for the tables in
// present. A count the copy cannot answer, because a column it reads has
// drifted, is listed in b.Unavailable and the rest carry on. A cancelled or
// expired ctx says nothing about the copy, so it fails the rehearsal instead
// of being reported as an unavailable count.
func countInformational(ctx context.Context, q *sql.DB, present []string, b *BeforeReport) error {
	b.MediaRows = make(map[string]int64)
	b.Unavailable = []string{}
	unavailable := func(what string, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("baseline: counting %s: %w", what, ctxErr)
		}
		b.Unavailable = append(b.Unavailable, fmt.Sprintf("%s: %v", what, err))
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(rehearsedMediaRows)) {
		table := name
		if name == "derived_thumbnails_ready" {
			table = "derived_thumbnails"
		}
		if !slices.Contains(present, table) {
			continue
		}
		var n int64
		if err := q.QueryRowContext(ctx, rehearsedMediaRows[name]).Scan(&n); err != nil {
			if err := unavailable("media_rows."+name, err); err != nil {
				return err
			}
			continue
		}
		b.MediaRows[name] = n
	}
	if slices.Contains(present, "jobs") {
		jobs, err := jobCounts(ctx, q)
		if err != nil {
			return unavailable("jobs", err)
		}
		b.Jobs = jobs
	}
	return nil
}

func integrityCheck(ctx context.Context, q *sql.DB) ([]string, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return nil, fmt.Errorf("baseline: integrity_check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, fmt.Errorf("baseline: integrity_check: %w", err)
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

func jobCounts(ctx context.Context, q *sql.DB) ([]JobCount, error) {
	rows, err := q.QueryContext(ctx, `SELECT type, state, count(*) FROM jobs GROUP BY type, state ORDER BY type, state`)
	if err != nil {
		return nil, fmt.Errorf("baseline: counting jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []JobCount{}
	for rows.Next() {
		var j JobCount
		if err := rows.Scan(&j.Type, &j.State, &j.Count); err != nil {
			return nil, fmt.Errorf("baseline: counting jobs: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// summariseLegacy describes the legacy applied set without refusing: the
// latest row per version wins, version 0 is goose's marker.
func summariseLegacy(ctx context.Context, q *sql.DB) (AppliedSummary, error) {
	var s AppliedSummary
	cols, err := columns(ctx, q, schemachain.LegacyTable)
	if err != nil {
		return s, err
	}
	latest := make(map[int64]bool)
	if len(cols) > 0 {
		rows, err := q.QueryContext(ctx, `SELECT version_id, is_applied FROM goose_db_version ORDER BY id ASC`)
		if err != nil {
			return s, fmt.Errorf("baseline: reading %s: %w", schemachain.LegacyTable, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				v  int64
				ok bool
			)
			if err := rows.Scan(&v, &ok); err != nil {
				return s, fmt.Errorf("baseline: reading %s: %w", schemachain.LegacyTable, err)
			}
			latest[v] = ok
		}
		if err := rows.Err(); err != nil {
			return s, err
		}
	}
	delete(latest, 0)
	var applied []int64
	for _, v := range slices.Sorted(maps.Keys(latest)) {
		if latest[v] {
			applied = append(applied, v)
		} else {
			s.RolledBack = append(s.RolledBack, v)
		}
	}
	s.Count = len(applied)
	if len(applied) > 0 {
		s.Max = applied[len(applied)-1]
	}
	versions, _ := legacyTarget(s.Max)
	s.Missing, s.Extra = diff(versions, applied)
	// Empty lists read as [] in the report, not null.
	s.Missing, s.Extra, s.RolledBack = nonNil(s.Missing), nonNil(s.Extra), nonNil(s.RolledBack)
	return s, nil
}

func describeAfter(ctx context.Context, db *sqlite.DB, before string) (*AfterReport, error) {
	a := &AfterReport{Unapplied: []int64{}}
	legacy, err := tablesExcept(ctx, db.Reader(), FabricVersionTable, PersonalVersionTable)
	if err != nil {
		return nil, err
	}
	if a.LegacyFingerprint, err = Fingerprint(ctx, db.Reader(), legacy); err != nil {
		return nil, err
	}
	a.LegacyUnchanged = a.LegacyFingerprint == before
	if a.Fenced, err = Fenced(ctx, db.Reader()); err != nil {
		return nil, err
	}
	if a.OwnedFingerprint, err = Fingerprint(ctx, db.Reader(), OwnedTables()); err != nil {
		return nil, err
	}
	for _, c := range []struct {
		ns  schemachain.Namespace
		dst *[]int64
	}{{Fabric(), &a.FabricApplied}, {Personal(), &a.PersonalApplied}} {
		chain, err := schemachain.New(db.Writer(), c.ns)
		if err != nil {
			return nil, err
		}
		if *c.dst, err = chain.Applied(ctx); err != nil {
			return nil, err
		}
		missing, err := chain.Unapplied(ctx)
		if err != nil {
			return nil, err
		}
		a.Unapplied = append(a.Unapplied, missing...)
	}
	return a, nil
}

func nonNil(vs []int64) []int64 {
	if vs == nil {
		return []int64{}
	}
	return vs
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- the operator names the snapshot to rehearse
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("baseline: hashing %s: %w", filepath.Base(path), err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyFile copies src to dst, refusing a dst that already exists, and returns
// the sha256 of the bytes it wrote.
func copyFile(src, dst string) (sum string, err error) {
	in, err := os.Open(src) // #nosec G304 -- the operator names the snapshot to rehearse
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- inside the operator's working directory
	if err != nil {
		return "", fmt.Errorf("baseline: creating the working copy: %w", err)
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		return "", fmt.Errorf("baseline: copying the snapshot: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), out.Sync()
}
