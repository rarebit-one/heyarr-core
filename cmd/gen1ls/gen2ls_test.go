package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/encryption"
	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	personalstateapi "github.com/rarebit-one/heyarr-core/internal/api/personalstate"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	psstore "github.com/rarebit-one/heyarr-core/internal/personalstate/store"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/cas"
)

// liveNode is a real Mnemosyne personal API (the personal-state and blob
// routes, bearer auth on) over a fixture's database and CAS, recording every
// request it serves.
type liveNode struct {
	f      *fixture
	url    string
	token  string
	config string

	mu       sync.Mutex
	requests []string

	// onBlob, when set, runs once just before the first blob request is
	// served: the middle of gen2ls's manifest pass.
	onBlob func()
	once   sync.Once
}

func newLiveNode(t *testing.T, f *fixture) *liveNode {
	t.Helper()
	ctx := context.Background()
	discard := slog.New(slog.DiscardHandler)
	cfg := config.Defaults()
	cfg.DataDir = f.dir
	cfg.HTTP.Addr = "127.0.0.1:0"
	cfg.HTTP.UnixSocket = ""
	cfg.HTTP.Auth.Enabled = true

	tokens, err := auth.NewStore(auth.StoreOptions{Writer: f.sdb.Writer(), Reader: f.sdb.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := auth.NewVerifier(auth.VerifierOptions{Store: tokens})
	if err != nil {
		t.Fatal(err)
	}
	ev, err := events.New(events.Options{Writer: f.sdb.Writer(), Reader: f.sdb.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	store, err := cas.OpenFS(f.casRoot)
	if err != nil {
		t.Fatal(err)
	}
	blobH, err := blobs.New(blobs.Options{Store: store, Logger: discard})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := psstore.New(psstore.Options{Writer: f.sdb.Writer(), Reader: f.sdb.Reader(), Events: ev})
	if err != nil {
		t.Fatal(err)
	}
	psAPI, err := personalstateapi.New(personalstateapi.Options{Store: ps})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := httpapi.New(httpapi.Options{
		Config: cfg, Logger: discard, DB: f.sdb, Verifier: verifier, Events: ev,
		Build:         buildinfo.Info{Version: "test", Commit: "abc123", Date: "2026-12-01T00:00:00Z"},
		SchemaVersion: 4, KnownSchemaVersion: 4,
		CASRoot: store.Root(),
		Mount:   []httpapi.MountFunc{blobH.Mount, psAPI.Mount},
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := tokens.Create(ctx, "coverage-audit", []auth.Scope{auth.ScopeRead}, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := &liveNode{f: f, token: tok.Secret}
	h := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		n.requests = append(n.requests, r.Method+" "+r.URL.Path)
		hook := n.onBlob
		n.mu.Unlock()
		if hook != nil && strings.Contains(r.URL.Path, "/blobs/") {
			n.once.Do(hook)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	n.url = ts.URL
	n.config = filepath.Join(f.dir, "client.yaml")
	writeFile(t, n.config, "data_dir: "+f.dir+"\n")
	return n
}

// served reports whether some request's path ends with suffix.
func (n *liveNode) served(suffix string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, r := range n.requests {
		if strings.HasSuffix(r, suffix) {
			return true
		}
	}
	return false
}

// nonGET returns every request that was not a read.
func (n *liveNode) nonGET() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for _, r := range n.requests {
		if !strings.HasPrefix(r, "GET ") {
			out = append(out, r)
		}
	}
	return out
}

// gen2ls runs the subcommand against the node with the token in a file (never
// argv), returning the paths it wrote to and its error.
func (n *liveNode) gen2ls(t *testing.T, token string, cust client.Custody) (out, stats string, stderr *bytes.Buffer, err error) {
	t.Helper()
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	writeFile(t, tokFile, token)
	out, stats = filepath.Join(dir, "gen2.jsonl"), filepath.Join(dir, "gen2.stats.json")
	stderr = &bytes.Buffer{}
	open := func(context.Context, string, string) (client.Custody, error) { return cust, nil }
	now := func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) }
	err = runGen2ls(context.Background(), []string{
		"--config", n.config, "--addr", n.url, "--token-file", tokFile,
		"--space", n.f.space, "--out", out, "--stats-out", stats,
	}, &bytes.Buffer{}, stderr, open, now)
	return out, stats, stderr, err
}

func (n *liveNode) changeCount(t *testing.T) int {
	t.Helper()
	var c int
	if err := n.f.db.QueryRow(`SELECT COUNT(*) FROM encrypted_changes`).Scan(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

func plainHash(b []byte) string {
	h := hashing.New()
	_, _ = h.Write(b)
	return h.Sum().String()
}

// TestGen2lsReadsTheLiveDrive: a #41-era file (hash recorded), a pre-#41 file
// (none), and a file whose drive size disagrees with its manifest. Every
// request is a GET, the node's data is untouched, and the token never appears
// in anything gen2ls writes.
func TestGen2lsReadsTheLiveDrive(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := crdt.NewDrive()
	f.put(d, "p/new.jpg", []byte("new bytes"), crdt.DriveMeta{PlaintextHash: plainHash([]byte("new bytes"))})
	f.put(d, "p/old.txt", []byte("old"), crdt.DriveMeta{})
	id := f.seal("p/liar.bin", []byte("twelve bytes"))
	c, err := d.Put("p/liar.bin", id, 99, 0) // the drive claims 99, the manifest says 12
	if err != nil {
		t.Fatal(err)
	}
	f.change(c)
	n := newLiveNode(t, f)
	before := n.changeCount(t)

	out, stats, stderr, err := n.gen2ls(t, n.token, f.cust)
	if err != nil {
		t.Fatalf("gen2ls: %v\n%s", err, stderr)
	}
	recs, err := readJSONL[gen2Record](out)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]gen2Record{}
	for _, r := range recs {
		by[r.Path] = r
	}
	if r := by["p/new.jpg"]; !r.ManifestVerified || r.ManifestBlob != f.blobs["p/new.jpg"] || r.PlaintextHash != plainHash([]byte("new bytes")) {
		t.Fatalf("p/new.jpg = %+v", r)
	}
	if r := by["p/old.txt"]; !r.ManifestVerified || r.PlaintextHash != "" {
		t.Fatalf("p/old.txt = %+v", r)
	}
	if r := by["p/liar.bin"]; r.ManifestVerified || !strings.Contains(r.ManifestError, "disagrees") {
		t.Fatalf("p/liar.bin = %+v, want its manifest unverified", r)
	}
	var st gen2Stats
	if err := readJSONFile(stats, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Complete || st.Source != sourceLive || st.Live != 3 || st.ManifestsVerified != 2 || st.SizeMismatches != 1 {
		t.Fatalf("stats = %+v", st)
	}

	if w := n.nonGET(); len(w) != 0 {
		t.Fatalf("gen2ls made non-GET requests: %v", w)
	}
	for _, route := range []string{"/keys", "/snapshot/base", "/changes", "/blobs/" + f.blobs["p/new.jpg"] + "/content"} {
		if !n.served(route) {
			t.Fatalf("the live node never served %s: the read did not go through the real API", route)
		}
	}
	if n.served("/blobs/" + f.content["p/new.jpg"] + "/content") {
		t.Fatal("gen2ls fetched a CONTENT blob")
	}
	if after := n.changeCount(t); after != before {
		t.Fatalf("the node's change log moved from %d to %d", before, after)
	}
	for _, p := range []string{out, stats} {
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), n.token) {
			t.Fatalf("%s contains the bearer token", p)
		}
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v (%v)", p, fi, err)
		}
	}
	if strings.Contains(stderr.String(), n.token) {
		t.Fatal("stderr contains the bearer token")
	}
}

// TestGen2lsInvalidAuth: a wrong token fails the read, writes nothing, and does
// not echo the token.
func TestGen2lsInvalidAuth(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.put(crdt.NewDrive(), "a.txt", []byte("a"), crdt.DriveMeta{})
	n := newLiveNode(t, f)
	const bad = "hy_not-a-real-token-0123456789abcdef"
	out, stats, stderr, err := n.gen2ls(t, bad, f.cust)
	if err == nil {
		t.Fatal("gen2ls succeeded with an invalid token")
	}
	var g gateError
	if errors.As(err, &g) || !strings.Contains(err.Error(), "credential was rejected") {
		t.Fatalf("err = %v, want the node's auth refusal as a plain error", err)
	}
	for _, p := range []string{out, stats} {
		if _, statErr := os.Stat(p); statErr == nil {
			t.Fatalf("%s was written after a failed read", p)
		}
	}
	if strings.Contains(err.Error(), bad) || strings.Contains(stderr.String(), bad) {
		t.Fatal("the invalid token was echoed")
	}
	if w := n.nonGET(); len(w) != 0 {
		t.Fatalf("non-GET requests: %v", w)
	}
}

func TestGen2lsRefusesAnotherDevice(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.put(crdt.NewDrive(), "a.txt", []byte("a"), crdt.DriveMeta{})
	n := newLiveNode(t, f)
	priv, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	out, _, _, err := n.gen2ls(t, n.token, client.NewKeyUnwrapper(priv))
	if err == nil || !strings.Contains(err.Error(), "no wrapped copy") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Fatal("a listing was written for a space this device cannot open")
	}
}

// TestGen2lsGatesAnIncompleteLog: a change whose parent the node does not
// hold (a cut or compacted log) makes the live listing incomplete.
func TestGen2lsGatesAnIncompleteLog(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.heads = []string{"blake3:" + strings.Repeat("ab", 32)}
	f.put(crdt.NewDrive(), "a.txt", []byte("a"), crdt.DriveMeta{})
	n := newLiveNode(t, f)
	_, stats, _, err := n.gen2ls(t, n.token, f.cust)
	var g gateError
	if !errors.As(err, &g) {
		t.Fatalf("err = %v, want the gen2 gate", err)
	}
	var st gen2Stats
	if err := readJSONFile(stats, &st); err != nil || st.Complete || st.MissingParents != 1 {
		t.Fatalf("stats = %+v (%v)", st, err)
	}
}

func TestGen2StatsGate(t *testing.T) {
	t.Parallel()
	for name, s := range map[string]gen2Stats{
		"offline source":  {Source: "offline"},
		"no source":       {},
		"rejected change": {Source: sourceLive, Rejected: 1},
		"missing parent":  {Source: sourceLive, MissingParents: 1},
		"compacted":       {Source: sourceLive, CompactionBase: true},
		"concurrent":      {Source: sourceLive, ChangeSet: "blake3:x", Concurrent: true},
		"no change set":   {Source: sourceLive},
	} {
		s.Complete = true // as a tampered file would claim
		s.gate()
		if s.Complete {
			t.Errorf("%s: passed the gate", name)
		}
	}
	ok := gen2Stats{Source: sourceLive, ChangeSet: "blake3:" + strings.Repeat("0", 64), ManifestErrors: 3}
	ok.gate()
	if !ok.Complete {
		t.Fatal("manifest errors alone must unbind entries, not gate the listing")
	}
}

// liveRec is a verified live gen2 record.
func liveRec(p string, size int64, manifest, hash string) gen2Record {
	return gen2Record{Path: p, Size: size, ManifestBlob: manifest, PlaintextHash: hash, ManifestVerified: true}
}

var liveOK = &gen2Stats{Source: sourceLive, ChangeSet: "blake3:" + strings.Repeat("0", 64), Complete: true}

func TestLiveBinding(t *testing.T) {
	t.Parallel()
	gen1 := []entry{live("a", 5, h1, m1)}
	cases := []struct {
		name       string
		in         compareInput
		wantStatus string
		wantSource string
		wantNeeds  []string
		verdict    string
	}{
		{
			name:       "#41 hash on the live head binds",
			in:         compareInput{Gen2Live: []gen2Record{liveRec("a", 5, m2, h1)}},
			wantStatus: statusHashMatch, wantSource: "gen2-live-meta", verdict: verdictCovered,
		},
		{
			name: "an unverified live manifest binds nothing",
			in: compareInput{
				Gen2Live:  []gen2Record{{Path: "a", Size: 5, ManifestBlob: m2, PlaintextHash: h1}},
				Gen2Index: []indexEntry{{Path: "a", PlaintextHash: h1, RemoteBlob: m2, Size: 5}},
			},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen2Hash}, verdict: verdictUnresolved,
		},
		{
			name: "index hash on the live manifest binds",
			in: compareInput{
				Gen2Live:  []gen2Record{liveRec("a", 5, m2, "")},
				Gen2Index: []indexEntry{{Path: "a", PlaintextHash: h1, RemoteBlob: m2, Size: 5}},
			},
			wantStatus: statusHashMatch, wantSource: "gen2-live-index", verdict: verdictCovered,
		},
		{
			// Changed manifest: the index was written for an older write.
			name: "index hash for a changed manifest is dropped",
			in: compareInput{
				Gen2Live:  []gen2Record{liveRec("a", 5, m2, "")},
				Gen2Index: []indexEntry{{Path: "a", PlaintextHash: h1, RemoteBlob: m1, Size: 5}},
			},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen2Hash}, verdict: verdictUnresolved,
		},
		{
			name: "drive-state hash on the live manifest binds",
			in: compareInput{
				Gen2Live:  []gen2Record{liveRec("a", 5, m2, "")},
				Gen2Drive: []indexEntry{{Path: "a", PlaintextHash: h1, RemoteBlob: m2, Size: 5}},
			},
			wantStatus: statusHashMatch, wantSource: "gen2-live-drive", verdict: verdictCovered,
		},
		{
			name:       "missing index, no #41 hash: unresolved",
			in:         compareInput{Gen2Live: []gen2Record{liveRec("a", 5, m2, "")}},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen2Hash}, verdict: verdictUnresolved,
		},
		{
			name: "two bound gen2 sources disagree",
			in: compareInput{
				Gen2Live:  []gen2Record{liveRec("a", 5, m2, h1)},
				Gen2Bound: []hashRecord{{Path: "a", ManifestBlob: m2, Size: 5, PlaintextHash: h2}},
			},
			wantStatus: statusHashConflict, verdict: verdictGaps,
		},
		{
			name:       "offline drive state alone is never authoritative",
			in:         compareInput{Gen2Drive: []indexEntry{{Path: "a", PlaintextHash: h1, RemoteBlob: m2, Size: 5}}},
			wantStatus: statusProvisionalMatch, wantNeeds: []string{needGen2Hash}, verdict: verdictNoGen2Listing,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.in.Gen1, tc.in.Gen1Stats = gen1, completeStats
			if tc.in.Gen2Live != nil {
				tc.in.Gen2LiveStats = liveOK
			}
			rs, sum := compare(tc.in)
			r := rs[0]
			if r.Status != tc.wantStatus || r.Gen2HashSource != tc.wantSource && tc.wantSource != "" || !equalStrings(r.Needs, tc.wantNeeds) || sum.Verdict != tc.verdict {
				t.Fatalf("status=%s source=%s needs=%v verdict=%s", r.Status, r.Gen2HashSource, r.Needs, sum.Verdict)
			}
			if sum.DeletionSafe != (tc.verdict == verdictCovered) {
				t.Fatalf("deletion_safe=%v under %s", sum.DeletionSafe, sum.Verdict)
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestIncompleteLiveListingGetsNoVerdict(t *testing.T) {
	t.Parallel()
	in := compareInput{
		Gen1: []entry{live("a", 5, h1, m1)}, Gen1Stats: completeStats,
		Gen2Live:      []gen2Record{liveRec("a", 5, m2, h1)},
		Gen2LiveStats: &gen2Stats{Source: sourceLive, Rejected: 1},
	}
	in.Gen2LiveStats.gate()
	_, sum := compare(in)
	if sum.Verdict != verdictGen2Partial || sum.DeletionSafe || sum.Gen2Authoritative {
		t.Fatalf("verdict = %s, authoritative = %v", sum.Verdict, sum.Gen2Authoritative)
	}
}

func TestCrossCheckListings(t *testing.T) {
	t.Parallel()
	liveL := []gen2Record{liveRec("a", 1, m1, ""), liveRec("b", 2, m2, "")}
	if err := crossCheckListings(liveL, []gen2Entry{{Path: "b", Size: 2}, {Path: "/a", Size: 1}}); err != nil {
		t.Fatalf("agreeing listings: %v", err)
	}
	for name, ls := range map[string][]gen2Entry{
		"size":  {{Path: "a", Size: 9}, {Path: "b", Size: 2}},
		"extra": {{Path: "a", Size: 1}, {Path: "b", Size: 2}, {Path: "c", Size: 3}},
		"fewer": {{Path: "a", Size: 1}},
	} {
		if err := crossCheckListings(liveL, ls); err == nil {
			t.Errorf("%s: disagreeing listings passed", name)
		}
	}
}

// TestStaleSameSizeContentAgainstTheLiveNode is the reviewer's stale case end
// to end against a live node: gen2's local drive state and index still describe
// the original write of p/x.jpg, which was since replaced on the node by
// different bytes of the same size. With the live read, the stale hashes are
// dropped and the replacement's own #41 hash decides.
func TestStaleSameSizeContentAgainstTheLiveNode(t *testing.T) {
	t.Parallel()
	original, replacement := []byte("original!!"), []byte("replaced!!")
	f := newFixture(t)
	d := crdt.NewDrive()
	f.put(d, "p/x.jpg", original, crdt.DriveMeta{PlaintextHash: plainHash(original)})
	oldManifest := f.blobs["p/x.jpg"]
	snap, err := d.Snapshot() // the local drive state, as of the original
	if err != nil {
		t.Fatal(err)
	}
	staleIndex := []indexEntry{{Path: "p/x.jpg", PlaintextHash: plainHash(original), RemoteBlob: oldManifest, Size: int64(len(original))}}
	f.put(d, "p/x.jpg", replacement, crdt.DriveMeta{PlaintextHash: plainHash(replacement)})
	n := newLiveNode(t, f)

	out, stats, stderr, err := n.gen2ls(t, n.token, f.cust)
	if err != nil {
		t.Fatalf("gen2ls: %v\n%s", err, stderr)
	}
	recs, _ := readJSONL[gen2Record](out)
	var st gen2Stats
	if err := readJSONFile(stats, &st); err != nil {
		t.Fatal(err)
	}
	staleDrive, err := gen2DriveEntries([]byte(`{"version":2,"space_id":"`+f.space+`","drive":`+string(snap)+`}`), f.space)
	if err != nil {
		t.Fatal(err)
	}
	// gen1 held the ORIGINAL bytes.
	gen1 := []entry{live("p/x.jpg", int64(len(original)), plainHash(original), m1)}

	// Offline only: the stale views agree with gen1, but nothing is proven.
	_, sum := compare(compareInput{Gen1: gen1, Gen1Stats: completeStats, Gen2Drive: staleDrive, Gen2Index: staleIndex})
	if sum.DeletionSafe || sum.Verdict != verdictNoGen2Listing {
		t.Fatalf("offline verdict = %s", sum.Verdict)
	}
	// Live: the stale hashes are dropped, the live #41 hash shows the bytes changed.
	rs, sum := compare(compareInput{Gen1: gen1, Gen1Stats: completeStats, Gen2Live: recs, Gen2LiveStats: &st, Gen2Drive: staleDrive, Gen2Index: staleIndex})
	if rs[0].Status != statusHashDiffers || rs[0].Gen2HashSource != "gen2-live-meta" || sum.Verdict != verdictGaps || sum.DeletionSafe {
		t.Fatalf("live: status=%s source=%s verdict=%s", rs[0].Status, rs[0].Gen2HashSource, sum.Verdict)
	}
}

// TestCoveredThroughTheLiveNode: the cheap path the live lister exists for. A
// gen1 vault whose files gen2 holds with #41 hashes is proven covered without
// pulling any gen2 content: gen1 hashes from `hash`, gen2 hashes from gen2ls.
func TestCoveredThroughTheLiveNode(t *testing.T) {
	t.Parallel()
	files := map[string][]byte{"docs/a.txt": []byte("alpha"), "docs/b.txt": []byte("bravo!")}

	g1 := newFixture(t)
	d1 := crdt.NewDrive()
	for p, b := range files {
		g1.put(d1, p, b, crdt.DriveMeta{})
	}
	g1.freeze()

	g2 := newFixture(t)
	d2 := crdt.NewDrive()
	for p, b := range files {
		g2.put(d2, p, b, crdt.DriveMeta{PlaintextHash: plainHash(b)})
	}
	n := newLiveNode(t, g2)

	ctx := context.Background()
	out := t.TempDir()
	open1 := func(context.Context, string, string) (client.Custody, error) { return g1.cust, nil }
	var stderr bytes.Buffer
	gen1, gen1Stats := filepath.Join(out, "gen1.jsonl"), filepath.Join(out, "gen1.stats.json")
	if err := runList(ctx, []string{"--db", g1.dbPath, "--cas", g1.casRoot, "--space", g1.space, "--out", gen1, "--stats-out", gen1Stats}, &stderr, open1); err != nil {
		t.Fatal(err)
	}
	gen2, gen2Stats, _, err := n.gen2ls(t, n.token, g2.cust)
	if err != nil {
		t.Fatal(err)
	}
	r1 := filepath.Join(out, "r1")
	var g gateError
	if err := runCompare([]string{"--gen1", gen1, "--gen1-stats", gen1Stats, "--gen2-live", gen2, "--gen2-live-stats", gen2Stats, "--out-dir", r1}, &bytes.Buffer{}, &stderr); !errors.As(err, &g) {
		t.Fatalf("round 1 (no gen1 hashes yet): %v", err)
	}
	hashes := filepath.Join(out, "gen1-hashes.jsonl")
	if err := runHash(ctx, []string{"--db", g1.dbPath, "--cas", g1.casRoot, "--space", g1.space, "--in", filepath.Join(r1, "unresolved.jsonl"), "--out", hashes}, &stderr, open1); err != nil {
		t.Fatal(err)
	}
	var sumOut bytes.Buffer
	if err := runCompare([]string{
		"--gen1", gen1, "--gen1-stats", gen1Stats, "--gen2-live", gen2, "--gen2-live-stats", gen2Stats,
		"--gen1-hashes", hashes, "--out-dir", filepath.Join(out, "r2"),
	}, &sumOut, &stderr); err != nil {
		t.Fatalf("round 2: %v\n%s", err, sumOut.String())
	}
	var sum summary
	if err := json.Unmarshal(sumOut.Bytes(), &sum); err != nil || sum.Verdict != verdictCovered || sum.Gen2ListingSource != "gen2ls" || sum.Gen2HashSources["gen2-live-meta"] != 2 {
		t.Fatalf("summary = %s (%v)", sumOut.String(), err)
	}
	if w := n.nonGET(); len(w) != 0 {
		t.Fatalf("non-GET requests: %v", w)
	}
}

// TestCompareRecomputesTheGen2Gate: a gen2ls stats file edited to claim
// "complete" while recording a rejected change still gets no verdict.
func TestCompareRecomputesTheGen2Gate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gen1, gen1Stats := filepath.Join(dir, "gen1.jsonl"), filepath.Join(dir, "gen1.stats.json")
	if err := writeJSONLFile(gen1, []entry{live("a", 5, h1, m1)}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(gen1Stats, listStats{Complete: true}); err != nil {
		t.Fatal(err)
	}
	gen2, gen2StatsPath := filepath.Join(dir, "gen2.jsonl"), filepath.Join(dir, "gen2.stats.json")
	if err := writeJSONLFile(gen2, []gen2Record{liveRec("a", 5, m2, h1)}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(gen2StatsPath, gen2Stats{Source: sourceLive, Rejected: 1, Complete: true}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := runCompare([]string{
		"--gen1", gen1, "--gen1-stats", gen1Stats, "--gen2-live", gen2, "--gen2-live-stats", gen2StatsPath,
		"--out-dir", filepath.Join(dir, "r"),
	}, &out, &bytes.Buffer{})
	var g gateError
	var sum summary
	if !errors.As(err, &g) || json.Unmarshal(out.Bytes(), &sum) != nil || sum.Verdict != verdictGen2Partial {
		t.Fatalf("err=%v summary=%s", err, out.String())
	}
}

// TestGen2lsNeverReadsAnOversizedManifest: a drive entry naming a large blob as
// its manifest is refused after at most maxManifestBytes+1 bytes.
func TestGen2lsNeverReadsAnOversizedManifest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	big := f.putBlob(bytes.Repeat([]byte{7}, maxManifestBytes+4096))
	c, err := crdt.NewDrive().Put("p/huge.bin", big, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.change(c)
	n := newLiveNode(t, f)
	out, _, stderr, err := n.gen2ls(t, n.token, f.cust)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	recs, _ := readJSONL[gen2Record](out)
	if len(recs) != 1 || recs[0].ManifestVerified || !strings.Contains(recs[0].ManifestError, "too large") {
		t.Fatalf("records = %+v", recs)
	}
}

// TestGen2lsDetectsConcurrentMutation: a write lands on the node while gen2ls
// is in its manifest pass — a same-size replacement, or a delete. The listing
// it already folded names a manifest that is no longer current (or a file
// that is gone), so the re-read must mark it incomplete and gate it.
func TestGen2lsDetectsConcurrentMutation(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"replace", "delete"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d := crdt.NewDrive()
			f.put(d, "p/x.jpg", []byte("original!!"), crdt.DriveMeta{})
			var c crdt.DriveChange
			var err error
			if kind == "replace" {
				id := f.seal("p/x.jpg", []byte("replaced!!"))
				c, err = d.Put("p/x.jpg", id, 10, 0)
			} else {
				c, err = d.Delete("p/x.jpg")
			}
			if err != nil {
				t.Fatal(err)
			}
			ec, err := statesync.EncodeChange(f.mgr, f.space, f.heads, c)
			if err != nil {
				t.Fatal(err)
			}
			n := newLiveNode(t, f)
			var hookErr error
			n.onBlob = func() {
				_, hookErr = f.db.Exec(`INSERT INTO encrypted_changes (change_id, space_id, parents, ciphertext, created_at, seq) VALUES (?, ?, ?, ?, ?, ?)`,
					ec.ChangeID, f.space, strings.Join(ec.Parents, ","), ec.Ciphertext, testNow.Add(time.Hour).Format(time.RFC3339), 99)
			}
			out, stats, _, err := n.gen2ls(t, n.token, f.cust)
			if hookErr != nil {
				t.Fatal(hookErr)
			}
			var g gateError
			if !errors.As(err, &g) {
				t.Fatalf("err = %v, want the gen2 gate for a concurrent %s", err, kind)
			}
			var st gen2Stats
			if err := readJSONFile(stats, &st); err != nil || !st.Concurrent || st.Complete {
				t.Fatalf("stats = %+v (%v)", st, err)
			}
			// The listing it wrote is the pre-mutation view; compare refuses it.
			recs, _ := readJSONL[gen2Record](out)
			_, sum := compare(compareInput{
				Gen1: []entry{live("p/x.jpg", 10, h1, m1)}, Gen1Stats: completeStats,
				Gen2Live: recs, Gen2LiveStats: &st,
			})
			if sum.DeletionSafe || sum.Verdict != verdictGen2Partial {
				t.Fatalf("verdict = %s", sum.Verdict)
			}
		})
	}
}

func TestGen2ContentHashBinding(t *testing.T) {
	t.Parallel()
	gen1 := []entry{live("a", 5, h1, m1)}
	cases := []struct {
		name       string
		in         compareInput
		wantStatus string
		wantSource string
		verdict    string
	}{
		{
			name:       "content hash of the live verified manifest binds",
			in:         compareInput{Gen2Live: []gen2Record{liveRec("a", 5, m2, "")}, Gen2LiveStats: liveOK, Gen2Bound: []hashRecord{{Path: "a", ManifestBlob: m2, Size: 5, PlaintextHash: h1}}},
			wantStatus: statusHashMatch, wantSource: "gen2-content", verdict: verdictCovered,
		},
		{
			// Stale same-size replacement: the hash was computed from the old
			// manifest m1; the path now holds m2 with the same size.
			name:       "content hash of a replaced same-size manifest is dropped",
			in:         compareInput{Gen2Live: []gen2Record{liveRec("a", 5, m2, "")}, Gen2LiveStats: liveOK, Gen2Bound: []hashRecord{{Path: "a", ManifestBlob: m1, Size: 5, PlaintextHash: h1}}},
			wantStatus: statusSizeMatch, verdict: verdictUnresolved,
		},
		{
			name:       "content hash naming no manifest stays provisional",
			in:         compareInput{Gen2Live: []gen2Record{liveRec("a", 5, m2, "")}, Gen2LiveStats: liveOK, Gen2Bound: []hashRecord{{Path: "a", Size: 5, PlaintextHash: h1}}},
			wantStatus: statusProvisionalMatch, wantSource: "gen2-content-unbound", verdict: verdictUnresolved,
		},
		{
			name:       "content hash of an unverified live manifest is dropped",
			in:         compareInput{Gen2Live: []gen2Record{{Path: "a", Size: 5, ManifestBlob: m2}}, Gen2LiveStats: liveOK, Gen2Bound: []hashRecord{{Path: "a", ManifestBlob: m2, Size: 5, PlaintextHash: h1}}},
			wantStatus: statusSizeMatch, verdict: verdictUnresolved,
		},
		{
			name:       "with a vault ls listing (no manifest ids) it stays provisional",
			in:         compareInput{Gen2: []gen2Entry{{Path: "a", Size: 5}}, Gen2Bound: []hashRecord{{Path: "a", ManifestBlob: m2, Size: 5, PlaintextHash: h1}}},
			wantStatus: statusProvisionalMatch, wantSource: "gen2-content-unbound", verdict: verdictUnresolved,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.in.Gen1, tc.in.Gen1Stats = gen1, completeStats
			rs, sum := compare(tc.in)
			if rs[0].Status != tc.wantStatus || rs[0].Gen2HashSource != tc.wantSource || sum.Verdict != tc.verdict || sum.DeletionSafe != (tc.verdict == verdictCovered) {
				t.Fatalf("status=%s source=%q verdict=%s safe=%v", rs[0].Status, rs[0].Gen2HashSource, sum.Verdict, sum.DeletionSafe)
			}
		})
	}
}

// TestGen2hashBindsToTheManifestItRead: gen2hash hashes by manifest id, so its
// record is of exactly that write even if the path was replaced afterwards —
// and compare then drops it against a live listing naming the replacement.
// It reads multi-frame content in ranged GETs and skips unverified records.
func TestGen2hashBindsToTheManifestItRead(t *testing.T) {
	t.Parallel()
	big := bytes.Repeat([]byte("0123456789abcdef"), (hashChunk+2*1<<20+5)/16)
	f := newFixture(t)
	d := crdt.NewDrive()
	f.put(d, "p/big.bin", big, crdt.DriveMeta{})
	f.put(d, "p/small.txt", []byte("small"), crdt.DriveMeta{})
	n := newLiveNode(t, f)
	out, stats, stderr, err := n.gen2ls(t, n.token, f.cust)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	listing, _ := readJSONL[gen2Record](out)
	for i := range listing {
		if listing[i].Path == "p/small.txt" {
			listing[i].ManifestVerified = false // as if its manifest had failed
			listing[i].ManifestError = "simulated"
		}
	}
	dir := t.TempDir()
	liveFile := filepath.Join(dir, "gen2.jsonl")
	if err := writeJSONLFile(liveFile, listing); err != nil {
		t.Fatal(err)
	}
	unresolvedFile := filepath.Join(dir, "unresolved.jsonl")
	if err := writeJSONLFile(unresolvedFile, []result{
		{entry: live("p/big.bin", int64(len(big)), plainHash(big), m1), Needs: []string{needGen2Hash}},
		{entry: live("p/small.txt", 5, "", m1), Needs: []string{needGen1Hash, needGen2Hash}},
		{entry: live("p/other.txt", 5, "", m1), Needs: []string{needGen1Hash}}, // not queued for gen2
	}); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(dir, "token")
	writeFile(t, tokFile, n.token)
	hashes := filepath.Join(dir, "gen2-hashes.jsonl")
	open := func(context.Context, string, string) (client.Custody, error) { return f.cust, nil }
	var errOut bytes.Buffer
	if err := runGen2hash(context.Background(), []string{
		"--config", n.config, "--addr", n.url, "--token-file", tokFile,
		"--space", f.space, "--live", liveFile, "--in", unresolvedFile, "--out", hashes,
	}, &bytes.Buffer{}, &errOut, open); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	recs, err := readJSONL[hashRecord](hashes)
	if err != nil || len(recs) != 1 || recs[0].Path != "p/big.bin" || recs[0].ManifestBlob != f.blobs["p/big.bin"] || recs[0].PlaintextHash != plainHash(big) {
		t.Fatalf("records = %+v (%v)", recs, err)
	}
	if !strings.Contains(errOut.String(), "p/small.txt: manifest not verified") {
		t.Fatalf("the unverified record was not reported as skipped:\n%s", errOut.String())
	}
	if w := n.nonGET(); len(w) != 0 {
		t.Fatalf("non-GET requests: %v", w)
	}
	if strings.Contains(errOut.String(), n.token) {
		t.Fatal("stderr contains the token")
	}

	var st gen2Stats
	if err := readJSONFile(stats, &st); err != nil {
		t.Fatal(err)
	}
	gen1 := []entry{live("p/big.bin", int64(len(big)), plainHash(big), m1)}
	// Bound to the live manifest it read: resolved.
	rs, _ := compare(compareInput{Gen1: gen1, Gen1Stats: completeStats, Gen2Live: listing, Gen2LiveStats: &st, Gen2Bound: recs})
	if rs[0].Status != statusHashMatch || rs[0].Gen2HashSource != "gen2-content" {
		t.Fatalf("status=%s source=%s", rs[0].Status, rs[0].Gen2HashSource)
	}
	// The path is then replaced by same-size bytes: a fresh live listing names
	// another manifest, and the old record no longer binds.
	replaced := slices.Clone(listing)
	for i := range replaced {
		if replaced[i].Path == "p/big.bin" {
			replaced[i].ManifestBlob = m2
		}
	}
	rs, sum := compare(compareInput{Gen1: gen1, Gen1Stats: completeStats, Gen2Live: replaced, Gen2LiveStats: &st, Gen2Bound: recs})
	if rs[0].Status != statusSizeMatch || sum.DeletionSafe {
		t.Fatalf("after replacement: status=%s verdict=%s", rs[0].Status, sum.Verdict)
	}
}

// TestCoveredForPreHashGen2Files: gen2 files written before mnemosyne-kmp#41
// carry no recorded hash; the full loop proves them covered by hashing both
// sides' content — gen1 from the frozen store, gen2 by verified manifest id.
func TestCoveredForPreHashGen2Files(t *testing.T) {
	t.Parallel()
	files := map[string][]byte{"docs/a.txt": []byte("alpha"), "docs/b.txt": []byte("bravo!")}
	g1 := newFixture(t)
	d1 := crdt.NewDrive()
	g2 := newFixture(t)
	d2 := crdt.NewDrive()
	for p, b := range files {
		g1.put(d1, p, b, crdt.DriveMeta{})
		g2.put(d2, p, b, crdt.DriveMeta{})
	}
	g1.freeze()
	n := newLiveNode(t, g2)
	ctx := context.Background()
	out := t.TempDir()
	open1 := func(context.Context, string, string) (client.Custody, error) { return g1.cust, nil }
	open2 := func(context.Context, string, string) (client.Custody, error) { return g2.cust, nil }
	var stderr bytes.Buffer
	var g gateError

	gen1, gen1Stats := filepath.Join(out, "gen1.jsonl"), filepath.Join(out, "gen1.stats.json")
	if err := runList(ctx, []string{"--db", g1.dbPath, "--cas", g1.casRoot, "--space", g1.space, "--out", gen1, "--stats-out", gen1Stats}, &stderr, open1); err != nil {
		t.Fatal(err)
	}
	gen2, gen2Stats, _, err := n.gen2ls(t, n.token, g2.cust)
	if err != nil {
		t.Fatal(err)
	}
	r1 := filepath.Join(out, "r1")
	if err := runCompare([]string{"--gen1", gen1, "--gen1-stats", gen1Stats, "--gen2-live", gen2, "--gen2-live-stats", gen2Stats, "--out-dir", r1}, &bytes.Buffer{}, &stderr); !errors.As(err, &g) {
		t.Fatalf("round 1: %v", err)
	}
	gen1Hashes := filepath.Join(out, "gen1-hashes.jsonl")
	if err := runHash(ctx, []string{"--db", g1.dbPath, "--cas", g1.casRoot, "--space", g1.space, "--in", filepath.Join(r1, "unresolved.jsonl"), "--out", gen1Hashes}, &stderr, open1); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(out, "token")
	writeFile(t, tokFile, n.token)
	gen2Hashes := filepath.Join(out, "gen2-hashes.jsonl")
	if err := runGen2hash(ctx, []string{
		"--config", n.config, "--addr", n.url, "--token-file", tokFile, "--space", g2.space,
		"--live", gen2, "--in", filepath.Join(r1, "unresolved.jsonl"), "--out", gen2Hashes,
	}, &bytes.Buffer{}, &stderr, open2); err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	var sumOut bytes.Buffer
	if err := runCompare([]string{
		"--gen1", gen1, "--gen1-stats", gen1Stats, "--gen2-live", gen2, "--gen2-live-stats", gen2Stats,
		"--gen1-hashes", gen1Hashes, "--gen2-hashes", gen2Hashes, "--out-dir", filepath.Join(out, "r2"),
	}, &sumOut, &stderr); err != nil {
		t.Fatalf("round 2: %v\n%s", err, sumOut.String())
	}
	var sum summary
	if err := json.Unmarshal(sumOut.Bytes(), &sum); err != nil || sum.Verdict != verdictCovered || sum.Gen2HashSources["gen2-content"] != 2 {
		t.Fatalf("summary = %s (%v)", sumOut.String(), err)
	}
	if w := n.nonGET(); len(w) != 0 {
		t.Fatalf("non-GET requests: %v", w)
	}
}
