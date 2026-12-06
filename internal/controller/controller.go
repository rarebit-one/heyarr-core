// Package controller hosts the API, the job scheduler and the reconcilers. It
// owns coordinated mutable decisions and never routinely moves bulk content
// bytes (spec §7).
package controller

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/rarebit-one/void-which-binds-go/notify"

	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	"github.com/rarebit-one/heyarr-core/internal/api/enrol"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	personalstateapi "github.com/rarebit-one/heyarr-core/internal/api/personalstate"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/controller/beat"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/deviceauth"
	"github.com/rarebit-one/heyarr-core/internal/discovery"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/guest"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/leases"
	"github.com/rarebit-one/heyarr-core/internal/media"
	"github.com/rarebit-one/heyarr-core/internal/peer/health"
	"github.com/rarebit-one/heyarr-core/internal/peer/identity"
	"github.com/rarebit-one/heyarr-core/internal/peer/leasesync"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/peer/mtls"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/replication"
	psstore "github.com/rarebit-one/heyarr-core/internal/personalstate/store"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/cas"
)

// Controller is the control-plane role.
//
// It is profile-neutral (#757): it builds what both binaries serve and asks
// its service.Service for the routes and beats that are one binary's alone.
type Controller struct {
	cfg config.Config
	log *slog.Logger
	db  *sqlite.DB
	svc service.Service
}

// New constructs the controller over the service its binary assembles —
// heyarr's media service or Mnemosyne's personal one. It must not start
// anything; Run does that, so that construction failures are reported before
// any listener exists.
func New(cfg config.Config, log *slog.Logger, svc service.Service) *Controller {
	return &Controller{cfg: cfg, log: log.With("role", "controller"), svc: svc}
}

// Name identifies the role in logs and supervision.
func (c *Controller) Name() string { return "controller" }

// startupTimeout bounds the work that must finish even if shutdown is
// requested — opening the database and migrating it. It exists so that a
// wedged migration cannot make the process unkillable.
const startupTimeout = 5 * time.Minute

// shutdownTimeout bounds draining in-flight HTTP requests. It sits inside
// cli.DefaultShutdownGrace so that the server gives up before the supervisor
// does — otherwise the supervisor's message ("roles did not stop") replaces the
// server's, which is the one that says what was still in flight.
const shutdownTimeout = 10 * time.Second

// databaseOptions opens the database as a long-running role: a write stuck
// behind another process's lock fails after ServiceWriteWait, not the one
// minute a one-shot command waits (#910).
func (c *Controller) databaseOptions() sqlite.Options {
	return sqlite.Options{Path: c.cfg.Database.Path, Logger: c.log, WriteWait: sqlite.ServiceWriteWait}
}

