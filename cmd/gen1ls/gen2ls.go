package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/void-which-binds-go/encryption"
	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaceopen"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultread"
)

// gen2Record is one live gen2 file as gen2ls lists it: the drive's current
// head at path, the manifest blob that head names, and the plaintext hash the
// SAME write recorded (mnemosyne-kmp#41; absent on earlier writes).
//
// ManifestVerified means gen2ls fetched that manifest from the live node,
// checked it against its BLAKE3 id, opened it with the space key, and found
// its plaintext size equal to the drive's. Only then does compare bind a hash
// to this entry.
type gen2Record struct {
	Path             string `json:"path"`
	Size             int64  `json:"size"`
	MTime            int64  `json:"mtime,omitempty"`
	ManifestBlob     string `json:"manifest_blob"`
	PlaintextHash    string `json:"plaintext_hash,omitempty"`
	ManifestVerified bool   `json:"manifest_verified"`
	ManifestError    string `json:"manifest_error,omitempty"`
}

// gen2Stats is gen2ls's account of the live read. Source is "live": it is the
// only gen2 listing besides `vault ls --json` that compare treats as
// authoritative, and only when Complete.
type gen2Stats struct {
	Source         string    `json:"source"`
	Space          string    `json:"space"`
	ListedAt       time.Time `json:"listed_at"`
	KeyEpoch       int       `json:"key_epoch"`
	Changes        int       `json:"changes"`
	Foreign        int       `json:"foreign_kind_changes"`
	Rejected       int       `json:"rejected_changes"`
	MissingParents int       `json:"missing_parents"`
	CompactionBase bool      `json:"compaction_base"`
	// ChangeSet is a digest of the sorted change ids the listing folded.
	// Concurrent is set when the node's change set (or compaction base)
	// differed when re-read after the manifest pass: gen2 changed during the
	// read, so the listing may name manifests that are no longer current.
	ChangeSet         string   `json:"change_set"`
	Concurrent        bool     `json:"concurrent_change"`
	Live              int      `json:"live"`
	LiveBytes         int64    `json:"live_bytes"`
	ManifestsVerified int      `json:"manifests_verified"`
	ManifestErrors    int      `json:"manifest_errors"`
	SizeMismatches    int      `json:"size_mismatches"`
	Complete          bool     `json:"complete"`
	IncompleteReasons []string `json:"incomplete_reasons,omitempty"`
}

const sourceLive = "live"

// gate sets Complete. A rejected change could be a delete the fold skipped (a
// path shown live that gen2 deleted), a missing parent or a compaction base
// means the change log alone is not the whole drive (vault ls replays changes
// only, too), and a listing not marked live is not one gen2ls made: any of
// these could make gen1 look covered when it is not. A manifest that fails to
// verify only unbinds its own entry, so it is reported but does not gate.
func (s *gen2Stats) gate() {
	s.IncompleteReasons = nil
	if s.Source != sourceLive {
		s.IncompleteReasons = append(s.IncompleteReasons, fmt.Sprintf("source is %q, not a live read", s.Source))
	}
	for _, c := range []struct {
		n    int
		what string
	}{
		{s.MissingParents, "parent change ids the node does not hold"},
		{s.Rejected, "drive changes rejected as malformed"},
	} {
		if c.n > 0 {
			s.IncompleteReasons = append(s.IncompleteReasons, fmt.Sprintf("%d %s", c.n, c.what))
		}
	}
	if s.CompactionBase {
		s.IncompleteReasons = append(s.IncompleteReasons, "the space was compacted against a snapshot; a change replay is not the whole drive")
	}
	if s.Concurrent {
		s.IncompleteReasons = append(s.IncompleteReasons, "gen2 changed during the read (its change set differed after the manifest pass); re-run with gen2 writers paused")
	}
	if s.ChangeSet == "" {
		s.IncompleteReasons = append(s.IncompleteReasons, "no change-set digest: not a complete gen2ls read")
	}
	s.Complete = len(s.IncompleteReasons) == 0
}

