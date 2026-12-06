// Package cli is the command library both binaries' trees are built from: the
// shared root, the host-administration, device and client commands, and the
// role supervisor.
//
// It is not a composition root. Which commands and roles each binary carries
// is decided by its assembly — internal/app/heyarr for cmd/heyarr and
// internal/app/mnemosyne for cmd/mnemosyne (ADR-0107, #757) — so that `heyarr
// all` and a three-process deployment still share one wiring path (ADR-0002),
// and a binary links only the service it names.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	"github.com/rarebit-one/heyarr-core/internal/config"
)

// Options are the process-level inputs to the command tree, injected so tests
// can drive it without touching the real stdio or signal handling.
type Options struct {
	Stdout io.Writer
	Stderr io.Writer
	// ShutdownGrace bounds how long roles may take to stop. Zero means
	// DefaultShutdownGrace.
	ShutdownGrace time.Duration
}

// withDefaults fills the zero fields of opts.
func (opts Options) withDefaults() Options {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.ShutdownGrace == 0 {
		opts.ShutdownGrace = DefaultShutdownGrace
	}
	return opts
}

// Binary is what differs between the two binaries' root commands, short of
// the commands themselves: the name, the help text and how the configuration
// file is found and loaded.
type Binary struct {
	Name  string
	Short string
	Long  string
	// ConfigUsage is the persistent --config flag's usage line.
	ConfigUsage string
	// ConfigPrintLong is `config print`'s long help.
	ConfigPrintLong string
	// ResolvePath resolves the --config value before any subcommand loads
	// it (#556).
	ResolvePath func(path string) string
	// Loader, when set, is the loader every subcommand's
	// config.LoadFromContext uses (config.WithLoader); nil means config.Load.
	Loader config.Loader
}

// Heyarr is the heyarr binary's root: media profile, HEYARR_ environment.
var Heyarr = Binary{
	Name:  "heyarr",
	Short: "Self-hosted content lifecycle, replication and consumption",
	Long: `Heyarr manages content across its full lifecycle — discovery, acquisition,
ingest, identification, storage, replication and consumption — while brokering
encrypted user state across trusted devices and peers.

One logical library, multiple complete sovereign peers.`,
	ConfigUsage: "path to the configuration file (default: $" + config.ConfigPathEnv + ", else " +
		config.SystemConfigPath + " if present, else built-in defaults plus HEYARR_ environment)",
	ConfigPrintLong: `Print configuration after defaults, the config file and HEYARR_ environment
have been layered and validated — which is what Heyarr will actually use, and
frequently not what any single source says.`,
	ResolvePath: config.ResolvePath,
}

// Mnemosyne is the mnemosyne binary's root: personal profile, MNEMOSYNE_
// environment (ADR-0107).
var Mnemosyne = Binary{
	Name:  "mnemosyne",
	Short: "Personal media service — encrypted vaults, drive CRDT, placement pins",
	Long: `Mnemosyne manages encrypted personal media across trusted devices and peers.

It is the personal-plane half of the heyarr-core repository (ADR-0107): a
second binary that mounts only the personal-state plane, vault blob upload,
placement pins, blob content serving, auth/tokens/device enrolment/recovery
and encrypted-state replication. Libraries, scanner, ingest, search,
identification, render and compat adapters are not mounted.`,
	ConfigUsage: "path to the configuration file (default: $" + config.MnemosyneConfigPathEnv + ", else " +
		config.MnemosyneSystemConfigPath + " if present, else built-in defaults plus MNEMOSYNE_ environment)",
	ConfigPrintLong: `Print configuration after defaults, the config file and MNEMOSYNE_ environment
have been layered and validated — which is what Mnemosyne will actually use.`,
	ResolvePath: config.ResolveMnemosynePath,
	// The shared subcommands (token, device, space, vault, …) load config
	// through config.LoadFromContext; tell them this is the mnemosyne profile,
	// or they derive heyarr.db beside the server's mnemosyne.db.
	Loader: config.LoadMnemosyne,
}

