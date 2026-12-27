package baseline

import (
	"context"
	"database/sql"
	"fmt"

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

// WorkerFenceVersion is the legacy version an adopted database records as
// rolled back, beside the fence. A legacy worker never migrates: it waits
// until every legacy migration it embeds is applied (sqlite.UnappliedMigrations),
// and an adopted database has applied them all, so the fence alone would let
// it start. With this one recorded as rolled back — the latest row for a
// version wins — that wait reports it missing and the worker refuses, as it
// already does on a fresh split database. The readers a legacy controller and
// a backup use skip rows that are not applied, so they still read the fence.
// Keep this at the baseline cut. Workers built at 81 do not know 82.
const WorkerFenceVersion int64 = 81

// Fenced reports whether the legacy chain's table records FenceVersion as
// applied. A database with no such table is not fenced.
func Fenced(ctx context.Context, q Querier) (bool, error) {
	exists, err := hasTable(ctx, q, schemachain.LegacyTable)
	if err != nil || !exists {
		return false, err
	}
	var fenced bool
	if err := q.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = ? AND is_applied = 1)`,
		FenceVersion).Scan(&fenced); err != nil {
		return false, fmt.Errorf("baseline: reading the fence: %w", err)
	}
	return fenced, nil
}

// OnlyFenced reports whether the legacy chain's table holds the fence and
// nothing else (goose's version-0 marker aside): a database a fresh split
// build fenced before building, and nothing legacy has touched since.
func OnlyFenced(ctx context.Context, q Querier) (bool, error) {
	fenced, err := Fenced(ctx, q)
	if err != nil || !fenced {
		return false, err
	}
	var others int
	if err := q.QueryRowContext(ctx,
		`SELECT count(*) FROM goose_db_version WHERE version_id NOT IN (0, ?)`, FenceVersion).Scan(&others); err != nil {
		return false, fmt.Errorf("baseline: reading the legacy table: %w", err)
	}
	return others == 0, nil
}

func hasTable(ctx context.Context, q Querier, name string) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		return false, fmt.Errorf("baseline: looking for %s: %w", name, err)
	}
	return n > 0, nil
}

// Fence records FenceVersion in the legacy chain's table, creating the table
// in goose's shape first on a database that never had one (a fresh fabric and
// personal database, fenced before it is built). It is idempotent, and it
// writes nothing else.
func Fence(ctx context.Context, db *sqlite.DB) error {
	return db.InTx(ctx, func(tx *sql.Tx) error { return fence(ctx, tx) })
}

// fence is Fence inside the caller's transaction.
func fence(ctx context.Context, tx *sql.Tx) error {
	store, err := database.NewStore(database.DialectSQLite3, schemachain.LegacyTable)
	if err != nil {
		return fmt.Errorf("baseline: fence: %w", err)
	}
	exists, err := hasTable(ctx, tx, schemachain.LegacyTable)
	if err != nil {
		return err
	}
	if !exists {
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

// fenceWorkers records WorkerFenceVersion as rolled back, after the fence, in
// an adoption's transaction.
func fenceWorkers(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 0)`, WorkerFenceVersion); err != nil {
		return fmt.Errorf("baseline: fence: recording version %d as rolled back: %w", WorkerFenceVersion, err)
	}
	return nil
}