// listGen2 reads the gen2 space from the live node exactly as
// `mnemosyne vault ls` does (spaceopen.Open, then every change folded into a
// drive) and adds what vault ls does not print: each entry's current manifest
// id, verified by fetching and opening the manifest. Every call it makes is a
// GET (SpaceKeys, KeyHistory, SnapshotBase, Changes, blob content), and it
// reads no content blob. It re-reads the change set and compaction base after
// the manifest pass and marks the listing incomplete if either moved.
func listGen2(ctx context.Context, c *apiclient.Client, cust client.Custody, spaceID string, now time.Time) ([]gen2Record, gen2Stats, error) {
	stats := gen2Stats{Source: sourceLive, Space: spaceID, ListedAt: now.UTC()}
	mgr, found, err := spaceopen.Open(ctx, c, cust, spaceID)
	if err != nil {
		return nil, stats, err
	}
	if !found {
		return nil, stats, fmt.Errorf("this device (%s) holds no wrapped copy of gen2 space %s", cust.RecipientID(), spaceID)
	}
	if e, ok := mgr.Epoch(spaceID); ok {
		stats.KeyEpoch = e
	}
	if _, based, err := c.SnapshotBase(ctx, spaceID); err != nil {
		return nil, stats, fmt.Errorf("checking for a compaction base: %w", err)
	} else if based {
		stats.CompactionBase = true
	}
	ecs, err := c.Changes(ctx, spaceID)
	if err != nil {
		return nil, stats, err
	}
	stats.Changes = len(ecs)
	stats.ChangeSet = changeSetDigest(ecs)
	held := make(map[string]bool, len(ecs))
	for _, ec := range ecs {
		held[ec.ChangeID] = true
	}
	for _, ec := range ecs {
		for _, p := range ec.Parents {
			if !held[p] {
				stats.MissingParents++
			}
		}
	}
	changes := make([]crdt.DriveChange, 0, len(ecs))
	for _, ec := range ecs {
		ch, err := statesync.DecodeChange[crdt.DriveChange](mgr, ec)
		if err != nil {
			return nil, stats, fmt.Errorf("gen2 change %s: %w", ec.ChangeID, err)
		}
		if ch.Foreign() {
			stats.Foreign++
			continue
		}
		changes = append(changes, ch)
	}
	d := crdt.NewDrive()
	stats.Rejected = len(d.ApplyReport(changes...))

	keys, ok := mgr.Keys(spaceID)
	if !ok {
		return nil, stats, fmt.Errorf("gen2 space %s has no open keys", spaceID)
	}
	var out []gen2Record
	for _, e := range d.Resolved() {
		r := gen2Record{Path: e.Path, Size: e.Size, MTime: e.MTime, ManifestBlob: e.Blob, PlaintextHash: e.Meta.PlaintextHash}
		size, err := liveManifestSize(ctx, c, keys, e.Blob)
		switch {
		case err != nil:
			r.ManifestError = err.Error()
			stats.ManifestErrors++
		case size != e.Size:
			r.ManifestError = fmt.Sprintf("manifest plaintext size %d disagrees with the drive's %d", size, e.Size)
			stats.SizeMismatches++
		default:
			r.ManifestVerified = true
			stats.ManifestsVerified++
		}
		stats.Live++
		stats.LiveBytes += e.Size
		out = append(out, r)
	}
	// Re-read what the listing rests on. Changes are content-addressed, so an
	// unchanged id set is an unchanged log: any write, delete, replacement or
	// compaction during the manifest pass shows up here.
	again, err := c.Changes(ctx, spaceID)
	if err != nil {
		return nil, stats, fmt.Errorf("re-reading the change log: %w", err)
	}
	_, basedAgain, err := c.SnapshotBase(ctx, spaceID)
	if err != nil {
		return nil, stats, fmt.Errorf("re-checking for a compaction base: %w", err)
	}
	if changeSetDigest(again) != stats.ChangeSet || basedAgain != stats.CompactionBase {
		stats.Concurrent = true
	}
	stats.gate()
	return out, stats, nil
}

