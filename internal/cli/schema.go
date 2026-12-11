package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
)

// schemaFor is the schema a one-shot command prepares before it touches the
// control database: the one the controller of cfg's profile runs (#975), so a
// command never migrates a database onto a chain its controller does not use.
func schemaFor(cfg config.Config) schemaset.Set {
	return schemaset.For(cfg.Profile == config.ProfilePersonal)
}

// ErrNotAdopted is a one-shot command run against a Mnemosyne database that is
// still on the legacy chain. Adopting it onto Mnemosyne's own chains is
// one-way and fences it against the previous binary, so it is the
// controller's first start that does it, after the operator has taken the
// rollback snapshot — never a backup or token command run to take one (#975).
var ErrNotAdopted = errors.New("the database is still on the legacy schema chain")

// prepareSchema is the schema preparation every one-shot command runs before
// it touches the control database: its profile's set, except that it never
// adopts a legacy database.
func prepareSchema(ctx context.Context, cfg config.Config, db *sqlite.DB) error {
	set := schemaFor(cfg)
	if _, split := set.(schemaset.Split); split {
		unadopted, err := schemaset.Unadopted(ctx, db)
		if err != nil {
			return err
		}
		if unadopted {
			return fmt.Errorf("%w: start the controller of this release once to adopt it, "+
				"after taking the rollback snapshot (a file copy, or a backup with the previous binary); "+
				"see docs/deploy/schema-adoption-rehearsal.md", ErrNotAdopted)
		}
	}
	return set.Prepare(ctx, db)
}
