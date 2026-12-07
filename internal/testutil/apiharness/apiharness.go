// Package apiharness is a running heyarr API over a real database, with a
// real CAS behind the blob endpoints, that a command tree is pointed at: the
// fixture the shared CLI's client tests (internal/cli) and heyarr's media
// command tests (internal/app/heyarr/mediacmd) both drive (#955). It builds no
// command tree itself — each package runs its own against Args — so it
// imports neither.
//
// Only tests import it.
package apiharness

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	personalstateapi "github.com/rarebit-one/heyarr-core/internal/api/personalstate"
	"github.com/rarebit-one/heyarr-core/internal/api/resources"
	"github.com/rarebit-one/heyarr-core/internal/api/trust"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	"github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/deviceauth"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	psstore "github.com/rarebit-one/heyarr-core/internal/personalstate/store"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The client commands are tested against a real API over a real database, with
// a real CAS behind the blob endpoints. Nothing is mocked and there is no fake
// transport: what is being tested is whether the CLI is a correct client of
// this API — pagination, problem documents, ranges, the event stream — and a
// fake server would only assert that the test's idea of the API is
// self-consistent.
//
// Everything that would otherwise differ per run is injected: the clock
// (ADR-0017), the identifier sequence, and the job queue's backoff jitter. That
// is what lets every --json shape be a golden file rather than a regex over the
// two fields that happen to be stable.

// Clock is the injected clock. It can be advanced, which is how a job is
// driven through five attempts and its backoff without the test taking a
// minute.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// Now is the clock's current instant.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// KnownSchemaVersion is the highest migration the harness pretends this
// binary embeds. It matches the applied version it reports, so the drift check
// on GET /api/v1/system is quiet by default and the --json goldens do not move
// every time a real migration lands.
const KnownSchemaVersion = 4

// FixedTime is the instant everything created in these tests is stamped with.
var FixedTime = time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)

// idSequence hands out stable, sortable identifiers of the same shape as the
// real UUIDv7 ones.
type idSequence struct {
	mu sync.Mutex
	n  int
}

func (s *idSequence) next() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return "01990000-0000-7000-8000-00000000new" + string(rune('0'+s.n)) // #nosec G115 -- a handful of fixture ids
}

// Harness is a running Heyarr API the CLI can be pointed at.
type Harness struct {
	T  *testing.T
	DB *sqlite.DB
	// Server is the httptest server, and nil when the harness bound real
	// listeners instead.
	Server *httptest.Server
	// HTTPServer is the real server, set only under WithRealListeners. Its
	// Addr() and SocketPath() are what it ACTUALLY bound, which is the whole
	// point: SocketPath() is empty when it declined the socket.
	HTTPServer *httpapi.Server
	Bound      bool
	Jobs       *jobs.Queue
	Events     *events.Log
	Tokens     *auth.Store
	Identities *deviceauth.Store
	CAS        *cas.FS
	Spaces     *psstore.Store
	Clock      *Clock
	ConfigPath string
	DataDir    string
}

type options struct {
	auth         bool
	streamBuffer int
	// dataDir overrides the temporary directory, for the tests that need a
	// data directory of a particular LENGTH (#170).
	dataDir string
	// bind makes the harness bind real listeners — a TCP port and the unix
	// socket the configuration implies — instead of an httptest server. It is
	// what lets a test observe the server declining a socket and the CLI
	// resolving where to go without being told by --addr.
	bind bool
	// clientAddr is what the config file records as http.addr. Empty means the
	// address actually bound. A test sets it to somewhere nothing answers to
	// prove a command went over the SOCKET rather than over TCP.
	clientAddr string
	// wrapAuthorizer turns on enrol-before-wrap (ADR-0049) on the
	// personal-state API, as a controller wires it, so a wrap for a recipient
	// that is not pinned is refused.
	wrapAuthorizer bool
	// deviceAuth lets a Device credential authenticate (ADR-0048) with the
	// device store as the verifier, every enrolled device authorised for write,
	// and the device store resolving shared-space members (ADR-0108) — what the
	// owner-gated routes need in front of them.
	deviceAuth bool
	// personal mounts the resource API as the personal profile does.
	personal bool
}

