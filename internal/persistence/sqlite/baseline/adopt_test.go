package baseline_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

const stamp = "2026-12-08T00:00:00Z"

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", strings.SplitN(strings.TrimSpace(query), "\n", 2)[0], err)
	}
}

// seededLegacy is a legacy database at the adoptable head with rows in owned
// tables and in a media table, the way a live Mnemosyne database has them.
func seededLegacy(t *testing.T) *sqlite.DB {
	t.Helper()
	db := testdb.Migrated(t)
	w := db.Writer()
	mustExec(t, w, `INSERT INTO peers (id, name, site, is_self, created_at) VALUES ('p1', 'peer-a', 'site-a', 1, ?)`, stamp)
	mustExec(t, w, `INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, 1024, ?)`,
		"blake3:"+strings.Repeat("ab", 32), stamp)
	mustExec(t, w, `INSERT INTO principals (id, kind, name, created_at) VALUES ('u1', 'user', 'someone', ?)`, stamp)
	mustExec(t, w, `INSERT INTO api_tokens (id, principal_id, name, token_hash, created_at) VALUES ('t1', 'u1', 'cli', 'h', ?)`, stamp)
	mustExec(t, w, `INSERT INTO quality_profiles (id, name, seeded, created_at, updated_at) VALUES ('q1', 'any', 1, ?, ?)`, stamp, stamp)
	return db
}

// state renders everything adoption could change: every schema object, and
// every row of every table (sqlite_sequence included), each table's rows
// sorted so the rendering does not depend on scan order. The two version
// tables, and sqlite_sequence's counters for them, are left out when
// skipVersionTables is set, so a successful adoption can be compared with the
// database it started from.
// state is every schema object and every row, as text. adopted leaves out
// what adoption adds and nothing else: the two chains' version tables, the
// legacy table's two fence rows and the sequence counter they advanced.
func state(t *testing.T, db *sqlite.DB, adopted bool) string {
	t.Helper()
	skip := func(name string) bool {
		return adopted && (name == baseline.FabricVersionTable || name == baseline.PersonalVersionTable)
	}
	fenceRow := func(l string) bool {
		fields := strings.Split(l, "|")
		return len(fields) > 2 && (fields[1] == fmt.Sprint(baseline.FenceVersion) ||
			(fields[1] == fmt.Sprint(baseline.WorkerFenceVersion) && fields[2] == "0"))
	}
	q := db.Reader()
	var b strings.Builder
	var tables []string
	for _, o := range schemaObjects(t, q) {
		if skip(o[2]) {
			continue
		}
		fmt.Fprintf(&b, "%s\n", strings.Join(o[:], "|"))
		if o[0] == "table" {
			tables = append(tables, o[1])
		}
	}
	for _, table := range tables {
		lines := tableRows(t, q, table)
		if table == "sqlite_sequence" {
			lines = slices.DeleteFunc(lines, func(l string) bool {
				name, _, _ := strings.Cut(l, "|")
				return skip(name) || (adopted && name == schemachain.LegacyTable)
			})
		}
		if adopted && table == schemachain.LegacyTable {
			lines = slices.DeleteFunc(lines, fenceRow)
		}
		fmt.Fprintf(&b, "== %s\n%s\n", table, strings.Join(lines, "\n"))
	}
	return b.String()
}

