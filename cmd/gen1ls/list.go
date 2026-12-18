package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rarebit-one/void-which-binds-go/encryption"
	"github.com/rarebit-one/void-which-binds-go/hashing"
	"golang.org/x/text/unicode/norm"

	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultread"
)

// maxManifestBytes caps what list will read as a manifest. A sealed manifest is
// a few hundred bytes of JSON; anything near this size is not one, and refusing
// it guarantees list never pulls a content blob into memory.
const maxManifestBytes = 1 << 20

// Entry states.
const (
	stateLive    = "live"
	stateDeleted = "deleted"
)

// entry is one gen1 drive file, as list emits it: plaintext metadata decrypted
// on this machine, plus the ciphertext blob ids a restore would need. A deleted
// entry is a path the log once held whose last write was tombstoned; its blobs
// are the last put's.
type entry struct {
	State         string   `json:"state"`
	Path          string   `json:"path"`
	Size          int64    `json:"size"`
	MTime         int64    `json:"mtime,omitempty"`
	PlaintextHash string   `json:"plaintext_hash,omitempty"`
	Mime          string   `json:"mime,omitempty"`
	ManifestBlob  string   `json:"manifest_blob"`
	ContentBlob   string   `json:"content_blob,omitempty"`
	ThumbnailBlob string   `json:"thumbnail_blob,omitempty"`
	SidecarBlob   string   `json:"sidecar_blob,omitempty"`
	MissingBlobs  []string `json:"missing_blobs,omitempty"`
	ManifestError string   `json:"manifest_error,omitempty"`
	SizeMismatch  bool     `json:"size_mismatch,omitempty"`
}

// blobs are the entry's ciphertext blob ids, manifest first.
func (e entry) blobs() []string {
	var out []string
	for _, b := range []string{e.ManifestBlob, e.ContentBlob, e.ThumbnailBlob, e.SidecarBlob} {
		if b != "" {
			out = append(out, b)
		}
	}
	return out
}

// listStats is list's account of what it read, for the operator to judge
// whether the listing is complete.
type listStats struct {
	Space          string `json:"space"`
	KeyEpoch       int    `json:"key_epoch"`
	Changes        int    `json:"changes"`
	Foreign        int    `json:"foreign_kind_changes"`
	Rejected       int    `json:"rejected_changes"`
	MissingParents int    `json:"missing_parents"`
	Snapshots      int    `json:"snapshots"`
	Live           int    `json:"live"`
	LiveBytes      int64  `json:"live_bytes"`
	Deleted        int    `json:"deleted"`
	ManifestErrors int    `json:"manifest_errors"`
	SizeMismatches int    `json:"size_mismatches"`
	EntriesMissing int    `json:"entries_with_missing_blobs"`
	// Complete is the gate compare enforces: no missing parent, no rejected
	// change, no manifest that failed to open, no manifest whose size disagrees
	// with the drive. Any of them means the listing may not be the whole vault
	// or may not describe its bytes, so no coverage verdict can rest on it.
	Complete          bool     `json:"complete"`
	IncompleteReasons []string `json:"incomplete_reasons,omitempty"`
}

// gate sets Complete and the reasons it is not.
func (s *listStats) gate() {
	s.IncompleteReasons = nil
	for _, c := range []struct {
		n    int
		what string
	}{
		{s.MissingParents, "parent change ids absent from the database (compacted or cut log)"},
		{s.Rejected, "drive changes rejected as malformed"},
		{s.ManifestErrors, "manifests that could not be read or opened"},
		{s.SizeMismatches, "manifests whose plaintext size disagrees with the drive"},
	} {
		if c.n > 0 {
			s.IncompleteReasons = append(s.IncompleteReasons, fmt.Sprintf("%d %s", c.n, c.what))
		}
	}
	s.Complete = len(s.IncompleteReasons) == 0
}

// casPath is where a blob's bytes sit under a CAS root: the layout
// storagefabric/cas.FS.blobPath writes, blobs/blake3/<2 hex>/<2 hex>/<hex>.
func casPath(root, blobID string) (string, error) {
	h, err := hashing.Parse(blobID)
	if err != nil {
		return "", err
	}
	hex := h.Hex()
	return filepath.Join(root, "blobs", hashing.Algorithm, hex[0:2], hex[2:4], hex), nil
}

// openSpace opens the space key from the frozen database with this device's
// custody, the way spaceopen.Open does over the API: the copy wrapped for this
// device, refused if it seals a superseded epoch, plus the key history.
func openSpace(ctx context.Context, st *store, spaceID string, cust client.Custody) (*client.Manager, int, error) {
	mine := cust.RecipientID()
	wrapped, epoch, found, err := st.wrappedFor(ctx, spaceID, mine)
	if err != nil {
		return nil, 0, err
	}
	if !found {
		rs, _ := st.recipients(ctx, spaceID)
		ids := make([]string, 0, len(rs))
		for _, r := range rs {
			ids = append(ids, r.Recipient)
		}
		return nil, 0, fmt.Errorf("gen1ls: this device (%s) holds no wrapped copy of space %s; it is wrapped for %v", mine, spaceID, ids)
	}
	current, err := st.keyEpoch(ctx, spaceID)
	if err != nil {
		return nil, 0, err
	}
	if epoch != current {
		return nil, 0, fmt.Errorf("gen1ls: this device's copy of space %s seals epoch %d but the space is at epoch %d (ADR-0103)", spaceID, epoch, current)
	}
	hist, err := st.history(ctx, spaceID, current)
	if err != nil {
		return nil, 0, err
	}
	mgr := client.New()
	if err := mgr.OpenWithHistory(spaceID, wrapped, current, hist, cust); err != nil {
		return nil, 0, err
	}
	return mgr, current, nil
}