// Option configures New.
type Option func(*options)

// WithAPIAuth turns authentication on, which is what the credential-resolution
// tests need.
func WithAPIAuth(o *options) { o.auth = true }

// WithWrapAuthorizer wires the device store as the personal-state API's
// recipient authorizer.
func WithWrapAuthorizer(o *options) { o.wrapAuthorizer = true }

// WithDeviceCredentials wires the device store as the Device-scheme verifier, with
// every enrolled device management-authorised, and as the member resolver.
func WithDeviceCredentials(o *options) { o.deviceAuth = true }

// WithPersonalProfile mounts what the Mnemosyne personal profile mounts from
// the resource API — peer membership and the device tombstone (#762, #914) —
// in place of its full route table, beside the personal-state plane and blob
// routes. controller.TestProfileRouting pins the real profile's table; this
// lets the CLI be driven against the same surface.
func WithPersonalProfile(o *options) { o.personal = true }

// allManaged is a ManagementAuthorizer that authorises every device for write.
type allManaged struct{}

func (allManaged) ManagementAuthorized(context.Context, string) (bool, error) { return true, nil }

// WithDataDir puts the harness in a directory the test chose.
func WithDataDir(dir string) Option {
	return func(o *options) { o.dataDir = dir }
}

// WithStreamBuffer sets the events stream's per-subscriber buffer, so a test
// can overflow it and observe the dropped-events notice.
func WithStreamBuffer(n int) Option {
	return func(o *options) { o.streamBuffer = n }
}

// WithRealListeners binds a port and a unix socket rather than serving through
// httptest, and stops args() passing --addr — so the CLI resolves the transport
// itself, which is the thing under test in #170.
func WithRealListeners(o *options) { o.bind = true }

// WithConfiguredAddr records a different http.addr in the config file than the
// one the server bound.
func WithConfiguredAddr(addr string) Option {
	return func(o *options) { o.clientAddr = addr }
}