// Run blocks until ctx is cancelled, then shuts down cleanly.
//
// Milestone 1 fills this in: the resource API (M1-14), the job scheduler
// (M1-05) and the reconcilers mount onto the HTTP foundation started here.
func (c *Controller) Run(ctx context.Context) error {
	// Startup deliberately does NOT use the shutdown context.
	//
	// A SIGTERM arriving while a migration is in flight would otherwise cancel
	// it mid-statement. Transactional DDL means that is safe rather than
	// corrupting, but it turns an ordinary restart into a startup *error* and
	// makes the next start redo the work — and a service you are afraid to
	// restart during an upgrade is worse than one that takes a moment longer to
	// stop. So schema work runs to completion, bounded by a timeout so a wedged
	// migration cannot make the process unkillable.
	startupCtx, cancelStartup := context.WithTimeout(context.WithoutCancel(ctx), startupTimeout)
	defer cancelStartup()

	// The controller is the only role that opens the database for writing: it
	// owns coordinated mutable state (§7, ADR-0003). Workers and peers reach it
	// through the controller, never by opening the file themselves.
	db, err := sqlite.Open(startupCtx, c.databaseOptions())
	if err != nil {
		return fmt.Errorf("controller: opening database: %w", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			c.log.Error("closing database", "error", err)
		}
	}()

	version, err := c.prepareSchema(startupCtx, db)
	if err != nil {
		return err
	}

	// Shutdown may have been requested while the schema work ran. That is a
	// clean stop, not a failure — report it as one.
	if ctx.Err() != nil {
		c.log.Info("controller stopped during startup", "schema_version", version)
		return nil
	}

	c.db = db

	node, err := c.bootstrapNode(startupCtx, db)
	if err != nil {
		return err
	}
	blobStore, self, material, peerHealth := node.blobStore, node.self, node.material, node.peerHealth

	srv, members, err := c.newServer(ctx, db, blobStore, version, peerHealth, self.PeerID, self.PublicKey, material)
	if err != nil {
		// Shutdown may have been requested while the server was being built — its
		// startup steps run on the shutdown context, so a cancel there (the
		// device-cert backfill, or any sibling added later) surfaces as an error.
		// That is a clean stop, the same as the schema-work check above, not a
		// startup failure.
		if ctx.Err() != nil {
			c.log.Info("controller stopped during startup", "schema_version", version)
			return nil
		}
		return err
	}
	if err := srv.Start(); err != nil {
		return fmt.Errorf("controller: %w", err)
	}

	// The peer fabric's listener (§26, ADR-0012, M4-05). It is constructed
	// unconditionally — which proves the identity on disk can still produce a
	// certificate — and binds only when peer.listen is set. A single-node
	// deployment needs no certificate configuration at all.
	peerSrv, err := c.newPeerSurface(db, self, members, blobStore, material, peerHealth)
	if err != nil {
		return err
	}
	if err := peerSrv.Start(); err != nil {
		return err
	}

	// mDNS / DNS-SD advertisement (ADR-0094 §Discovery, Phase 2). The client-
	// facing sibling of the renderer package's SSDP: it announces this node's
	// service — `_heyarr._tcp` for heyarr's, `_mnemosyne._tcp` for Mnemosyne's
	// (ADR-0107) — on the trusted interfaces so a client finds this
	// node without being told an address, and a heyarr client never finds a
	// Mnemosyne node. It is started after srv.Start() because it advertises the
	// port the TCP listener actually bound, and it is inert unless there is a
	// trusted, multicast-capable interface AND a reachable port — a socket-only
	// or loopback-only node names nothing a device on the LAN could dial,
	// exactly as it mints no renderer URL.
	advertiser := c.startDiscovery(ctx, srv.Addr())

	if err := c.startBeats(ctx, db, self, material, members, peerHealth); err != nil {
		return err
	}

	// "started" is logged only after every listener is bound. A start line
	// printed before the socket exists is a lie that costs someone an
	// afternoon: the supervisor, the acceptance script and an operator tailing
	// the log all treat it as "you can talk to it now".
	c.log.Info("controller started",
		"database", c.cfg.Database.Path,
		"schema_version", version,
		"peer_id", self.PeerID,
		// The PUBLIC key. It is what another site needs in order to enrol this
		// node (ADR-0012), and it is safe in a log by construction — the
		// private half is a file this process never reads into a log field.
		"peer_public_key", self.PublicKeyString(),
		"http_addr", srv.Addr(),
		"unix_socket", srv.SocketPath(),
		"auth_enabled", c.cfg.HTTP.Auth.Enabled,
		// Empty when this node serves no peer surface, which is a
		// configuration rather than a failure.
		"peer_addr", peerSrv.Addr())

	return c.serve(ctx, srv, peerSrv, advertiser)
}

// prepareSchema migrates the database and converges the configuration-owned
// rows on it, returning the schema version it is at. It runs on the STARTUP
// context (see Run).
func (c *Controller) prepareSchema(startupCtx context.Context, db *sqlite.DB) (int64, error) {
	if err := sqlite.Migrate(startupCtx, db); err != nil {
		return 0, fmt.Errorf("controller: migrating database: %w", err)
	}
	version, err := sqlite.SchemaVersion(startupCtx, db)
	if err != nil {
		return 0, fmt.Errorf("controller: reading schema version: %w", err)
	}

	// The libraries block is control-plane configuration, so the controller
	// owns turning it into rows — and the scan that follows is a job, because
	// the worker that runs it may be another process entirely (§4, ADR-0002).
	//
	// Like the migration above it, this runs on the STARTUP context rather than
	// the shutdown one, and for the same reason: it is idempotent schema-shaped
	// work that the next start would only have to redo, and a SIGTERM arriving
	// here should be an ordinary stop rather than a start that half-happened.
	// A misconfigured library is a startup failure — discovering it hours later
	// when a scan silently never happens is much more expensive.
	if err := reconcileLibraries(startupCtx, db, c.cfg, c.log); err != nil {
		return 0, err
	}

	// Quality profiles are seeded before anything else can want them (§62,
	// M3-01). A Heyarr with no profiles is one where the first interesting
	// thing you can do — want something — requires authoring JSON against a
	// vocabulary you have not read.
	//
	// It converges on the profile name and never overwrites, so an operator
	// who tunes a default keeps their tuning across every restart.
	if err := seedQualityProfiles(startupCtx, db, c.cfg, c.log); err != nil {
		return 0, err
	}
	return version, nil
}

