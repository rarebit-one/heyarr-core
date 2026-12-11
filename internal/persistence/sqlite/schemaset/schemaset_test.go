package schemaset_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
)

func open(t *testing.T) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "heyarr.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Mnemosyne runs its own fabric and personal chains; heyarr stays on the
// legacy chain for all of #975 (ADR-0131).
func TestEachProfileRunsItsSchema(t *testing.T) {
	if got := schemaset.For(true); got != (schemaset.Split{}) {
		t.Errorf("For(personal) = %T, want Split", got)
	}
	if got := schemaset.For(false); got != (schemaset.Legacy{}) {
		t.Errorf("For(media) = %T, want Legacy", got)
	}
	if _, ok := schemaset.For(true).Media().(corestore.NoMedia); !ok {
		t.Errorf("Mnemosyne's ledger media = %T, want NoMedia", schemaset.For(true).Media())
	}
	if _, ok := schemaset.For(false).Media().(corestore.MediaTables); !ok {
		t.Errorf("heyarr's ledger media = %T, want MediaTables", schemaset.For(false).Media())
	}
}

// Legacy is the sqlite.Migrate family, unchanged: on an empty database every
// embedded migration is unapplied; Prepare applies them; then the version is
// the known one and nothing is unapplied.
func TestLegacyIsTheLegacyMigrator(t *testing.T) {
	ctx := t.Context()
	db := open(t)
	set := schemaset.Legacy{}

	before, err := set.Unapplied(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	want, err := sqlite.UnappliedMigrations(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != len(want) || len(before) == 0 {
		t.Fatalf("unapplied on an empty database: %d, want %d (> 0)", len(before), len(want))
	}
	for i, m := range before {
		if m.Chain != schemaset.LegacyChain || m.Version != want[i] {
			t.Fatalf("unapplied[%d] = %+v, want legacy %d", i, m, want[i])
		}
	}

	if err := set.Prepare(ctx, db); err != nil {
		t.Fatal(err)
	}
	known, err := set.Known()
	if err != nil {
		t.Fatal(err)
	}
	if k, _ := sqlite.KnownSchemaVersion(); known != k {
		t.Errorf("Known = %d, sqlite.KnownSchemaVersion = %d", known, k)
	}
	if v, err := set.Version(ctx, db); err != nil || v != known {
		t.Errorf("Version after Prepare = %d, %v; want %d", v, err, known)
	}
	if after, err := set.Unapplied(ctx, db); err != nil || len(after) != 0 {
		t.Errorf("unapplied after Prepare = %v, %v", after, err)
	}
}

// Prepare keeps the migrator's downgrade refusal (§49).
func TestLegacyPrepareRefusesANewerDatabase(t *testing.T) {
	ctx := t.Context()
	db := open(t)
	set := schemaset.Legacy{}
	if err := set.Prepare(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES (999999, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := set.Prepare(ctx, db); !errors.Is(err, sqlite.ErrSchemaNewerThanBinary) {
		t.Errorf("Prepare on a newer database = %v, want ErrSchemaNewerThanBinary", err)
	}
}

func TestMigrationNamesItsChain(t *testing.T) {
	for _, tc := range []struct {
		m    schemaset.Migration
		want string
	}{
		{schemaset.Migration{Chain: schemaset.LegacyChain, Version: 42}, "00042"},
		{schemaset.Migration{Chain: "fabric", Version: 3}, "fabric/00003"},
	} {
		if got := tc.m.String(); got != tc.want {
			t.Errorf("%+v = %q, want %q", tc.m, got, tc.want)
		}
	}
}
