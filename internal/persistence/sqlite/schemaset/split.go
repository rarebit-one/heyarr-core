package schemaset

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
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
// Mnemosyne runs.
//
// Prepare takes a database from one of the states it can explain:
//
//   - empty: fenced first, then built by the baselines (baseline.Fresh), so
//     no moment exists when a legacy binary could take the half-built
//     database for one of its own;
//   - fenced, holding the fence alone: a fresh build interrupted after the
//     fence, finished the same way;
//   - on the legacy chain and unfenced: adopted (baseline.Adopt), which
//     refuses anything but the exact adoptable head and fences in the same
//     transaction;
//   - fenced and on the chains: a split database;
//
// then both chains are brought up. Any other state is refused
// (ErrUnrecognised) before anything is written, and so is a chain at a
// version this binary does not embed (sqlite.ErrSchemaNewerThanBinary).
type Split struct{}

var _ Set = Split{}

// Name implements Set.
func (Split) Name() string { return "split" }

// ErrUnrecognised is a database Split will not take: no build, adoption or
// fence it performs leaves a database in that state.
var ErrUnrecognised = errors.New("schemaset: the database is in no state the split schema can take")

// Prepare implements Set.
func (s Split) Prepare(ctx context.Context, db *sqlite.DB) error {
	st, err := inspect(ctx, db.Writer())
	if err != nil {
		return err
	}
	switch {
	case !st.legacyTable && !st.chains:
		// Refuse a database holding tables of its own before the fence
		// writes anything.
		if err := baseline.CheckFresh(ctx, db.Writer()); err != nil {
			return fmt.Errorf("schemaset: building a fresh database: %w", err)
		}
		if err := baseline.Fence(ctx, db); err != nil {
			return err
		}
		if err := baseline.Fresh(ctx, db.Writer()); err != nil {
			return fmt.Errorf("schemaset: building a fresh database: %w", err)
		}
	case st.onlyFenced && !st.chains:
		if err := baseline.Fresh(ctx, db.Writer()); err != nil {
			return fmt.Errorf("schemaset: finishing a fresh database: %w", err)
		}
	case st.legacyTable && !st.fenced && !st.chains:
		// Adoption commits the database to NoMedia, which refuses media
		// rows; refuse them here, before the adoption fences the database
		// against the binary that could still use it.
		if err := corestore.RefuseMediaRows(ctx, db.Writer()); err != nil {
			return fmt.Errorf("schemaset: the legacy database still holds media rows: %w", err)
		}
		if _, err := baseline.Adopt(ctx, db); err != nil {
			return fmt.Errorf("schemaset: adopting the legacy database: %w", err)
		}
	case st.fenced && st.chains:
	default:
		return fmt.Errorf("%w: legacy table %v, fenced %v, chains %v",
			ErrUnrecognised, st.legacyTable, st.fenced, st.chains)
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

// Media implements Set: the split chains build no media tables, so the ledger
// runs with corestore.NoMedia, whose guard refuses a database that still
// holds media rows (an adopted one holds none, #975's rehearsal).
func (Split) Media() corestore.Media { return corestore.NoMedia{} }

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

// Admit implements Set. A recovery may install exactly what Prepare will take:
// a split database whose chains hold nothing this binary does not embed, a
// fresh build interrupted after its fence, or a legacy database at the
// adoptable head, which Prepare will adopt (a legacy-81 backup must not be
// refused just because the chains start at 1). Anything else is refused
// before it is installed. manifestVersion is not used: on a split database
// it is the fence.
func (s Split) Admit(ctx context.Context, snapshot *sql.DB, _ int64) error {
	st, err := inspect(ctx, snapshot)
	if err != nil {
		return err
	}
	switch {
	case st.fenced && st.chains:
		chains, err := s.chains(snapshot)
		if err != nil {
			return err
		}
		for _, c := range chains {
			if err := refuseNewer(ctx, c.chain, c.name); err != nil {
				return err
			}
		}
		return nil
	case st.onlyFenced && !st.chains:
		// A fresh build interrupted after its fence; Prepare finishes it.
		return nil
	case st.legacyTable && !st.fenced && !st.chains:
		if _, err := baseline.Adoptable(ctx, snapshot); err != nil {
			return fmt.Errorf("schemaset: the backup will not adopt: %w", err)
		}
		if err := corestore.RefuseMediaRows(ctx, snapshot); err != nil {
			return fmt.Errorf("schemaset: the backup still holds media rows: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("%w: the backup holds neither a split nor an adoptable legacy database", ErrUnrecognised)
	}
}

// Chains implements Set: the fabric chain and then the personal chain. It
// only reads.
func (s Split) Chains(ctx context.Context, db *sqlite.DB) ([]Chain, error) {
	chains, err := s.chains(db.Reader())
	if err != nil {
		return nil, err
	}
	out := make([]Chain, 0, len(chains))
	for _, c := range chains {
		applied, err := c.chain.Applied(ctx)
		if err != nil {
			return nil, err
		}
		missing, err := c.chain.Unapplied(ctx)
		if err != nil {
			return nil, err
		}
		known := c.chain.Known()
		ch := Chain{Name: c.name, Known: known[len(known)-1], Unapplied: missing}
		if len(applied) > 0 {
			ch.Applied = applied[len(applied)-1]
		}
		if ch.Unapplied == nil {
			ch.Unapplied = []int64{}
		}
		out = append(out, ch)
	}
	return out, nil
}

// Unadopted reports whether db is a legacy database Split would adopt: on the
// legacy chain, unfenced, with neither chain. Adoption is one-way, so only
// the controller's start does it; a one-shot command asks first and refuses
// rather than adopting the database an operator may be about to snapshot.
func Unadopted(ctx context.Context, db *sqlite.DB) (bool, error) {
	st, err := inspect(ctx, db.Reader())
	if err != nil {
		return false, err
	}
	return st.legacyTable && !st.fenced && !st.chains, nil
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

// refuseNewer refuses a chain that has applied a migration this binary does
// not embed: a newer binary migrated it, and running against it would write
// rows that violate constraints this binary has never heard of (§49). Not
// only one above the highest: chains allow gap-fillers, so a newer build's
// migration can sit below a version this binary knows. It wraps
// sqlite.ErrSchemaNewerThanBinary so every caller that already recognises
// the legacy refusal recognises this one.
func refuseNewer(ctx context.Context, c *schemachain.Chain, name string) error {
	applied, err := c.Applied(ctx)
	if err != nil {
		return err
	}
	known := c.Known()
	var unknown []int64
	for _, v := range applied {
		if _, ok := slices.BinarySearch(known, v); !ok {
			unknown = append(unknown, v)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("%w: the %s chain has applied %v, which this binary (up to %d) does not embed — "+
			"it was migrated by a newer build; upgrade rather than downgrade",
			sqlite.ErrSchemaNewerThanBinary, name, unknown, known[len(known)-1])
	}
	return nil
}

// state is what Prepare branches on.
type state struct {
	legacyTable bool // goose_db_version exists
	fenced      bool // and records the fence
	onlyFenced  bool // and holds nothing but the fence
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
		if st.onlyFenced, err = baseline.OnlyFenced(ctx, q); err != nil {
			return st, err
		}
	}
	return st, nil
}
