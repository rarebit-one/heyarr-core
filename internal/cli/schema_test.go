package cli

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The Mnemosyne binary's commands compare against the personal profile's
// schema, and heyarr's against the legacy chain (#975). Both are the legacy
// chain until the switch, so this pins the wiring, not the outcome.
func TestEachBinaryNamesItsProfile(t *testing.T) {
	if !Mnemosyne.Personal || Heyarr.Personal {
		t.Errorf("Mnemosyne.Personal = %v, Heyarr.Personal = %v; want true, false", Mnemosyne.Personal, Heyarr.Personal)
	}
	var seen Options
	NewRoot(Options{}, Mnemosyne, func(opts Options, _ *string) []*cobra.Command { seen = opts; return nil })
	if !seen.personal {
		t.Error("NewRoot did not hand the Mnemosyne binary's commands the personal profile")
	}
}

// A one-shot command never adopts a Mnemosyne database still on the legacy
// chain: adoption is one-way, and an operator runs `backup` to take the very
// snapshot that is the rollback (#975). It refuses, leaving the database as it
// was; a fresh database it builds; heyarr's legacy database it migrates.
func TestOneShotsNeverAdopt(t *testing.T) {
	ctx := t.Context()
	open := func(t *testing.T, path string) *sqlite.DB {
		t.Helper()
		db, err := sqlite.Open(ctx, sqlite.Options{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	personal := config.MnemosyneDefaults()

	legacy := open(t, testdb.MigratedPath(t))
	if err := prepareSchema(ctx, personal, legacy); !errors.Is(err, ErrNotAdopted) {
		t.Fatalf("a Mnemosyne one-shot on a legacy database = %v, want ErrNotAdopted", err)
	}
	if fenced, err := baseline.Fenced(ctx, legacy.Reader()); err != nil || fenced {
		t.Errorf("the refused one-shot fenced the database: %v, %v", fenced, err)
	}
	if unadopted, err := schemaset.Unadopted(ctx, legacy); err != nil || !unadopted {
		t.Errorf("the refused one-shot changed the database: unadopted %v, %v", unadopted, err)
	}

	fresh := open(t, filepath.Join(t.TempDir(), "mnemosyne.db"))
	if err := prepareSchema(ctx, personal, fresh); err != nil {
		t.Fatalf("a Mnemosyne one-shot on a fresh database: %v", err)
	}
	if missing, err := (schemaset.Split{}).Unapplied(ctx, fresh); err != nil || len(missing) != 0 {
		t.Errorf("the fresh database was not built: %v, %v", missing, err)
	}

	heyarr := open(t, filepath.Join(t.TempDir(), "heyarr.db"))
	if err := prepareSchema(ctx, config.Defaults(), heyarr); err != nil {
		t.Fatalf("a heyarr one-shot: %v", err)
	}
}
