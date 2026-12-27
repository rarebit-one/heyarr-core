package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/void-which-binds-go/encryption"
	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaceopen"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultread"
)

// apiFetcher serves vaultread from the live node with GETs only. Fetch is
// for manifests and is capped; content goes through FetchRange a chunk at a
// time, so no whole file is ever held.
type apiFetcher struct{ c *apiclient.Client }

func (f apiFetcher) Fetch(ctx context.Context, blobID string) ([]byte, error) {
	bc, err := f.c.OpenBlobContent(ctx, blobID, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bc.Body.Close() }()
	if bc.Offset != 0 {
		return nil, fmt.Errorf("the node answered %s from offset %d, not 0", blobID, bc.Offset)
	}
	b, err := io.ReadAll(io.LimitReader(bc.Body, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxManifestBytes {
		return nil, fmt.Errorf("%s is too large to be a manifest; not read whole", blobID)
	}
	return b, nil
}

// FetchRange reads exactly [start, end) of a blob, skipping ahead if the node
// ignored the range (the vault CLI's blobFetcher contract).
func (f apiFetcher) FetchRange(ctx context.Context, blobID string, start, end int64) ([]byte, error) {
	if end < start {
		return nil, fmt.Errorf("range end %d is before start %d", end, start)
	}
	bc, err := f.c.OpenBlobContent(ctx, blobID, start)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bc.Body.Close() }()
	if skip := start - bc.Offset; skip > 0 {
		if _, err := io.CopyN(io.Discard, bc.Body, skip); err != nil {
			return nil, fmt.Errorf("skipping to offset %d of %s: %w", start, blobID, err)
		}
	} else if skip < 0 {
		return nil, fmt.Errorf("the node answered %s from offset %d, past %d", blobID, bc.Offset, start)
	}
	buf := make([]byte, end-start)
	if _, err := io.ReadFull(bc.Body, buf); err != nil {
		return nil, fmt.Errorf("reading [%d,%d) of %s: %w", start, end, blobID, err)
	}
	return buf, nil
}

// gen2HashQueue picks, from compare's unresolved.jsonl, the gen2 paths a
// content hash would help (the entry's own path and its candidates, for
// entries queued gen2-hash), resolved against gen2ls's listing. Only verified
// records can be hashed; the rest are returned as skipped with a reason.
func gen2HashQueue(rs []result, listing []gen2Record) (want []gen2Record, skipped []string) {
	byPath := map[string]gen2Record{}
	for _, r := range listing {
		byPath[normPath(r.Path)] = r
	}
	seen := map[string]bool{}
	for _, r := range rs {
		if !slices.Contains(r.Needs, needGen2Hash) {
			continue
		}
		for _, p := range append([]string{r.Path}, r.Candidates...) {
			p = normPath(p)
			if seen[p] {
				continue
			}
			seen[p] = true
			lr, ok := byPath[p]
			switch {
			case !ok:
				if p != normPath(r.Path) || len(r.Candidates) == 0 {
					skipped = append(skipped, p+": not in the gen2 listing")
				}
			case !lr.ManifestVerified:
				skipped = append(skipped, p+": manifest not verified ("+lr.ManifestError+")")
			default:
				want = append(want, lr)
			}
		}
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Path < want[j].Path })
	sort.Strings(skipped)
	return want, skipped
}

// gen2HashRecords decrypts each record's content from the live node, a chunk at
// a time, by its MANIFEST ID, and returns the BLAKE3 of the plaintext bound to
// that id. Frames are authenticated against the manifest (vaultframe file_id
// and index), so the hash is of exactly that write's bytes, whatever the path
// points at now. Plaintext is hashed in memory and never written.
func gen2HashRecords(ctx context.Context, f vaultread.BlobFetcher, keys []encryption.SpaceKey, want []gen2Record) ([]hashRecord, []error) {
	var (
		out  []hashRecord
		errs []error
	)
	for _, r := range want {
		h := hashing.New()
		var off int64
		ok := true
		for off < r.Size {
			n := min(int64(hashChunk), r.Size-off)
			pt, err := vaultread.ReadRangeWithKeys(ctx, f, keys, r.ManifestBlob, off, n)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: content at %d: %w", r.Path, off, err))
				ok = false
				break
			}
			if len(pt) == 0 {
				errs = append(errs, fmt.Errorf("%s: content read stalled at %d", r.Path, off))
				ok = false
				break
			}
			_, _ = h.Write(pt)
			clear(pt)
			off += int64(len(pt))
		}
		if ok {
			out = append(out, hashRecord{Path: r.Path, ManifestBlob: r.ManifestBlob, Size: r.Size, PlaintextHash: h.Sum().String()})
		}
	}
	return out, errs
}

