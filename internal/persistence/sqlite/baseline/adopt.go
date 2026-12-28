package baseline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/pressly/goose/v3/database"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
)

// The schema fingerprints adoption checks (see Fingerprint). The package's
// golden test pins the same values independently and proves a fresh
// database built by Fresh carries OwnedFingerprint, so a change to an owned
// table must change this constant, visibly, in the same review.
const (
	legacy81Fingerprint = "17489f6ab47422f4642ec3b3381b5b612aff9ce5cf2ef89cc501393911e080e8"
	// Preserve admission before private cover references were added.
	legacy82Fingerprint = "5af256ada1cda22563b42bb6386b9ebd4bf7e8fdd2931e0be91a931b764065bb"
	// LegacyHeadFingerprint is every object of a database the legacy chain
	// brought to the head LegacyAdoptable names.
	LegacyHeadFingerprint = "f9faedf34515430521d18a0799fc4ff313f2f9b71626982cd794c1b5913cc6b9"
	// OwnedFingerprint is the fabric and personal chains' tables and indexes.
	OwnedFingerprint = "70d4032d7cd61599b27135ccb0950de74084a6810c276a1faa338e6a285a67cd"
)

// The baseline cut includes every migration through 81 except the four
// deliberate gaps in the legacy chain.
var legacy81 = func() []int64 {
	var v []int64
	for i := int64(1); i <= 81; i++ {
		if i != 26 && i != 27 && i != 30 && i != 31 {
			v = append(v, i)
		}
	}
	return v
}()

// The first media extension predates the private reference table.
var legacy82 = append(slices.Clone(legacy81), 82)

// LegacyAdoptable is the newest reviewed legacy applied set, including
// media-only migrations 82 and 83. Keep it independent of the embedded migrations
// so adding a migration requires a review of its effect on the baselines.
var LegacyAdoptable = append(slices.Clone(legacy82), 83)

// The baseline cut and the media-only extensions have identical owned DDL.
// Each requires its own exact applied set and whole-schema fingerprint.
func legacyTarget(maxVersion int64) ([]int64, string) {
	if maxVersion == 81 {
		return legacy81, legacy81Fingerprint
	}
	if maxVersion == 82 {
		return legacy82, legacy82Fingerprint
	}
	return LegacyAdoptable, LegacyHeadFingerprint
}

// The applied sets the chains' baselines stamp.
var (
	fabricBaseline   = []int64{1, 2}
	personalBaseline = []int64{1}
)

// ErrNotAdoptable is returned by Adopt for a database that is not exactly a
// legacy database at a reviewed head, or that a previous adoption left in
// a state this one does not recognise. Nothing has been written.
var ErrNotAdoptable = errors.New("baseline: database cannot be adopted")

// Outcome is what Adopt did.
type Outcome int

const (
	// Adopted means the baselines were stamped by this call.
	Adopted Outcome = iota + 1
	// AlreadyAdopted means both chains already held exactly their baselines;
	// nothing was written.
	AlreadyAdopted
)

func (o Outcome) String() string {
	switch o {
	case Adopted:
		return "adopted"
	case AlreadyAdopted:
		return "already adopted"
	default:
		return fmt.Sprintf("Outcome(%d)", int(o))
	}
}

// afterFabricStamp runs between the two chains' stamps inside the adoption
// transaction. It is nil outside tests, which use it to fail the transaction
// part way and prove nothing survives.
var afterFabricStamp func(*sql.Tx) error

// Adopt brings a legacy database under the fabric and personal chains by
// stamping their baselines as applied, without running any of their DDL: the
// tables already exist, exactly as the baselines would create them.
//
// It refuses (ErrNotAdoptable), before writing, unless
//
//   - the legacy chain's applied set matches a reviewed head, with no
//     version whose latest row records a rollback;
//   - the whole schema's fingerprint matches that head, which also
//     proves 00070_blob_releases.sql's NO TRANSACTION rebuild finished and
//     left nothing behind, and the owned fingerprint is OwnedFingerprint;
//   - auto_vacuum is incremental and foreign_key_check finds nothing; and
//   - neither chain's version table exists — or both do, holding exactly
//     their baselines, which is AlreadyAdopted.
//
// The checks run again inside the one IMMEDIATE transaction that stamps, so
// a concurrent migration or adoption cannot slip between check and stamp.
// The transaction creates the two version tables and their rows, and records
// FenceVersion (and WorkerFenceVersion as rolled back) in goose_db_version so
// no legacy controller or worker opens the database again, and nothing else:
// the legacy rows and the media tables stay as they are, inert.
func Adopt(ctx context.Context, db *sqlite.DB) (Outcome, error) {
	// The early check refuses without taking the write lock. It reads in one
	// transaction because its checks are several statements: read outside
	// one, an adoption committing between them shows a database that is
	// neither before nor after it (no version tables, then a fingerprint
	// that includes them).
	if err := checkInSnapshot(ctx, db.Reader()); err != nil {
		return 0, err
	}
	var outcome Outcome
	var fingerprint string
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		if outcome, fingerprint, err = checkAdoptable(ctx, tx); err != nil || outcome == AlreadyAdopted {
			return err
		}
		if err := stamp(ctx, tx, FabricVersionTable, fabricBaseline); err != nil {
			return err
		}
		if afterFabricStamp != nil {
			if err := afterFabricStamp(tx); err != nil {
				return err
			}
		}
		if err := stamp(ctx, tx, PersonalVersionTable, personalBaseline); err != nil {
			return err
		}
		if err := fence(ctx, tx); err != nil {
			return err
		}
		return fenceWorkers(ctx, tx)
	})
	if err != nil {
		return 0, err
	}
	if outcome == Adopted {
		if err := verifyAdopted(ctx, db, fingerprint); err != nil {
			return 0, err
		}
	}
	return outcome, nil
}

