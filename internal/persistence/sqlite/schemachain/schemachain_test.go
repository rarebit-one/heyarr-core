package schemachain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"
	"golang.org/x/sync/errgroup"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
)

var memSeq atomic.Int64

// openMemory is a private in-memory database with one connection, the shape
// of sqlite.DB's writer pool.
func openMemory(t *testing.T) *sql.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:schemachain-%d?mode=memory&cache=shared", memSeq.Add(1))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// migration is one synthetic SQL migration file.
func migration(up, down string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("-- +goose Up\n" + up + "\n-- +goose Down\n" + down + "\n")}
}

func createTable(name string) *fstest.MapFile {
	return migration("CREATE TABLE "+name+" (id INTEGER PRIMARY KEY);", "DROP TABLE "+name+";")
}

func mustChain(t *testing.T, db *sql.DB, table string, files fstest.MapFS) *Chain {
	t.Helper()
	c, err := New(db, Namespace{Table: table, FS: files})
	if err != nil {
		t.Fatalf("New(%q): %v", table, err)
	}
	return c
}

func mustUp(t *testing.T, c *Chain) []int64 {
	t.Helper()
	ran, err := c.Up(t.Context())
	if err != nil {
		t.Fatalf("Up(%s): %v", c.table, err)
	}
	return ran
}

func mustApplied(t *testing.T, c *Chain) []int64 {
	t.Helper()
	got, err := c.Applied(t.Context())
	if err != nil {
		t.Fatalf("Applied(%s): %v", c.table, err)
	}
	return got
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n != 0
}

func TestNewRefusesUnsafeNamespaces(t *testing.T) {
	db := openMemory(t)
	files := fstest.MapFS{"00001_a.sql": createTable("a")}
	for _, tc := range []struct {
		name  string
		table string
		fs    fstest.MapFS
	}{
		{"empty table name", "", files},
		{"the legacy table", LegacyTable, files},
		// SQLite folds identifier case, so this IS the legacy table.
		{"the legacy table in upper case", "GOOSE_DB_VERSION", files},
		{"mixed case", "Fabric_schema", files},
		{"reserved by SQLite", "sqlite_chain", files},
		{"SQL in the name", "x; DROP TABLE blobs", files},
		{"quoted", `"fabric"`, files},
		{"leading digit", "1fabric", files},
		{"longer than 63", strings.Repeat("a", 64), files},
		{"no filesystem", "fabric_schema", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := Namespace{Table: tc.table}
			if tc.fs != nil {
				ns.FS = tc.fs
			}
			if _, err := New(db, ns); !errors.Is(err, ErrInvalidNamespace) {
				t.Fatalf("New(%q) = %v, want ErrInvalidNamespace", tc.table, err)
			}
		})
	}

	t.Run("an empty chain", func(t *testing.T) {
		if _, err := New(db, Namespace{Table: "fabric_schema", FS: fstest.MapFS{}}); !errors.Is(err, goose.ErrNoMigrations) {
			t.Fatalf("New with no migrations = %v, want goose.ErrNoMigrations", err)
		}
	})
}

// Two chains in one database share version numbers and nothing else.
func TestTwoChainsKeepIndependentVersionSets(t *testing.T) {
	db := openMemory(t)
	fabric := mustChain(t, db, "fabric_schema", fstest.MapFS{
		"00001_fabric_blobs.sql": createTable("fabric_blobs"),
		"00002_fabric_peers.sql": createTable("fabric_peers"),
	})
	personal := mustChain(t, db, "personal_schema", fstest.MapFS{
		"00001_personal_spaces.sql": createTable("personal_spaces"),
		"00003_personal_pins.sql":   createTable("personal_pins"),
		"README.md":                 {Data: []byte("not a migration")},
	})

	if got := fabric.Known(); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("fabric Known = %v", got)
	}
	if got := personal.Known(); !slices.Equal(got, []int64{1, 3}) {
		t.Fatalf("personal Known = %v", got)
	}

	if ran := mustUp(t, fabric); !slices.Equal(ran, []int64{1, 2}) {
		t.Fatalf("fabric Up ran %v, want [1 2]", ran)
	}
	// The fabric chain has recorded version 1. The personal chain's version 1
	// is still pending: a shared table would have called it done.
	if got := mustApplied(t, personal); len(got) != 0 {
		t.Fatalf("personal Applied before its Up = %v, want none", got)
	}
	if ran := mustUp(t, personal); !slices.Equal(ran, []int64{1, 3}) {
		t.Fatalf("personal Up ran %v, want [1 3]", ran)
	}

	if got := mustApplied(t, fabric); !slices.Equal(got, []int64{1, 2}) {
		t.Errorf("fabric Applied = %v, want [1 2]", got)
	}
	if got := mustApplied(t, personal); !slices.Equal(got, []int64{1, 3}) {
		t.Errorf("personal Applied = %v, want [1 3]", got)
	}
	for _, name := range []string{"fabric_schema", "personal_schema", "fabric_blobs", "fabric_peers", "personal_spaces", "personal_pins"} {
		if !tableExists(t, db, name) {
			t.Errorf("table %s missing", name)
		}
	}
	if tableExists(t, db, LegacyTable) {
		t.Errorf("a chain created %s", LegacyTable)
	}

	// Running again is a no-op for both.
	if ran := mustUp(t, fabric); len(ran) != 0 {
		t.Errorf("second fabric Up ran %v", ran)
	}
	if ran := mustUp(t, personal); len(ran) != 0 {
		t.Errorf("second personal Up ran %v", ran)
	}
}

