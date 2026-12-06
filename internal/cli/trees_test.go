package cli

import "github.com/spf13/cobra"

// The command trees this package's tests drive: each binary's root and its
// commands, as its assembly builds them, short of the roles and of the
// commands defined outside this package. The roles, those commands — heyarr's
// media commands (internal/app/heyarr/mediacmd, #955), `mnemosyne vault`
// (internal/app/mnemosyne/vaultcmd, #957) — and the real roots, end to end,
// are tested where they are assembled (internal/app/heyarr,
// internal/app/mnemosyne), which this package cannot import (#757).

func newHeyarrTree(opts Options) *cobra.Command {
	return NewRoot(opts, Heyarr, func(opts Options, configPath *string) []*cobra.Command {
		return CommonCommands(opts, configPath)
	})
}

func newMnemosyneTree(opts Options) *cobra.Command {
	return NewRoot(opts, Mnemosyne, func(opts Options, configPath *string) []*cobra.Command {
		return CommonCommands(opts, configPath)
	})
}