// newGen2hashCommand builds `gen1ls gen2hash`: the gen2 counterpart of hash,
// authenticated as gen2ls is. It hashes only the verified gen2ls records that
// compare queued for a gen2 hash.
func newGen2hashCommand(open custodyFunc) *cobra.Command {
	var (
		cf                    cli.ClientFlags
		configPath, deviceDir string
		space, live, in, out  string
	)
	cmd := &cobra.Command{
		Use:   "gen2hash",
		Short: "Hash the live gen2 content of queued entries by their verified manifest ids (reads content; GETs only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for name, v := range map[string]string{"space": space, "live": live, "in": in, "out": out} {
				if v == "" {
					return fmt.Errorf("gen2hash: --%s is required", name)
				}
			}
			listing, err := readJSONL[gen2Record](live)
			if err != nil {
				return err
			}
			queued, err := readJSONL[result](in)
			if err != nil {
				return err
			}
			want, skipped := gen2HashQueue(queued, listing)
			ctx := cmd.Context()
			c, err := cf.NewClient(ctx, configPath)
			if err != nil {
				return err
			}
			cust, err := open(ctx, configPath, deviceDir)
			if err != nil {
				return fmt.Errorf("opening this device's custody: %w", err)
			}
			keys, err := gen2Keys(ctx, c, cust, space)
			if err != nil {
				return err
			}
			stderr := cmd.ErrOrStderr()
			fmt.Fprintf(stderr, "decrypting the gen2 content of %d manifests to hash it (in memory only); %d skipped\n", len(want), len(skipped))
			for _, s := range skipped {
				fmt.Fprintln(stderr, "skipped:", s)
			}
			recs, errs := gen2HashRecords(ctx, apiFetcher{c: c}, keys, want)
			for _, e := range errs {
				fmt.Fprintln(stderr, "gen2hash:", e)
			}
			if err := writeJSONLFile(out, recs); err != nil {
				return err
			}
			if len(errs) > 0 {
				return fmt.Errorf("%d of %d gen2 manifests could not be hashed", len(errs), len(want))
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cf.Register(cmd)
	cmd.Flags().StringVar(&configPath, "config", "", "heyarr/mnemosyne config (client address, token file, custody backend)")
	cmd.Flags().StringVar(&deviceDir, "device-dir", "", "this machine's device key directory (default: the platform default)")
	cmd.Flags().StringVar(&space, "space", "", "the gen2 vault space id")
	cmd.Flags().StringVar(&live, "live", "", "gen1ls gen2ls --out (the verified manifest ids to hash by)")
	cmd.Flags().StringVar(&in, "in", "", "compare's unresolved.jsonl; only entries queued for a gen2 hash are read")
	cmd.Flags().StringVar(&out, "out", "", "where to write the hashes (JSONL, created 0600); pass to compare --gen2-hashes")
	return cmd
}

// gen2Keys opens the gen2 space key with this device's custody, as vault ls
// does, and returns every epoch's key.
func gen2Keys(ctx context.Context, c *apiclient.Client, cust client.Custody, spaceID string) ([]encryption.SpaceKey, error) {
	mgr, found, err := spaceopen.Open(ctx, c, cust, spaceID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("this device (%s) holds no wrapped copy of gen2 space %s", cust.RecipientID(), spaceID)
	}
	keys, ok := mgr.Keys(spaceID)
	if !ok {
		return nil, errors.New("the gen2 space has no open keys")
	}
	return keys, nil
}

func runGen2hash(ctx context.Context, args []string, stdout, stderr io.Writer, open custodyFunc) error {
	cmd := newGen2hashCommand(open)
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd.ExecuteContext(ctx)
}
