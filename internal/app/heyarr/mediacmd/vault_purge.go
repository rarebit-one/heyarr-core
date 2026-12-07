package mediacmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/rarebit-one/void-which-binds-go/hashing"
	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/persistence/vaultpurge"
)

// newVaultAdminCommand builds `heyarr vault`, which on heyarr holds only host
// administration for the vault data a media node kept from before the vault
// moved to the personal profile (ADR-0107, #754). The vault client itself is
// Mnemosyne's (`mnemosyne vault`).
func newVaultAdminCommand(opts cli.Options, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vault",
		Short: "Retire the legacy vault data a media node still holds (#823)",
		Long: `Host administration for the vault blobs a media node kept from before the
vault moved to the personal profile (ADR-0107). The vault client is Mnemosyne's
("mnemosyne vault"); heyarr serves media.`,
		// Runnable, so NoArgs is enforced: a client verb such as `heyarr vault ls`
		// is an unknown command here rather than a silent help page.
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newVaultPurgeCommand(opts, configPath))
	return cmd
}

func newVaultPurgeCommand(_ cli.Options, configPath *string) *cobra.Command {
	var (
		yes    bool
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "purge",
		Short: "Release every legacy vault placement pin so GC can reclaim it (#823)",
		Long: `Remove every placement pin and every placement taken from a sibling on this
media node, recording release intent for each blob nothing else wants (#779,
ADR-0114), so a later "heyarr gc --honour-releases --apply" can reclaim its
last copy.

On a media node every placement pin and taken placement is legacy vault: the
media profile mounts no vault routes and runs no placement exchange. Since no
device or sibling can reach them any more, nothing else would ever release
them, and GC's last-copy rule would keep the bytes forever.

Bytes from an upload that predates their catalog row (#659) are adopted first,
so their release waits out the grace window like any other.

Library media is never released. A pin on a blob that an asset, a scanned
library file or a ready thumbnail reaches is removed, and the bytes stay.

Like gc, this works on this node's database directly, as host administration,
and changes nothing unless you pass --yes. Run it as the service's user.

After a real run:

  heyarr gc --honour-releases --apply    starts each released blob's grace window
  (wait out the window; the default is a week)
  heyarr gc --honour-releases --apply    reclaims them, with the basis "released"

It refuses on the personal profile, where pins are devices' live retention
decisions.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadFromContext(cmd.Context(), *configPath)
			if err != nil {
				return err
			}
			if cfg.Profile == config.ProfilePersonal {
				return fmt.Errorf("vault purge: refused on the personal profile, where placement " +
					"pins are devices' live retention decisions; it retires a media node's legacy " +
					"vault pins (#823)")
			}
			return cli.WithHost(cmd.Context(), *configPath, func(ctx context.Context, h cli.Host) error {
				// The catalog is the ledger: its embedded corestore decides
				// release intent with the media check (#958).
				purger, err := vaultpurge.New(vaultpurge.Options{DB: h.DB, Events: h.Events, Ledger: h.Catalog})
				if err != nil {
					return err
				}
				var p vaultpurge.PinPurge
				if yes {
					p, err = purger.Purge(ctx, heldIn(h.Store))
				} else {
					p, err = purger.Preview(ctx, heldIn(h.Store))
				}
				if err != nil {
					return err
				}
				return printPinPurge(cmd.OutOrStdout(), p, !yes, asJSON)
			})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "remove the pins; without it nothing is changed")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit machine-readable JSON")
	return cmd
}

// heldIn reports the bytes this node's own store holds for a hash, so the purge
// can adopt pinned bytes that have no catalog row.
func heldIn(store *cas.FS) vaultpurge.HeldSize {
	return func(ctx context.Context, hash string) (int64, bool, error) {
		h, err := hashing.Parse(hash)
		if err != nil {
			return 0, false, err
		}
		d, err := store.Stat(ctx, h)
		switch {
		case errors.Is(err, cas.ErrNotFound):
			return 0, false, nil
		case err != nil:
			return 0, false, err
		}
		return d.Size, true, nil
	}
}

func printPinPurge(w io.Writer, p vaultpurge.PinPurge, dryRun, asJSON bool) error {
	if asJSON {
		return cli.EmitJSON(w, struct {
			DryRun bool `json:"dry_run"`
			vaultpurge.PinPurge
		}{dryRun, p})
	}
	if dryRun {
		fmt.Fprintf(w, "vault purge (dry run — nothing was changed)\n\n")
		fmt.Fprintf(w, "  placement pins      %d\n", p.Pins)
		fmt.Fprintf(w, "  taken placements    %d\n", p.Taken)
		fmt.Fprintf(w, "  blobs               %d\n", p.Blobs)
		fmt.Fprintf(w, "  bytes               %d\n", p.Bytes)
		fmt.Fprintf(w, "  would be adopted    %d\n", p.Adopted)
		fmt.Fprintf(w, "  would be released   %d\n", p.Releasable)
		fmt.Fprintf(w, "  still wanted        %d\n", p.StillWanted)
	} else {
		fmt.Fprintf(w, "vault purge (applied)\n\n")
		fmt.Fprintf(w, "  pins removed        %d\n", p.Pins)
		fmt.Fprintf(w, "  placements retired  %d\n", p.Taken)
		fmt.Fprintf(w, "  blobs               %d\n", p.Blobs)
		fmt.Fprintf(w, "  bytes               %d\n", p.Bytes)
		fmt.Fprintf(w, "  adopted             %d\n", p.Adopted)
		fmt.Fprintf(w, "  released            %d\n", p.Releasable)
		fmt.Fprintf(w, "  still wanted        %d\n", p.StillWanted)
	}
	if p.StillWanted > 0 {
		fmt.Fprintf(w, "\nStill wanted: an asset, a scanned library file or a ready thumbnail reaches\n"+
			"them, so they are unpinned but not released. Library media is never released.\n")
	}
	switch {
	case dryRun && p.Pins+p.Taken > 0:
		fmt.Fprintf(w, "\nNothing was removed. Re-run with --yes to remove the pins and record the releases.\n")
	case !dryRun && p.Releasable > 0:
		fmt.Fprintf(w, "\nNext:\n"+
			"  heyarr gc --honour-releases --apply    starts the grace window (%s by default)\n"+
			"  then, after the window:\n"+
			"  heyarr gc --honour-releases --apply    reclaims them, with the basis \"released\"\n",
			integrity.DefaultGrace)
	case p.Pins+p.Taken == 0:
		fmt.Fprintf(w, "\nNo placement pins or taken placements: there is nothing to purge.\n")
	}
	return nil
}
