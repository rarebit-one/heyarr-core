// Package devicecmd is heyarr's own `device` subcommands: `device mcp`, the
// Personal MCP (§73), and `device gateway`, the device-side Subsonic gateway
// (ADR-0051). Both serve heyarr's media state — playlists, starred, history,
// reading positions — so only cmd/heyarr carries them; Mnemosyne's `device`
// tree does not (#757). The shared `device` command is internal/cli's.
package devicecmd

import (
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/device/devicekeys"
	"github.com/rarebit-one/heyarr-core/internal/device/personalmcp"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/spf13/cobra"
)

// MCP builds `heyarr device mcp`: the Personal MCP (§73) on this machine.
//
// Local stdio, and deliberately not a tool on the controller's MCP: §72 says
// controller-side MCP cannot decrypt user artifacts, and a controller tool that
// managed device keys would put the private key on the server. See ADR-0032.
func MCP(_ cli.Options, dir *string) *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the Personal MCP for this machine's device key and personal state (§73)",
		Long: `Serve the Personal MCP over stdio, for an agent running on THIS machine.

This is not the Heyarr MCP. The Heyarr MCP is served by the controller and
covers the library, acquisition, peers and playback; it cannot see private
state and never will (§72). This one runs here and exposes the key-management
verbs this device can perform.

With --config it also exposes the READ tools over your encrypted personal state
(§73) — your playlists, starred items, listening history and reading positions:
it fetches the ciphertext from the controller, unwraps the space key with THIS
device's key, and decrypts and merges the matching CRDT locally — the controller
sees only ciphertext and can read none of it. Without --config it serves the
device-key tools alone.

It speaks newline-delimited JSON-RPC 2.0 on stdin and stdout, so configure your
agent to launch it as a command rather than to dial a URL. Nothing but protocol
messages goes to stdout.

On a device whose keys are held in a sealed file, the first read that unwraps
asks for the passphrase on the terminal (never on stdin, which carries the
protocol), or reads ` + devicekeys.PassphraseFileEnvVar + ` when it is set — which
an agent-launched server with no terminal needs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, err := cli.OpenDeviceStore(*dir)
			if err != nil {
				return err
			}
			opts := personalmcp.Options{
				Store:   store,
				Version: buildinfo.Get().Version,
				Stdin:   cmd.InOrStdin(),
				Stdout:  cmd.OutOrStdout(),
			}
			// With a controller configured, wire the read-over-real-state tools.
			// The decrypt happens here, on the device; the controller only ever
			// serves ciphertext (§72, §73).
			if configPath != "" {
				var flags cli.ClientFlags
				c, err := flags.NewClient(cmd.Context(), configPath)
				if err != nil {
					return err
				}
				cust, err := cli.SelectCustody(cmd.Context(), &configPath, *dir, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				opts.PersonalState = personalStateReader{cli.NewSpaceReader(cmd.Context(), c, cust)}
			}
			srv, err := personalmcp.New(opts)
			if err != nil {
				return err
			}
			// Readiness on stderr, never stdout: on this transport a stray
			// line of prose on stdout is a protocol error.
			fmt.Fprintf(cmd.ErrOrStderr(), "heyarr personal mcp: serving %s over stdio (%d tools)\n",
				store.Dir(), len(srv.Names()))
			return srv.Serve(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "",
		"connect to this controller to expose the read tools over your encrypted personal state (§73)")
	return cmd
}

// personalStateReader adapts the device-side decrypt path (cli.SpaceReader)
// to the Personal MCP's read tools: the CRDTs it merges on this device, in the
// shapes the tools answer with.
type personalStateReader struct{ r cli.SpaceReader }

func (p personalStateReader) Playlist(spaceID string) ([]string, error) { return p.r.Playlist(spaceID) }

func (p personalStateReader) Starred(spaceID string) ([]string, error) { return p.r.Starred(spaceID) }

// History returns the recent/frequent/now-playing views a stock client asks
// for, from the play log decrypted on this device (§46, §72).
func (p personalStateReader) History(spaceID string) (personalmcp.PlayHistory, error) {
	log, err := p.r.PlayLog(spaceID)
	if err != nil {
		return personalmcp.PlayHistory{}, err
	}
	return playHistory(log), nil
}

func playHistory(log *crdt.PlayLog) personalmcp.PlayHistory {
	var recent []string
	for _, e := range log.Recent() {
		recent = append(recent, e.ID)
	}
	var frequent []personalmcp.ItemCount
	for _, e := range log.Frequent() {
		frequent = append(frequent, personalmcp.ItemCount{ID: e.ID, Count: e.Count})
	}
	now, _ := log.NowPlaying()
	return personalmcp.PlayHistory{Recent: recent, Frequent: frequent, NowPlaying: now}
}

// ReadingPositions returns each publication's latest position, decrypted on
// this device (§45, §72).
func (p personalStateReader) ReadingPositions(spaceID string) ([]personalmcp.ReadingPosition, error) {
	positions, err := p.r.ReadingPositions(spaceID)
	if err != nil {
		return nil, err
	}
	return readingPositions(positions), nil
}

func readingPositions(positions *crdt.ReadingPositions) []personalmcp.ReadingPosition {
	var out []personalmcp.ReadingPosition
	for _, e := range positions.All() {
		out = append(out, personalmcp.ReadingPosition{PubID: e.PubID, Position: e.Position})
	}
	return out
}