// Adoptable runs every adoption precondition against q without writing:
// Adopted for a database Adopt would stamp, AlreadyAdopted for one both
// chains already hold at their baselines, ErrNotAdoptable otherwise. It is
// how a recovery's dry run learns, against a read-only snapshot, whether the
// restored database will adopt.
func Adoptable(ctx context.Context, q Querier) (Outcome, error) {
	outcome, _, err := checkAdoptable(ctx, q)
	return outcome, err
}

// checkInSnapshot runs checkAdoptable in a read transaction, which WAL gives
// a single consistent snapshot.
func checkInSnapshot(ctx context.Context, reader *sql.DB) error {
	tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("baseline: beginning the adoption check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = Adoptable(ctx, tx)
	return err
}

// stamp creates a chain's version table and records its baseline, through
// goose's own store, as goose's provider would on its first run: the table,
// the version-0 marker row, then one applied row per version.
func stamp(ctx context.Context, tx *sql.Tx, table string, versions []int64) error {
	store, err := database.NewStore(database.DialectSQLite3, table)
	if err != nil {
		return fmt.Errorf("baseline: %s: %w", table, err)
	}
	if err := store.CreateVersionTable(ctx, tx); err != nil {
		return fmt.Errorf("baseline: creating %s: %w", table, err)
	}
	for _, v := range append([]int64{0}, versions...) {
		if err := store.Insert(ctx, tx, database.InsertRequest{Version: v}); err != nil {
			return fmt.Errorf("baseline: stamping %s version %d: %w", table, v, err)
		}
	}
	return nil
}

// verifyAdopted reads the committed result back through the chains
// themselves: both fully applied, the legacy objects untouched, and fenced.
func verifyAdopted(ctx context.Context, db *sqlite.DB, want string) error {
	fenced, err := Fenced(ctx, db.Writer())
	if err != nil {
		return err
	}
	if !fenced {
		return fmt.Errorf("baseline: after adoption %s does not record the fence %d",
			schemachain.LegacyTable, FenceVersion)
	}
	for _, ns := range []schemachain.Namespace{Fabric(), Personal()} {
		c, err := schemachain.New(db.Writer(), ns)
		if err != nil {
			return err
		}
		missing, err := c.Unapplied(ctx)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("baseline: after adoption %s still lacks %v", ns.Table, missing)
		}
	}
	legacy, err := tablesExcept(ctx, db.Writer(), FabricVersionTable, PersonalVersionTable)
	if err != nil {
		return err
	}
	fp, err := Fingerprint(ctx, db.Writer(), legacy)
	if err != nil {
		return err
	}
	if fp != want {
		return fmt.Errorf("baseline: after adoption the legacy schema reads %s, not %s", fp, want)
	}
	return nil
}

