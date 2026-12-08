package baseline_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The schema fingerprints these tests pin, so a change to an owned table, or
// to the legacy chain's head, shows up in review as a changed constant rather
// than passing silently.
//
// legacyHead is every object of a database the legacy chain brought to
// version 81. The two live Mnemosyne databases the Stage 1 rehearsal copied
// carry exactly this value too.
const (
	legacyHeadFingerprint = "17489f6ab47422f4642ec3b3381b5b612aff9ce5cf2ef89cc501393911e080e8"
	ownedFingerprint      = "70d4032d7cd61599b27135ccb0950de74084a6810c276a1faa338e6a285a67cd"
	fabricFingerprint     = "cad2c770970b19aa90d0514706ff7a43d0ad974a2c885cc03325a16345ec760e"
	personalFingerprint   = "fc57f99a3671f1cc935bb67573661df86ad3500f46e423a4c48a5c7c2464fb31"
)

func openEmpty(t *testing.T) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "heyarr.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func freshDB(t *testing.T) *sqlite.DB {
	t.Helper()
	db := openEmpty(t)
	if err := baseline.Fresh(t.Context(), db.Writer()); err != nil {
		t.Fatalf("Fresh: %v", err)
	}
	return db
}

func fingerprint(t *testing.T, db *sqlite.DB, tables []string) string {
	t.Helper()
	fp, err := baseline.Fingerprint(t.Context(), db.Reader(), tables)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func tableNames(t *testing.T, db *sqlite.DB) []string {
	t.Helper()
	rows, err := db.Reader().QueryContext(t.Context(),
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func pragmaInt(t *testing.T, db *sqlite.DB, pragma string) int {
	t.Helper()
	var v int
	if err := db.Reader().QueryRowContext(t.Context(), "PRAGMA "+pragma).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// pragmaRows renders a table-valued pragma's rows, minus the named columns
// (cid and seq number rows, which say nothing about the schema).
func pragmaRows(t *testing.T, db *sqlite.DB, pragma, table string, skip ...string) string {
	t.Helper()
	rows, err := db.Reader().QueryContext(t.Context(), `SELECT * FROM pragma_`+pragma+`(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make(map[string]any)
		for i, c := range cols {
			if !slices.Contains(skip, c) {
				row[c] = vals[i]
			}
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// 🔴 The point of copying stored DDL rather than replaying the legacy files:
// a fresh database built by the fabric and personal chains carries every
// owned table and index exactly as a legacy database does — the same SQL
// text, the same columns, keys and indexes, the same auto-vacuum mode — and
// nothing else. If an owned table changes in one chain and not the other,
// this fails.
func TestBaselinesReproduceTheLegacyOwnedSchema(t *testing.T) {
	legacy := testdb.Migrated(t)
	fresh := freshDB(t)

	if baseline.LegacyHeadFingerprint != legacyHeadFingerprint || baseline.OwnedFingerprint != ownedFingerprint {
		t.Errorf("the package's adoption fingerprints (%s, %s) are not the pinned ones",
			baseline.LegacyHeadFingerprint, baseline.OwnedFingerprint)
	}
	if got := fingerprint(t, legacy, nil); got != legacyHeadFingerprint {
		t.Errorf("legacy head fingerprint = %s, pinned %s", got, legacyHeadFingerprint)
	}
	for _, c := range []struct {
		name   string
		tables []string
		want   string
	}{
		{"fabric", baseline.FabricTables, fabricFingerprint},
		{"personal", baseline.PersonalTables, personalFingerprint},
		{"owned", baseline.OwnedTables(), ownedFingerprint},
	} {
		l, f := fingerprint(t, legacy, c.tables), fingerprint(t, fresh, c.tables)
		if l != f {
			t.Errorf("%s: legacy %s, fresh %s", c.name, l, f)
		}
		if f != c.want {
			t.Errorf("%s: fresh %s, pinned %s", c.name, f, c.want)
		}
	}

	// The same agreement read structurally, which says WHICH table drifted
	// when the text comparison above fails.
	for _, table := range baseline.OwnedTables() {
		for _, p := range []struct {
			pragma string
			skip   []string
		}{{"table_xinfo", []string{"cid"}}, {"foreign_key_list", []string{"id", "seq"}}, {"index_list", []string{"seq"}}} {
			l := pragmaRows(t, legacy, p.pragma, table, p.skip...)
			f := pragmaRows(t, fresh, p.pragma, table, p.skip...)
			if l != f {
				t.Errorf("%s %s:\nlegacy %s\nfresh  %s", table, p.pragma, l, f)
			}
		}
	}

	if l, f := pragmaInt(t, legacy, "auto_vacuum"), pragmaInt(t, fresh, "auto_vacuum"); l != 2 || f != 2 {
		t.Errorf("auto_vacuum: legacy %d, fresh %d; want 2 (incremental) for both", l, f)
	}

	want := append(baseline.OwnedTables(), baseline.FabricVersionTable, baseline.PersonalVersionTable)
	slices.Sort(want)
	if got := tableNames(t, fresh); !slices.Equal(got, want) {
		t.Errorf("fresh database tables = %v\nwant the owned tables and the two version tables only: %v", got, want)
	}
}

// The committed baselines are what Render produces from today's legacy head.
// scripts/gen.sh asserts the same in CI; this says it at `go test`.
func TestTheCommittedBaselinesAreRenderedFromTheLegacyHead(t *testing.T) {
	legacy := testdb.Migrated(t)
	files, err := baseline.Render(t.Context(), legacy.Reader())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{baseline.AutoVacuumFile, baseline.FabricBaselineFile, baseline.PersonalBaselineFile} {
		committed, err := os.ReadFile(filepath.FromSlash(name))
		if err != nil {
			t.Fatal(err)
		}
		if string(files[name]) != string(committed) {
			t.Errorf("%s differs from what Render produces; run make gen", name)
		}
	}
	if len(files) != 3 {
		t.Errorf("Render produced %d files, want 3", len(files))
	}
}

// Every owned table's foreign keys stay inside the owned set, and the fabric
// chain's inside the fabric chain, so fabric alone and fabric then personal
// are both closed — no owned table needs a media table to exist.
func TestOwnedForeignKeysAreClosed(t *testing.T) {
	legacy := testdb.Migrated(t)
	for _, table := range baseline.OwnedTables() {
		for _, target := range fkTargets(t, legacy, table) {
			switch {
			case slices.Contains(baseline.FabricTables, table) && !slices.Contains(baseline.FabricTables, target):
				t.Errorf("fabric table %s references %s, outside the fabric chain", table, target)
			case !slices.Contains(baseline.OwnedTables(), target):
				t.Errorf("personal table %s references %s, which neither chain owns", table, target)
			}
		}
	}
}

func fkTargets(t *testing.T, db *sqlite.DB, table string) []string {
	t.Helper()
	rows, err := db.Reader().QueryContext(t.Context(),
		`SELECT DISTINCT "table" FROM pragma_foreign_key_list(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			t.Fatal(err)
		}
		out = append(out, target)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The fabric chain on its own is a working ledger database: foreign keys
// check clean and the corestore ledger accepts the no-media claim there,
// because no media table exists to contradict it.
func TestTheFabricChainStandsAlone(t *testing.T) {
	db := openEmpty(t)
	fabric, err := schemachain.New(db.Writer(), baseline.Fabric())
	if err != nil {
		t.Fatal(err)
	}
	ran, err := fabric.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ran, []int64{1, 2}) {
		t.Errorf("fabric chain ran %v, want [1 2]", ran)
	}
	if got := fingerprint(t, db, baseline.FabricTables); got != fabricFingerprint {
		t.Errorf("fabric fingerprint %s, pinned %s", got, fabricFingerprint)
	}
	for _, table := range tableNames(t, db) {
		if slices.Contains(baseline.PersonalTables, table) {
			t.Errorf("the fabric chain created the personal table %s", table)
		}
	}
	var violations int
	if err := db.Reader().QueryRowContext(t.Context(),
		`SELECT count(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil {
		t.Fatal(err)
	}
	if violations != 0 {
		t.Errorf("foreign_key_check: %d violations", violations)
	}
	log, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := corestore.New(corestore.Options{
		DB: db, Events: log, Media: corestore.NoMedia{},
		SelfPeer: func(context.Context) (string, error) { return "self-peer", nil },
	}); err != nil {
		t.Errorf("a ledger with no media on a fabric-only database: %v", err)
	}
}

// Fresh continues a database a previous run left part way, and a second run
// on a complete one changes nothing.
func TestFreshResumesAndIsIdempotent(t *testing.T) {
	db := openEmpty(t)
	fabric, err := schemachain.New(db.Writer(), baseline.Fabric())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fabric.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := baseline.Fresh(t.Context(), db.Writer()); err != nil {
		t.Fatalf("Fresh after the fabric chain alone: %v", err)
	}
	before := fingerprint(t, db, nil)
	if err := baseline.Fresh(t.Context(), db.Writer()); err != nil {
		t.Fatalf("second Fresh: %v", err)
	}
	if after := fingerprint(t, db, nil); after != before {
		t.Error("a second Fresh changed the schema")
	}
	for _, ns := range []schemachain.Namespace{baseline.Fabric(), baseline.Personal()} {
		c, err := schemachain.New(db.Writer(), ns)
		if err != nil {
			t.Fatal(err)
		}
		if missing, err := c.Unapplied(t.Context()); err != nil || len(missing) > 0 {
			t.Errorf("%s: unapplied %v, err %v", ns.Table, missing, err)
		}
	}
}

// A legacy database is adopted, never built over: Fresh refuses it, and
// anything else holding a table neither chain owns, before writing.
func TestFreshRefusesADatabaseThatIsNotFresh(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T) *sqlite.DB{
		"legacy chain at head": func(t *testing.T) *sqlite.DB { return testdb.Migrated(t) },
		"a foreign table": func(t *testing.T) *sqlite.DB {
			db := openEmpty(t)
			if _, err := db.Writer().ExecContext(t.Context(), `CREATE TABLE works (id TEXT PRIMARY KEY)`); err != nil {
				t.Fatal(err)
			}
			return db
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := setup(t)
			before := fingerprint(t, db, nil)
			err := baseline.Fresh(t.Context(), db.Writer())
			if !errors.Is(err, baseline.ErrNotFresh) {
				t.Fatalf("Fresh = %v, want ErrNotFresh", err)
			}
			if after := fingerprint(t, db, nil); after != before {
				t.Error("a refused Fresh changed the schema")
			}
		})
	}
}

// The chains never touch the legacy chain's table, and a fresh database
// never gets one.
func TestFreshNeverCreatesTheLegacyVersionTable(t *testing.T) {
	db := freshDB(t)
	var n int
	if err := db.Reader().QueryRowContext(t.Context(),
		`SELECT count(*) FROM sqlite_master WHERE name = ?`, schemachain.LegacyTable).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%s exists on a fresh database", schemachain.LegacyTable)
	}
}