// A gap-filler numbered below the highest applied version is applied, and
// only the applied SET sees that it was missing: MAX was already past it.
func TestGapFillerBelowTheHighestIsAppliedOutOfOrder(t *testing.T) {
	db := openMemory(t)
	v1 := mustChain(t, db, "fabric_schema", fstest.MapFS{
		"00001_a.sql": createTable("a"),
		"00003_c.sql": createTable("c"),
	})
	if ran := mustUp(t, v1); !slices.Equal(ran, []int64{1, 3}) {
		t.Fatalf("first Up ran %v", ran)
	}

	v2 := mustChain(t, db, "fabric_schema", fstest.MapFS{
		"00001_a.sql": createTable("a"),
		"00002_b.sql": createTable("b"), // the gap-filler
		"00003_c.sql": createTable("c"),
		"00004_d.sql": createTable("d"),
	})
	var highest int64
	if err := db.QueryRow(`SELECT MAX(version_id) FROM fabric_schema WHERE is_applied = 1`).Scan(&highest); err != nil {
		t.Fatal(err)
	}
	if highest < 2 {
		t.Fatalf("highest applied = %d; the test needs it past the gap", highest)
	}
	missing, err := v2.Unapplied(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missing, []int64{2, 4}) {
		t.Fatalf("Unapplied = %v, want [2 4] (MAX %d hides 2)", missing, highest)
	}

	// Out-of-order first, then new.
	if ran := mustUp(t, v2); !slices.Equal(ran, []int64{2, 4}) {
		t.Fatalf("second Up ran %v, want [2 4]", ran)
	}
	if got := mustApplied(t, v2); !slices.Equal(got, []int64{1, 2, 3, 4}) {
		t.Errorf("Applied = %v, want [1 2 3 4]", got)
	}
	if !tableExists(t, db, "b") {
		t.Error("the gap-filler did not run")
	}
}

func TestFailedMigrationRollsBackAndStopsTheChain(t *testing.T) {
	db := openMemory(t)
	broken := fstest.MapFS{
		"00001_a.sql": createTable("a"),
		"00002_half.sql": migration(
			"CREATE TABLE half (id INTEGER PRIMARY KEY);\nINSERT INTO no_such_table VALUES (1);",
			"DROP TABLE half;"),
		"00003_c.sql": createTable("c"),
	}
	c := mustChain(t, db, "fabric_schema", broken)
	ran, err := c.Up(t.Context())
	if err == nil {
		t.Fatal("Up succeeded over a failing migration")
	}
	if !strings.Contains(err.Error(), "00002_half.sql") {
		t.Errorf("error does not name the failing migration: %v", err)
	}
	if !slices.Equal(ran, []int64{1}) {
		t.Errorf("Up reported %v as applied, want [1]", ran)
	}
	if got := mustApplied(t, c); !slices.Equal(got, []int64{1}) {
		t.Errorf("Applied = %v, want [1]", got)
	}
	if tableExists(t, db, "half") {
		t.Error("the failed migration's CREATE survived its rollback")
	}
	if tableExists(t, db, "c") {
		t.Error("a migration after the failure ran")
	}

	fixed := mustChain(t, db, "fabric_schema", fstest.MapFS{
		"00001_a.sql":    broken["00001_a.sql"],
		"00002_half.sql": createTable("half"),
		"00003_c.sql":    broken["00003_c.sql"],
	})
	if ran := mustUp(t, fixed); !slices.Equal(ran, []int64{2, 3}) {
		t.Fatalf("Up after the fix ran %v, want [2 3]", ran)
	}
}

