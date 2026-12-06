// Package heyarr assembles the heyarr binary (cmd/heyarr): its command tree,
// and the controller, worker and peer roles over heyarr's media service
// (ADR-0002, ADR-0107, #757).
//
// This package and Mnemosyne's (internal/app/mnemosyne) are the only places a
// role is constructed. cmd/heyarr imports this and nothing else, so what it
// links is what this package names; scripts/link-guard.sh checks that nothing
// of Mnemosyne's reaches it.
package heyarr

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/app/heyarr/devicecmd"
	"github.com/rarebit-one/heyarr-core/internal/app/heyarr/mediacmd"
	"github.com/rarebit-one/heyarr-core/internal/app/heyarr/mediasvc"
	"github.com/rarebit-one/heyarr-core/internal/app/heyarr/mediaworker"
	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/controller"
	"github.com/rarebit-one/heyarr-core/internal/peer"
)

// Main is the heyarr process entry point.
func Main() { cli.Main(NewRootCommand) }

// NewRootCommand builds heyarr's full command tree.
func NewRootCommand(opts cli.Options) *cobra.Command {
	// Every subcommand loads through heyarr's Load, which validates the
	// providers block config no longer does (#959).
	root := cli.Heyarr
	root.Loader = Load
	return cli.NewRoot(opts, root, func(opts cli.Options, configPath *string) []*cobra.Command {
		// heyarr's `device` tree carries `device mcp` and `device gateway`,
		// which serve its media state; Mnemosyne's does not (#757).
		cmds := append(cli.CommonCommands(opts, configPath, devicecmd.MCP, devicecmd.Gateway),
			cli.MediaCommands(opts, configPath)...)
		cmds = append(cmds, mediacmd.Commands(opts, configPath)...)
		return append(cmds,
			newRoleCommand("controller",
				"Own coordinated mutable state: catalog, policy, jobs, API", opts, configPath, rolesController),
			newRoleCommand("worker",
				"Execute leased jobs", opts, configPath, rolesWorker),
			newRoleCommand("peer",
				"Serve and replicate bytes", opts, configPath, rolesPeer),
			newRoleCommand("all",
				"Run every role in one process (small deployments)", opts, configPath,
				rolesController|rolesWorker|rolesPeer),
		)
	})
}

// roleSet selects which roles a command starts. `all` is the union rather than a
// separate code path, so there is exactly one way a role gets constructed.
type roleSet uint8

const (
	rolesController roleSet = 1 << iota
	rolesWorker
	rolesPeer
)

func newRoleCommand(name, short string, opts cli.Options, configPath *string, roles roleSet) *cobra.Command {
	return &cobra.Command{
		Use:   name,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRoles(cmd.Context(), opts, *configPath, roles)
		},
	}
}

// runRoles loads configuration, builds the selected roles and supervises them.
func runRoles(ctx context.Context, opts cli.Options, configPath string, roles roleSet) error {
	return cli.RunRoles(ctx, opts, configPath, cli.Start{
		Load:     Load,
		Starting: "heyarr",
		Attrs:    func(config.Config) []any { return []any{"roles", roleNames(roles)} },
		Roles: func(cfg config.Config, log *slog.Logger) ([]cli.Role, error) {
			// heyarr links only the media service, so it runs only the media
			// profile: a personal-profile configuration is Mnemosyne's to serve
			// (ADR-0107, #757).
			if cfg.Profile == config.ProfilePersonal {
				return nil, fmt.Errorf("heyarr serves the %q profile only; profile %q is Mnemosyne's — run mnemosyne",
					config.ProfileMedia, cfg.Profile)
			}
			var running []cli.Role
			if roles&rolesController != 0 {
				running = append(running, controller.New(cfg, log, mediasvc.New()))
			}
			if roles&rolesWorker != 0 {
				running = append(running, mediaworker.New(cfg, log))
			}
			if roles&rolesPeer != 0 {
				running = append(running, peer.New(cfg, log))
			}
			return running, nil
		},
	})
}

func roleNames(roles roleSet) []string {
	var names []string
	if roles&rolesController != 0 {
		names = append(names, "controller")
	}
	if roles&rolesWorker != 0 {
		names = append(names, "worker")
	}
	if roles&rolesPeer != 0 {
		names = append(names, "peer")
	}
	return names
}
