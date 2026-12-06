package mediaworker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/peer/mtls"
	"github.com/rarebit-one/heyarr-core/internal/peer/transfer"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/manifests"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/pieces"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
	"github.com/rarebit-one/heyarr-core/internal/worker"
	"github.com/rarebit-one/void-which-binds-go/hashing"
)

// The three-node transfer fabric — a destination, a source and a controller —
// that heyarr's peer-pull and dead-swarm tests run on. It is the fabric
// internal/worker's replicate_blob tests use (replicateblob_test.go), copied:
// tests cannot share unexported helpers across packages.

// countingBlobServer is a source's byte-serving surface with a request counter
// and a switch for the two ways a source can misbehave.
//
// It wraps the REAL blobs.Handler rather than reimplementing it: the point of
// these tests is what the destination does with what a source sends, and a
// hand-rolled source would let a mistake in the real one go unnoticed.
type countingBlobServer struct {
	inner *blobs.Handler
	// requests counts every blob-content request that reached this node,
	// whatever it answered. It is the observation the data-path assertion
	// rests on, and it is asserted to FIRE before it is asserted to stay
	// silent.
	requests atomic.Int64
	// wrong, when set, serves these bytes instead, with an ETag naming their
	// digest — a source that honestly labels the wrong content. That is the
	// shape that separates "verify against what the source claimed" from
	// "verify against what we asked for": a source labelling its own wrong
	// bytes passes the first check and fails the second.
	wrong []byte
	// truncateOnce, when set, writes half the body and drops the connection,
	// then clears itself so the retry succeeds.
	truncateOnce atomic.Bool
	// redirectTo, when set, answers 302 to this URL instead of serving. It is
	// the reverse proxy nobody decided to add.
	redirectTo string
	// body is the honest content, used by the truncating path.
	body []byte
	// rangedRequests counts requests carrying a Range header, which is how a
	// test observes that the CHUNKED path ran rather than inferring it from a
	// transfer that succeeded (M5-06).
	rangedRequests atomic.Int64
	// failRangesAfter, when positive, refuses ranged reads once that many have
	// been served. It is how a chunked transfer is interrupted part-way with a
	// real partial left on the destination's disk — a source going away
	// mid-transfer, which is the case resumption exists for.
	failRangesAfter atomic.Int64
}

