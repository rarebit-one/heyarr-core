// Package vaultcmd is `mnemosyne vault`: the vault client, Mnemosyne's alone
// (ADR-0107, #754, #957). It seals files and objects into a vault space on
// this device and reads them back; the vault codec (vaultframe, vaultread),
// the drive (vaultcrdt) and object refs (vaultref) are linked through here and
// nowhere else, so cmd/heyarr links none of them (scripts/link-guard.list).
//
// It is assembled only by internal/app/mnemosyne. heyarr's `vault` is the
// legacy pin purge (internal/app/heyarr/mediacmd, #823), which needs none of
// this.
package vaultcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/rarebit-one/void-which-binds-go/device"
	"github.com/rarebit-one/void-which-binds-go/hashing"
	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/recipientkey"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultcrdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultframe"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultread"
)

// New builds `mnemosyne vault` — the media-vault client (ADR-0021,
// ADR-0095, ADR-0096, ADR-0097). It is the reference client for the vault: an
// admin-blind, cross-site personal-media store whose bytes the peer holds only as
// ciphertext it cannot open.
//
// Like `space` it is a HYBRID (see internal/cli's newSpaceCommand): it talks to a running
// controller over /api/v1 (--config) AND holds this machine's device key
// (--device-dir). The split is the whole point — the peer stores the opaque
// ciphertext blobs, the encrypted drive changes and the opaque placement pins, and
// this device alone holds the space key that seals a file into frames and opens
// them back. A file is pushed as: seal the plaintext into fixed ciphertext frames
// under the space key (vaultframe), content-address and upload the content blob and
// the sealed manifest (both self-pin on upload), then write the manifest's blob id
// at a path in the space's DRIVE CRDT (vaultcrdt.Drive) as one encrypted change. Pulling
// reverses it: materialise the drive, resolve the path to its manifest blob, and
// range-read + decrypt the content frames (vaultread).
func New(opts cli.Options, configPath *string) *cobra.Command {
	vc := &vaultCustody{configPath: configPath}
	cmd := &cobra.Command{
		Use:   "vault",
		Short: "Push, pull and list files in an encrypted media vault (ADR-0021, ADR-0095)",
		Long: `Work with an encrypted media vault — a person's files as a path-addressed
drive whose bytes the peer holds only as ciphertext it cannot open.

A file is sealed into fixed ciphertext frames under the space key on THIS device
(never on the peer), content-addressed, and uploaded as opaque blobs; its manifest
blob id is then recorded at a vault path in the space's drive CRDT. Reading
reverses it entirely on the device. The peer stores ciphertext blobs, encrypted
drive changes and opaque placement pins, and can open none of it (Invariant 6).

Like the space commands these need both a running controller (--config) and this
machine's device key (--device-dir): the controller stores the ciphertext, the
device holds the only key that opens it.

An executor (ADR-0104) is not a device. It authenticates with its restricted
token and opens spaces with its sealed service-recipient key instead:
--sealed-key <file> (from ` + "`heyarr recipient init`" + `), its PIN read from the
systemd credential ` + recipientkey.DefaultPINCredential + ` or --pin-file. It sees only the
spaces an owner's device granted it, and decrypts only those wrapped for it.`,
	}
	cmd.PersistentFlags().StringVar(&vc.deviceDir, "device-dir", "",
		"where this machine's device key lives (default: your config directory; "+device.EnvDir+" overrides)")
	vc.override.Register(cmd)

	cmd.AddCommand(
		newVaultPushCommand(opts, configPath, vc),
		newVaultPullCommand(opts, configPath, vc),
		newVaultLsCommand(opts, configPath, vc),
		newVaultGetRefCommand(opts, configPath, vc),
		newVaultPutRefCommand(opts, configPath, vc),
	)
	vc.stderr = cmd.ErrOrStderr // cobra resolves it up to the root at call time
	return cmd
}