// nodeBootstrap is what Run needs about this node before any listener exists:
// its CAS, its peer identity, the certificate material derived from it, and the
// peer-reachability tracker both servers record liveness through.
type nodeBootstrap struct {
	blobStore  cas.Store
	self       identity.Identity
	material   *mtls.Material
	peerHealth *health.Tracker
}

// bootstrapNode readies the CAS root and establishes the peer identity,
// certificate material and peer health, all before the server is constructed.
func (c *Controller) bootstrapNode(startupCtx context.Context, db *sqlite.DB) (nodeBootstrap, error) {
	// The CAS root is the controller's to have ready before it says it is up:
	// /readyz reports on it, and an operator who has not created it yet should
	// learn that from a readiness probe rather than from an ingest failing
	// hours into a scan. The layout inside it belongs to the storage fabric
	// (ADR-0006); all that happens here is that the directory exists.
	if c.cfg.CAS.Root != "" {
		if err := os.MkdirAll(c.cfg.CAS.Root, 0o750); err != nil {
			return nodeBootstrap{}, fmt.Errorf("controller: creating the CAS root %s: %w", c.cfg.CAS.Root, err)
		}
	}

	// The CAS is opened once, here, and handed to whatever serves from it. The
	// controller does not know the layout inside the root (ADR-0006) — only
	// that a store exists to read blobs through.
	blobStore, err := cas.OpenFS(c.cfg.CAS.Root)
	if err != nil {
		return nodeBootstrap{}, fmt.Errorf("controller: opening the CAS at %s: %w", c.cfg.CAS.Root, err)
	}

	// The peer identity, and ADR-0010's refusal.
	//
	// This runs BEFORE the server is constructed, let alone started. A node
	// that binds a listener and then discovers its identity is contested has
	// already served reads under it, and "the read was served by peer X" is a
	// claim that cannot be withdrawn once another machine has made it too.
	//
	// It is also before the reconcilers and the job queue: a job leased under
	// a contested identity is worse again, because the lease outlives the
	// process that took it.
	identityEvents, err := events.New(events.Options{
		Writer: db.Writer(), Reader: db.Reader(), Logger: c.log,
	})
	if err != nil {
		return nodeBootstrap{}, fmt.Errorf("controller: opening the event log for the peer identity: %w", err)
	}
	identityCatalog, err := catalog.New(catalog.Options{
		DB: db, Events: identityEvents,
		PeerName: c.cfg.Peer.Name, PeerSite: c.cfg.Peer.Site, Logger: c.log,
	})
	if err != nil {
		return nodeBootstrap{}, fmt.Errorf("controller: opening the catalog for the peer identity: %w", err)
	}
	self, err := identity.Ensure(startupCtx, identity.Options{
		DataDir: c.cfg.DataDir,
		Peers:   identityCatalog,
		CAS:     blobStore,
		Logger:  c.log,
	})
	if err != nil {
		return nodeBootstrap{}, fmt.Errorf("controller: %w", err)
	}

	// This node's certificate material, derived once and used twice: the peer
	// listener presents it, and the health probe dials with it (#184). It is
	// built here, before either, so that an identity that cannot produce a
	// certificate is a startup failure rather than a probe that quietly never
	// works.
	material, err := c.peerMaterial(self)
	if err != nil {
		return nodeBootstrap{}, err
	}

	// Peer reachability (§31, §32, M4-10, #184).
	//
	// Constructed BEFORE both servers, because both record liveness through
	// it: an inbound request from a peer is the best evidence that peer is up,
	// and it is evidence that arrives on the request path — on the client API
	// for anything holding a bearer token, and on the PEER surface for a
	// remote peer, which holds none.
	//
	// The idle probe dials the peer fabric itself, pinned, with this node's
	// certificate. It used to speak plain HTTPS to /healthz, which an mTLS
	// listener will not complete a handshake with — so in the topology this
	// milestone actually builds, the probe could not answer either, and a
	// remote peer's health never left `unknown` (#184).
	peerHealth, err := health.New(health.Options{
		DB:     db,
		Events: identityEvents,
		Prober: health.MTLSProber{Material: material, Logger: c.log},
		Logger: c.log,
	})
	if err != nil {
		return nodeBootstrap{}, fmt.Errorf("controller: opening peer health: %w", err)
	}
	return nodeBootstrap{blobStore: blobStore, self: self, material: material, peerHealth: peerHealth}, nil
}