// changeSetDigest is the BLAKE3 of a change log's sorted ids.
func changeSetDigest(ecs []protocol.EncryptedChange) string {
	ids := make([]string, 0, len(ecs))
	for _, ec := range ecs {
		ids = append(ids, ec.ChangeID)
	}
	sort.Strings(ids)
	h := hashing.New()
	for _, id := range ids {
		_, _ = h.Write([]byte(id + "\n"))
	}
	return h.Sum().String()
}

// liveManifestSize fetches one manifest blob from the live node, reading at
// most maxManifestBytes (a manifest is a few hundred bytes; a longer body is
// refused unread, so a content blob is never pulled), verifies it against its
// id, opens it, and returns the plaintext size it records.
func liveManifestSize(ctx context.Context, c *apiclient.Client, keys []encryption.SpaceKey, blobID string) (int64, error) {
	bc, err := c.OpenBlobContent(ctx, blobID, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = bc.Body.Close() }()
	if bc.Offset != 0 {
		return 0, fmt.Errorf("the node answered from offset %d, not 0", bc.Offset)
	}
	sealed, err := io.ReadAll(io.LimitReader(bc.Body, maxManifestBytes+1))
	if err != nil {
		return 0, err
	}
	if len(sealed) > maxManifestBytes {
		return 0, errors.New("blob is too large to be a manifest; not read")
	}
	m, _, err := vaultread.OpenManifestWithKeys(keys, blobID, sealed)
	if err != nil {
		return 0, err
	}
	return m.PlaintextSize, nil
}

// newGen2lsCommand builds `gen1ls gen2ls`. It takes the vault CLI's own client
// flags (cli.ClientFlags: --addr, --token, --token-file, HEYARR_TOKEN, the data
// directory's token), so it authenticates exactly as `mnemosyne vault ls` does,
// and the vault CLI's custody (--config, --device-dir).
func newGen2lsCommand(open custodyFunc, now func() time.Time) *cobra.Command {
	var (
		cf                    cli.ClientFlags
		configPath, deviceDir string
		space, out, statsOut  string
	)
	cmd := &cobra.Command{
		Use:   "gen2ls",
		Short: "List the live gen2 vault with each entry's current, verified manifest id (read-only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for name, v := range map[string]string{"space": space, "out": out, "stats-out": statsOut} {
				if v == "" {
					return fmt.Errorf("gen2ls: --%s is required", name)
				}
			}
			ctx := cmd.Context()
			c, err := cf.NewClient(ctx, configPath)
			if err != nil {
				return err
			}
			cust, err := open(ctx, configPath, deviceDir)
			if err != nil {
				return fmt.Errorf("opening this device's custody: %w", err)
			}
			recs, stats, err := listGen2(ctx, c, cust, space, now())
			if err != nil {
				return err // nothing is written: a failed read leaves no partial listing
			}
			if err := writeJSONLFile(out, recs); err != nil {
				return err
			}
			if err := writeJSONFile(statsOut, stats); err != nil {
				return err
			}
			if err := writeJSON(cmd.ErrOrStderr(), stats); err != nil {
				return err
			}
			if !stats.Complete {
				return gateError{fmt.Sprintf("the gen2 listing is INCOMPLETE (%v); no coverage verdict can rest on it", stats.IncompleteReasons)}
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
	cmd.Flags().StringVar(&out, "out", "", "where to write the listing (JSONL, created 0600, never overwritten)")
	cmd.Flags().StringVar(&statsOut, "stats-out", "", "where to write the read's stats and completeness gate (JSON, 0600); compare requires it")
	return cmd
}

func runGen2ls(ctx context.Context, args []string, stdout, stderr io.Writer, open custodyFunc, now func() time.Time) error {
	cmd := newGen2lsCommand(open, now)
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd.ExecuteContext(ctx)
}