// A NO TRANSACTION migration cannot be rolled back: what ran before the
// failure stays, and the version is not recorded. This pins the limitation
// 00070_blob_releases.sql brings to any chain that carries it.
func TestFailedNoTransactionMigrationKeepsWhatRanAndIsNotRecorded(t *testing.T) {
	db := openMemory(t)
	c := mustChain(t, db, "fabric_schema", fstest.MapFS{
		"00001_notx.sql": {Data: []byte("-- +goose NO TRANSACTION\n-- +goose Up\n" +
			"CREATE TABLE kept (id INTEGER PRIMARY KEY);\nINSERT INTO no_such_table VALUES (1);\n" +
			"-- +goose Down\nDROP TABLE kept;\n")},
	})
	if _, err := c.Up(t.Context()); err == nil {
		t.Fatal("Up succeeded over a failing migration")
	}
	if !tableExists(t, db, "kept") {
		t.Error("the statement before the failure was rolled back; NO TRANSACTION should not do that")
	}
	if got := mustApplied(t, c); len(got) != 0 {
		t.Errorf("Applied = %v; a failed migration must not be recorded", got)
	}
}

func TestUpRefusesAVersionTheChainDoesNotEmbed(t *testing.T) {
	db := openMemory(t)
	newer := mustChain(t, db, "fabric_schema", fstest.MapFS{
		"00001_a.sql": createTable("a"),
		"00002_b.sql": createTable("b"),
		"00003_c.sql": createTable("c"),
	})
	mustUp(t, newer)

	for _, tc := range []struct {
		name  string
		files fstest.MapFS
	}{
		// An older binary against a newer database.
		{"older build", fstest.MapFS{
			"00001_a.sql": createTable("a"),
			"00002_b.sql": createTable("b"),
		}},
		// Another chain pointed at the same table by mistake: goose would
		// read its versions 1..3 as done and skip 5's predecessors.
		{"another chain on the same table", fstest.MapFS{
			"00001_x.sql": createTable("x"),
			"00005_y.sql": createTable("y"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mustChain(t, db, "fabric_schema", tc.files)
			ran, err := c.Up(t.Context())
			if !errors.Is(err, ErrUnknownApplied) {
				t.Fatalf("Up = %v, want ErrUnknownApplied", err)
			}
			if len(ran) != 0 {
				t.Errorf("Up ran %v before refusing", ran)
			}
			if tableExists(t, db, "x") || tableExists(t, db, "y") {
				t.Error("a refused chain wrote schema")
			}
			if got := mustApplied(t, newer); !slices.Equal(got, []int64{1, 2, 3}) {
				t.Errorf("Applied after refusal = %v, want [1 2 3]", got)
			}
		})
	}
}

// goose skips a version that has any row, so one whose latest row records a
// rollback looks done to goose and missing to the applied set. Up says so
// rather than reporting success.
func TestUpReportsAVersionGooseSkipsButIsNotApplied(t *testing.T) {
	db := openMemory(t)
	c := mustChain(t, db, "fabric_schema", fstest.MapFS{
		"00001_a.sql": createTable("a"),
		"00002_b.sql": createTable("b"),
	})
	mustUp(t, c)
	if _, err := db.Exec(`INSERT INTO fabric_schema (version_id, is_applied) VALUES (2, 0)`); err != nil {
		t.Fatal(err)
	}
	if got := mustApplied(t, c); !slices.Equal(got, []int64{1}) {
		t.Fatalf("Applied = %v, want [1]: the latest row for 2 says rolled back", got)
	}
	if _, err := c.Up(t.Context()); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("Up = %v, want ErrIncomplete", err)
	}
}

