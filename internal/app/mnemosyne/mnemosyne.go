// Package mnemosyne assembles the mnemosyne binary (cmd/mnemosyne): its command
// tree, and the controller and worker roles over Mnemosyne's personal service
// (ADR-0107, #757).
//
// Mnemosyne is a single-service binary: the controller runs in personal profile
// over internal/app/mnemosyne/personalsvc, and the worker is the personal
// worker (GC, peer convergence, blob transfer). The library, scanner, playback
// and provider commands are absent; the token and admin commands are kept —
// operators still need them to manage credentials on a personal node.
//
// cmd/mnemosyne imports this and nothing else, so what it links is what this
// package names; scripts/link-guard.sh checks that nothing of heyarr's media
// service reaches it.
package mnemosyne

import (
	"context"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/app/mnemosyne/personalsvc"
	"github.com/rarebit-one/heyarr-core/internal/app/mnemosyne/vaultcmd"
	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/controller"
	"github.com/rarebit-one/heyarr-core/internal/worker"
)

// Main is the mnemosyne process entry point.
func Main() { cli.Main(NewRootCommand) }

// NewRootCommand builds the mnemosyne command tree.
func NewRootCommand(opts cli.Options) *cobra.Command {
	return cli.NewRoot(opts, cli.Mnemosyne, func(opts cli.Options, configPath *string) []*cobra.Command {
		return append(cli.CommonCommands(opts, configPath),
			// The vault client: the main reason to run Mnemosyne (#957).
			vaultcmd.New(opts, configPath),
			// Mnemosyne runs only the controller role: personal profile (ADR-0107).
			newServeCommand(opts, configPath),
			// The worker role: GC, peer convergence and blob transfer (Phase 1b).
			newWorkerCommand(opts, configPath),
			// The operator default: controller + worker in one process (small nodes).
			newAllCommand(opts, configPath),
		)
	})
}

// newServeCommand returns the single "serve" subcommand that runs the
// controller in personal profile. It is named "serve" rather than "controller"
// or "all" to set the right expectation: there is only one role.
func newServeCommand(opts cli.Options, configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the Mnemosyne personal-media service",
		Long: `Start the Mnemosyne controller in personal profile (ADR-0107).

This is the one role Mnemosyne offers. It mounts the personal-state plane,
vault blob upload, placement pins and blob content serving. All media beats
and surfaces are excluded.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServe(cmd.Context(), opts, *configPath)
		},
	}
}

// runServe loads Mnemosyne configuration and runs the controller in personal
// profile.
func runServe(ctx context.Context, opts cli.Options, configPath string) error {
	return cli.RunRoles(ctx, opts, configPath, cli.Start{
		Load:     config.LoadMnemosyne,
		Starting: "mnemosyne",
		Attrs:    func(cfg config.Config) []any { return []any{"profile", cfg.Profile} },
		Roles: func(cfg config.Config, log *slog.Logger) ([]cli.Role, error) {
			return []cli.Role{controller.New(cfg, log, personalsvc.New())}, nil
		},
	})
}

// newWorkerCommand returns the "worker" subcommand that runs the
// PersonalWorker: GC, peer convergence and blob transfer for the personal
// profile. It is kept separate from "serve" because the two roles have
// different resource requirements and are independently runnable (ADR-0002):
// a small device may run only "serve", while a node with more disk runs both.
func newWorkerCommand(opts cli.Options, configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "worker",
		Short: "Run the Mnemosyne personal worker (GC, peer convergence, blob transfer)",
		Long: `Start the Mnemosyne worker role for the personal profile (ADR-0107, Phase 1b).

The worker runs three categories of background job:

  gc_blobs          — reclaims orphaned vault bytes (apply=true, every six hours).
  reconcile_peer    — drives vault-blob convergence toward the placement-pin desired
                      set on every enrolled peer (every five minutes, at startup).
  replicate_blob    — moves vault blobs to the peers that reconcile_peer named as
                      destinations (mTLS, bounded concurrency).
  chunk_blob        — produces chunk manifests for resumable large-blob transfers
                      (lazy, §16, ADR-0035).

The controller (mnemosyne serve) does not start a GC beat or a convergence beat.
A Mnemosyne deployment without this process running will never collect garbage or
converge vault blobs to remote peers.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runWorker(cmd.Context(), opts, *configPath)
		},
	}
}

// runWorker loads Mnemosyne configuration and runs the personal worker role.
func runWorker(ctx context.Context, opts cli.Options, configPath string) error {
	return cli.RunRoles(ctx, opts, configPath, cli.Start{
		Load:     config.LoadMnemosyne,
		Starting: "mnemosyne worker",
		Attrs:    func(cfg config.Config) []any { return []any{"profile", cfg.Profile} },
		Roles: func(cfg config.Config, log *slog.Logger) ([]cli.Role, error) {
			return []cli.Role{worker.NewPersonalWorker(cfg, log)}, nil
		},
	})
}

// newAllCommand returns the "all" subcommand that runs the controller
// and the PersonalWorker together in one process. This is the operator default
// for small deployments (including the homelab-ops Nix module and the
// deploy/systemd/mnemosyne.service unit). Larger deployments can run "serve"
// and "worker" as separate processes on different machines.
//
// Invariant 4 of ADR-0002 still holds: the controller and the worker
// communicate only through the job table and HTTP, never an in-process pointer.
// supervise enforces this by coupling them only through context cancellation.
func newAllCommand(opts cli.Options, configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "all",
		Short: "Run the controller and worker together (operator default)",
		Long: `Start the Mnemosyne controller (personal profile) and the PersonalWorker in one
process. This is the default mode for small deployments, and the ExecStart used
by deploy/systemd/mnemosyne.service and the homelab-ops Nix module.

The two roles are coupled only through context cancellation (ADR-0002, Invariant
4): they share no in-process pointer. A separate "serve" + "worker" deployment
on two machines works identically; "all" is an operational convenience, not an
architectural coupling.

Job types registered by the worker:
  gc_blobs          — reclaims orphaned vault bytes every six hours.
  reconcile_peer    — drives vault-blob convergence at startup and every five minutes.
  replicate_blob    — moves vault blobs to peers that reconcile_peer named as destinations.
  chunk_blob        — produces chunk manifests for resumable large-blob transfers.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAll(cmd.Context(), opts, *configPath)
		},
	}
}

// runAll loads Mnemosyne configuration and runs the controller and the
// PersonalWorker under a single supervisor. It is the Mnemosyne analogue of
// heyarr's `all`.
func runAll(ctx context.Context, opts cli.Options, configPath string) error {
	return cli.RunRoles(ctx, opts, configPath, cli.Start{
		Load:     config.LoadMnemosyne,
		Starting: "mnemosyne",
		Attrs: func(cfg config.Config) []any {
			return []any{"profile", cfg.Profile, "roles", []string{"controller", "worker"}}
		},
		Roles: func(cfg config.Config, log *slog.Logger) ([]cli.Role, error) {
			return []cli.Role{
				controller.New(cfg, log, personalsvc.New()),
				worker.NewPersonalWorker(cfg, log),
			}, nil
		},
	})
}