// vaultCustody is how a vault command opens space keys: this machine's device
// key by default, or the backend the --unwrapper/--sealed-key flags name.
// stderr resolves where best-effort wake warnings go when custody is selected,
// not when the command is built, so an embedder's later SetErr is honoured.
type vaultCustody struct {
	configPath *string
	deviceDir  string
	override   cli.CustodyOverride
	stderr     func() io.Writer
}

func (v *vaultCustody) selectCustody(ctx context.Context) (client.Custody, error) {
	w := io.Writer(os.Stderr)
	if v.stderr != nil {
		w = v.stderr()
	}
	return cli.SelectCustodyWith(ctx, v.configPath, v.deviceDir, &v.override, w)
}

// loadDrive materialises a space's vault DRIVE CRDT on this device: list the
// encrypted changes the peer holds, decrypt each under the space key into a
// vaultcrdt.DriveChange, and fold them into a fresh drive. It returns the drive and the
// changes (whose heads parent a new write). Unlike the playlist's `materialise`
// this takes no snapshot path — the drive's changes are replayed directly (the
// CRDT is idempotent and order-independent, so a full replay converges).
func loadDrive(ctx context.Context, c *apiclient.Client, mgr *client.Manager, spaceID string) (*vaultcrdt.Drive, []protocol.EncryptedChange, error) {
	changes, err := c.Changes(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	decoded, err := statesync.DecodeAllChanges[vaultcrdt.DriveChange](mgr, changes)
	if err != nil {
		return nil, nil, err
	}
	d := vaultcrdt.NewDrive()
	d.Apply(decoded...)
	return d, changes, nil
}

// blobFetcher adapts the API client to vaultread.BlobFetcher: Fetch reads a whole
// blob, FetchRange reads exactly [start, end). It backs both with the shared,
// honest GET /blobs/{hash}/content byte-range contract (blobs.go) — no vault-
// specific read route exists or is needed.
type blobFetcher struct{ c *apiclient.Client }

// Fetch returns a blob's whole bytes.
func (f blobFetcher) Fetch(ctx context.Context, blobID string) ([]byte, error) {
	bc, err := f.c.OpenBlobContent(ctx, blobID, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bc.Body.Close() }()
	return io.ReadAll(bc.Body)
}

// FetchRange returns a blob's bytes in the half-open range [start, end), the
// convention vaultframe/vaultread use. It asks the read route to resume from
// start; if the peer ignored the range (a 200, not a 206) the body begins at
// bc.Offset, so it discards the gap before reading exactly end-start bytes rather
// than returning the wrong window.
func (f blobFetcher) FetchRange(ctx context.Context, blobID string, start, end int64) ([]byte, error) {
	if end < start {
		return nil, fmt.Errorf("vault: range end %d is before start %d", end, start)
	}
	bc, err := f.c.OpenBlobContent(ctx, blobID, start)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bc.Body.Close() }()
	if skip := start - bc.Offset; skip > 0 {
		if _, err := io.CopyN(io.Discard, bc.Body, skip); err != nil {
			return nil, fmt.Errorf("vault: skipping to offset %d of %s: %w", start, blobID, err)
		}
	}
	buf := make([]byte, end-start)
	if _, err := io.ReadFull(bc.Body, buf); err != nil {
		return nil, fmt.Errorf("vault: reading [%d,%d) of %s: %w", start, end, blobID, err)
	}
	return buf, nil
}

// vaultPushView is the --json shape of `vault push`.
type vaultPushView struct {
	SpaceID      string `json:"space_id"`
	Path         string `json:"path"`
	ManifestBlob string `json:"manifest_blob"`
	ContentBlob  string `json:"content_blob"`
	Size         int64  `json:"size"`
	ChangeID     string `json:"change_id"`
}