// schemaObjects is every sqlite_master row as type, name, table name, SQL.
func schemaObjects(t *testing.T, q *sql.DB) [][4]string {
	t.Helper()
	rows, err := q.QueryContext(t.Context(),
		`SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out [][4]string
	for rows.Next() {
		var o [4]string
		if err := rows.Scan(&o[0], &o[1], &o[2], &o[3]); err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func tableRows(t *testing.T, q *sql.DB, table string) []string {
	t.Helper()
	rows, err := q.QueryContext(t.Context(), `SELECT * FROM "`+table+`"`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = fmt.Sprintf("%v", v)
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func applied(t *testing.T, db *sqlite.DB, ns schemachain.Namespace) []int64 {
	t.Helper()
	c, err := schemachain.New(db.Writer(), ns)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Applied(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// 🔴 Adoption is a stamp, not a migration: afterwards both chains read as
// fully applied, and every object and every row the database held before is
// exactly as it was — the legacy chain's rows and the media tables included.
// Only the two version tables and the legacy table's two fence rows are new:
// the fence, which makes the legacy migrator refuse the database, and the
// worker fence, which makes a legacy worker's wait refuse it.
func TestAdoptStampsTheBaselinesWithoutDDL(t *testing.T) {
	db := seededLegacy(t)
	before := state(t, db, true)
	beforeGoose := tableRows(t, db.Reader(), schemachain.LegacyTable)

	outcome, err := baseline.Adopt(t.Context(), db)
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if outcome != baseline.Adopted {
		t.Fatalf("Adopt = %v, want adopted", outcome)
	}

	if after := state(t, db, true); after != before {
		t.Errorf("adoption changed something besides the version tables:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	afterGoose := tableRows(t, db.Reader(), schemachain.LegacyTable)
	added := slices.DeleteFunc(slices.Clone(afterGoose), func(l string) bool { return slices.Contains(beforeGoose, l) })
	var addedKinds []string
	for _, l := range added {
		fields := strings.Split(l, "|")
		addedKinds = append(addedKinds, fields[1]+"/"+fields[2])
	}
	slices.Sort(addedKinds)
	wantKinds := []string{fmt.Sprint(baseline.FenceVersion) + "/1", fmt.Sprint(baseline.WorkerFenceVersion) + "/0"}
	slices.Sort(wantKinds)
	if len(afterGoose) != len(beforeGoose)+2 || !slices.Equal(addedKinds, wantKinds) {
		t.Errorf("%s: want the legacy rows unchanged plus the fence and the worker fence; before %d rows, after %d, new %q",
			schemachain.LegacyTable, len(beforeGoose), len(afterGoose), added)
	}
	if got := applied(t, db, baseline.Fabric()); !slices.Equal(got, []int64{1, 2}) {
		t.Errorf("fabric applied %v, want [1 2]", got)
	}
	if got := applied(t, db, baseline.Personal()); !slices.Equal(got, []int64{1}) {
		t.Errorf("personal applied %v, want [1]", got)
	}
	for _, ns := range []schemachain.Namespace{baseline.Fabric(), baseline.Personal()} {
		c, err := schemachain.New(db.Writer(), ns)
		if err != nil {
			t.Fatal(err)
		}
		ran, err := c.Up(t.Context())
		if err != nil || len(ran) > 0 {
			t.Errorf("%s: Up after adoption ran %v, err %v; want nothing", ns.Table, ran, err)
		}
	}
	if got := fingerprint(t, db, baseline.OwnedTables()); got != ownedFingerprint {
		t.Errorf("adopted owned fingerprint %s, want a fresh database's %s", got, ownedFingerprint)
	}

	// A legacy worker's wait — every legacy binary's, unchanged — finds a
	// migration it embeds missing, so it refuses rather than starting.
	if missing, err := sqlite.UnappliedMigrations(t.Context(), db); err != nil ||
		!slices.Equal(missing, []int64{baseline.WorkerFenceVersion}) {
		t.Errorf("legacy chain unapplied after adoption: %v, %v; want [%d]", missing, err, baseline.WorkerFenceVersion)
	}
	// The legacy migrator refuses the adopted database as newer than itself,
	// and writes nothing.
	if err := sqlite.Migrate(t.Context(), db); !errors.Is(err, sqlite.ErrSchemaNewerThanBinary) {
		t.Fatalf("sqlite.Migrate after adoption = %v, want ErrSchemaNewerThanBinary", err)
	}
	if got := tableRows(t, db.Reader(), schemachain.LegacyTable); !slices.Equal(got, afterGoose) {
		t.Errorf("the refused sqlite.Migrate wrote to %s", schemachain.LegacyTable)
	}
	// A legacy backup of it reports the fence as its schema version, so a
	// legacy recovery refuses it in its dry run.
	if v, err := sqlite.AppliedSchemaVersion(t.Context(), db); err != nil || v != baseline.FenceVersion {
		t.Errorf("AppliedSchemaVersion after adoption = %d, %v; want the fence %d", v, err, baseline.FenceVersion)
	}
}

func versionTable(t *testing.T, db *sqlite.DB, name string, versions ...int64) {
	t.Helper()
	mustExec(t, db.Writer(), `CREATE TABLE `+name+` (
		id INTEGER PRIMARY KEY AUTOINCREMENT, version_id INTEGER NOT NULL,
		is_applied INTEGER NOT NULL, tstamp TIMESTAMP DEFAULT (datetime('now')))`)
	for _, v := range append([]int64{0}, versions...) {
		mustExec(t, db.Writer(), `INSERT INTO `+name+` (version_id, is_applied) VALUES (?, 1)`, v)
	}
}

// 🔴 Every precondition refuses on its own, before anything is written: the
// database afterwards is byte for byte the one Adopt was handed.
func TestAdoptRefusesWithoutWriting(t *testing.T) {
	cases := map[string]func(t *testing.T) *sqlite.DB{
		"no legacy chain": func(t *testing.T) *sqlite.DB { return openEmpty(t) },
		"a legacy version missing": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `DELETE FROM goose_db_version WHERE version_id = 70`)
			return db
		},
		"a legacy version the head does not have": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			// Keep this beyond the reviewed private cover migration.
			mustExec(t, db.Writer(), `INSERT INTO goose_db_version (version_id, is_applied) VALUES (84, 1)`)
			return db
		},
		"a legacy version rolled back": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `INSERT INTO goose_db_version (version_id, is_applied) VALUES (70, 0)`)
			return db
		},
		"an extra index on an owned table": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `CREATE INDEX blobs_by_size ON blobs (size)`)
			return db
		},
		"an added column on an owned table": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `ALTER TABLE blobs ADD COLUMN note TEXT`)
			return db
		},
		"00070's rebuild left behind": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `CREATE TABLE durability_evidence_new (blob_hash TEXT)`)
			return db
		},
		"a media table dropped": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `DROP TABLE cover_extractions`)
			return db
		},
		"auto_vacuum off": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `PRAGMA auto_vacuum = NONE`)
			mustExec(t, db.Writer(), `VACUUM`)
			return db
		},
		"a foreign key violation": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			conn, err := db.Writer().Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			for _, q := range []string{
				`PRAGMA foreign_keys = OFF`,
				`INSERT INTO api_tokens (id, principal_id, name, token_hash, created_at) VALUES ('t2', 'nobody', 'x', 'h', '` + stamp + `')`,
				`PRAGMA foreign_keys = ON`,
			} {
				if _, err := conn.ExecContext(t.Context(), q); err != nil {
					t.Fatal(err)
				}
			}
			return db
		},
		"only the fabric version table": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			versionTable(t, db, baseline.FabricVersionTable, 1, 2)
			return db
		},
		"version tables holding something else": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			versionTable(t, db, baseline.FabricVersionTable, 1)
			versionTable(t, db, baseline.PersonalVersionTable, 1)
			return db
		},
		"a non-version table under a chain's name": func(t *testing.T) *sqlite.DB {
			db := seededLegacy(t)
			mustExec(t, db.Writer(), `CREATE TABLE personal_schema_version (note TEXT)`)
			return db
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			db := setup(t)
			before := state(t, db, false)
			outcome, err := baseline.Adopt(t.Context(), db)
			if !errors.Is(err, baseline.ErrNotAdoptable) {
				t.Fatalf("Adopt = %v, %v; want ErrNotAdoptable", outcome, err)
			}
			if after := state(t, db, false); after != before {
				t.Errorf("a refused adoption changed the database:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// A refusal over schema drift says whether the owned tables drifted, which is
// what an operator needs to know first.
func TestARefusalOverDriftReportsTheOwnedFingerprint(t *testing.T) {
	db := seededLegacy(t)
	mustExec(t, db.Writer(), `DROP TABLE cover_extractions`)
	_, err := baseline.Adopt(t.Context(), db)
	if err == nil || !strings.Contains(err.Error(), "owned tables "+ownedFingerprint) {
		t.Errorf("Adopt = %v; want the refusal to report the owned fingerprint, unchanged", err)
	}
}

// Adopting twice is harmless: the second call recognises its own work and
// writes nothing.
func TestAdoptIsIdempotent(t *testing.T) {
	db := seededLegacy(t)
	if _, err := baseline.Adopt(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	before := state(t, db, false)
	outcome, err := baseline.Adopt(t.Context(), db)
	if err != nil {
		t.Fatalf("second Adopt: %v", err)
	}
	if outcome != baseline.AlreadyAdopted {
		t.Errorf("second Adopt = %v, want already adopted", outcome)
	}
	if after := state(t, db, false); after != before {
		t.Error("a second Adopt changed the database")
	}
}

// 🔴 The stamp is one transaction: a failure after the fabric chain is
// stamped and before the personal chain is leaves neither, and the next
// attempt adopts cleanly. So does a cancelled context.
func TestAFailedAdoptionLeavesNothingBehind(t *testing.T) {
	db := seededLegacy(t)
	before := state(t, db, false)

	boom := errors.New("injected failure between the stamps")
	restore := baseline.SetAfterFabricStamp(func(*sql.Tx) error { return boom })
	_, err := baseline.Adopt(t.Context(), db)
	restore()
	if !errors.Is(err, boom) {
		t.Fatalf("Adopt = %v, want the injected failure", err)
	}
	if after := state(t, db, false); after != before {
		t.Errorf("a failed adoption left something behind:\n%s", after)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := baseline.Adopt(cancelled, db); err == nil {
		t.Fatal("Adopt with a cancelled context succeeded")
	}
	if after := state(t, db, false); after != before {
		t.Error("a cancelled adoption left something behind")
	}

	if outcome, err := baseline.Adopt(t.Context(), db); err != nil || outcome != baseline.Adopted {
		t.Fatalf("Adopt after the failures = %v, %v", outcome, err)
	}
}

// Adoptions racing each other and the legacy migrator stamp once: one call
// adopts, the rest find it done, and each version table holds one row per
// version. The legacy migrator either ran first, with nothing to do, or ran
// after the adoption and was refused by its fence.
func TestConcurrentAdoptionsStampOnce(t *testing.T) {
	db := seededLegacy(t)
	const n = 8
	outcomes := make([]baseline.Outcome, n)
	errs := make([]error, n+1)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { outcomes[i], errs[i] = baseline.Adopt(t.Context(), db) })
	}
	wg.Go(func() { errs[n] = sqlite.Migrate(t.Context(), db) })
	wg.Wait()

	for i, err := range errs[:n] {
		if err != nil {
			t.Fatalf("adoption %d: %v", i, err)
		}
	}
	if err := errs[n]; err != nil && !errors.Is(err, sqlite.ErrSchemaNewerThanBinary) {
		t.Fatalf("the racing legacy migrator: %v, want success or the fence's refusal", err)
	}
	adopted := 0
	for _, o := range outcomes {
		if o == baseline.Adopted {
			adopted++
		}
	}
	if adopted != 1 {
		t.Errorf("%d calls adopted, want exactly 1 (outcomes %v)", adopted, outcomes)
	}
	for table, want := range map[string]int{baseline.FabricVersionTable: 3, baseline.PersonalVersionTable: 2} {
		var got int
		if err := db.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM `+table).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s holds %d rows, want %d (version 0 and the baseline)", table, got, want)
		}
	}
}

// The pinned adoptable set is the legacy chain this binary embeds today. A
// legacy migration added later fails this, and whoever adds it decides what
// adoption does with a database that has applied it.
func TestTheAdoptableSetIsTheEmbeddedLegacyChain(t *testing.T) {
	db := testdb.Migrated(t)
	var versions []int64
	for _, line := range tableRows(t, db.Reader(), schemachain.LegacyTable) {
		fields := strings.Split(line, "|")
		var v int64
		if _, err := fmt.Sscan(fields[1], &v); err != nil {
			t.Fatalf("parsing %q: %v", line, err)
		}
		if v != 0 && fields[2] == "1" {
			versions = append(versions, v)
		}
	}
	slices.Sort(versions)
	if !slices.Equal(versions, baseline.LegacyAdoptable) {
		t.Errorf("a freshly migrated legacy database applies %v\nLegacyAdoptable is %v", versions, baseline.LegacyAdoptable)
	}
	// Through private covers at 83, less the four deliberate gaps.
	if len(baseline.LegacyAdoptable) != 79 {
		t.Errorf("LegacyAdoptable has %d versions, want 79", len(baseline.LegacyAdoptable))
	}
}
