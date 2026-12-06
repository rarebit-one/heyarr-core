package psharness

import (
	"bytes"
	"context"
	"io"
	"sort"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	psclient "github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaceopen"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultcrdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultframe"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultread"
)

// A vault drive's content, written and read at the codec level, for a test of
// something other than the vault client — a rotation, a revocation sweep —
// that needs a vault space with a file in it. The vault client itself, which
// does the same through `mnemosyne vault`, is tested in
// internal/app/mnemosyne/vaultcmd.

// SealFile seals data into the vault space under the key mgr holds for it —
// which may be a superseded one, as a device that has not yet seen a
// rotation would — uploads the content blob and the sealed manifest, and
// records the manifest at path in the space's drive as one change, parented on
// the current heads.
func (h *Harness) SealFile(mgr *psclient.Manager, spaceID, path string, data []byte) {
	h.T.Helper()
	key, ok := mgr.SpaceKey(spaceID)
	if !ok {
		h.T.Fatalf("the manager holds no key for space %s", spaceID)
	}
	var content bytes.Buffer
	m, err := vaultframe.Seal(key, bytes.NewReader(data), &content)
	if err != nil {
		h.T.Fatal(err)
	}
	if err := h.Client.PutVaultBlob(h.Ctx, m.Content, bytes.NewReader(content.Bytes())); err != nil {
		h.T.Fatal(err)
	}
	sealed, err := vaultframe.SealManifest(key, m)
	if err != nil {
		h.T.Fatal(err)
	}
	mh := hashing.New()
	_, _ = mh.Write(sealed)
	manifestID := mh.Sum().String()
	if err := h.Client.PutVaultBlob(h.Ctx, manifestID, bytes.NewReader(sealed)); err != nil {
		h.T.Fatal(err)
	}
	drive, changes := h.drive(mgr, spaceID)
	ch, err := drive.Put(path, manifestID, m.PlaintextSize, 1)
	if err != nil {
		h.T.Fatal(err)
	}
	ec, err := statesync.EncodeChange(mgr, spaceID, protocol.Heads(changes), ch)
	if err != nil {
		h.T.Fatal(err)
	}
	if _, err := h.Client.PutChange(h.Ctx, ec); err != nil {
		h.T.Fatal(err)
	}
}

// ReadFile opens the space afresh as the device in DeviceDir — key history
// and all — and reads the file at path back, decrypting it with every key on
// the ring.
func (h *Harness) ReadFile(spaceID, path string) []byte {
	h.T.Helper()
	mgr := h.open(spaceID)
	drive, _ := h.drive(mgr, spaceID)
	entry, ok := drive.Get(path)
	if !ok || entry.Conflicted {
		h.T.Fatalf("vault path %q in space %s: present %v, conflicted %v", path, spaceID, ok, entry.Conflicted)
	}
	keys, _ := mgr.Keys(spaceID)
	data, err := vaultread.ReadAllWithKeys(h.Ctx, fetcher{h}, keys, entry.Blob)
	if err != nil {
		h.T.Fatal(err)
	}
	return data
}

// ListFiles opens the space afresh and lists its drive's live paths, sorted.
func (h *Harness) ListFiles(spaceID string) []string {
	h.T.Helper()
	drive, _ := h.drive(h.open(spaceID), spaceID)
	var paths []string
	for _, e := range drive.List() {
		paths = append(paths, e.Path)
	}
	sort.Strings(paths)
	return paths
}

func (h *Harness) open(spaceID string) *psclient.Manager {
	h.T.Helper()
	mgr, found, err := spaceopen.Open(h.Ctx, h.Client, h.Custody(), spaceID)
	if err != nil {
		h.T.Fatal(err)
	}
	if !found {
		h.T.Fatalf("this device cannot read space %s", spaceID)
	}
	return mgr
}

// drive folds every change the controller holds for the space into a drive.
func (h *Harness) drive(mgr *psclient.Manager, spaceID string) (*vaultcrdt.Drive, []protocol.EncryptedChange) {
	h.T.Helper()
	changes, err := h.Client.Changes(h.Ctx, spaceID)
	if err != nil {
		h.T.Fatal(err)
	}
	decoded, err := statesync.DecodeAllChanges[vaultcrdt.DriveChange](mgr, changes)
	if err != nil {
		h.T.Fatal(err)
	}
	d := vaultcrdt.NewDrive()
	d.Apply(decoded...)
	return d, changes
}

// fetcher is a vaultread.BlobFetcher over the blob-content route. It reads
// whole blobs, which is all a test's files need.
type fetcher struct{ h *Harness }

func (f fetcher) Fetch(ctx context.Context, blobID string) ([]byte, error) {
	bc, err := f.h.Client.OpenBlobContent(ctx, blobID, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bc.Body.Close() }()
	return io.ReadAll(bc.Body)
}

func (f fetcher) FetchRange(ctx context.Context, blobID string, start, end int64) ([]byte, error) {
	all, err := f.Fetch(ctx, blobID)
	if err != nil {
		return nil, err
	}
	if start < 0 || end > int64(len(all)) || end < start {
		return nil, io.ErrUnexpectedEOF
	}
	return all[start:end], nil
}
