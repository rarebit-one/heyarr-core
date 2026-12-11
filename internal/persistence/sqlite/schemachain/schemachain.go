// Package schemachain runs one named migration chain against a SQLite
// database: its own migrations, recorded in its own version table (#975).
//
// It exists so the fabric, personal and media schemas can later be owned by
// separate chains in one database without replaying the legacy chain that
// sqlite.Migrate records in goose_db_version. schemaset.Split runs the fabric
// and personal chains through it; nothing selects that set until Stage 2.
//
// Unlike sqlite.Migrate it holds no package-level state. Every Chain owns a
// goose.Provider built from the caller's fs.FS and table name, with goose's
// global Go-migration registry switched off, so two chains — or a chain and
// the legacy migrator — can run in one process without sharing a filesystem,
// a dialect or a table.
package schemachain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pressly/goose/v3"
)

// LegacyTable is the version table sqlite.Migrate records the legacy chain
// in. A chain may never use it: sharing it would make goose read the legacy
// chain's versions as this chain's.
const LegacyTable = "goose_db_version"

// tableName is what a chain's version table may be called. goose splices the
// name into its SQL unquoted, so it must be a plain identifier; and SQLite
// compares identifiers case-insensitively, so it is lower-case only — otherwise
// "GOOSE_DB_VERSION" would pass a comparison with LegacyTable and still name
// the legacy table.
var tableName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

var (
	// ErrInvalidNamespace is returned by New for a table name that is not a
	// plain lower-case identifier, is reserved, or names the legacy table.
	ErrInvalidNamespace = errors.New("schemachain: invalid namespace")

	// ErrNotAVersionTable is returned when the chain's table name is already
	// taken by a table that is not a goose version table.
	ErrNotAVersionTable = errors.New("schemachain: table exists and is not a version table")

	// ErrUnknownApplied is returned when the database has applied a version
	// this chain does not embed. Either a newer build migrated it — and an
	// older binary writing against a newer schema corrupts it silently (§49) —
	// or two chains are recording into one table. Neither is safe to migrate.
	ErrUnknownApplied = errors.New("schemachain: database has applied migrations this chain does not know")

	// ErrIncomplete is returned by Up when goose finished without error but
	// the chain's applied set still lacks a migration it embeds.
	ErrIncomplete = errors.New("schemachain: migrations remain unapplied")
)

// Namespace names one migration chain: the migrations it embeds and the table
// that records which of them a database has applied.
type Namespace struct {
	// Table is the chain's version table. It must be a lower-case identifier
	// and must not be LegacyTable or start with "sqlite_".
	Table string
	// FS holds the chain's migrations, NNNNN_name.sql at its root (use
	// fs.Sub for an embedded subdirectory). goose would also read a
	// numbered .go file as a Go migration, which a chain cannot register, so
	// the FS should carry SQL only.
	FS fs.FS
}

// Chain is one namespace bound to one database.
type Chain struct {
	db       *sql.DB
	table    string
	provider *goose.Provider
	known    []int64
}

// New binds ns to db. db must be a writer: goose creates the version table on
// the first Up. New itself reads nothing from the database.
func New(db *sql.DB, ns Namespace) (*Chain, error) {
	if db == nil {
		return nil, errors.New("schemachain: nil database")
	}
	if ns.FS == nil {
		return nil, fmt.Errorf("%w: no migration filesystem", ErrInvalidNamespace)
	}
	if !tableName.MatchString(ns.Table) {
		return nil, fmt.Errorf("%w: table %q is not a lower-case identifier", ErrInvalidNamespace, ns.Table)
	}
	if ns.Table == LegacyTable {
		return nil, fmt.Errorf("%w: %q is the legacy chain's table", ErrInvalidNamespace, ns.Table)
	}
	if strings.HasPrefix(ns.Table, "sqlite_") {
		return nil, fmt.Errorf("%w: names beginning sqlite_ are reserved by SQLite", ErrInvalidNamespace)
	}

	p, err := goose.NewProvider(goose.DialectSQLite3, db, ns.FS,
		goose.WithTableName(ns.Table),
		// The legacy chain's gap-filling policy (see sqlite.Migrate) mints
		// migrations below versions some database has already passed; a chain
		// that inherits the policy must apply them rather than refuse.
		goose.WithAllowOutofOrder(true),
		// goose's global Go-migration registry is package state shared by
		// every provider in the process. A chain is its FS and nothing else.
		goose.WithDisableGlobalRegistry(true),
		goose.WithLogger(goose.NopLogger()),
	)
	if err != nil {
		return nil, fmt.Errorf("schemachain: %s: %w", ns.Table, err)
	}
	var known []int64
	for _, s := range p.ListSources() {
		known = append(known, s.Version)
	}
	slices.Sort(known)
	return &Chain{db: db, table: ns.Table, provider: p, known: known}, nil
}

// Known is every migration the chain embeds, ascending.
func (c *Chain) Known() []int64 { return slices.Clone(c.known) }

// KnownVersions is every migration ns embeds, ascending, read from the
// NNNNN_name.sql filenames at the root of its FS without a database: what a
// binary reports it expects before it has opened one. It agrees with what New
// lists, which TestKnownVersionsAgreesWithTheProvider pins.
func KnownVersions(ns Namespace) ([]int64, error) {
	if ns.FS == nil {
		return nil, fmt.Errorf("%w: no migration filesystem", ErrInvalidNamespace)
	}
	entries, err := fs.ReadDir(ns.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("schemachain: %s: reading migrations: %w", ns.Table, err)
	}
	var known []int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		numeric, _, ok := strings.Cut(e.Name(), "_")
		if !ok {
			return nil, fmt.Errorf("schemachain: %s: migration %q does not start with a version", ns.Table, e.Name())
		}
		v, err := strconv.ParseInt(numeric, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("schemachain: %s: migration %q: %w", ns.Table, e.Name(), err)
		}
		known = append(known, v)
	}
	if len(known) == 0 {
		return nil, fmt.Errorf("schemachain: %s: no migrations are embedded", ns.Table)
	}
	slices.Sort(known)
	return known, nil
}