// startBeats opens the queue, catalog and event log the controller's beats
// share and starts every one of them on the SERVING context.
func (c *Controller) startBeats(ctx context.Context, db *sqlite.DB, self identity.Identity,
	material *mtls.Material, members *membership.Store, peerHealth *health.Tracker,
) error {
	// The continuous control-plane backup (§49, ADR-0044, M7-02). Runs on both
	// services — personal state is worth backing up as much as the catalog.
	// The interval was validated at config load, so the error here cannot fire.
	backupInterval, _ := c.cfg.BackupInterval()

	// The event log and job queue shared by every beat, the service's and the
	// core's alike.
	reconcileEvents, err := events.New(events.Options{
		Writer: db.Writer(), Reader: db.Reader(), Logger: c.log,
	})
	if err != nil {
		return fmt.Errorf("controller: opening the event log for reconciliation: %w", err)
	}
	reconcileQueue, err := jobs.New(jobs.Options{
		Writer: db.Writer(), Reader: db.Reader(), Events: reconcileEvents,
	})
	if err != nil {
		return fmt.Errorf("controller: opening the job queue for reconciliation: %w", err)
	}

	// The service's own beats first: heyarr's acquisition, enrichment and
	// catalog-sync beats, or Mnemosyne's placement and pin-expiry beats.
	if err := c.svc.StartBeats(ctx, service.BeatDeps{
		Config: c.cfg, Log: c.log,
		DB: db, Events: reconcileEvents, Queue: reconcileQueue,
		Self: self, Members: members, Material: material, PeerHealth: peerHealth,
		BackupInterval: backupInterval,
	}); err != nil {
		return err
	}

	startBackup(ctx, db, reconcileEvents, c.cfg.DataDir, c.cfg.Backup.Dir,
		backupInterval, backupRetention(c.cfg.Backup.Retain), self.PeerID, c.log, material, members)

	// Encrypted personal state replicates to every trusted Full Peer by default
	// (§37, §45). It shares the backup cadence — both are peer-sync RPO intervals,
	// so a node that takes control-plane backups also fans out its personal state,
	// and one with backups disabled relies on the on-demand /state/replicate route
	// (a dedicated interval knob is a follow-up if the two need to diverge).
	startStatePlaneReplication(ctx, db, reconcileEvents, backupInterval,
		self.PeerID, c.log, material, members)

	// Retention pruning (#721). Validated at config load, so the errors here
	// cannot fire in production; they are read rather than dropped so a future
	// change to RetentionDurations cannot silently pass an unparsed value
	// through.
	eventsWindow, succeededWindow, deadWindow, _ := c.cfg.RetentionDurations()
	startRetention(ctx, db, reconcileEvents,
		eventsWindow, succeededWindow, deadWindow, c.log, beat.Wall)

	// The device write lease beat (ADR-0048, #285): every write-authorised
	// device gets a write lease for each sibling site. See leasebeat.go. Both
	// services: a management grant authorises write on either, and a sibling
	// honours a lease only after opting into this peer, so issuing is harmless.
	if err := c.startDeviceLeases(ctx, db, reconcileEvents, members); err != nil {
		return err
	}
	// Its other half: fetch the leases each sibling issued for this site into
	// the lease cache. See leasefetchbeat.go.
	return c.startLeaseFetch(ctx, db, reconcileEvents, self, material, members)
}

// startLeaseFetch starts the sibling lease fetch beat on the serving context.
// A node with no certificate material or no membership store has no peer
// surface and no sibling to fetch from, so it is a supported no-op there.
func (c *Controller) startLeaseFetch(ctx context.Context, db *sqlite.DB, eventLog *events.Log,
	self identity.Identity, material *mtls.Material, members *membership.Store,
) error {
	if material == nil || members == nil {
		return nil
	}
	return startSiblingLeaseFetch(ctx, db, eventLog, self.PublicKey, members,
		leasesync.NewClient(material, c.log), nil, c.log, beat.Wall)
}

// startDeviceLeases starts the device write lease beat on the serving context,
// signing with this node's identity key. A node with no membership store has no
// siblings to issue for.
func (c *Controller) startDeviceLeases(ctx context.Context, db *sqlite.DB, eventLog *events.Log, members *membership.Store) error {
	if members == nil {
		return nil
	}
	signer, err := identity.Signer(c.cfg.DataDir)
	if err != nil {
		return fmt.Errorf("controller: loading the identity key for device write leases: %w", err)
	}
	grants, err := catalog.New(catalog.Options{
		DB: db, Events: eventLog,
		PeerName: c.cfg.Peer.Name, PeerSite: c.cfg.Peer.Site, Logger: c.log,
	})
	if err != nil {
		return fmt.Errorf("controller: opening the management-grant store for device write leases: %w", err)
	}
	return startDeviceLeaseIssuer(ctx, db, eventLog, signer, grants, members, nil, c.log, beat.Wall)
}

