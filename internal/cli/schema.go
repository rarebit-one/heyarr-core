package cli

import (
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
)

// schemaFor is the schema a one-shot command prepares before it touches the
// control database: the one the controller of cfg's profile runs (#975), so a
// command never migrates a database onto a chain its controller does not use.
func schemaFor(cfg config.Config) schemaset.Set {
	return schemaset.For(cfg.Profile == config.ProfilePersonal)
}