// Applied is the complete set of migrations the database has applied in this
// chain, ascending — never just the highest. Gap-fillers make the highest
// applied version a false witness: a database at 42 that has not applied a
// gap-filler 22 is missing a table no MAX can see.
//
// It only reads, and reports nothing for a database whose version table does
// not exist yet; asking goose would create it.
func (c *Chain) Applied(ctx context.Context) ([]int64, error) {
	exists, err := c.tableExists(ctx)
	if err != nil || !exists {
		return nil, err
	}
	// Oldest first, so the most recent row for a version wins. goose's
	// provider deletes a rolled-back version's row rather than recording
	// is_applied = 0, but the legacy migrator's rows taught us not to assume.
	rows, err := c.db.QueryContext(ctx,
		`SELECT version_id, is_applied FROM `+c.table+` ORDER BY id ASC`) //nolint:gosec // table name is validated in New
	if err != nil {
		return nil, fmt.Errorf("schemachain: %s: reading applied migrations: %w", c.table, err)
	}
	defer func() { _ = rows.Close() }()
	applied := make(map[int64]bool)
	for rows.Next() {
		var (
			version int64
			ok      bool
		)
		if err := rows.Scan(&version, &ok); err != nil {
			return nil, fmt.Errorf("schemachain: %s: reading applied migrations: %w", c.table, err)
		}
		applied[version] = ok
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("schemachain: %s: reading applied migrations: %w", c.table, err)
	}
	// Version 0 is goose's marker that the table was initialised, not a
	// migration.
	delete(applied, 0)
	var out []int64
	for _, v := range slices.Sorted(maps.Keys(applied)) {
		if applied[v] {
			out = append(out, v)
		}
	}
	return out, nil
}

// Unapplied is every migration the chain embeds that the database has not
// applied, ascending. Empty means the chain is fully in place.
func (c *Chain) Unapplied(ctx context.Context) ([]int64, error) {
	applied, err := c.Applied(ctx)
	if err != nil {
		return nil, err
	}
	var missing []int64
	for _, v := range c.known {
		if _, ok := slices.BinarySearch(applied, v); !ok {
			missing = append(missing, v)
		}
	}
	return missing, nil
}

// Up applies every unapplied migration in the chain, gap-fillers first, and
// returns the versions it applied, in the order it applied them.
//
// Each migration runs in its own transaction unless it is marked
// NO TRANSACTION. A failing transactional migration leaves nothing behind;
// the ones before it stay applied. A failing NO TRANSACTION migration keeps
// whatever statements ran before the failure and is not recorded — the same
// as the legacy chain, and why such migrations must be idempotent.
//
// It refuses, before writing anything, when the database has applied a
// version the chain does not embed (ErrUnknownApplied) or the table name is
// held by something other than a version table (ErrNotAVersionTable).
func (c *Chain) Up(ctx context.Context) ([]int64, error) {
	applied, err := c.Applied(ctx)
	if err != nil {
		return nil, err
	}
	var unknown []int64
	for _, v := range applied {
		if _, ok := slices.BinarySearch(c.known, v); !ok {
			unknown = append(unknown, v)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("%w: %s has applied %v; this chain embeds %v",
			ErrUnknownApplied, c.table, unknown, c.known)
	}

	results, err := c.provider.Up(ctx)
	var partial *goose.PartialError
	if errors.As(err, &partial) {
		results = partial.Applied
	}
	ran := make([]int64, 0, len(results))
	for _, r := range results {
		ran = append(ran, r.Source.Version)
	}
	if partial != nil {
		return ran, fmt.Errorf("schemachain: %s: applying %s: %w",
			c.table, path.Base(partial.Failed.Source.Path), partial.Err)
	}
	if err != nil {
		return ran, fmt.Errorf("schemachain: %s: applying migrations: %w", c.table, err)
	}

	// goose decides what to run from which versions have a row at all, not
	// from is_applied, so a version whose latest row says "not applied" is
	// skipped as done. Success means the whole set is in place, so ask.
	missing, err := c.Unapplied(ctx)
	if err != nil {
		return ran, err
	}
	if len(missing) > 0 {
		return ran, fmt.Errorf("%w: %s still lacks %v", ErrIncomplete, c.table, missing)
	}
	return ran, nil
}

// tableExists reports whether the chain's version table exists, and refuses
// one that does but is not shaped like a goose version table: a chain named
// after a schema table must not write version rows into it.
func (c *Chain) tableExists(ctx context.Context) (bool, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT name FROM pragma_table_info(?)`, c.table)
	if err != nil {
		return false, fmt.Errorf("schemachain: %s: looking for the version table: %w", c.table, err)
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, fmt.Errorf("schemachain: %s: looking for the version table: %w", c.table, err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("schemachain: %s: looking for the version table: %w", c.table, err)
	}
	if len(cols) == 0 {
		return false, nil
	}
	for _, want := range []string{"id", "version_id", "is_applied", "tstamp"} {
		if !cols[want] {
			return false, fmt.Errorf("%w: %s has no %s column", ErrNotAVersionTable, c.table, want)
		}
	}
	return true, nil
}
