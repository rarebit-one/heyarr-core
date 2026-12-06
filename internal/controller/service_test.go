package controller

import (
	"github.com/rarebit-one/heyarr-core/internal/app/heyarr/mediasvc"
	"github.com/rarebit-one/heyarr-core/internal/app/mnemosyne/personalsvc"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
)

// testService is the service a test controller runs: the one the binary that
// serves cfg's profile assembles — Mnemosyne's personal service for the
// personal profile, heyarr's media service otherwise — so the core's tests
// keep covering the controller each binary actually runs (#757).
func testService(cfg config.Config) service.Service {
	if cfg.Profile == config.ProfilePersonal {
		return personalsvc.New()
	}
	return mediasvc.New()
}