// checkAdoptable runs every precondition, returning AlreadyAdopted for a
// database both chains already hold at their baselines and Adopted with the
// checked legacy fingerprint for one that may be stamped.
func checkAdoptable(ctx context.Context, q Querier) (Outcome, string, error) {
	fabric, err := versionRows(ctx, q, FabricVersionTable)
	if err != nil {
		return 0, "", err
	}
	personal, err := versionRows(ctx, q, PersonalVersionTable)
	if err != nil {
		return 0, "", err
	}
	switch {
	case fabric != nil && personal != nil:
		if slices.Equal(fabric, fabricBaseline) && slices.Equal(personal, personalBaseline) {
			return AlreadyAdopted, "", nil
		}
		return 0, "", fmt.Errorf("%w: %s holds %v and %s holds %v, not the baselines %v and %v",
			ErrNotAdoptable, FabricVersionTable, fabric, PersonalVersionTable, personal,
			fabricBaseline, personalBaseline)
	case fabric != nil || personal != nil:
		return 0, "", fmt.Errorf("%w: only one of %s and %s exists; a partial adoption is not resumed",
			ErrNotAdoptable, FabricVersionTable, PersonalVersionTable)
	}

	legacy, err := versionRows(ctx, q, schemachain.LegacyTable)
	if err != nil {
		return 0, "", err
	}
	if legacy == nil {
		return 0, "", fmt.Errorf("%w: there is no %s; a database without the legacy chain is built by Fresh",
			ErrNotAdoptable, schemachain.LegacyTable)
	}
	var maxVersion int64
	if len(legacy) > 0 {
		maxVersion = legacy[len(legacy)-1]
	}
	versions, fingerprint := legacyTarget(maxVersion)
	if missing, extra := diff(versions, legacy); len(missing) > 0 || len(extra) > 0 {
		return 0, "", fmt.Errorf("%w: the legacy chain's applied set is not the adoptable head: missing %v, extra %v",
			ErrNotAdoptable, missing, extra)
	}

	whole, err := Fingerprint(ctx, q, nil)
	if err != nil {
		return 0, "", err
	}
	owned, err := Fingerprint(ctx, q, OwnedTables())
	if err != nil {
		return 0, "", err
	}
	if whole != fingerprint || owned != OwnedFingerprint {
		return 0, "", fmt.Errorf("%w: schema fingerprint %s (want %s); owned tables %s (want %s)",
			ErrNotAdoptable, whole, fingerprint, owned, OwnedFingerprint)
	}

	var autoVacuum, violations int
	if err := q.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&autoVacuum); err != nil {
		return 0, "", fmt.Errorf("baseline: reading auto_vacuum: %w", err)
	}
	if autoVacuum != 2 {
		return 0, "", fmt.Errorf("%w: auto_vacuum is %d, not 2 (incremental)", ErrNotAdoptable, autoVacuum)
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil {
		return 0, "", fmt.Errorf("baseline: checking foreign keys: %w", err)
	}
	if violations > 0 {
		return 0, "", fmt.Errorf("%w: foreign_key_check reports %d violations", ErrNotAdoptable, violations)
	}
	return Adopted, whole, nil
}

// versionRows is a version table's applied set, ascending, or nil when the
// table does not exist. The latest row for a version wins, and a version
// whose latest row records a rollback refuses: goose skips any version with a
// row at all, so that database is neither applied nor safe to stamp over.
// Version 0 is goose's initialisation marker, not a migration.
func versionRows(ctx context.Context, q Querier, table string) ([]int64, error) {
	cols, err := columns(ctx, q, table)
	if err != nil || len(cols) == 0 {
		return nil, err
	}
	for _, want := range []string{"id", "version_id", "is_applied", "tstamp"} {
		if !cols[want] {
			return nil, fmt.Errorf("%w: %s exists and is not a version table (no %s column)",
				ErrNotAdoptable, table, want)
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT version_id, is_applied FROM `+table+` ORDER BY id ASC`) //nolint:gosec // table is one of three constants
	if err != nil {
		return nil, fmt.Errorf("baseline: reading %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	applied := make(map[int64]bool)
	for rows.Next() {
		var (
			v  int64
			ok bool
		)
		if err := rows.Scan(&v, &ok); err != nil {
			return nil, fmt.Errorf("baseline: reading %s: %w", table, err)
		}
		applied[v] = ok
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("baseline: reading %s: %w", table, err)
	}
	delete(applied, 0)
	out := []int64{}
	for _, v := range slices.Sorted(maps.Keys(applied)) {
		if !applied[v] {
			return nil, fmt.Errorf("%w: %s records version %d as rolled back", ErrNotAdoptable, table, v)
		}
		out = append(out, v)
	}
	return out, nil
}

func columns(ctx context.Context, q Querier, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, fmt.Errorf("baseline: looking for %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("baseline: looking for %s: %w", table, err)
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func tablesExcept(ctx context.Context, q Querier, except ...string) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("baseline: listing tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("baseline: listing tables: %w", err)
		}
		if !slices.Contains(except, name) {
			out = append(out, name)
		}
	}
	return out, rows.Err()
}

// diff reports what want has that got lacks, and what got has beyond want.
func diff(want, got []int64) (missing, extra []int64) {
	for _, v := range want {
		if !slices.Contains(got, v) {
			missing = append(missing, v)
		}
	}
	for _, v := range got {
		if !slices.Contains(want, v) {
			extra = append(extra, v)
		}
	}
	return missing, extra
}
