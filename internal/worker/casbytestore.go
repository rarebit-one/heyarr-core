package worker

// casbytestore.go adapts the content store to the ingest pipeline's ByteStore.
// It sits with the shared worker runtime, not with heyarr's ingest handler,
// because it is storage glue rather than ingest policy, and the fabric handlers'
// tests build blobs through the same pipeline.

import (
	"context"
	"fmt"
	"io"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/domain/ingest"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/cas"
)

// CASByteStore adapts the content-addressed store to the ingest domain's
// ByteStore port.
//
// It exists because neither side may import the other: the domain must not know
// how bytes are stored, and the storage fabric must stay extractable
// (ADR-0006, ADR-0007). The adapter is the seam, and it is deliberately thin —
// anything clever in here is a decision that belongs on one side or the other.
type CASByteStore struct {
	store cas.Store
}

// NewCASByteStore adapts a CAS store for ingest.
func NewCASByteStore(store cas.Store) *CASByteStore { return &CASByteStore{store: store} }

var _ ingest.ByteStore = (*CASByteStore)(nil)

// StagingDir delegates to stores that expose a managed scratch directory.
func (a *CASByteStore) StagingDir() (string, error) {
	s, ok := a.store.(interface{ StagingDir() string })
	if !ok {
		return "", fmt.Errorf("ingest: content store has no staging directory")
	}
	return s.StagingDir(), nil
}

// Link materialises a source file into the store.
func (a *CASByteStore) Link(ctx context.Context, sourcePath string, mode ingest.Materialisation) (ingest.Blob, error) {
	desc, err := a.store.Link(ctx, sourcePath, cas.Materialisation(mode))
	if err != nil {
		return ingest.Blob{}, err
	}
	return ingest.Blob{
		Hash:            desc.Hash.String(),
		Size:            desc.Size,
		Materialised:    ingest.Materialisation(desc.Materialised),
		Deduplicated:    desc.Deduplicated,
		DegradedBecause: desc.DegradedBecause,
	}, nil
}

// CheckPrivateBlob conservatively rejects a blob with external hardlinks.
func (a *CASByteStore) CheckPrivateBlob(ctx context.Context, hash string) error {
	s, ok := a.store.(interface {
		CheckPrivateBlob(context.Context, hashing.Hash) error
	})
	if !ok {
		return fmt.Errorf("ingest: content store cannot prove private blob")
	}
	h, err := hashing.Parse(hash)
	if err != nil {
		return err
	}
	return s.CheckPrivateBlob(ctx, h)
}

// OpenBlob gives the pipeline random access to stored bytes, for reading a
// publication container's own index (§69).
func (a *CASByteStore) OpenBlob(ctx context.Context, hash string) (ingest.ReaderAtCloser, int64, error) {
	h, err := hashing.Parse(hash)
	if err != nil {
		return nil, 0, err
	}
	rc, desc, err := a.store.Open(ctx, h)
	if err != nil {
		return nil, 0, err
	}
	return readerAt{rc}, desc.Size, nil
}

// readerAt adapts the CAS's seekable reader to io.ReaderAt.
//
// It is here rather than in the CAS because ReaderAt's contract — concurrent
// calls, no shared seek position — is stricter than ReadSeeker's, and this
// adapter is explicitly single-goroutine: one ingest examines one archive.
// Promising the stronger contract from the store would be promising something
// its callers do not need and its implementation does not provide.
type readerAt struct{ rs cas.ReadSeekCloser }

func (r readerAt) ReadAt(p []byte, off int64) (int, error) {
	if _, err := r.rs.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(r.rs, p)
}

func (r readerAt) Close() error { return r.rs.Close() }