func (c *countingBlobServer) Content(w http.ResponseWriter, r *http.Request) {
	c.requests.Add(1)
	if r.Header.Get("Range") != "" {
		served := c.rangedRequests.Add(1)
		if limit := c.failRangesAfter.Load(); limit > 0 && served > limit {
			http.Error(w, "this source has gone away mid-transfer", http.StatusServiceUnavailable)
			return
		}
	}
	switch {
	case c.redirectTo != "":
		http.Redirect(w, r, c.redirectTo, http.StatusFound)
	case c.wrong != nil:
		digest, _, err := hashing.HashReader(bytes.NewReader(c.wrong))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// The source says, truthfully, what it is about to send. A destination
		// that believed it would accept these bytes forever.
		w.Header().Set("ETag", `"blake3-`+digest.Hex()+`"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(c.wrong)
	case c.truncateOnce.Load():
		c.truncateOnce.Store(false)
		w.Header().Set("Content-Length", fmt.Sprint(len(c.body)))
		_, _ = w.Write(c.body[:len(c.body)/2])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Abort without finishing the declared body. The destination sees an
		// unexpected EOF, which is what a peer losing power mid-transfer looks
		// like from the other end.
		panic(http.ErrAbortHandler)
	default:
		c.inner.Content(w, r)
	}
}

// transferFabric is a destination, a source and a controller.
type transferFabric struct {
	t *testing.T

	// The destination: the node under test.
	db    *sqlite.DB
	cat   *catalog.Catalog
	store *cas.FS
	self  string

	// The source: a real peer surface over real mTLS.
	sourceID string
	// sourceKey is the source's identity key, for a test that signs as it.
	sourceKey    ed25519.PrivateKey
	sourceStore  *cas.FS
	sourceSrv    *peerapi.Server
	sourceBlobs  *countingBlobServer
	sourceMans   *fabricManifests
	sourcePieces *fabricPieces

	// The controller: a plain client-API blob route, standing in for the node
	// that schedules. It holds the same bytes so that a data-path mistake would
	// SUCCEED rather than fail for an unrelated reason — an assertion that a
	// wrong path also happens not to work proves nothing.
	controller *httptest.Server
	// controllerStore is what the controller's stand-in serves from. A test
	// plants the same bytes there so that a data-path mistake would SUCCEED —
	// an assertion that the wrong path also happens not to work proves nothing.
	controllerStore *cas.FS
	controllerHits  *atomic.Int64

	puller *transfer.Puller
	stamp  string
}

func newTransferFabric(t *testing.T) *transferFabric {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()

	db := testdb.Migrated(t)
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{
		DB: db, Events: eventLog, PeerName: "destination", PeerSite: "site-b",
	})
	if err != nil {
		t.Fatal(err)
	}
	self, err := cat.SelfPeer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	store, err := cas.OpenFS(filepath.Join(dir, "cas"))
	if err != nil {
		t.Fatal(err)
	}

	f := &transferFabric{
		t: t, db: db, cat: cat, store: store, self: self,
		stamp: time.Now().UTC().Format(time.RFC3339Nano),
	}

	// Identities. Two keypairs, each pinned by the other: there is no CA in
	// this fabric and a certificate is a container for a public key
	// (ADR-0012).
	destPub, destPriv := generateKey(t)
	srcPub, srcPriv := generateKey(t)

	f.sourceKey = srcPriv
	f.sourceID = "01990000-0000-7000-8000-0000000source"
	f.exec(`INSERT INTO peers (id, name, site, mode, is_self, public_key, endpoint, health, created_at, enrolled_at)
		VALUES (?, 'source', 'site-a', 'full', 0, ?, '', 'reachable', ?, ?)`,
		f.sourceID, []byte(srcPub), f.stamp, f.stamp)
	if f.sourceID == f.self {
		t.Fatal("the fixture's source IS the destination; nothing below would prove anything")
	}

	// The source's disk and its peer surface.
	f.sourceStore, err = cas.OpenFS(filepath.Join(dir, "source-cas"))
	if err != nil {
		t.Fatal(err)
	}
	sourceHandler, err := blobs.New(blobs.Options{Store: f.sourceStore})
	if err != nil {
		t.Fatal(err)
	}
	f.sourceBlobs = &countingBlobServer{inner: sourceHandler}
	f.sourceMans = newFabricManifests()
	f.sourcePieces = &fabricPieces{}
	srcMaterial, err := mtls.NewMaterial(mtls.MaterialOptions{PrivateKey: srcPriv, PeerID: f.sourceID})
	if err != nil {
		t.Fatal(err)
	}
	f.sourceSrv, err = peerapi.New(peerapi.Options{
		Addr:     "127.0.0.1:0",
		Material: srcMaterial,
		// The source admits exactly the destination. Membership is the only
		// trust root in the inter-peer path (ADR-0012).
		Members: mtls.PinnedKey(mtls.Peer{
			PeerID: f.self, Name: "destination", PublicKey: destPub,
		}),
		SelfPeerID: f.sourceID,
		Blobs:      f.sourceBlobs,
		// A manifest route, so a test can put the source into either of §16's
		// two answerable states: it holds a manifest for these bytes, or it
		// holds none and the blob is pulled whole (M5-05, M5-06).
		Manifests: f.sourceMans,
		// A piece route, so a test can put the source into the state §23 is
		// about and no earlier milestone could express: holding PART of a blob.
		// It counts what it is asked, so a test can assert the piece path was
		// not taken as easily as that it was.
		Pieces: f.sourcePieces,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.sourceSrv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.sourceSrv.Shutdown(shutdown)
	})
	f.exec(`UPDATE peers SET endpoint = ? WHERE id = ?`, "https://"+f.sourceSrv.Addr(), f.sourceID)

	// The controller: the client API's blob route, over its own store, behind a
	// counter. Not part of the fabric's membership and never dialled by a
	// transfer — which is the whole assertion.
	var hits atomic.Int64
	f.controllerHits = &hits
	controllerStore, err := cas.OpenFS(filepath.Join(dir, "controller-cas"))
	if err != nil {
		t.Fatal(err)
	}
	controllerHandler, err := blobs.New(blobs.Options{Store: controllerStore})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Route("/api/v1", func(r chi.Router) {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/content") {
					hits.Add(1)
				}
				next.ServeHTTP(w, r)
			})
		})
		controllerHandler.Mount(r)
	})
	f.controller = httptest.NewServer(router)
	t.Cleanup(f.controller.Close)
	f.controllerStore = controllerStore

	// The destination's puller, built directly rather than through lazyPuller:
	// these tests are about what a transfer does, and reading a key off disk is
	// what LazyPuller's own test covers.
	destMaterial, err := mtls.NewMaterial(mtls.MaterialOptions{PrivateKey: destPriv, PeerID: f.self})
	if err != nil {
		t.Fatal(err)
	}
	f.puller, err = transfer.New(transfer.Options{Material: destMaterial, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *transferFabric) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Writer().Exec(query, args...); err != nil {
		f.t.Fatalf("seeding (%s): %v", query, err)
	}
}

func generateKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func (f *transferFabric) handler() worker.HandlerFunc {
	return worker.ReplicateBlobHandler(worker.TransferDeps{
		Catalog: f.cat,
		Store:   f.store,
		Puller:  func() (*transfer.Puller, error) { return f.puller, nil },
		Logger:  slog.New(slog.DiscardHandler),
	})
}

// fabricPieces is the source's piece routes: what it says it holds of a blob,
// and the bytes for those pieces.
//
// Empty by default, which is the honest state for every test written before
// M6 — a source that holds blobs WHOLE has no pieces to offer and answers 404,
// exactly as a node with no transfer in flight does.
type fabricPieces struct {
	mu sync.Mutex
	// content is the whole blob, from which claimed pieces are cut.
	content []byte
	// claimed is the pieces this source will admit to and serve.
	claimed map[int]bool
	// asked counts availability requests, so a test can assert the piece path
	// was NOT taken as readily as that it was.
	asked int
	// served counts pieces handed over.
	served int
}

func (f *fabricPieces) PieceAvailability(
	_ context.Context, _ hashing.Hash,
) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if len(f.content) == 0 {
		// Never heard of it, which is a 404 and NOT an empty availability —
		// the difference between "no transfer of it here" and "fetching,
		// nothing yet".
		return "", false, nil
	}
	g, err := pieces.For(int64(len(f.content)))
	if err != nil {
		return "", false, err
	}
	have := pieces.NewAvailability(g.Count())
	for i := range g.Count() {
		if f.claimed[i] {
			have.Add(i)
		}
	}
	return pieces.Encode(g, have), true, nil
}

func (f *fabricPieces) ReadPiece(
	_ context.Context, _ hashing.Hash, index int,
) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.claimed[index] {
		return nil, peerapi.ErrNoSuchPiece
	}
	g, err := pieces.For(int64(len(f.content)))
	if err != nil {
		return nil, err
	}
	off, length, err := g.Range(index)
	if err != nil {
		return nil, peerapi.ErrNoSuchPiece
	}
	f.served++
	return append([]byte(nil), f.content[off:off+length]...), nil
}

// fabricManifests is the source's manifest store on the peer surface.
type fabricManifests struct {
	mu     sync.Mutex
	stored map[string]manifests.Manifest
	held   map[string]bool
}

func newFabricManifests() *fabricManifests {
	return &fabricManifests{stored: map[string]manifests.Manifest{}, held: map[string]bool{}}
}

// hold records that the source has the bytes and has decided nothing about
// chunking them — §16's third state, and the state that means "pull whole".
func (f *fabricManifests) hold(blob hashing.Hash) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held[blob.String()] = true
}

func (f *fabricManifests) ChunkManifest(
	_ context.Context, blob hashing.Hash,
) (manifests.Manifest, manifests.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := blob.String()
	if !f.held[key] {
		return manifests.Manifest{}, "", fmt.Errorf("%w: %s", peerapi.ErrNoSuchBlob, blob)
	}
	if m, ok := f.stored[key]; ok {
		return m, manifests.StatePresent, nil
	}
	return manifests.Manifest{}, manifests.StateUndecided, nil
}