// New starts a harness for the life of the test.
func New(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	ctx := context.Background()

	var ho options
	for _, o := range opts {
		o(&ho)
	}

	dir := ho.dataDir
	if dir == "" {
		dir = t.TempDir()
	}
	dbPath := filepath.Join(dir, "heyarr.db")
	testdb.WriteMigrated(t, dbPath)
	db, err := sqlite.Open(ctx, sqlite.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	clock := &Clock{t: FixedTime}
	store, err := auth.NewStore(auth.StoreOptions{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := auth.NewVerifier(auth.VerifierOptions{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	queue, err := jobs.New(jobs.Options{
		Writer: db.Writer(), Reader: db.Reader(), Clock: clock, Events: eventLog,
		// Seeded, so a retried job's backoff is the same on every run and in
		// every order. The jitter is a production property, not a test one.
		Rand: rand.New(rand.NewPCG(1, 2)), // #nosec G404 -- determinism in a test
	})
	if err != nil {
		t.Fatal(err)
	}
	store2, err := cas.OpenFS(filepath.Join(dir, "cas"))
	if err != nil {
		t.Fatal(err)
	}

	// The peer fabric's trust root (ADR-0012, M4-04), so `heyarr peers add`,
	// `show` and `remove` have something real behind them.
	members, err := membership.New(membership.Options{
		DB: db, Events: eventLog, Clock: clock, NewID: (&idSequence{}).next,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}

	identities, err := deviceauth.New(deviceauth.Options{
		Writer: db.Writer(), Reader: db.Reader(), Events: eventLog, Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The catalog the API's write intents go through — wanting something
	// creates an acquisition row (§57) — so `desired add` and `stores sync`
	// have something real behind them.
	cat, err := catalog.New(catalog.Options{
		DB: db, Events: eventLog, PeerName: "peer-a", PeerSite: "site-a", Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	api, err := resources.New(resources.Options{
		DB:              db,
		Catalog:         cat,
		Jobs:            queue,
		Events:          eventLog,
		Tokens:          store,
		Identities:      identities,
		Membership:      members,
		Logger:          slog.New(slog.DiscardHandler),
		Now:             clock.Now,
		NewID:           (&idSequence{}).next,
		StreamHeartbeat: 50 * time.Millisecond,
		StreamBuffer:    ho.streamBuffer,
	})
	if err != nil {
		t.Fatal(err)
	}
	blobHandler, err := blobs.New(blobs.Options{Store: store2, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	// The encrypted personal-state surface (/spaces), which `device revoke`
	// sweeps for spaces wrapped for the revoked device (ADR-0049, ADR-0068).
	psStore, err := psstore.New(psstore.Options{Writer: db.Writer(), Reader: db.Reader(), Events: eventLog})
	if err != nil {
		t.Fatal(err)
	}
	psOpts := personalstateapi.Options{Store: psStore}
	if ho.wrapAuthorizer {
		psOpts.Authorizer = identities
	}
	if ho.deviceAuth {
		psOpts.Members = identities
	}
	psAPI, err := personalstateapi.New(psOpts)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.DataDir = dir
	cfg.HTTP.Addr = "127.0.0.1:0"
	cfg.HTTP.UnixSocket = ""
	cfg.HTTP.Auth.Enabled = ho.auth
	if ho.bind {
		// The socket the configuration implies, which is what the CLI will
		// compute from data_dir too. Whether the server manages to bind it is
		// the question.
		cfg.HTTP.UnixSocket = filepath.Join(dir, "heyarr.sock")
	}

	srvOpts := httpapi.Options{
		Config:        cfg,
		Logger:        slog.New(slog.DiscardHandler),
		DB:            db,
		Verifier:      verifier,
		Events:        eventLog,
		Build:         buildinfo.Info{Version: "test", Commit: "abc123", Date: "2026-08-20T00:00:00Z"},
		SchemaVersion: 4,
		// Equal to SchemaVersion, so the golden --json shapes do not change
		// every time a migration is added. The drift tests set them apart
		// deliberately.
		KnownSchemaVersion: KnownSchemaVersion,
		CASRoot:            store2.Root(),
		Mount:              []httpapi.MountFunc{api.Mount, blobHandler.Mount, psAPI.Mount},
	}
	if ho.personal {
		// The personal profile's own wiring (personalsvc.peersAPI): the trust
		// routes on their own, without the resource API (#954).
		trustAPI, err := trust.New(trust.Options{
			DB:         db,
			Jobs:       queue,
			Ledger:     cat.Store,
			Membership: members,
			Identities: identities,
			Logger:     slog.New(slog.DiscardHandler),
			Now:        clock.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		srvOpts.Mount = []httpapi.MountFunc{blobHandler.Mount, psAPI.Mount, trustAPI.MountPeers, trustAPI.MountDeviceRevocation}
	}
	if ho.deviceAuth {
		srvOpts.DeviceVerifier = identities
		srvOpts.ManagementAuthorizer = allManaged{}
	}
	srv, err := httpapi.New(srvOpts)
	if err != nil {
		t.Fatal(err)
	}
	h := &Harness{
		T: t, DB: db, Jobs: queue, Events: eventLog, Tokens: store, Identities: identities,
		CAS: store2, Spaces: psStore, Clock: clock, DataDir: dir, Bound: ho.bind,
	}

	configPath := filepath.Join(dir, "heyarr.yaml")
	body := "data_dir: " + dir + "\npeer:\n  name: test\n"
	if ho.bind {
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		})
		h.HTTPServer = srv
		addr := ho.clientAddr
		if addr == "" {
			addr = srv.Addr()
		}
		body += "http:\n  addr: " + addr + "\n  auth:\n    enabled: " +
			strconv.FormatBool(ho.auth) + "\n"
	} else {
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		h.Server = ts
	}
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	h.ConfigPath = configPath
	return h
}

// Args prefixes a command line with the flags that point the CLI at this
// harness.
func (h *Harness) Args(rest ...string) []string {
	if h.Bound {
		// Deliberately no --addr: the CLI has to work out for itself where the
		// API is, which is what #170 got wrong.
		return append([]string{"--config", h.ConfigPath}, rest...)
	}
	return append([]string{"--config", h.ConfigPath, "--addr", h.Server.URL}, rest...)
}

// Exec runs a seeding statement against the database, failing the test on an
// error.
func (h *Harness) Exec(query string, args ...any) {
	h.T.Helper()
	if _, err := h.DB.Writer().ExecContext(context.Background(), query, args...); err != nil {
		h.T.Fatalf("seeding (%s): %v", query, err)
	}
}

// PutBlob writes bytes into the CAS and records them in the catalog, which is
// what an ingest would have done.
func (h *Harness) PutBlob(content string) cas.Descriptor {
	h.T.Helper()
	desc, err := h.CAS.Put(context.Background(), strings.NewReader(content))
	if err != nil {
		h.T.Fatal(err)
	}
	h.Exec(`INSERT INTO blobs (hash, size, mime, first_seen_at)
		VALUES (?, ?, 'application/octet-stream', ?)`,
		desc.Hash.String(), desc.Size, SeedTime)
	return desc
}

// KillJob drives a job to dead through the real queue: claim it, fail it,
// advance past the backoff, repeat until its attempts are exhausted.
//
// It is deliberately the queue's own state machine rather than an UPDATE that
// writes 'dead' into the row. A test that sets the state it wants to observe is
// testing its own SQL — and the transition it skips (attempts, finished_at,
// last_error) is exactly what the CLI reports.
func (h *Harness) KillJob(id string) {
	h.T.Helper()
	ctx := context.Background()
	const owner = "test-worker"

	for i := 0; i < 20; i++ {
		job, err := h.Jobs.Get(ctx, id)
		if err != nil {
			h.T.Fatalf("reading job %s: %v", id, err)
		}
		if job.State == jobs.Dead {
			return
		}
		// Past the longest backoff the queue can choose, so the job is due.
		h.Clock.Advance(30 * time.Minute)

		claimed, err := h.Jobs.Claim(ctx, jobs.ClaimOptions{
			Owner: owner, Types: []string{job.Type}, LeaseTTL: time.Minute,
		})
		if errors.Is(err, jobs.ErrNoWork) {
			continue
		}
		if err != nil {
			h.T.Fatalf("claiming %s: %v", id, err)
		}
		if claimed.ID != id {
			h.T.Fatalf("claimed %s while trying to fail %s — the fixture has more than one claimable job",
				claimed.ID, id)
		}
		failure := errors.New("the library root is not readable")
		if err := h.Jobs.Fail(ctx, claimed.ID, owner, failure); err != nil {
			h.T.Fatalf("failing %s: %v", id, err)
		}
	}
	h.T.Fatalf("job %s never reached dead", id)
}

// Client builds an API client pointed at the harness, for the tests that
// exercise the client package's own logic rather than a command.
func (h *Harness) Client(t *testing.T) *client.Client {
	t.Helper()
	c, err := client.New(client.Options{Addr: h.Server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// AwaitScanJob polls until a scan_library job exists and returns its id.
//
// Polling for the condition rather than sleeping: the job is enqueued by
// another goroutine running the CLI, and a fixed wait is a bet on machine speed
// that CI eventually loses.
func (h *Harness) AwaitScanJob() string {
	h.T.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var id string
		err := h.DB.Reader().QueryRowContext(context.Background(),
			`SELECT id FROM jobs WHERE type = 'scan_library' ORDER BY id ASC LIMIT 1`).Scan(&id)
		if err == nil {
			return id
		}
		if !errors.Is(err, sql.ErrNoRows) {
			h.T.Fatalf("looking for the scan job: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.T.Fatal("no scan job was ever enqueued")
	return ""
}

// ServeUnix binds the same handler on a unix socket and returns its path, so
// the default transport is exercised end to end rather than assumed to work.
func (h *Harness) ServeUnix(t *testing.T) string {
	t.Helper()
	// Not t.TempDir(): a socket path is a fixed-size array in a C struct (104
	// bytes on darwin), and the framework's temporary paths are long enough to
	// exceed it — which presents as "bind: invalid argument".
	dir, err := os.MkdirTemp("", "hy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Skipf("unix sockets are not usable here: %v", err)
	}
	srv := &http.Server{Handler: h.Server.Config.Handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

// CorruptBlobFile rewrites a blob's bytes underneath the CAS, which is what a
// failing disk or an external tool editing a hard-linked original does.
func CorruptBlobFile(t *testing.T, h *Harness, hash string) {
	t.Helper()
	found := ""
	err := filepath.WalkDir(h.CAS.Root(), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.Contains(hash, d.Name()) {
			found = path
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == "" {
		t.Fatalf("no file in the CAS is named after %s", hash)
	}
	// The stored file is read-only, as the CAS intends.
	if err := os.Chmod(found, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(found, []byte("not those bytes at all"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// NormalisePaths replaces the harness's temporary directory, which is the one
// thing in a --json shape that legitimately differs per run.
func (h *Harness) NormalisePaths(s string) string {
	return strings.ReplaceAll(s, h.DataDir, "<data_dir>")
}

// ---------------------------------------------------------------------------
// Fixtures — every identifier and timestamp fixed, so the golden files change
// only when a shape does.
// ---------------------------------------------------------------------------

// The fixture catalog's identifiers, as Seed writes them.
const (
	PeerID     = "01990000-0000-7000-8000-000000000p01"
	LibFilmsID = "01990000-0000-7000-8000-0000000000l1"
	LibBooksID = "01990000-0000-7000-8000-0000000000l2"
	RootID     = "01990000-0000-7000-8000-0000000000r1"
	Work1ID    = "01990000-0000-7000-8000-0000000000w1"
	Work2ID    = "01990000-0000-7000-8000-0000000000w2"
	Work3ID    = "01990000-0000-7000-8000-0000000000w3"
	Edition1ID = "01990000-0000-7000-8000-0000000000e1"
	Edition2ID = "01990000-0000-7000-8000-0000000000e2"
	Edition3ID = "01990000-0000-7000-8000-0000000000e3"
	Asset1ID   = "01990000-0000-7000-8000-0000000000a1"
	Asset2ID   = "01990000-0000-7000-8000-0000000000a2"
	Asset3ID   = "01990000-0000-7000-8000-0000000000a3"
	JobDeadID  = "01990000-0000-7000-8000-0000000000j2"

	Blob1Hash = "blake3:1111111111111111111111111111111111111111111111111111111111111111"
	Blob2Hash = "blake3:2222222222222222222222222222222222222222222222222222222222222222"

	SeedTime = "2026-08-01T00:00:00Z"
)

// Seed writes a small catalog: two libraries, three works, three assets, one
// dead job and one peer.
func (h *Harness) Seed() *Harness {
	h.T.Helper()

	h.Exec(`INSERT INTO peers (id, name, site, mode, endpoint, is_self, created_at)
		VALUES (?, 'peer-a', 'site-a', 'full', 'http://127.0.0.1:7777', 1, ?)`, PeerID, SeedTime)

	h.Exec(`INSERT INTO libraries (id, name, content_type, enabled, created_at) VALUES
		(?, 'films', 'movie', 1, ?), (?, 'books', 'book', 1, ?)`,
		LibFilmsID, SeedTime, LibBooksID, SeedTime)
	h.Exec(`INSERT INTO library_roots (id, library_id, path, ingest_mode, enabled, created_at)
		VALUES (?, ?, '/srv/films', 'reflink', 1, ?)`, RootID, LibFilmsID, SeedTime)

	h.Exec(`INSERT INTO works (id, content_type, work_key, title, sort_title, year, attributes, created_at, updated_at) VALUES
		(?, 'movie', 'arrival|2016', 'Arrival', 'arrival', 2016, '{"director":"Villeneuve"}', ?, ?),
		(?, 'movie', 'blade-runner-2049|2017', 'Blade Runner 2049', 'blade runner 2049', 2017, '{}', ?, ?),
		(?, 'book', 'dune|1965', 'Dune', 'dune', 1965, '{}', ?, ?)`,
		Work1ID, SeedTime, SeedTime, Work2ID, SeedTime, SeedTime, Work3ID, SeedTime, SeedTime)

	h.Exec(`INSERT INTO editions (id, work_id, label, edition_type, language, attributes, created_at) VALUES
		(?, ?, '2160p', 'remux', 'en', '{"hdr":"dv"}', ?),
		(?, ?, '1080p', 'web', 'en', '{}', ?),
		(?, ?, 'first', 'print', NULL, '{}', ?)`,
		Edition1ID, Work1ID, SeedTime, Edition2ID, Work2ID, SeedTime, Edition3ID, Work3ID, SeedTime)

	h.Exec(`INSERT INTO blobs (hash, size, mime, first_seen_at) VALUES
		(?, 42949672960, 'video/x-matroska', ?), (?, 8589934592, 'video/mp4', ?)`,
		Blob1Hash, SeedTime, Blob2Hash, SeedTime)

	h.Exec(`INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash, source_path,
			role, filename, mime, identification_source, missing_since, created_at, updated_at) VALUES
		(?, ?, ?, 'managed', ?, '/srv/films/Arrival.mkv', 'primary', 'Arrival.mkv', 'video/x-matroska', 'path', NULL, ?, ?),
		(?, ?, ?, 'managed', ?, '/srv/films/BR2049.mp4', 'primary', 'BR2049.mp4', 'video/mp4', 'path', ?, ?, ?),
		(?, ?, ?, 'linked', NULL, '/srv/books/Dune.epub', 'primary', 'Dune.epub', 'application/epub+zip', 'filename', NULL, ?, ?)`,
		Asset1ID, Edition1ID, LibFilmsID, Blob1Hash, SeedTime, SeedTime,
		Asset2ID, Edition2ID, LibFilmsID, Blob2Hash, SeedTime, SeedTime, SeedTime,
		Asset3ID, Edition3ID, LibBooksID, SeedTime, SeedTime)

	h.Exec(`INSERT INTO jobs (id, type, payload, state, priority, dedupe_key, required_capability,
			run_after, attempts, max_attempts, last_error, created_at, updated_at, finished_at) VALUES
		(?, 'ingest_artifact', '{"path":"/srv/films/Broken.mkv"}', 'dead', 100, NULL, '',
			?, 5, 5, 'the file could not be read', ?, ?, ?)`,
		JobDeadID, SeedTime, SeedTime, SeedTime, SeedTime)

	return h
}

var (
	uuidPattern      = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	timestampPattern = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T[\d:.]+Z`)
	tokenPattern     = regexp.MustCompile(auth.TokenPrefix + `[a-z2-7]+_[a-z2-7]+`)
)

// Normalise replaces the parts of command output that legitimately differ on
// every run, so a golden file asserts the *shape* — field names, nesting,
// presence — which is the part a client depends on and a refactor breaks
// silently.
func Normalise(s string) string {
	s = uuidPattern.ReplaceAllString(s, "<uuid>")
	s = timestampPattern.ReplaceAllString(s, "<timestamp>")
	s = tokenPattern.ReplaceAllString(s, "<token>")
	return s
}