// serve blocks until ctx is cancelled or a listener fails, then drains both
// servers and stops advertising.
func (c *Controller) serve(ctx context.Context, srv *httpapi.Server, peerSrv *peerapi.Server, advertiser *discovery.Advertiser) error {
	var runErr error
	select {
	case <-ctx.Done():
	case err := <-srv.Err():
		runErr = err
	case err := <-peerSrv.Err():
		runErr = err
	}

	// Draining must not use the cancelled context, or shutdown would return
	// instantly and kill every in-flight request — including a range response
	// halfway through a large blob, which is precisely the request most worth
	// finishing.
	shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancelShutdown()
	// Stop announcing before the listeners drain: a client that heard the last
	// announcement must not then find the port closed. Stop is a no-op when
	// advertisement was inert.
	advertiser.Stop()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		c.log.Error("the http server did not shut down cleanly", "error", err)
	}
	if err := peerSrv.Shutdown(shutdownCtx); err != nil {
		c.log.Error("the peer surface did not shut down cleanly", "error", err)
	}

	c.log.Info("controller stopped")
	return runErr
}

// newServer wires the HTTP API. Authentication is constructed even when it is
// disabled, so the two configurations differ in one boolean rather than in
// which objects exist.
// It returns the membership store alongside the server because the peer
// surface (M4-05) must consult the SAME trust root the enrolment endpoints
// write and the request guard reads. Two stores over one database would answer
// identically today and would be exactly the seam a cache gets added behind.
// The health tracker is passed IN rather than built here for the mirror-image
// reason: it is constructed before the server so that the peer guard mounted
// on this router can record liveness through the same tracker the idle probe
// and the reconciler read.
//
// selfKey is this node's public key: the site a sibling's write lease must name
// to lift a device here. Nil (a test that builds no identity) wires no lease
// check, which leaves every device on its grant or the read floor.
func (c *Controller) newServer(ctx context.Context, db *sqlite.DB, blobStore cas.Store, schemaVersion int64, peerHealth *health.Tracker, selfPeerID string, selfKey ed25519.PublicKey, material *mtls.Material) (*httpapi.Server, *membership.Store, error) {
	store, err := auth.NewStore(auth.StoreOptions{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}
	verifier, err := auth.NewVerifier(auth.VerifierOptions{Store: store})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}
	// Resolved here so a misconfigured path stops startup rather than being
	// discovered later, and so GET /api/v1/system can report what this node
	// can actually do (ADR-0023). An absent toolchain is not an error.
	toolchain, err := media.Resolve(context.Background(), media.Options{
		FFprobePath:  c.cfg.Media.FFprobePath,
		FFmpegPath:   c.cfg.Media.FFmpegPath,
		PdftoppmPath: c.cfg.Media.PdftoppmPath,
		Logger:       c.log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}

	// The log is built here rather than inside routes because it now has two
	// consumers: the resource API, which appends to it, and GET /api/v1/system,
	// which reports its head. One log, so the head the endpoint reports is the
	// head the stream resumes from.
	eventLog, err := events.New(events.Options{
		Writer: db.Writer(), Reader: db.Reader(), Logger: c.log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}
	// The peer fabric's trust root (§26, ADR-0012, M4-04). One store, shared
	// between the enrolment endpoints that write it and the request guard that
	// reads it, so that a peer removed through the API stops being trusted by
	// the very next request rather than by the next restart.
	members, err := membership.New(membership.Options{
		DB: db, Events: eventLog, Logger: c.log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: opening peer membership: %w", err)
	}
	// The Milestone 8 device-identity store (§40, ADR-0048): pinned user
	// identities and the device keys they vouch for. One store, shared by the
	// enrolment paths that write it and the authentication middleware that reads
	// it, so a device revoked through the API stops authenticating on the very
	// next request — the same "one trust root, read every request" shape as peer
	// membership above.
	deviceIdentities, err := deviceauth.New(deviceauth.Options{
		Writer: db.Writer(), Reader: db.Reader(), Events: eventLog,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: opening device identity store: %w", err)
	}
	// ADR-0068: a device enrolled before the op log existed holds a v1/v2 cert,
	// which IS a genesis-signed add. Record those once so the log speaks for
	// every enrolled device from the first start, not only after each device
	// next authenticates. Idempotent; zero on every start after the first.
	if n, err := deviceIdentities.BackfillLegacyCerts(ctx); err != nil {
		// A cancel landing while this query runs is a shutdown request, not a
		// failure: the backfill is idempotent and the next start redoes it. Surface
		// the context error so Run treats it as the clean stop it is (the same shape
		// as the schema-work check in Run), rather than wrapping it as a startup
		// error a reader would take for a broken database.
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("controller: recording legacy device certs as membership ops: %w", err)
	} else if n > 0 {
		c.log.Info("recorded legacy device certs as membership ops", "count", n)
	}
	warnIfNoUsersPinned(ctx, c.log, c.cfg.HTTP.Auth.Enabled, deviceIdentities)
	// A configured notify plane needs its bearer, so resolve it here whatever
	// the service makes of it: a set notify.url with no token stops startup on
	// every node, including loopback- or socket-only ones.
	var plane *notify.EnqueueClient
	if c.cfg.Notify.Enabled() {
		token, err := c.cfg.Notify.EnqueueToken()
		if err != nil {
			return nil, nil, fmt.Errorf("controller: %w", err)
		}
		plane = &notify.EnqueueClient{Base: strings.TrimSpace(c.cfg.Notify.URL), Token: token}
	}

	routes, err := c.routes(ctx, routeDeps{
		db: db, tokens: store, verifier: verifier, blobStore: blobStore, eventLog: eventLog,
		members: members, identities: deviceIdentities, selfPeerID: selfPeerID, material: material,
		toolchain: toolchain, notify: plane,
	})
	if err != nil {
		return nil, nil, err
	}
	publicMounts := routes.Public
	// Device self-enrolment (ADR-0067): a paired device presents its user-signed
	// cert and a possession proof and is recorded under its pinned user, with no
	// admin step. It is a public mount for the same reason the relay is — the
	// device is not yet enrolled, so it cannot authenticate — and it is judged by
	// the SAME store the Device scheme verifies against. Core, so on both
	// services: Mnemosyne still enrolls devices (ADR-0107).
	enrolHandler, err := enrol.New(enrol.Options{Identities: deviceIdentities, Logger: c.log})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: standing up device self-enrolment: %w", err)
	}
	publicMounts = append(publicMounts, enrolHandler.Mount)
	// What this binary knows how to migrate to, as opposed to what the database
	// is actually at. The two are compared on GET /api/v1/system (#150), and
	// they are read from two different places on purpose: one is compiled in,
	// the other is on disk, and the whole point is to notice when they disagree.
	knownSchema, err := sqlite.KnownSchemaVersion()
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}

	// The follow-management authorizer (ADR-0061): the same catalog the resource
	// endpoints write grants through, read here to resolve a web-login session's
	// scope. It reads only the session_management_grants table, so a second
	// catalog instance is harmless — the state it consults is on disk, not in
	// memory — and it keeps the interim write-authorization path off the read
	// floor without threading the resource API back out of routes. It is consulted
	// only on the session path, so a node with no broker (sessions == nil) pays it
	// nothing.
	grantAuthorizer, err := catalog.New(catalog.Options{
		DB: db, Events: eventLog,
		PeerName: c.cfg.Peer.Name, PeerSite: c.cfg.Peer.Site, Logger: c.log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: opening the management-grant store: %w", err)
	}

	// The guest access-lease issuer (ADR-0094): when guest mode is enabled, a
	// credential-less caller from inside the trusted-net boundary is admitted as a
	// guest backed by a short-lived M7 lease. It is the SAME access_leases table,
	// signer and event log the peer surface's lease store uses — a second handle
	// over one store of record, the pattern the personal-state and catalog stores
	// already follow here — so a guest lease is listable and revocable exactly as
	// a cross-site lease is. Built only when the mode is on, so a node that never
	// serves guests loads no lease signer for it.
	var guestLeases httpapi.GuestLeaseIssuer
	if c.cfg.HTTP.Guest.Enabled {
		leaseSigner, err := identity.Signer(c.cfg.DataDir)
		if err != nil {
			return nil, nil, fmt.Errorf("controller: loading the identity key for guest leases: %w", err)
		}
		guestLeaseStore, err := leases.New(leases.Options{
			Writer: db.Writer(), Reader: db.Reader(), Events: eventLog,
			Signer: leaseSigner, Siblings: siblingKeys{store: members},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("controller: opening the guest access-lease store: %w", err)
		}
		guestLeases = guest.NewMinter(guestLeaseStore, guest.DefaultTTL)
	}

	writeLeases, err := c.deviceWriteLeases(ctx, db, eventLog, members, selfKey)
	if err != nil {
		return nil, nil, err
	}

	srv, err := httpapi.New(httpapi.Options{
		Config:           c.cfg,
		Logger:           c.log,
		DB:               db,
		Verifier:         verifier,
		GuestLeases:      guestLeases,
		DeviceVerifier:   deviceIdentities,
		SessionValidator: routes.Sessions,
		// The same store, asked a different question: is the device that
		// approved this session still a member (#420). Wired here rather than
		// left nil so a revoked device's live sessions stop on the next
		// request rather than at their own expiry.
		DeviceMembership:     deviceIdentities,
		ManagementAuthorizer: grantAuthorizer,
		DeviceWriteLeases:    writeLeases,
		Events:               eventLog,
		Media:                mediaInfo(toolchain),
		Build:                buildinfo.Get(),
		SchemaVersion:        schemaVersion,
		KnownSchemaVersion:   knownSchema,
		PlacementDrift:       routes.PlacementDrift,
		CASRoot:              c.cfg.CAS.Root,
		Mount:                routes.API,
		MountPublic:          publicMounts,
		PeerMembership:       members,
		PeerLiveness:         liveness(peerHealth),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}
	for _, collector := range routes.Collectors {
		if err := srv.Registry().Register(collector); err != nil {
			return nil, nil, fmt.Errorf("controller: registering a service metric: %w", err)
		}
	}
	return srv, members, nil
}

// routeDeps is what the client API is built from: the stores newServer
// opened and this node's identity-derived material. It exists so routes takes
// one value rather than ten positional parameters.
type routeDeps struct {
	db         *sqlite.DB
	tokens     *auth.Store
	verifier   *auth.Verifier
	blobStore  cas.Store
	eventLog   *events.Log
	members    *membership.Store
	identities *deviceauth.Store
	selfPeerID string
	material   *mtls.Material
	toolchain  media.Toolchain
	notify     *notify.EnqueueClient
}

// routes builds the two surfaces every service serves — the client blob route
// and the personal-state plane — and hands them, with the stores beneath them,
// to the service, which composes its client API from them.
//
// It is one function rather than a literal inside newServer because the
// OpenAPI parity test (ADR-0015) drives *this* path. A test that built its own
// list of mounts would be asserting that the specification matches a second
// hand-maintained list, which is the failure the ADR exists to prevent.
//
// The authenticated API routes and the unauthenticated public ones (the
// renderer route, ADR-0040, and its kin) come back apart rather than in one
// slice because they are mounted on different routers with different trust
// roots, and a mix-up in either direction is severe: an API route mounted
// publicly is the library given away, and the renderer route mounted
// privately is a 401 for every television.
func (c *Controller) routes(ctx context.Context, d routeDeps) (service.Routes, error) {
	// The event log is passed in rather than built here because the queue
	// records its own transitions through it (§76, ADR-0009) and GET
	// /api/v1/system reports its head — and those must be the same log.
	queue, err := jobs.New(jobs.Options{Writer: d.db.Writer(), Reader: d.db.Reader(), Events: d.eventLog})
	if err != nil {
		return service.Routes{}, fmt.Errorf("controller: %w", err)
	}
	// The catalog answers §56's satisfaction questions for the API. It is the
	// same construction reconcileLibraries and the worker use — one catalog
	// per process would be tidier, and is a refactor rather than this issue.
	cat, err := catalog.New(catalog.Options{
		DB: d.db, Events: d.eventLog,
		PeerName: c.cfg.Peer.Name, PeerSite: c.cfg.Peer.Site, Logger: c.log,
	})
	if err != nil {
		return service.Routes{}, fmt.Errorf("controller: opening the catalog: %w", err)
	}
	blobHandler, err := c.blobRoute(d, queue, cat)
	if err != nil {
		return service.Routes{}, err
	}
	psAPI, err := c.personalStateAPI(d)
	if err != nil {
		return service.Routes{}, err
	}
	return c.svc.Routes(ctx, service.RouteDeps{
		Config: c.cfg, Log: c.log,
		DB: d.db, Tokens: d.tokens, Verifier: d.verifier, BlobStore: d.blobStore,
		Events: d.eventLog, Queue: queue, Catalog: cat,
		Members: d.members, Identities: d.identities, SelfPeerID: d.selfPeerID,
		Material: d.material, Toolchain: d.toolchain, Notify: d.notify,
		Blobs: blobHandler, PersonalState: psAPI,
	})
}

// blobRoute builds the client blob route. Both services mount it — heyarr's to
// serve the library, Mnemosyne's to serve vault ciphertext — and heyarr's
// renderer and compatibility adapters delegate byte serving to it.
func (c *Controller) blobRoute(d routeDeps, queue *jobs.Queue, cat *catalog.Catalog) (*blobs.Handler, error) {
	// The CLIENT blob route may serve a blob that is still arriving, blocking
	// until the requested range lands (§33, §84, ADR-0044). That capability is
	// wired HERE and nowhere else: the peer surface builds its own handler with
	// no Partial, so the peer content route keeps its untouched whole-blob
	// contract (ADR-0042). The adapter decodes the piece record into byte terms
	// so the blob-serving package needs no piece awareness; a store that cannot
	// stage partials does not satisfy the reader, and the route falls back to a
	// plain 404.
	var partialSource blobs.PartialSource
	if pr, ok := d.blobStore.(partialStore); ok {
		partialSource = piecePartialSource{store: pr, log: c.log}
	}
	// A GET for a blob this node DESIRES but does not hold, with no transfer in
	// flight, ensures one — idempotently, through the job table — and block-then-
	// serves off it (§33, #371 Option A). Wired only here, on the client route:
	// the gate (a want/replica intent already exists) keeps it from becoming
	// fetch-on-request, and the peer surface builds its own handler with neither
	// this nor Partial, so its whole-blob contract is untouched (ADR-0042).
	ensurer := blobTransferEnsurer{cat: cat, queue: queue, log: c.log}
	// A restricted principal (ADR-0104) reads only vault blobs. The grant store
	// is a second handle over the personal-state tables, stateless over the
	// pools like every other one here.
	grants, err := psstore.New(psstore.Options{Writer: d.db.Writer(), Reader: d.db.Reader(), Events: d.eventLog})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the space-grant store: %w", err)
	}
	blobHandler, err := blobs.New(blobs.Options{
		Store:      d.blobStore,
		Logger:     c.log,
		Partial:    partialSource,
		Ensure:     ensurer,
		VaultBlobs: cat,
		Grants:     grants,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}
	return blobHandler, nil
}

// personalStateAPI builds the encrypted personal-state plane's device-facing API.
func (c *Controller) personalStateAPI(d routeDeps) (*personalstateapi.API, error) {
	// The encrypted personal-state plane's device-facing API (§38, §42,
	// ADR-0049). It stores the opaque things a device pushes — a space, the
	// wrapped copies of its key, the encrypted changes — and can read none of
	// them (Invariant 6). The store is a thin single-writer wrapper over the same
	// controller database (ADR-0003); the peer-to-peer sync surface (#322) opens
	// its own over the same DB, which is safe because there is one writer.
	psStore, err := psstore.New(psstore.Options{Writer: d.db.Writer(), Reader: d.db.Reader(), Events: d.eventLog})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the personal-state store: %w", err)
	}
	// On a node with a peer surface (it has certificate material), the plane
	// replicates to every trusted Full Peer (§37, §45): the reconciler dials each
	// peer's state routes with this node's cert and pushes the opaque metadata,
	// wrapped keys and missing changes. Without material there is no peer to reach,
	// and the replicate route answers 503 — a single-peer node, not a wiring error.
	var replicator personalstateapi.Replicator
	if d.material != nil {
		replicator = replication.NewReconciler(
			psStore,
			replication.NewClient(d.material, c.log),
			fullPeerLister{members: d.members, self: d.selfPeerID},
			d.eventLog, c.log)
	}
	// Principals resolves the executor a space grant names (ADR-0104), and the
	// store's service recipients are the only wraps a restricted caller is
	// shown: its own. Members resolves the users a shared-space membership
	// change names and the device keys they hold (ADR-0108).
	// MemberWrites lets a member's read-floor device push changes to the
	// spaces it holds the current key of (ADR-0128).
	memberWrites, err := personalstateapi.NewMemberWriteAuthority(psStore, d.identities)
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}
	psAPI, err := personalstateapi.New(personalstateapi.Options{
		Store: psStore, Replicator: replicator, Authorizer: d.identities,
		Principals: d.tokens, Recipients: psStore, Members: d.identities,
		MemberWrites: memberWrites, Logger: c.log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	return psAPI, nil
}

// liveness converts a possibly-absent tracker into the interface the HTTP
// foundation takes.
//
// It exists because a typed nil pointer stored in an interface is not a nil
// interface: assigning a nil *health.Tracker straight to the field would give
// the guard something that reads as present and panics on first use. The
// conversion is one line and the bug is a nil dereference on the request path,
// so it is one line worth having.
func liveness(t *health.Tracker) httpapi.PeerLiveness {
	if t == nil {
		return nil
	}
	return t
}

// mediaInfo renders a resolved toolchain for GET /api/v1/system.
//
// The mapping lives here rather than in internal/media so that the media
// package stays free of the API's wire shape, and in the controller rather
// than in the HTTP package so that the HTTP foundation does not import the
// toolchain to describe it.
func mediaInfo(tc media.Toolchain) []httpapi.ToolInfo {
	tools := tc.Tools()
	out := make([]httpapi.ToolInfo, 0, len(tools))
	for _, t := range tools {
		out = append(out, httpapi.ToolInfo{
			Name:      t.Name,
			Path:      t.Path,
			Version:   t.Version,
			Available: t.Available,
			Detail:    t.Detail,
		})
	}
	return out
}