func newVaultPushCommand(_ cli.Options, configPath *string, vc *vaultCustody) *cobra.Command {
	var (
		flags     cli.ClientFlags
		spaceID   string
		vaultPath string
	)
	cmd := &cobra.Command{
		Use:   "push <file>",
		Short: "Seal a local file into the vault and record it at a vault path",
		Long: `Seal a local file into fixed ciphertext frames under the space key on THIS
device, upload the content blob and the sealed manifest (both self-pin on upload,
so they are retained), and record the manifest's blob id at --path in the space's
drive CRDT as one encrypted change.

The plaintext is never uploaded — the frames and the manifest are sealed here; the
peer stores ciphertext it cannot open.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			filePath := args[0]
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *apiclient.Client) error {
				cust, err := vc.selectCustody(cmd.Context())
				if err != nil {
					return err
				}
				f, err := os.Open(filePath) //nolint:gosec // a user-named file to seal is the whole point
				if err != nil {
					return err
				}
				defer func() { _ = f.Close() }()
				info, err := f.Stat()
				if err != nil {
					return err
				}
				open := func(ctx context.Context) (*client.Manager, error) { return cli.OpenSpace(ctx, c, cust, spaceID) }
				view, err := vaultPutFresh(ctx, c, open, spaceID, vaultPath, f, info.ModTime().Unix())
				if err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), view)
				}
				fmt.Fprintf(cmd.OutOrStdout(),
					"pushed %s (%d bytes) to %s\n\n  manifest: %s\n  content:  %s\n  change:   %s\n",
					filePath, view.Size, view.Path, view.ManifestBlob, view.ContentBlob, view.ChangeID)
				return nil
			})
		},
	}
	flags.Register(cmd)
	cmd.Flags().StringVar(&spaceID, "space", "", "the vault's space id (required)")
	cmd.Flags().StringVar(&vaultPath, "path", "", "the vault path to write the file at (required)")
	_ = cmd.MarkFlagRequired("space")
	_ = cmd.MarkFlagRequired("path")
	return cmd
}

// vaultPut seals r under the space's current key, uploads the content blob and
// the sealed manifest, and records the manifest at vaultPath in the space's
// drive CRDT as one encrypted change parented on the current heads. The
// plaintext never leaves this process.
func vaultPut(ctx context.Context, c *apiclient.Client, mgr *client.Manager, spaceID, vaultPath string,
	r io.Reader, mtime int64,
) (vaultPushView, error) {
	// A write seals under the CURRENT key only (ADR-0103), and names that key's
	// epoch when it publishes, so the peer refuses it if a rotation lands first.
	sk, ok := mgr.SpaceKey(spaceID)
	if !ok {
		return vaultPushView{}, fmt.Errorf("this device does not hold the key for space %s", spaceID)
	}
	epoch, _ := mgr.Epoch(spaceID)

	// Seal the plaintext into ciphertext frames, holding the content blob in a
	// buffer so it can be content-addressed and uploaded. The manifest carries
	// the content blob's id (its BLAKE3, over the ciphertext) so a reader can
	// fetch it.
	var content bytes.Buffer
	m, err := vaultframe.Seal(sk, r, &content)
	if err != nil {
		return vaultPushView{}, err
	}
	if err := c.PutVaultBlob(ctx, m.Content, bytes.NewReader(content.Bytes())); err != nil {
		return vaultPushView{}, err
	}

	// Seal the manifest and content-address it the same way, so a drive entry
	// can reference it as a canonical blake3 blob id.
	sealed, err := vaultframe.SealManifest(sk, m)
	if err != nil {
		return vaultPushView{}, err
	}
	mh := hashing.New()
	_, _ = mh.Write(sealed)
	manifestID := mh.Sum().String()
	if err := c.PutVaultBlob(ctx, manifestID, bytes.NewReader(sealed)); err != nil {
		return vaultPushView{}, err
	}

	// Record the manifest blob at the vault path in the drive CRDT, then ship
	// the write as one encrypted change parented on the current heads.
	drive, changes, err := loadDrive(ctx, c, mgr, spaceID)
	if err != nil {
		return vaultPushView{}, err
	}
	change, err := drive.Put(vaultPath, manifestID, m.PlaintextSize, mtime)
	if err != nil {
		return vaultPushView{}, err
	}
	ec, err := statesync.EncodeChange(mgr, spaceID, protocol.Heads(changes), change)
	if err != nil {
		return vaultPushView{}, err
	}
	id, err := c.PutChangeAtEpoch(ctx, ec, epoch)
	if err != nil {
		return vaultPushView{}, err
	}
	// Only now, with the change accepted, are the two uploads named by
	// anything, so only now are they confirmed: a node with provisional upload
	// pins releases an unconfirmed upload after a day (ADR-0096 amendment,
	// #714). Confirming earlier would bring back the leak it exists to close.
	if err := confirmVaultUploads(ctx, c, m.Content, manifestID); err != nil {
		return vaultPushView{}, fmt.Errorf("the write was recorded as change %s, but %w — "+
			"push the file again within a day so the node keeps its bytes", id, err)
	}
	return vaultPushView{
		SpaceID: spaceID, Path: vaultPath, ManifestBlob: manifestID,
		ContentBlob: m.Content, Size: m.PlaintextSize, ChangeID: id,
	}, nil
}

// confirmVaultUploads confirms a write's uploads and fails unless each is now
// permanent on the node.
func confirmVaultUploads(ctx context.Context, c *apiclient.Client, blobs ...string) error {
	results, err := c.ConfirmVaultBlobs(ctx, blobs)
	if err != nil {
		return err
	}
	for _, r := range results {
		if r.Status != "confirmed" && r.Status != "already_permanent" {
			return fmt.Errorf("the node did not confirm blob %s (%s)", r.Blob, r.Status)
		}
	}
	return nil
}

// vaultPutFresh is vaultPut against a space that may be rotated mid-write
// (#712). It opens the space, seals and publishes; if the peer refuses the
// change because the key epoch moved on, it re-opens the space, rewinds r and
// seals once more under the new key. A second refusal is an error with nothing
// recorded in the drive. The blobs a refused attempt uploaded stay on the node
// with no change naming them — ciphertext under an unguessable id, so not a
// disclosure — and are never confirmed, so a node with provisional upload pins
// releases them to GC after a day (#714).
func vaultPutFresh(ctx context.Context, c *apiclient.Client, open func(context.Context) (*client.Manager, error),
	spaceID, vaultPath string, r io.ReadSeeker, mtime int64,
) (vaultPushView, error) {
	for attempt := 1; ; attempt++ {
		mgr, err := open(ctx)
		if err != nil {
			return vaultPushView{}, err
		}
		view, err := vaultPut(ctx, c, mgr, spaceID, vaultPath, r, mtime)
		if !apiclient.IsChangeKeyEpochMismatch(err) {
			return view, err
		}
		if attempt == maxVaultSealAttempts {
			return vaultPushView{}, fmt.Errorf("space %s was rotated again while this write was re-sealed; nothing was recorded, retry: %w", spaceID, err)
		}
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return vaultPushView{}, fmt.Errorf("rewinding to re-seal after a rotation: %w", err)
		}
	}
}

// maxVaultSealAttempts bounds vaultPutFresh: the first seal plus one re-seal
// after a rotation.
const maxVaultSealAttempts = 2

// vaultGet reads the file at vaultPath back, decrypting it on this machine
// with every key on the space's ring. errVaultPathAbsent and
// errVaultPathConflicted name the two refusals.
func vaultGet(ctx context.Context, c *apiclient.Client, mgr *client.Manager, spaceID, vaultPath string) ([]byte, error) {
	// Every key on the ring, newest first: a file pushed before a rotation is
	// sealed under the key of its epoch (ADR-0103).
	keys, ok := mgr.Keys(spaceID)
	if !ok {
		return nil, fmt.Errorf("this device does not hold the key for space %s", spaceID)
	}
	drive, _, err := loadDrive(ctx, c, mgr, spaceID)
	if err != nil {
		return nil, err
	}
	entry, ok := drive.Get(vaultPath)
	if !ok {
		return nil, fmt.Errorf("%w: %q in space %s", errVaultPathAbsent, vaultPath, spaceID)
	}
	if entry.Conflicted {
		return nil, fmt.Errorf("%w: vault path %q on space %s — resolve the conflict before pulling",
			errVaultPathConflicted, vaultPath, spaceID)
	}
	return vaultread.ReadAllWithKeys(ctx, blobFetcher{c: c}, keys, entry.Blob)
}

var (
	errVaultPathAbsent     = errors.New("no file at that vault path")
	errVaultPathConflicted = errors.New("conflicting versions")
)

func newVaultPullCommand(_ cli.Options, configPath *string, vc *vaultCustody) *cobra.Command {
	var (
		flags   cli.ClientFlags
		outPath string
	)
	cmd := &cobra.Command{
		Use:   "pull <space-id> <vault-path>",
		Short: "Read a file from the vault, decrypting it on this device",
		Long: `Materialise the space's drive, resolve the vault path to its manifest blob,
and read the file back by range-fetching and decrypting only that manifest's
content frames — all on this device. Write it to -o, or to stdout.

A path that is absent, or one that currently has more than one live version (a
conflict), is refused rather than guessing which bytes were meant.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			spaceID, vaultPath := args[0], args[1]
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *apiclient.Client) error {
				cust, err := vc.selectCustody(cmd.Context())
				if err != nil {
					return err
				}
				mgr, err := cli.OpenSpace(ctx, c, cust, spaceID)
				if err != nil {
					return err
				}
				data, err := vaultGet(ctx, c, mgr, spaceID, vaultPath)
				if err != nil {
					return err
				}
				if outPath == "" || outPath == "-" {
					_, err := cmd.OutOrStdout().Write(data)
					return err
				}
				if err := os.WriteFile(outPath, data, 0o600); err != nil {
					return err
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "wrote %d bytes to %s\n", len(data), outPath)
				return nil
			})
		},
	}
	flags.Register(cmd)
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "write to this file instead of stdout")
	return cmd
}

