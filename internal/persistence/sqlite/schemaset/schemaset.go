// Package schemaset is the schema one binary runs on its control database,
// chosen in one place (#975, ADR-0131).
//
// Every role and one-shot command that migrates, reports or waits for the
// schema asks its Set rather than calling the legacy migrator directly, so the
// day Mnemosyne moves from the legacy chain to its fabric and personal chains
// is one switch here, not a sweep of the controller, the worker, the CLI and
// recovery. Until then every Set is Legacy and behaves exactly as the
// sqlite.Migrate family it wraps.
package schemaset

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
)

// LegacyChain names the legacy goose chain in a Migration.
const LegacyChain = "legacy"

// Set is the schema one binary runs.
type Set interface {
	// Name says which set this is, for logs and errors.
	Name() string
	// Prepare brings the database to this binary's schema. It refuses a
	// database newer than this binary (sqlite.ErrSchemaNewerThanBinary): an
	// older binary writing against a newer schema corrupts it silently (§49).
	// Only roles that own the schema call it (§7, ADR-0003).
	Prepare(ctx context.Context, db *sqlite.DB) error
	// Version is the scalar schema version a node reports and logs.
	Version(ctx context.Context, db *sqlite.DB) (int64, error)
	// Known is the scalar version this binary expects, the other side of the
	// drift check (#150).
	Known() (int64, error)
	// Unapplied is every migration this binary embeds that the database has
	// not applied, in order. It only reads, on the reader pool, so a role that
	// does not own the schema can ask while the controller migrates.
	Unapplied(ctx context.Context, db *sqlite.DB) ([]Migration, error)
	// Admit decides, before a recovery installs anything, whether a verified
	// backup is one this set can prepare. snapshot is the backup's read-only
	// database and manifestVersion its manifest's scalar. A backup newer than
	// this binary wraps sqlite.ErrSchemaNewerThanBinary.
	Admit(ctx context.Context, snapshot *sql.DB, manifestVersion int64) error
	// Chains is each chain's state, for a node's system report, or nil for a
	// set that reports only the scalar Version (the legacy chain).
	Chains(ctx context.Context, db *sqlite.DB) ([]Chain, error)
	// Media is the media definition the shared ledger runs with on this
	// schema: the legacy chain's media tables, or none on the split chains.
	Media() corestore.Media
}

// Chain is one chain's state in a database: its highest applied and highest
// embedded migration, and what it has not applied.
type Chain struct {
	Name      string
	Applied   int64
	Known     int64
	Unapplied []int64
}

// Migration names one migration of one chain.
type Migration struct {
	Chain   string
	Version int64
}

// String is the migration as an operator reads it: the legacy chain's bare
// five-digit number, which is how its files are named, or chain/number.
func (m Migration) String() string {
	if m.Chain == LegacyChain {
		return fmt.Sprintf("%05d", m.Version)
	}
	return fmt.Sprintf("%s/%05d", m.Chain, m.Version)
}

// personalSet is the set the personal profile (Mnemosyne) runs: its own
// fabric and personal chains (#975, ADR-0131).
var personalSet Set = Split{}

// For returns the set a binary runs: personal for Mnemosyne's profile, and
// the legacy chain for heyarr's, which stays on it for all of #975.
func For(personal bool) Set {
	if personal {
		return personalSet
	}
	return Legacy{}
}

// Legacy is the single goose chain both binaries have always run
// (goose_db_version, 00001 onwards).
type Legacy struct{}

var _ Set = Legacy{}

// Name implements Set.
func (Legacy) Name() string { return LegacyChain }

// Prepare implements Set with sqlite.Migrate.
func (Legacy) Prepare(ctx context.Context, db *sqlite.DB) error { return sqlite.Migrate(ctx, db) }

// Version implements Set with sqlite.SchemaVersion: the highest applied
// migration, which a gap-filler applied late does not lower.
func (Legacy) Version(ctx context.Context, db *sqlite.DB) (int64, error) {
	return sqlite.SchemaVersion(ctx, db)
}

// Known implements Set with sqlite.KnownSchemaVersion.
func (Legacy) Known() (int64, error) { return sqlite.KnownSchemaVersion() }

// Admit implements Set exactly as recovery always has: the manifest's version
// against the highest migration this binary embeds.
func (l Legacy) Admit(_ context.Context, _ *sql.DB, manifestVersion int64) error {
	known, err := l.Known()
	if err != nil {
		return err
	}
	if manifestVersion > known {
		return fmt.Errorf("%w: backup is at %d, this binary knows up to %d",
			sqlite.ErrSchemaNewerThanBinary, manifestVersion, known)
	}
	return nil
}

// Media implements Set: the legacy chain builds the media tables, so the
// ledger answers from them (corestore.MediaTables).
func (Legacy) Media() corestore.Media { return corestore.MediaTables{} }

// Chains implements Set: the legacy chain reports only its scalar.
func (Legacy) Chains(context.Context, *sqlite.DB) ([]Chain, error) { return nil, nil }

// Unapplied implements Set with sqlite.UnappliedMigrations.
func (Legacy) Unapplied(ctx context.Context, db *sqlite.DB) ([]Migration, error) {
	versions, err := sqlite.UnappliedMigrations(ctx, db)
	if err != nil {
		return nil, err
	}
	out := make([]Migration, len(versions))
	for i, v := range versions {
		out[i] = Migration{Chain: LegacyChain, Version: v}
	}
	return out, nil
}