// listSpace decrypts the space's drive changes from the frozen database, folds
// them, and returns every live file (conflicts relocated, as a client renders
// them) and every deleted path. It opens each entry's manifest blob from the
// CAS to name its content blob and check its size; it never reads content.
func listSpace(ctx context.Context, st *store, casRoot, spaceID string, cust client.Custody) ([]entry, listStats, error) {
	stats := listStats{Space: spaceID}
	mgr, epoch, err := openSpace(ctx, st, spaceID, cust)
	if err != nil {
		return nil, stats, err
	}
	stats.KeyEpoch = epoch
	if stats.Snapshots, err = st.snapshotCount(ctx, spaceID); err != nil {
		return nil, stats, err
	}
	ecs, err := st.changes(ctx, spaceID)
	if err != nil {
		return nil, stats, err
	}
	stats.Changes = len(ecs)

	// A parent the database does not hold means the log was compacted or cut:
	// the fold below would then miss whatever those changes wrote.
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
		c, err := statesync.DecodeChange[crdt.DriveChange](mgr, ec)
		if err != nil {
			return nil, stats, fmt.Errorf("gen1ls: change %s: %w", ec.ChangeID, err)
		}
		if c.Foreign() {
			stats.Foreign++
			continue
		}
		changes = append(changes, c)
	}
	d := crdt.NewDrive()
	stats.Rejected = len(d.ApplyReport(changes...))

	var out []entry
	for _, e := range d.Resolved() {
		out = append(out, entry{
			State: stateLive, Path: e.Path, Size: e.Size, MTime: e.MTime,
			PlaintextHash: e.Meta.PlaintextHash, Mime: e.Meta.Mime, ManifestBlob: e.Blob,
			ThumbnailBlob: e.Meta.Thumbnail, SidecarBlob: e.Meta.Sidecar,
		})
		stats.Live++
		stats.LiveBytes += e.Size
	}
	out = append(out, deletedEntries(d, changes)...)
	stats.Deleted = len(out) - stats.Live

	keys, ok := mgr.Keys(spaceID)
	if !ok {
		return nil, stats, fmt.Errorf("gen1ls: space %s has no open keys", spaceID)
	}
	for i := range out {
		e := &out[i]
		m, err := readManifest(casRoot, keys, e.ManifestBlob)
		if err != nil {
			e.ManifestError = err.Error()
			stats.ManifestErrors++
		} else {
			e.ContentBlob = m.content
			if m.size != e.Size {
				e.SizeMismatch = true
				stats.SizeMismatches++
			}
		}
		for _, b := range e.blobs() {
			p, err := casPath(casRoot, b)
			if err != nil {
				e.MissingBlobs = append(e.MissingBlobs, b)
				continue
			}
			if _, err := os.Stat(p); err != nil {
				e.MissingBlobs = append(e.MissingBlobs, b)
			}
		}
		if len(e.MissingBlobs) > 0 {
			stats.EntriesMissing++
		}
	}
	stats.gate()
	return out, stats, nil
}

// deletedEntries are the paths some valid put named that the converged drive no
// longer shows, each with the blobs of its greatest put by (At, Writer).
func deletedEntries(d *crdt.Drive, changes []crdt.DriveChange) []entry {
	last := map[string]crdt.DriveChange{}
	for _, c := range changes {
		if c.Op != crdt.OpPut || c.Validate() != nil {
			continue
		}
		if _, live := d.Get(c.Path); live {
			continue
		}
		key := normPath(c.Path)
		if prev, ok := last[key]; ok && (prev.At > c.At || (prev.At == c.At && prev.Writer >= c.Writer)) {
			continue
		}
		last[key] = c
	}
	paths := make([]string, 0, len(last))
	for p := range last {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]entry, 0, len(paths))
	for _, p := range paths {
		c := last[p]
		out = append(out, entry{
			State: stateDeleted, Path: p, Size: c.Size, MTime: c.MTime,
			PlaintextHash: c.PlaintextHash, Mime: c.Mime, ManifestBlob: c.Blob,
			ThumbnailBlob: c.Thumbnail, SidecarBlob: c.Sidecar,
		})
	}
	return out
}

// normPath is the drive's path rule (crdt.normalisePath, ADR-0095): NFC,
// forward slashes, cleaned, no leading slash. Both generations' paths are put
// through it before they are compared.
func normPath(p string) string {
	p = norm.NFC.String(p)
	return strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(p, "\\", "/")), "/")
}

type manifestInfo struct {
	content string
	size    int64
}

// readManifest opens one manifest blob from the CAS. The blob is verified
// against its id before it is opened (vaultread.OpenManifestWithKeys).
func readManifest(casRoot string, keys []encryption.SpaceKey, blobID string) (manifestInfo, error) {
	p, err := casPath(casRoot, blobID)
	if err != nil {
		return manifestInfo{}, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return manifestInfo{}, err
	}
	if fi.Size() > maxManifestBytes {
		return manifestInfo{}, errors.New("blob is too large to be a manifest; not read")
	}
	sealed, err := os.ReadFile(p) // #nosec G304 -- a blob path under the CAS root the operator named, size-capped above
	if err != nil {
		return manifestInfo{}, err
	}
	m, _, err := vaultread.OpenManifestWithKeys(keys, blobID, sealed)
	if err != nil {
		return manifestInfo{}, err
	}
	return manifestInfo{content: m.Content, size: m.PlaintextSize}, nil
}