func TestATableNameTakenBySchemaIsRefused(t *testing.T) {
	db := openMemory(t)
	if _, err := db.Exec(`CREATE TABLE blobs (digest TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	c := mustChain(t, db, "blobs", fstest.MapFS{"00001_a.sql": createTable("a")})
	if _, err := c.Applied(t.Context()); !errors.Is(err, ErrNotAVersionTable) {
		t.Fatalf("Applied = %v, want ErrNotAVersionTable", err)
	}
	if _, err := c.Up(t.Context()); !errors.Is(err, ErrNotAVersionTable) {
		t.Fatalf("Up = %v, want ErrNotAVersionTable", err)
	}
	if tableExists(t, db, "a") {
		t.Error("a refused chain wrote schema")
	}
}

// Reading the applied set is a read: unlike goose, it does not create the
// version table.
func TestReadingAFreshDatabaseCreatesNothing(t *testing.T) {
	db := openMemory(t)
	c := mustChain(t, db, "fabric_schema", fstest.MapFS{"00001_a.sql": createTable("a")})
	if got := mustApplied(t, c); len(got) != 0 {
		t.Fatalf("Applied = %v on a fresh database", got)
	}
	missing, err := c.Unapplied(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missing, []int64{1}) {
		t.Fatalf("Unapplied = %v, want [1]", missing)
	}
	if tableExists(t, db, "fabric_schema") {
		t.Error("reading created the version table")
	}
}

type legacyState struct {
	rows      []string
	version   int64
	unapplied []int64
}

func readLegacy(t *testing.T, db *sqlite.DB) legacyState {
	t.Helper()
	ctx := t.Context()
	rows, err := db.Reader().QueryContext(ctx,
		`SELECT id, version_id, is_applied, tstamp FROM goose_db_version ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var s legacyState
	for rows.Next() {
		var (
			id, version int64
			applied     bool
			stamp       string
		)
		if err := rows.Scan(&id, &version, &applied, &stamp); err != nil {
			t.Fatal(err)
		}
		s.rows = append(s.rows, fmt.Sprint(id, version, applied, stamp))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if s.version, err = sqlite.AppliedSchemaVersion(ctx, db); err != nil {
		t.Fatal(err)
	}
	if s.unapplied, err = sqlite.UnappliedMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	return s
}

// On a database the legacy chain has migrated, chains record beside it and
// change nothing the legacy migrator, the worker's schema wait or the
// newer-than-binary guard read.
func TestChainsLeaveTheLegacyChainUntouched(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "heyarr.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	before := readLegacy(t, db)
	if len(before.rows) == 0 || len(before.unapplied) != 0 {
		t.Fatalf("legacy chain not fully applied: %d rows, unapplied %v", len(before.rows), before.unapplied)
	}

	// Version numbers that collide with legacy ones on purpose.
	for _, table := range []string{"fabric_schema", "personal_schema"} {
		c := mustChain(t, db.Writer(), table, fstest.MapFS{
			"00001_" + table + "_one.sql": createTable(table + "_one"),
			"00081_" + table + "_two.sql": createTable(table + "_two"),
		})
		if ran := mustUp(t, c); !slices.Equal(ran, []int64{1, 81}) {
			t.Fatalf("%s Up ran %v, want [1 81]", table, ran)
		}
	}

	after := readLegacy(t, db)
	if !slices.Equal(before.rows, after.rows) {
		t.Errorf("goose_db_version changed:\nbefore %v\nafter  %v", before.rows, after.rows)
	}
	if before.version != after.version || !slices.Equal(before.unapplied, after.unapplied) {
		t.Errorf("legacy version %d→%d, unapplied %v→%v", before.version, after.version, before.unapplied, after.unapplied)
	}
	if got := goose.TableName(); got != LegacyTable {
		t.Errorf("goose's global table name is %q; a chain must not touch goose's globals", got)
	}
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatalf("legacy Migrate after the chains: %v", err)
	}
	if again := readLegacy(t, db); !slices.Equal(before.rows, again.rows) {
		t.Errorf("legacy Migrate after the chains wrote rows: %v", again.rows)
	}
}

// Chains hold no package state: chains on separate databases and the legacy
// migrator run at once without a race (go test -race).
func TestChainsRunConcurrentlyWithTheLegacyMigrator(t *testing.T) {
	g, ctx := errgroup.WithContext(t.Context())
	g.Go(func() error {
		db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "heyarr.db")})
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		return sqlite.Migrate(ctx, db)
	})
	for i := range 4 {
		db := openMemory(t)
		table := fmt.Sprintf("chain_%d", i)
		g.Go(func() error {
			c, err := New(db, Namespace{Table: table, FS: fstest.MapFS{
				"00001_a.sql": createTable(table + "_a"),
				"00002_b.sql": createTable(table + "_b"),
			}})
			if err != nil {
				return err
			}
			return upAndCheck(ctx, c, []int64{1, 2})
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
}

func upAndCheck(ctx context.Context, c *Chain, want []int64) error {
	if _, err := c.Up(ctx); err != nil {
		return err
	}
	got, err := c.Applied(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("%s Applied = %v, want %v", c.table, got, want)
	}
	return nil
}

// KnownVersions reads the same set from the filenames that New's provider
// lists, so a binary reports what it would actually apply.
func TestKnownVersionsAgreesWithTheProvider(t *testing.T) {
	ns := Namespace{Table: "test_chain", FS: fstest.MapFS{
		"00001_a.sql": {Data: []byte("-- +goose Up\nCREATE TABLE a (id INTEGER);\n")},
		"00003_c.sql": {Data: []byte("-- +goose Up\nCREATE TABLE c (id INTEGER);\n")},
		"README.md":   {Data: []byte("not a migration")},
	}}
	got, err := KnownVersions(ns)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c, err := New(db.Writer(), ns)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, c.Known()) || !slices.Equal(got, []int64{1, 3}) {
		t.Errorf("KnownVersions = %v, provider lists %v; want [1 3]", got, c.Known())
	}
	if _, err := KnownVersions(Namespace{Table: "empty", FS: fstest.MapFS{}}); err == nil {
		t.Error("an empty chain reported known versions")
	}
}
