package schemaset

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
)

// Chain names in a Migration.
const (
	FabricChain   = "fabric"
	PersonalChain = "personal"
)

// Split is the fabric chain and then the personal chain (ADR-0131): the schema
// Mnemosyne moves to. Nothing selects it yet.
//
// Prepare takes a database from whatever state it is found in:
//
//   - empty: built by the baselines (baseline.Fresh), then fenced;
//   - on the legacy chain and unfenced: adopted (baseline.Adopt), which refuses
//     anything but the exact adoptable head and fences in the same transaction;
//   - already on the chains: fenced if it is not yet (a database adopted before
//     the fence existed, or a fresh build interrupted after the baselines);
//
// then both chains are brought up. A chain at a version this binary does not
// embed is refused as newer than the binary, before anything is written.
type Split struct{}

var _ Set = Split{}

// Name implements Set.
func (Split) Name() string { return "split" }

// ErrUnrecognised is a database Split will not take: it holds the legacy
// chain's table in a shape neither adoption nor the fence explains.
var ErrUnrecognised = errors.New("schemaset: the database is in no state the split schema can take")

// Prepare implements Set.
func (s Split) Prepare(ctx context.Context, db *sqlite.DB) error {
	st, err := inspect(ctx, db.Writer())
	if err != nil {
		return err
	}
	switch {
	case !st.legacyTable && !st.chains:
		// Fresh refuses a database holding anything but the chains' tables.
		if err := baseline.Fresh(ctx, db.Writer()); err != nil {
			return fmt.Errorf("schemaset: building a fresh database: %w", err)
		}
	case st.legacyTable && !st.fenced && !st.chains:
		if _, err := baseline.Adopt(ctx, db); err != nil {
			return fmt.Errorf("schemaset: adopting the legacy database: %w", err)
		}
	case st.fenced && !st.chains:
		// The fence is written after the chains' tables, never before.
		return fmt.Errorf("%w: it is fenced but holds neither chain", ErrUnrecognised)
	case st.legacyTable && !st.fenced && st.chains:
		// On the chains but unfenced: only an adoption that predates the
		// fence explains it, and Adopt says whether it is one.
		outcome, err := baseline.Adopt(ctx, db)
		if err != nil {
			return fmt.Errorf("schemaset: %w: %w", ErrUnrecognised, err)
		}
		if outcome != baseline.AlreadyAdopted {
			return fmt.Errorf("%w: adoption reported %v", ErrUnrecognised, outcome)
		}
	}
	if err := baseline.Fence(ctx, db); err != nil {
		return err
	}
	chains, err := s.chains(db.Writer())
	if err != nil {
		return err
	}
	for _, c := range chains {
		if err := refuseNewer(ctx, c.chain, c.name); err != nil {
			return err
		}
	}
	for _, c := range chains {
		if _, err := c.chain.Up(ctx); err != nil {
			return fmt.Errorf("schemaset: %w", err)
		}
	}
	return nil
}

// Version implements Set: the fabric chain's highest applied migration, the
// scalar a split node reports (owner decision D2, #975).
func (s Split) Version(ctx context.Context, db *sqlite.DB) (int64, error) {
	c, err := schemachain.New(db.Reader(), baseline.Fabric())
	if err != nil {
		return 0, err
	}
	applied, err := c.Applied(ctx)
	if err != nil || len(applied) == 0 {
		return 0, err
	}
	return applied[len(applied)-1], nil
}

// Known implements Set: the fabric chain's highest embedded migration.
func (Split) Known() (int64, error) {
	known, err := schemachain.KnownVersions(baseline.Fabric())
	if err != nil {
		return 0, err
	}
	return known[len(known)-1], nil
}

// Unapplied implements Set: the fabric chain's unapplied migrations, then the
// personal chain's. It only reads.
func (s Split) Unapplied(ctx context.Context, db *sqlite.DB) ([]Migration, error) {
	chains, err := s.chains(db.Reader())
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, c := range chains {
		missing, err := c.chain.Unapplied(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range missing {
			out = append(out, Migration{Chain: c.name, Version: v})
		}
	}
	return out, nil
}

type namedChain struct {
	name  string
	chain *schemachain.Chain
}

// chains is the fabric chain and then the personal chain, bound to q. Order
// matters: personal tables reference fabric's principals.
func (Split) chains(q *sql.DB) ([]namedChain, error) {
	fabric, err := schemachain.New(q, baseline.Fabric())
	if err != nil {
		return nil, err
	}
	personal, err := schemachain.New(q, baseline.Personal())
	if err != nil {
		return nil, err
	}
	return []namedChain{{FabricChain, fabric}, {PersonalChain, personal}}, nil
}

// refuseNewer refuses a chain that has applied a migration above the highest
// this binary embeds: a newer binary migrated it, and running against it
// would write rows that violate constraints this binary has never heard of
// (§49). It wraps sqlite.ErrSchemaNewerThanBinary so every caller that
// already recognises the legacy refusal recognises this one.
func refuseNewer(ctx context.Context, c *schemachain.Chain, name string) error {
	applied, err := c.Applied(ctx)
	if err != nil || len(applied) == 0 {
		return err
	}
	known := c.Known()
	if top := applied[len(applied)-1]; top > known[len(known)-1] {
		return fmt.Errorf("%w: the %s chain is at version %d, this binary knows up to %d — "+
			"it was migrated by a newer build; upgrade rather than downgrade",
			sqlite.ErrSchemaNewerThanBinary, name, top, known[len(known)-1])
	}
	return nil
}

// state is what Prepare branches on.
type state struct {
	legacyTable bool // goose_db_version exists
	fenced      bool // and records the fence
	chains      bool // either chain's version table exists
}

func inspect(ctx context.Context, q *sql.DB) (state, error) {
	exists := func(name string) (bool, error) {
		var n int
		if err := q.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
			return false, fmt.Errorf("schemaset: looking for %s: %w", name, err)
		}
		return n > 0, nil
	}
	var st state
	var err error
	if st.legacyTable, err = exists(schemachain.LegacyTable); err != nil {
		return st, err
	}
	for _, table := range []string{baseline.FabricVersionTable, baseline.PersonalVersionTable} {
		found, err := exists(table)
		if err != nil {
			return st, err
		}
		st.chains = st.chains || found
	}
	if st.legacyTable {
		if st.fenced, err = baseline.Fenced(ctx, q); err != nil {
			return st, err
		}
	}
	return st, nil
}