// NewRoot builds a binary's root command: the persistent --config flag, the
// version and config commands, and whatever commands adds. The configuration
// path adds' commands are handed is resolved before any of them runs.
func NewRoot(opts Options, b Binary, adds func(opts Options, configPath *string) []*cobra.Command) *cobra.Command {
	opts = opts.withDefaults()

	var configPath string

	root := &cobra.Command{
		Use:           b.Name,
		Short:         b.Short,
		Long:          b.Long,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(opts.Stdout)
	root.SetErr(opts.Stderr)
	root.PersistentFlags().StringVarP(&configPath, "config", "c", "", b.ConfigUsage)

	// Resolve the config file once, before any subcommand loads it, so a bare
	// `heyarr <cmd>` on the same host as the service targets the service's data
	// directory rather than the built-in defaults (#556). Writing the result
	// back into the shared configPath means every command — the client
	// commands and the local-DB ones (token, fsck, gc) alike — see the same
	// resolution. No subcommand defines its own PersistentPreRunE, so this one
	// runs for all of them; the device/identity/pair commands ignore configPath
	// by design, and resolving it for them changes nothing.
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		configPath = b.ResolvePath(configPath)
		if b.Loader != nil {
			cmd.SetContext(config.WithLoader(cmd.Context(), b.Loader))
		}
		return nil
	}

	root.AddCommand(newVersionCommand(b.Name), newConfigCommand(b.ConfigPrintLong, &configPath))
	root.AddCommand(adds(opts, &configPath)...)
	return root
}

// CommonCommands are the commands both binaries carry: host administration,
// the device, identity and pairing commands, and the client commands that are
// not one service's alone. deviceExtras are added under `device`: heyarr's
// `device mcp` and `device gateway` (#757).
func CommonCommands(opts Options, configPath *string, deviceExtras ...DeviceCommand) []*cobra.Command {
	return []*cobra.Command{
		newTokenCommand(opts, configPath),
		newAdminCommand(opts, configPath),
		newFsckCommand(opts, configPath),
		newBackupCommand(opts, configPath),
		// The device commands. Not a client of the controller and not host
		// administration: they manage the key of the person at the keyboard,
		// in that person's own config directory (§40, ADR-0032). They take no
		// --config on purpose.
		newDeviceCommand(opts, configPath, deviceExtras),
		// The identity commands sit beside the device commands and for the same
		// reason: they manage the key of the person at the keyboard — here the
		// user identity that vouches for device keys (§40, ADR-0048) — in that
		// person's own config directory, taking no --config (ADR-0032).
		newIdentityCommand(opts),
		// Pairing sits beside identity: an old device authorises a new one over
		// a dumb relay, exchanging through the server rather than trusting it
		// (§40, ADR-0022, ADR-0038). Client-side, taking no --config.
		newPairCommand(opts),
		newGCCommand(opts, configPath),
		newRecoverCommand(opts, configPath),
		// Everything below this line talks to a running controller over
		// /api/v1; everything above it is host administration that has to work
		// before a credential exists or when the controller will not start.
		//
		// Encrypted personal state (§38, §42, ADR-0049). A hybrid: it talks to
		// the controller over /api/v1 like a client command, and holds this
		// machine's device key like a device command — the controller stores the
		// ciphertext and only this device holds the key that opens it.
		newSpaceCommand(opts, configPath),
		// Service recipients (ADR-0104): an owner's device registers an
		// executor's public key, as this machine's enrolled device.
		newRecipientCommand(opts, configPath),
		newPeersCommand(opts, configPath),
		newEventsCommand(opts, configPath),
		newSystemCommand(opts, configPath),
	}
}

// MediaCommands are heyarr's own commands: the library, acquisition, playback
// and enrichment clients, renderer discovery, and `vault purge`.
func MediaCommands(opts Options, configPath *string) []*cobra.Command {
	return []*cobra.Command{
		// Renderer discovery is multicast on the local segment and needs
		// neither a controller nor a credential. An operator standing in the
		// living room can run it before Heyarr is configured at all.
		newRenderersCommand(opts, configPath),
		// `vault purge` is host administration like gc: it retires the legacy
		// vault pins a media node kept from before the split (#823). There is
		// no vault CLIENT here: that is Mnemosyne's (`mnemosyne vault`,
		// ADR-0107, #754).
		newVaultAdminCommand(opts, configPath),
		newLibraryCommand(opts, configPath),
		newDesiredCommand(opts, configPath),
		newStoresCommand(opts, configPath),
		newQualityProfileCommand(opts, configPath),
		newScanCommand(opts, configPath),
		newWorksCommand(opts, configPath),
		newAssetsCommand(opts, configPath),
		newPlayCommand(opts, configPath),
		newBlobsCommand(opts, configPath),
		newJobsCommand(opts, configPath),
		newSubtitlesCommand(opts, configPath),
		newProbeCommand(opts, configPath),
		newEnrichCommand(opts, configPath),
	}
}

