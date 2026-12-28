package schemaset_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

func exec(t *testing.T, db *sqlite.DB, q string) {
	t.Helper()
	if _, err := db.Writer().ExecContext(t.Context(), q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func tables(t *testing.T, db *sqlite.DB) []string {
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
	return out
}

// requireSplit checks a database Split has prepared: both chains complete,
// the owned schema exactly the baselines', fenced, reporting the fabric
// chain, refused by the legacy migrator, and unchanged by a second Prepare.
func requireSplit(t *testing.T, db *sqlite.DB) {
	t.Helper()
	ctx := t.Context()
	set := schemaset.Split{}
	if missing, err := set.Unapplied(ctx, db); err != nil || len(missing) != 0 {
		t.Fatalf("unapplied after Prepare: %v, %v", missing, err)
	}
	if owned, err := baseline.Fingerprint(ctx, db.Reader(), baseline.OwnedTables()); err != nil || owned != baseline.OwnedFingerprint {
		t.Errorf("owned fingerprint %s, %v; want the baselines' %s", owned, err, baseline.OwnedFingerprint)
	}
	if fenced, err := baseline.Fenced(ctx, db.Reader()); err != nil || !fenced {
		t.Errorf("fenced = %v, %v", fenced, err)
	}
	known, err := set.Known()
	if err != nil {
		t.Fatal(err)
	}
	if v, err := set.Version(ctx, db); err != nil || v != known || known != 2 {
		t.Errorf("Version = %d, %v; Known = %d; want both the fabric chain's 2", v, err, known)
	}
	if err := sqlite.Migrate(ctx, db); !errors.Is(err, sqlite.ErrSchemaNewerThanBinary) {
		t.Errorf("the legacy migrator on a split database: %v, want ErrSchemaNewerThanBinary", err)
	}
	// A legacy worker's wait finds migrations it embeds missing, so it refuses.
	if missing, err := (schemaset.Legacy{}).Unapplied(ctx, db); err != nil || len(missing) == 0 {
		t.Errorf("a legacy worker's wait on a split database: unapplied %v, %v; want some", missing, err)
	}
	before := tables(t, db)
	if err := set.Prepare(ctx, db); err != nil {
		t.Fatalf("a second Prepare: %v", err)
	}
	if after := tables(t, db); !slices.Equal(after, before) {
		t.Errorf("a second Prepare changed the tables: %v -> %v", before, after)
	}
}

// An empty database is built by the baselines and fenced.
func TestSplitBuildsAFreshDatabase(t *testing.T) {
	db := open(t)
	if err := (schemaset.Split{}).Prepare(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	requireSplit(t, db)
}

// A legacy database at the adoptable head is adopted, not migrated.
func TestSplitAdoptsTheLegacyHead(t *testing.T) {
	db := testdb.Migrated(t)
	if err := (schemaset.Split{}).Prepare(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	requireSplit(t, db)
}

// Build the release schema with its original migrations. Only heyarr runs
// the missing media migrations. Mnemosyne stamps its chains on the unchanged schema.
func TestPrepareFromLegacy81(t *testing.T) { checkLegacyUpgrade(t, 81) }
func TestPrepareFromLegacy82(t *testing.T) { checkLegacyUpgrade(t, 82) }

func checkLegacyUpgrade(t *testing.T, from int64) {
	t.Helper()
	for name, personal := range map[string]bool{"heyarr": false, "mnemosyne": true} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := open(t)
			// SchemaVersion configures goose with the embedded legacy chain.
			if _, err := sqlite.SchemaVersion(ctx, db); err != nil {
				t.Fatal(err)
			}
			if err := goose.UpToContext(ctx, db.Writer(), "migrations", from); err != nil {
				t.Fatal(err)
			}
			if v, err := sqlite.SchemaVersion(ctx, db); err != nil || v != from {
				t.Fatalf("starting version %d, %v", v, err)
			}
			exec(t, db, `INSERT INTO jobs (id, type, run_after, created_at, updated_at)
				VALUES ('j1', 'replicate_blob', '0', '0', '0')`)
			set := schemaset.For(personal)
			if err := set.Admit(ctx, db.Reader(), from); err != nil {
				t.Fatal(err)
			}
			if err := set.Prepare(ctx, db); err != nil {
				t.Fatal(err)
			}
			changes := func() [2]int64 {
				t.Helper()
				var counts [2]int64
				if err := db.Writer().QueryRowContext(ctx, `SELECT total_changes(), schema_version FROM pragma_schema_version`).Scan(&counts[0], &counts[1]); err != nil {
					t.Fatal(err)
				}
				return counts
			}
			before := changes()
			if err := set.Prepare(ctx, db); err != nil {
				t.Fatal(err)
			}
			if after := changes(); after != before {
				t.Errorf("Prepare changed total_changes or schema_version on replay: %v -> %v", before, after)
			}
			if personal {
				requireSplit(t, db)
				missing, err := sqlite.UnappliedMigrations(ctx, db)
				if err != nil || !slices.Contains(missing, int64(81)) {
					t.Fatalf("legacy worker fence missing from %v, %v", missing, err)
				}
			} else if v, err := set.Version(ctx, db); err != nil || v != 83 {
				t.Fatalf("upgraded version %d, %v", v, err)
			}
			got := tables(t, db)
			for _, table := range []string{"music_album_candidates", "music_album_overrides", "music_album_backfill"} {
				if present := slices.Contains(got, table); present != (!personal || from == 82) {
					t.Errorf("%s present = %v, want %v", table, present, !personal || from == 82)
				}
			}
			if slices.Contains(got, "music_album_private_covers") == personal {
				t.Fatal("only the media chain should add private covers")
			}
			var kind string
			if err := db.Reader().QueryRowContext(ctx, `SELECT type FROM jobs WHERE id='j1'`).Scan(&kind); err != nil || kind != "replicate_blob" {
				t.Fatalf("existing job type %q, %v", kind, err)
			}
		})
	}
}

// A fresh build interrupted after its fence — the fence comes first — is
// finished, and in the meantime a legacy controller refuses it.
func TestSplitFinishesAFreshBuildInterruptedAfterTheFence(t *testing.T) {
	ctx := t.Context()
	db := open(t)
	if err := baseline.Fence(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.Migrate(ctx, db); !errors.Is(err, sqlite.ErrSchemaNewerThanBinary) {
		t.Fatalf("a legacy migrator on the half-built database: %v, want ErrSchemaNewerThanBinary", err)
	}
	if err := (schemaset.Split{}).Prepare(ctx, db); err != nil {
		t.Fatal(err)
	}
	requireSplit(t, db)
}

// What Split will not take, it refuses before writing anything.
func TestSplitRefusesWhatItCannotTake(t *testing.T) {
	for name, tc := range map[string]struct {
		build func(t *testing.T) *sqlite.DB
		want  error
	}{
		"a legacy database short of the head": {func(t *testing.T) *sqlite.DB {
			db := testdb.Migrated(t)
			exec(t, db, `DELETE FROM goose_db_version WHERE version_id = 82`)
			return db
		}, baseline.ErrNotAdoptable},
		"a database holding tables of its own": {func(t *testing.T) *sqlite.DB {
			db := open(t)
			exec(t, db, `CREATE TABLE stranger (id INTEGER)`)
			return db
		}, baseline.ErrNotFresh},
		"a legacy database fenced without the chains": {func(t *testing.T) *sqlite.DB {
			db := testdb.Migrated(t)
			if err := baseline.Fence(t.Context(), db); err != nil {
				t.Fatal(err)
			}
			return db
		}, schemaset.ErrUnrecognised},
		// No real database was ever adopted before the fence existed, and a
		// split build fences first, so an unfenced database on the chains has
		// an explanation Split cannot check.
		"on the chains but unfenced (adopted, fence removed)": {func(t *testing.T) *sqlite.DB {
			db := testdb.Migrated(t)
			if _, err := baseline.Adopt(t.Context(), db); err != nil {
				t.Fatal(err)
			}
			exec(t, db, `DELETE FROM goose_db_version WHERE version_id = 1000000`)
			return db
		}, schemaset.ErrUnrecognised},
		"on the chains with no legacy table (built without the fence)": {func(t *testing.T) *sqlite.DB {
			db := open(t)
			if err := baseline.Fresh(t.Context(), db.Writer()); err != nil {
				t.Fatal(err)
			}
			return db
		}, schemaset.ErrUnrecognised},
	} {
		t.Run(name, func(t *testing.T) {
			db := tc.build(t)
			before := tables(t, db)
			err := (schemaset.Split{}).Prepare(t.Context(), db)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Prepare = %v, want %v", err, tc.want)
			}
			if after := tables(t, db); !slices.Equal(after, before) {
				t.Errorf("a refused Prepare changed the tables: %v -> %v", before, after)
			}
		})
	}
}

// A chain a newer binary moved past what this one embeds is refused as newer,
// with the legacy refusal's sentinel, and nothing is applied.
func TestSplitRefusesANewerChain(t *testing.T) {
	ctx := t.Context()
	db := open(t)
	set := schemaset.Split{}
	if err := set.Prepare(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO `+baseline.PersonalVersionTable+` (version_id, is_applied) VALUES (9, 1)`)
	if err := set.Prepare(ctx, db); !errors.Is(err, sqlite.ErrSchemaNewerThanBinary) {
		t.Errorf("Prepare on a newer personal chain = %v, want ErrSchemaNewerThanBinary", err)
	}
}

// Unapplied only reads: on an empty database it lists the fabric chain and
// then the personal chain, and creates nothing.
func TestSplitUnappliedOnlyReads(t *testing.T) {
	db := open(t)
	got, err := (schemaset.Split{}).Unapplied(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	want := []schemaset.Migration{
		{Chain: schemaset.FabricChain, Version: 1},
		{Chain: schemaset.FabricChain, Version: 2},
		{Chain: schemaset.PersonalChain, Version: 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Unapplied = %v, want %v", got, want)
	}
	if ts := tables(t, db); len(ts) != 0 {
		t.Errorf("Unapplied created %v", ts)
	}
}

// Chains reports both chains of a split database, fully applied; the legacy
// chain reports none.
func TestChainsReportTheSplitChains(t *testing.T) {
	ctx := t.Context()
	db := open(t)
	set := schemaset.Split{}
	if err := set.Prepare(ctx, db); err != nil {
		t.Fatal(err)
	}
	got, err := set.Chains(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != schemaset.FabricChain || got[1].Name != schemaset.PersonalChain ||
		got[0].Applied != 2 || got[0].Known != 2 || got[1].Applied != 1 || got[1].Known != 1 ||
		len(got[0].Unapplied)+len(got[1].Unapplied) != 0 {
		t.Errorf("Chains = %+v", got)
	}
	if legacy, err := (schemaset.Legacy{}).Chains(ctx, db); err != nil || legacy != nil {
		t.Errorf("the legacy chain reported chains %+v, %v", legacy, err)
	}
}

// Each set names itself for logs and errors.
func TestEachSetNamesItself(t *testing.T) {
	for want, set := range map[string]schemaset.Set{"legacy": schemaset.Legacy{}, "split": schemaset.Split{}} {
		if got := set.Name(); got != want {
			t.Errorf("%T.Name() = %q, want %q", set, got, want)
		}
	}
}

// A legacy database that still holds a media row is refused before adoption,
// untouched: no chains, no fence. Adopting it would commit it to NoMedia,
// whose ledger refuses it, and fence it against the binary that can still
// use it.
func TestSplitRefusesALegacyDatabaseWithMediaRows(t *testing.T) {
	ctx := t.Context()
	db := testdb.Migrated(t)
	const ts = "2026-08-01T00:00:00Z"
	const blob = "blake3:0000000000000000000000000000000000000000000000000000000000000001"
	for _, q := range []string{
		`INSERT INTO blobs (hash, size, first_seen_at) VALUES ('` + blob + `', 1, '` + ts + `')`,
		`INSERT INTO libraries (id, name, content_type, created_at) VALUES ('lib-a', 'Films', 'movie', '` + ts + `')`,
		`INSERT INTO works (id, content_type, work_key, title, sort_title, created_at, updated_at)
			VALUES ('work-a', 'movie', 'movie:a', 'A', 'a', '` + ts + `', '` + ts + `')`,
		`INSERT INTO editions (id, work_id, edition_key, created_at) VALUES ('edition-a', 'work-a', '', '` + ts + `')`,
		`INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash, source_path,
				role, filename, identification_source, created_at, updated_at)
			VALUES ('asset-a', 'edition-a', 'lib-a', 'managed', '` + blob + `', '/srv/a.mkv', 'primary', 'a.mkv', 'seeded', '` + ts + `', '` + ts + `')`,
	} {
		exec(t, db, q)
	}
	before := tables(t, db)
	if err := (schemaset.Split{}).Prepare(ctx, db); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Fatalf("Prepare on a legacy database with an asset = %v, want ErrMediaRowsPresent", err)
	}
	if after := tables(t, db); !slices.Equal(after, before) {
		t.Errorf("the refused Prepare changed the tables: %v -> %v", before, after)
	}
	if fenced, err := baseline.Fenced(ctx, db.Reader()); err != nil || fenced {
		t.Errorf("the refused Prepare fenced the database: %v, %v", fenced, err)
	}
}
