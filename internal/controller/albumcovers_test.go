package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	peercatalog "github.com/rarebit-one/heyarr-core/fabric/peer/catalog"
	"github.com/rarebit-one/heyarr-core/fabric/peer/identity"
	"github.com/rarebit-one/heyarr-core/fabric/peer/inventory"
	"github.com/rarebit-one/heyarr-core/fabric/peer/mtls"
	"github.com/rarebit-one/heyarr-core/fabric/peer/placementwire"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/chunking"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/manifests"
	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	"github.com/rarebit-one/heyarr-core/internal/app/heyarr/mediaworker"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/domain/secret"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
	"github.com/rarebit-one/heyarr-core/internal/providers/musicbrainz"
	"github.com/rarebit-one/void-which-binds-go/hashing"
)

// Compare the very same digest before and after recording evidence. A
// generic 404 check would miss the manifest route's two different failures.
func TestPrivateCoverSurfaces(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c := newProfileHandler(t, config.Defaults())
	h, client := profileSurfaceHandler(t, c, noPeerPresented)
	token := h.token(t, "cover-test", auth.ScopeAdmin)
	registerSelf(t, h, "local")
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	registered, err := h.members.Register(ctx, membership.Registration{Name: "remote", Site: "test", PublicKey: pub})
	check(err)
	remote := registered.Member.PeerID
	db := h.db
	log, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	check(err)
	store, err := cas.OpenFS(c.cfg.CAS.Root)
	check(err)
	cat, err := catalog.New(catalog.Options{DB: db, Events: log, PeerName: "local", PeerSite: "site-a", LocalStore: store})
	check(err)
	self, err := cat.SelfPeer(ctx)
	check(err)
	placements, err := placementstore.New(placementstore.Options{DB: db, Events: log, Ledger: cat.Store})
	check(err)
	handler, err := blobs.New(blobs.Options{Store: store})
	check(err)
	material, err := mtls.NewMaterial(mtls.MaterialOptions{PrivateKey: key, PeerID: self, Lifetime: time.Hour, RenewBefore: time.Minute})
	check(err)
	deps := c.peerDeps(db, log, cat.Store, identity.Identity{PeerID: self})
	peer, err := peerapi.New(peerapi.Options{
		Material: material, Members: peerLookup{store: h.members}, SelfPeerID: self,
		Blobs: handler, Manifests: peerManifests{ledger: cat.Store}, Pieces: peerPieces{store: store}, Inventory: cat.Store,
		Snapshots: c.svc.PeerCatalogSnapshots(deps), CatalogOps: c.svc.PeerCatalogOps(deps),
	})
	check(err)

	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.Writer().ExecContext(ctx, query, args...)
		check(err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		check(db.Reader().QueryRowContext(ctx, query, args...).Scan(&n))
		return n
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	primary, err := store.Put(ctx, strings.NewReader("primary"))
	check(err)
	source := primary.Hash.String()
	exec(`INSERT INTO blobs(hash,size,mime,first_seen_at) VALUES(?,?,'audio/flac',?)`, source, primary.Size, stamp)
	exec(`INSERT INTO works(id,content_type,work_key,title,sort_title,attributes,created_at,updated_at)
 VALUES('w','music','music-recording:11111111-1111-4111-8111-111111111111','A','a',json_object('metadata_matched_blob',?),?,?)`, source, stamp, stamp)
	exec(`INSERT INTO editions(id,work_id,created_at) VALUES('e','w',?)`, stamp)
	exec(`INSERT INTO assets(id,edition_id,blob_hash,role,created_at,updated_at) VALUES('a','e',?,'primary',?,?)`, source, stamp, stamp)
	evidence := catalog.AlbumEvidence{WorkID: "w", MatchedDigest: source, SourceAssetID: "a"}
	var cover bytes.Buffer
	check(png.Encode(&cover, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	data := cover.Bytes()
	digest, size, err := hashing.HashReader(bytes.NewReader(data))
	check(err)
	hash := digest.String()
	remove := func() {
		t.Helper()
		exec("DELETE FROM music_album_candidates WHERE work_id='w'")
		if count("SELECT count(*) FROM music_album_private_covers") != 0 {
			t.Fatal("private reference survived cascade")
		}
	}

	type reply struct {
		code                         int
		body, etag, length, location string
	}
	request := func(method, path, body string) reply {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("X-Request-Id", "cover-check")
		req.Header.Set("Content-Type", "application/json")
		target := client
		if strings.HasPrefix(path, peerapi.Prefix+"/") {
			target = peer.Handler()
			req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{PublicKey: pub}}}
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		target.ServeHTTP(w, req)
		return reply{w.Code, w.Body.String(), w.Header().Get("ETag"), w.Header().Get("Content-Length"), w.Header().Get("Location")}
	}
	tool := func(name, args string) reply {
		t.Helper()
		return request("POST", "/api/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	}
	args := `{"blob_hash":"` + hash + `"}`
	direct := func() map[string]reply {
		out := map[string]reply{}
		for _, prefix := range []string{"/api/v1", "/peer/v1"} {
			path := prefix + "/blobs/" + hash
			for _, method := range []string{"GET", "HEAD"} {
				out[method+prefix] = request(method, path+"/content", "")
			}
		}
		for _, suffix := range []string{"", "/probe"} {
			out["metadata"+suffix] = request("GET", "/api/v1/blobs/"+hash+suffix, "")
		}
		for _, suffix := range []string{"/manifest", "/pieces", "/pieces/0"} {
			out[suffix] = request("GET", "/peer/v1/blobs/"+hash+suffix, "")
		}
		out["replicas"] = request("GET", "/api/v1/replicas?blob_hash="+hash, "")
		for _, name := range []string{"get_replica_status", "verify_blob"} {
			out[name] = tool(name, args)
		}
		return out
	}
	compare := func(want map[string]reply) {
		t.Helper()
		for name, got := range direct() {
			if got != want[name] {
				t.Errorf("%s changed from %+v to %+v", name, want[name], got)
			}
		}
	}
	unknown := direct()
	for name, r := range unknown {
		want := 404
		if name == "replicas" || name == "verify_blob" || name == "get_replica_status" {
			want = 200
		}
		if r.code != want {
			t.Fatalf("%s unknown: %+v", name, r)
		}
	}
	if !strings.Contains(unknown["verify_blob"].body, "no blob") || !strings.Contains(unknown["get_replica_status"].body, "structuredContent") || !strings.Contains(unknown["/manifest"].body, "holds no blob") {
		t.Fatalf("unknown responses: %+v", unknown)
	}
	checkPrivateEvents := func() {
		t.Helper()
		streamCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(streamCtx, "GET", "/api/v1/events?after=0", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := &albumEventRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
		client.ServeHTTP(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "music_album") || strings.Contains(w.Body.String(), hash) {
			t.Fatalf("event replay: %s", w.Body.String())
		}
	}
	bin := t.TempDir()
	check(os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\necho '{}'\n"), 0o700))
	t.Setenv("PATH", bin)
	stub := albumResponses(data)
	lookup, err := musicbrainz.New(musicbrainz.Options{Name: "test", HTTPClient: &http.Client{Transport: stub}})
	check(err)
	payload, err := json.Marshal(evidence)
	check(err)
	resolve := mediaworker.AlbumHandler(cat, store, lookup, stub)
	check(resolve(ctx, jobs.Job{Type: catalog.AlbumJobType, Payload: payload}))
	resolved, err := cat.AlbumCandidates(ctx, "w")
	check(err)
	if len(resolved) != 1 || resolved[0].Resolution != "resolved" || resolved[0].CoverHash != hash || resolved[0].ReleaseID != coverRelease {
		t.Fatal("lookup did not resolve the expected private cover")
	}
	private, err := cas.OpenFS(filepath.Join(store.Root(), "album-covers"))
	check(err)
	check(private.Verify(ctx, digest))
	candidate := resolved[0]
	candidate.CoverHash = ""
	art := catalog.FetchedArtwork{BlobHash: hash, Size: size, MIME: "image/png"}
	record := func() { t.Helper(); check(cat.InsertAlbumCandidateWithCover(ctx, candidate, art, data)) }
	compare(unknown)
	checkPrivateEvents()
	if count("SELECT count(*) FROM assets WHERE blob_hash=?", hash) != 0 ||
		count("SELECT count(*) FROM jobs WHERE type='verify_blob' OR instr(payload,?) OR instr(dedupe_key,?)", hash, hash) != 0 || count("SELECT count(*) FROM events WHERE subject_id=? OR instr(payload,?)", hash, hash) != 0 ||
		count("SELECT count(*) FROM derived_thumbnails WHERE source_hash=? OR thumb_hash=?", hash, hash) != 0 ||
		count("SELECT count(*) FROM music_album_candidates WHERE cover_hash IS NULL") != 1 {
		t.Fatal("private resolution escaped its reference table")
	}

	for _, path := range []string{"/works", "/works/w", "/works/w/assets", "/artists", "/authors", "/assets", "/assets/a", "/replicas", "/jobs", "/publications", "/consumption/continue"} {
		r := request("GET", "/api/v1"+path, "")
		if r.code != 200 || strings.Contains(r.body, hash) {
			t.Errorf("%s: %+v", path, r)
		}
	}
	for _, name := range []string{"browse_library", "list_artists", "list_authors", "continue_rail", "list_jobs", "search_content"} {
		params := "{}"
		if name == "search_content" {
			params = `{"content_type":"music"}`
		}
		r := tool(name, params)
		if r.code != 200 || !strings.Contains(r.body, "structuredContent") || strings.Contains(r.body, hash) {
			t.Errorf("%s: %+v", name, r)
		}
	}
	for _, path := range []string{"/artwork", "/backdrop"} {
		for _, method := range []string{"GET", "HEAD"} {
			r := request(method, "/api/v1/works/w"+path, "")
			if r.code != 404 || r.location != "" {
				t.Errorf("%s: %+v", path, r)
			}
		}
	}
	for _, path := range []string{"/api/v1/search", "/peer/v1/catalog/ops"} {
		body := `{"content_type":"music"}`
		if path == "/peer/v1/catalog/ops" {
			body = `{"ops":[]}`
		}
		r := request("POST", path, body)
		if r.code != 200 || strings.Contains(r.body, hash) {
			t.Errorf("%s: %+v", path, r)
		}
	}
	checkExports := func(ordinary bool) {
		t.Helper()
		snap := request("GET", "/peer/v1/catalog/snapshot", "")
		if snap.code != 200 || !strings.Contains(snap.body, source) || strings.Contains(snap.body, hash) != ordinary {
			t.Errorf("snapshot: %+v", snap)
		}
		var full peercatalog.Snapshot
		check(json.Unmarshal([]byte(snap.body), &full))
		delta := request("GET", "/peer/v1/catalog/snapshot?holding="+strconv.FormatInt(full.Meta.Version, 10), "")
		var incremental peercatalog.Snapshot
		check(json.Unmarshal([]byte(delta.body), &incremental))
		if delta.code != 200 || incremental.Meta.Kind != peercatalog.KindIncremental || !strings.Contains(delta.body, source) || strings.Contains(delta.body, hash) != ordinary {
			t.Errorf("incremental snapshot: %+v", delta)
		}
		ops := request("GET", "/peer/v1/catalog/ops", "")
		if ops.code != 200 || strings.Contains(ops.body, hash) {
			t.Errorf("ops: %+v", ops)
		}
		inv, err := inventory.Collect(ctx, inventory.Options{Store: store})
		check(err)
		held, err := placements.HeldClaim(ctx, placementwire.Range{})
		check(err)
		offers, err := placements.OfferPlacements(ctx, remote, true, placementwire.Range{})
		check(err)
		for _, entries := range []any{inv.Entries(), held, offers} {
			encoded, err := json.Marshal(entries)
			check(err)
			if bytes.Contains(encoded, []byte(hash)) != ordinary {
				t.Errorf("export: %s", encoded)
			}
		}
		report := inventory.Report{PeerID: remote, Mode: inventory.ModeIncremental, ObservedAt: time.Now().UTC(), Entries: []inventory.Entry{{BlobHash: hash, State: inventory.StatePresent, BytesPresent: size}}}
		body, err := json.Marshal(report)
		check(err)
		result := request("POST", "/peer/v1/inventory", string(body))
		var outcome inventory.Outcome
		check(json.Unmarshal([]byte(result.body), &outcome))
		if result.code != 200 || outcome.Entries != 1 || (outcome.Unknown == 0) != ordinary {
			t.Errorf("inventory: %+v", result)
		}
	}
	checkExports(false)
	status, err := placements.PlacementStatusOf(ctx, hash, nil)
	check(err)
	if len(status.HeldAt)+len(status.PinnedTo)+len(status.TakenFrom) != 0 {
		t.Fatalf("private placement: %+v", status)
	}
	confirmed, err := placements.ConfirmUploadPins(ctx, self, []string{hash}, "", false)
	check(err)
	if len(confirmed) != 1 || confirmed[0].Status != placementstore.ConfirmNotHeld {
		t.Fatalf("private upload confirmation: %+v", confirmed)
	}
	remove()
	// Rejection of the private row rolls the candidate back too.
	if cat.InsertAlbumCandidateWithCover(ctx, candidate, art, data[:1]) == nil || count("SELECT count(*) FROM music_album_candidates") != 0 {
		t.Fatal("invalid private reference did not roll back")
	}
	// Cover identity participates in replay even with a NULL legacy column.
	check(cat.InsertAlbumCandidate(ctx, candidate))
	record()
	rows, err := cat.AlbumCandidates(ctx, "w")
	check(err)
	if len(rows) != 2 || ((rows[0].CoverHash != hash || rows[1].CoverHash != "") && (rows[1].CoverHash != hash || rows[0].CoverHash != "")) {
		t.Fatalf("candidate replay: %+v", rows)
	}

	// Ordinary arrival after a private write, followed by the opposite order.
	_, err = store.PutExpecting(ctx, bytes.NewReader(data), digest)
	check(err)
	exec(`INSERT INTO blobs(hash,size,mime,first_seen_at) VALUES(?,?,'application/octet-stream',?)`, hash, size, stamp)
	exec(`INSERT INTO replicas(blob_hash,peer_id,state,bytes_present,updated_at) VALUES(?,?,'present',?,?)`, hash, self, size, stamp)
	check(placements.PinPlacement(ctx, hash, remote))
	checkExports(true)
	if r := request("GET", "/peer/v1/blobs/"+hash+"/manifest", ""); r.code != 404 || !strings.Contains(r.body, "No Chunk Manifest") {
		t.Fatalf("ordinary manifest state: %+v", r)
	}
	manifest, err := manifests.Generate(ctx, bytes.NewReader(data), digest, chunking.DefaultConfig(), time.Now().UTC())
	check(err)
	check(cat.SaveChunkManifest(ctx, manifest))
	exec(`INSERT INTO blob_probes(blob_hash,container,probed_at) VALUES(?,'png',?)`, hash, stamp)
	ordinary := direct()
	for name, r := range ordinary {
		if r.code != 200 {
			t.Errorf("ordinary %s: %+v", name, r)
		}
	}
	for name, marker := range map[string]string{"metadata": "application/octet-stream", "/manifest": hash, "metadata/probe": "png", "replicas": hash, "verify_blob": "queued", "get_replica_status": "present", "GET/api/v1": string(data), "GET/peer/v1": string(data), "/pieces/0": string(data)} {
		if !strings.Contains(ordinary[name].body, marker) {
			t.Errorf("ordinary %s: %+v", name, ordinary[name])
		}
	}
	remove()
	compare(ordinary)
	record()
	compare(ordinary)
	if count("SELECT count(*) FROM music_album_private_covers WHERE digest=? AND mime='image/png' AND size=?", hash, size) != 1 {
		t.Fatal("ordinary registration suppressed private evidence")
	}
	remove()
	compare(ordinary)
	check(store.Verify(ctx, digest))
	checkExports(true)
}

// End the in-memory stream once replay has reached the candidate event.
type albumEventRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (r *albumEventRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if strings.Contains(r.Body.String(), "music_album") {
		r.cancel()
	}
}

const coverRelease = "22222222-2222-4222-8222-222222222222"

type albumResponses []byte

func (albumResponses) RoundTrip(req *http.Request) (*http.Response, error) {
	const recording = "11111111-1111-4111-8111-111111111111"
	if !strings.HasSuffix(req.URL.Path, "/recording/"+recording) {
		return nil, os.ErrInvalid
	}
	body := `{"id":"` + recording + `","releases":[{"id":"` + coverRelease + `","title":"A"}]}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (data albumResponses) Fetch(_ context.Context, url secret.Value) (io.ReadCloser, string, error) {
	if url.Reveal() != (musicbrainz.RecordingAlbum{ID: coverRelease}).FrontCover().Reveal() {
		return nil, "", os.ErrInvalid
	}
	return io.NopCloser(bytes.NewReader(data)), "image/png", nil
}