func newVersionCommand(name string) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print build information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := buildinfo.Get()
			if asJSON {
				return emitJSON(cmd.OutOrStdout(), info)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s (%s, built %s, %s)\n",
				name, info.Version, info.Commit, info.Date, info.GoVersion)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit machine-readable JSON")
	return cmd
}

func newConfigCommand(printLong string, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect configuration",
	}
	print := &cobra.Command{
		Use:   "print",
		Short: "Print the fully resolved configuration",
		Long:  printLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadFromContext(cmd.Context(), *configPath)
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), cfg)
		},
	}
	// --redacted is accepted now and does nothing, because nothing in the
	// configuration is secret yet: credentials are argon2id-hashed in the
	// database (ADR-0011), never in this file. It exists so the habit of
	// reaching for it is already correct when provider credentials arrive in
	// Milestone 3.
	var redacted bool
	print.Flags().BoolVar(&redacted, "redacted", false,
		"hide secret values (no-op today — configuration holds no secrets)")
	cmd.AddCommand(print)
	return cmd
}

// Start is what a role command does once its configuration has loaded: log
// the starting line, build the roles and supervise them. It exists so both
// binaries' role commands share one shape and one supervisor (ADR-0002).
type Start struct {
	// Load loads the configuration from the resolved --config path.
	Load config.Loader
	// Starting is the first word of the starting and stopped lines:
	// "heyarr", "mnemosyne" or "mnemosyne worker".
	Starting string
	// Attrs are logged on the starting line after the build and node fields.
	Attrs func(cfg config.Config) []any
	// Roles builds the roles to supervise from the loaded configuration.
	Roles func(cfg config.Config, log *slog.Logger) ([]Role, error)
}

// RunRoles loads configuration, builds the roles s names and supervises them.
// Every role is constructed the same way regardless of how many are running,
// which is what keeps `heyarr all` honest about ADR-0002.
func RunRoles(ctx context.Context, opts Options, configPath string, s Start) error {
	opts = opts.withDefaults()
	cfg, err := s.Load(configPath)
	if err != nil {
		return err
	}
	if err := cfg.EnsureDataDir(); err != nil {
		return err
	}

	log := newLogger(cfg.Log, opts.Stderr)
	info := buildinfo.Get()
	attrs := []any{
		"version", info.Version,
		"commit", info.Commit,
		"go", info.GoVersion,
		"peer", cfg.Peer.Name,
		"site", cfg.Peer.Site,
		"data_dir", cfg.DataDir,
	}
	if s.Attrs != nil {
		attrs = append(attrs, s.Attrs(cfg)...)
	}
	log.Info(s.Starting+" starting", attrs...)

	roles, err := s.Roles(cfg, log)
	if err != nil {
		return err
	}
	err = supervise(ctx, log, opts.ShutdownGrace, roles...)
	log.Info(s.Starting + " stopped")
	return err
}

// exitError is an error that ends the process with a specific exit code.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

// WithExit makes err end the process with code rather than 1, for a command
// that documents its exit statuses (Mnemosyne's ref-addressed vault commands,
// internal/app/mnemosyne/vaultcmd). A nil err stays nil.
func WithExit(code int, err error) error {
	if err == nil {
		return nil
	}
	return &exitError{code: code, err: err}
}

// ExitCode is the process exit status Main uses for a failed command: the
// code WithExit gave it, else 1.
func ExitCode(err error) int {
	var coded *exitError
	if errors.As(err, &coded) {
		return coded.code
	}
	return 1
}

// Main is a binary's process entry point. It wires signal handling to context
// cancellation so that SIGTERM from systemd produces the same clean shutdown as
// Ctrl-C from a terminal.
func Main(newRoot func(Options) *cobra.Command) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := newRoot(Options{})
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", root.Name(), err)
		os.Exit(ExitCode(err))
	}
}
