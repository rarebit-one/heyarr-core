// Package baseline holds the fabric and personal schema chains that split the
// legacy migration chain's ownership (#975 Stage 1, ADR-0131).
//
// Each chain starts from a baseline: the final stored DDL of the tables it
// owns, taken from a database the legacy chain brought to its head, rather
// than a replay of the legacy files that mixed fabric, personal and media
// tables in one migration (00002_core.sql is the worst of them). Copying the
// stored DDL is what makes a fresh database built by these chains carry the
// owned tables byte for byte as a legacy database carries them, including the
// text ALTER and RENAME rewrote.
//
// schemaset.Split runs these chains. Nothing selects it until Stage 2 switches
// Mnemosyne over; heyarr stays on the legacy chain for the whole of #975.
package baseline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
)

//go:embed fabric/*.sql personal/*.sql
var migrations embed.FS

// The version tables the two chains record into. Neither is the legacy
// chain's goose_db_version, which an adopted database keeps, inert apart from
// the fence (FenceVersion).
const (
	FabricVersionTable   = "fabric_schema_version"
	PersonalVersionTable = "personal_schema_version"
)

// FabricTables are the tables the fabric chain owns: the storage ledger,
// peers, placement intent, identity and authentication, the job queue and
// the event log. Both binaries' controllers need every one of them.
var FabricTables = []string{
	"access_leases",
	"api_tokens",
	"blob_releases",
	"blobs",
	"cached_leases",
	"chunk_manifests",
	"device_identities",
	"durability_evidence",
	"events",
	"inventory_reports",
	"jobs",
	"local_chunks",
	"manifest_chunks",
	"membership_ops",
	"peer_control_backups",
	"peer_placements",
	"peers",
	"placement_pins",
	"principals",
	"quarantine",
	"replicas",
	"session_management_grants",
	"user_identities",
}

// PersonalTables are the tables the personal chain owns: the encrypted
// personal-state plane. Two of them reference the fabric chain's principals,
// so the personal chain always runs after the fabric chain.
var PersonalTables = []string{
	"encrypted_changes",
	"encrypted_snapshots",
	"encrypted_spaces",
	"service_recipients",
	"snapshot_bases",
	"space_grants",
	"space_key_history",
	"space_members",
	"state_peer_acks",
	"wrapped_keys",
}

// OwnedTables is every table either chain owns, sorted.
func OwnedTables() []string {
	return slices.Sorted(slices.Values(append(slices.Clone(FabricTables), PersonalTables...)))
}

// Fabric is the fabric chain's namespace.
func Fabric() schemachain.Namespace { return namespace(FabricVersionTable, "fabric") }

// Personal is the personal chain's namespace.
func Personal() schemachain.Namespace { return namespace(PersonalVersionTable, "personal") }

func namespace(table, dir string) schemachain.Namespace {
	sub, err := fs.Sub(migrations, dir)
	if err != nil {
		// The directory is embedded at build time; fs.Sub fails only on an
		// invalid name, which is a constant here.
		panic(err)
	}
	return schemachain.Namespace{Table: table, FS: sub}
}

// ErrNotFresh is returned by Fresh for a database that is not a fresh or
// partly built fabric/personal database: one that carries the legacy chain
// (adopt it instead) or a table neither chain owns.
var ErrNotFresh = errors.New("baseline: database is not a fresh fabric/personal database")

// Fresh brings a new database to the fabric chain's head and then the
// personal chain's. Rerunning it on a database a previous Fresh left part way
// continues where it stopped.
//
// The order is checked here rather than left to SQLite, which does not
// enforce a foreign key's target at CREATE time: a personal table created
// before principals would be accepted and fail only at its first write.
func Fresh(ctx context.Context, db *sql.DB) error {
	if err := checkFresh(ctx, db); err != nil {
		return err
	}
	fabric, err := schemachain.New(db, Fabric())
	if err != nil {
		return err
	}
	if _, err := fabric.Up(ctx); err != nil {
		return err
	}
	personal, err := schemachain.New(db, Personal())
	if err != nil {
		return err
	}
	_, err = personal.Up(ctx)
	return err
}

// CheckFresh refuses, without writing, a database Fresh would refuse: one
// holding anything but the two chains' tables and a legacy table that holds
// only the fence.
func CheckFresh(ctx context.Context, db *sql.DB) error { return checkFresh(ctx, db) }

// checkFresh refuses a database holding anything but the two chains' tables,
// and a goose_db_version that holds only the fence (a split build fences
// before it builds).
func checkFresh(ctx context.Context, db *sql.DB) error {
	allowed := map[string]bool{FabricVersionTable: true, PersonalVersionTable: true}
	onlyFenced, err := OnlyFenced(ctx, db)
	if err != nil {
		return err
	}
	allowed[schemachain.LegacyTable] = onlyFenced
	for _, t := range OwnedTables() {
		allowed[t] = true
	}
	rows, err := db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return fmt.Errorf("baseline: listing tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var foreign []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("baseline: listing tables: %w", err)
		}
		if !allowed[name] {
			foreign = append(foreign, name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("baseline: listing tables: %w", err)
	}
	if len(foreign) > 0 {
		return fmt.Errorf("%w: it holds %s", ErrNotFresh, strings.Join(foreign, ", "))
	}
	return nil
}

// Querier is what the package reads through: a *sql.DB, *sql.Tx or *sql.Conn.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Fingerprint is the sha256 of the stored schema of the given tables and
// their indexes: each sqlite_master row's type, name, table name and SQL
// (NULL as empty) joined with 0x1f, rows ordered by type then name and joined
// with newlines. With no tables it covers every object not named sqlite_%.
//
// It compares the SQL text exactly as SQLite stored it, so two databases
// match only if every owned object was created by the same statement text —
// the strongest check that a baseline and a legacy chain agree, and the one
// the adoption gate needs.
func Fingerprint(ctx context.Context, q Querier, tables []string) (string, error) {
	query := `SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'`
	args := make([]any, 0, len(tables))
	if len(tables) > 0 {
		query += ` AND tbl_name IN (?` + strings.Repeat(`, ?`, len(tables)-1) + `)`
		for _, t := range tables {
			args = append(args, t)
		}
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY type, name`, args...)
	if err != nil {
		return "", fmt.Errorf("baseline: reading the schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	h := sha256.New()
	first := true
	for rows.Next() {
		var typ, name, tbl, text string
		if err := rows.Scan(&typ, &name, &tbl, &text); err != nil {
			return "", fmt.Errorf("baseline: reading the schema: %w", err)
		}
		if !first {
			h.Write([]byte{'\n'})
		}
		first = false
		h.Write([]byte(typ + "\x1f" + name + "\x1f" + tbl + "\x1f" + text))
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("baseline: reading the schema: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
