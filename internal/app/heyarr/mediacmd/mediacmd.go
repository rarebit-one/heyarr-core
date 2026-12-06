// Package mediacmd is heyarr's own commands (#955): the library, acquisition,
// catalog, playback and enrichment clients, renderer discovery and control,
// and `vault purge`. They are heyarr's alone, so they live in its assembly
// rather than the shared command library (internal/cli), and cmd/mnemosyne
// links none of what they need — the renderer stack and the playback domain
// among it (scripts/link-guard.list, ADR-0107, #757).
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