// vaultEntryView is one live vault file in the --json shape of `vault ls`.
// Mime and TakenAt come from the entry's optional metadata (ADR-0113) and are
// omitted when the writer recorded none.
type vaultEntryView struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Mime       string `json:"mime,omitempty"`
	TakenAt    int64  `json:"taken_at,omitempty"`
	Conflicted bool   `json:"conflicted"`
}

func newVaultLsCommand(_ cli.Options, configPath *string, vc *vaultCustody) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:   "ls <space-id>",
		Short: "List the live files in a vault",
		Long: `Materialise the space's drive on this device and list its live files — each
file's vault path, plaintext size, content type (when its writer recorded one),
and whether the path is currently conflicted (more than one live version).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			spaceID := args[0]
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *apiclient.Client) error {
				cust, err := vc.selectCustody(cmd.Context())
				if err != nil {
					return err
				}
				mgr, err := cli.OpenSpace(ctx, c, cust, spaceID)
				if err != nil {
					return err
				}
				drive, _, err := loadDrive(ctx, c, mgr, spaceID)
				if err != nil {
					return err
				}
				entries := drive.List()
				if flags.JSON() {
					views := make([]vaultEntryView, 0, len(entries))
					for _, e := range entries {
						views = append(views, vaultEntryView{
							Path: e.Path, Size: e.Size, Mime: e.Meta.Mime, TakenAt: e.Meta.TakenAt, Conflicted: e.Conflicted,
						})
					}
					return cli.EmitJSON(cmd.OutOrStdout(), views)
				}
				if len(entries) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "(empty vault)")
					return nil
				}
				t := cli.NewTable("PATH", "SIZE", "TYPE", "CONFLICTED")
				for _, e := range entries {
					conflicted := ""
					if e.Conflicted {
						conflicted = "conflicted"
					}
					t.Add(e.Path, fmt.Sprintf("%d", e.Size), e.Meta.Mime, conflicted)
				}
				return t.Render(cmd.OutOrStdout(), "(empty vault)")
			})
		},
	}
	flags.Register(cmd)
	return cmd
}
