package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultread"
)

// hashChunk is how much plaintext one range read decrypts: 8 frames.
const hashChunk = 8 << 20

// casFetcher serves vaultread from a local CAS root, read-only.
type casFetcher struct{ root string }

func (f casFetcher) Fetch(_ context.Context, blobID string) ([]byte, error) {
	p, err := casPath(f.root, blobID)
	if err != nil {
		return nil, err
	}
	// vaultread fetches only manifests whole; content goes through FetchRange.
	// The cap keeps a whole-blob read from ever pulling content into memory.
	if fi, err := os.Stat(p); err == nil && fi.Size() > maxManifestBytes {
		return nil, fmt.Errorf("gen1ls: %s is too large to be a manifest; not read whole", blobID)
	}
	return os.ReadFile(p) // #nosec G304 -- a blob path under the CAS root the operator named, derived from a parsed blake3 id
}

func (f casFetcher) FetchRange(_ context.Context, blobID string, start, end int64) ([]byte, error) {
	if end < start {
		return nil, fmt.Errorf("gen1ls: range end %d is before start %d", end, start)
	}
	p, err := casPath(f.root, blobID)
	if err != nil {
		return nil, err
	}
	fh, err := os.Open(p) // #nosec G304 -- a blob path under the CAS root the operator named, derived from a parsed blake3 id
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	buf := make([]byte, end-start)
	if _, err := io.ReadFull(io.NewSectionReader(fh, start, end-start), buf); err != nil {
		return nil, fmt.Errorf("gen1ls: reading [%d,%d) of %s: %w", start, end, blobID, err)
	}
	return buf, nil
}

// gen1HashQueue picks, from compare's unresolved.jsonl, only the entries a
// gen1 content hash would help: queued for gen1-hash and without one yet.
// Everything else is skipped, so hash decrypts no more content than it must.
func gen1HashQueue(rs []result) (want []entry, skipped int) {
	for _, r := range rs {
		if slices.Contains(r.Needs, needGen1Hash) && r.PlaintextHash == "" && r.ManifestBlob != "" {
			want = append(want, r.entry)
			continue
		}
		skipped++
	}
	return want, skipped
}

// hashEntries decrypts the CONTENT of each named entry, a chunk at a time, and
// returns the BLAKE3 of its plaintext. It is the only path in gen1ls that reads
// content, and it reads only the entries it is handed (gen1HashQueue of
// compare's unresolved.jsonl). Plaintext is hashed in memory and never written anywhere.
func hashEntries(ctx context.Context, st *store, casRoot, spaceID string, cust client.Custody, want []entry) ([]hashRecord, []error) {
	mgr, _, err := openSpace(ctx, st, spaceID, cust)
	if err != nil {
		return nil, []error{err}
	}
	keys, ok := mgr.Keys(spaceID)
	if !ok {
		return nil, []error{fmt.Errorf("gen1ls: space %s has no open keys", spaceID)}
	}
	f := casFetcher{root: casRoot}
	var (
		out  []hashRecord
		errs []error
	)
	for _, e := range want {
		m, err := readManifest(casRoot, keys, e.ManifestBlob)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: manifest: %w", e.Path, err))
			continue
		}
		h := hashing.New()
		var off int64
		for off < m.size {
			n := min(int64(hashChunk), m.size-off)
			pt, err := vaultread.ReadRangeWithKeys(ctx, f, keys, e.ManifestBlob, off, n)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: content at %d: %w", e.Path, off, err))
				break
			}
			_, _ = h.Write(pt)
			clear(pt)
			off += int64(len(pt))
			if len(pt) == 0 {
				errs = append(errs, fmt.Errorf("%s: content read stalled at %d", e.Path, off))
				break
			}
		}
		if off != m.size {
			continue
		}
		out = append(out, hashRecord{Path: e.Path, ManifestBlob: e.ManifestBlob, Size: m.size, PlaintextHash: h.Sum().String()})
	}
	return out, errs
}
