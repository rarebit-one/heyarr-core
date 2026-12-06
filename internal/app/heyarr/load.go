package heyarr

import (
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/providers"
)

// Load is heyarr's configuration loader: config.Load, then the providers
// block, which only heyarr reads (#959). Every heyarr command loads through it
// — the roles, and each CLI subcommand through the root's Loader — so a bad
// providers block refuses to start exactly as it did when config.Validate
// checked it.
//
// Providers are validated by the registry, which owns the rules — an
// endpoint that is not a URL, a required credential that is missing, a
// capability that does not exist. They are startup errors for ADR-0023's
// reason applied to configuration: somebody named this service, and silently
// using none is worse than not starting.
//
// Reachability is deliberately NOT checked here. That inverts the asymmetry
// and it is the whole of ADR-0025: a download client down at 03:00 must not
// stop Heyarr serving the library at 03:01.
func Load(path string) (config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return config.Config{}, err
	}
	if _, err := providers.Validate(cfg.Providers); err != nil {
		return config.Config{}, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}
