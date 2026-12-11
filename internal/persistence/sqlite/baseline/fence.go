package baseline

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/pressly/goose/v3/database"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
)

// FenceVersion is the version a database on the fabric and personal chains
// records in the legacy chain's table, so that no binary built before those
// chains will open it (#975, ADR-0131).
//
// An adopted database keeps its legacy rows, so a legacy binary — a rollback,
// or a stray restore — would read it as fully migrated and write against
// whatever the fabric and personal chains have since made of it, the silent
// corruption sqlite.Migrate's downgrade guard exists to stop. The fence is
// far above any legacy migration number, so that guard, unchanged in every
// binary ever shipped, refuses instead: Migrate with ErrSchemaNewerThanBinary,
// and recovery's dry run because a backup's manifest reports it as the
// schema version. No legacy migration file will ever carry this number.
const FenceVersion int64 = 1_000_000

// Fenced reports whether the database records FenceVersion in the legacy
// chain's table. A database with no such table is not fenced.
func Fenced(ctx context.Context, q Querier) (bool, error) {
	applied, err := versionRows(ctx, q, schemachain.LegacyTable)
	if err != nil {
		return false, err
	}
	_, found := slices.BinarySearch(applied, FenceVersion)
	return found, nil
}

// Fence records FenceVersion in the legacy chain's table, creating the table
// in goose's shape first on a database that never had one (a fresh fabric and
// personal database). It is idempotent, and it writes nothing else.
func Fence(ctx context.Context, db *sqlite.DB) error {
	return db.InTx(ctx, func(tx *sql.Tx) error { return fence(ctx, tx) })
}

// fence is Fence inside the caller's transaction; adoption runs it in the
// one that stamps, so an adopted database is never unfenced.
func fence(ctx context.Context, tx *sql.Tx) error {
	store, err := database.NewStore(database.DialectSQLite3, schemachain.LegacyTable)
	if err != nil {
		return fmt.Errorf("baseline: fence: %w", err)
	}
	cols, err := columns(ctx, tx, schemachain.LegacyTable)
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		if err := store.CreateVersionTable(ctx, tx); err != nil {
			return fmt.Errorf("baseline: fence: creating %s: %w", schemachain.LegacyTable, err)
		}
		if err := store.Insert(ctx, tx, database.InsertRequest{Version: 0}); err != nil {
			return fmt.Errorf("baseline: fence: initialising %s: %w", schemachain.LegacyTable, err)
		}
	}
	fenced, err := Fenced(ctx, tx)
	if err != nil || fenced {
		return err
	}
	if err := store.Insert(ctx, tx, database.InsertRequest{Version: FenceVersion}); err != nil {
		return fmt.Errorf("baseline: fence: recording version %d in %s: %w",
			FenceVersion, schemachain.LegacyTable, err)
	}
	return nil
}
