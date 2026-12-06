// Package mediacmd is heyarr's own commands: renderer discovery and control,
// and `play` (#955). They are heyarr's alone, so they live in its assembly
// rather than the shared command library (internal/cli): cmd/mnemosyne links
// neither the renderer stack nor the playback domain through them
// (scripts/link-guard.list, ADR-0107, #757).
//
// It is assembled only by internal/app/heyarr, and reaches the shared CLI
// through its exported seams (cli.ClientFlags, cli.EmitJSON, …) only.
package mediacmd

import (
	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/cli"
)

// Commands are the commands of this package, for heyarr's root.
func Commands(opts cli.Options, configPath *string) []*cobra.Command {
	return []*cobra.Command{
		// Renderer discovery is multicast on the local segment and needs
		// neither a controller nor a credential. An operator standing in the
		// living room can run it before Heyarr is configured at all.
		newRenderersCommand(opts, configPath),
		newPlayCommand(opts, configPath),
	}
}
