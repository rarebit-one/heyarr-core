// Package service is the seam between the profile-neutral controller core
// (internal/controller) and the service one binary assembles on top of it:
// heyarr's media service (internal/app/heyarr/mediasvc) or Mnemosyne's
// personal service (internal/app/mnemosyne/personalsvc). See ADR-0107 and
// heyarr-core#757.
//
// The core builds what both binaries serve — the database and its schema, the
// peer identity and the mTLS peer surface, authentication and device
// enrolment, the blob route, the personal-state plane, discovery and the
// peer-sync beats — and asks its Service for the rest. Which routes, beats and
// packages a binary carries is therefore decided by which Service its assembly
// hands the core, not by a profile switch inside it, and scripts/link-guard.sh
// checks the result with `go list -deps`.
//
// This package sits apart from the core so that a service imports neither the
// core nor the other service, and the core's own tests can still build a real
// controller over either.
package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rarebit-one/void-which-binds-go/notify"

	"github.com/rarebit-one/heyarr-core/fabric/peer/identity"
	"github.com/rarebit-one/heyarr-core/fabric/peer/mtls"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	personalstateapi "github.com/rarebit-one/heyarr-core/internal/api/personalstate"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/deviceauth"
	"github.com/rarebit-one/heyarr-core/internal/discovery"
	"github.com/rarebit-one/heyarr-core/internal/drift"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/peer/health"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
)

// Service is one binary's half of the controller.
type Service interface {
	// Discovery is the DNS-SD service this node announces as (ADR-0094,
	// #758): a Mnemosyne node must not show up to a heyarr client browsing
	// `_heyarr._tcp`.
	Discovery() discovery.Service

	// Routes builds this service's client API. The core has already built the
	// blob route and the personal-state plane (RouteDeps.Blobs and
	// RouteDeps.PersonalState); the service decides whether and in which order
	// they are mounted, so a route table is composed in exactly one place.
	Routes(ctx context.Context, d RouteDeps) (Routes, error)

	// PrepareSchema converges this service's configuration-owned rows, after
	// the core has migrated the database and before anything is served. It
	// runs on the startup context (see controller.Run): schema-shaped,
	// idempotent work that a SIGTERM must not cut in half. heyarr reconciles
	// its `libraries:` block and seeds its quality profiles here; Mnemosyne
	// owns no such rows (#961).
	PrepareSchema(ctx context.Context, d SchemaDeps) error

	// PeerPlacements answers a sibling asking which blobs it wants kept there
	// (ADR-0114), over the peer surface's ledger. Nil means this service keeps
	// no placement, and the peer route answers 503.
	PeerPlacements(d PeerDeps) peerapi.PlacementSource

	// PeerFanOut answers a sibling asking what this node did with the acquire
	// ops it signed (ADR-0119 #924 amendment), over the peer surface's ledger.
	// Nil means this service evaluates no siblings' acquire ops, and the peer
	// route answers 503.
	PeerFanOut(d PeerDeps) peerapi.FanOutSource

	// PeerCatalogOps is the editorial catalog op log a sibling reads and
	// pushes to (ADR-0073, #449). Every op names a media work, and applying a
	// delete removes one, so it is the media service's. Nil means this service
	// converges no catalog with a sibling, and the peer route answers 503
	// (#975).
	PeerCatalogOps(d PeerDeps) peerapi.CatalogOpSource

	// PeerCatalogSnapshots builds the catalog snapshot an attached Full Peer
	// reads (§52), over the peer surface's ledger. Its body is the media
	// catalogue, so it is the media service's. Nil means this service holds no
	// catalogue to snapshot, and the peer route answers 503 (#975).
	PeerCatalogSnapshots(d PeerDeps) peerapi.SnapshotSource

	// StartBeats starts this service's beats on the serving context. The core
	// starts its own (backup, personal-state replication, retention and the
	// device write leases) after it.
	StartBeats(ctx context.Context, d BeatDeps) error
}

// SchemaDeps is what a service's schema preparation runs on: the migrated
// database and the configuration whose rows it converges.
type SchemaDeps struct {
	Config config.Config
	Log    *slog.Logger
	DB     *sqlite.DB
}

// RouteDeps is what a service's routes are built from: the stores the core
// opened, this node's identity-derived material, and the two surfaces the core
// builds for every service.
type RouteDeps struct {
	Config config.Config
	Log    *slog.Logger

	DB         *sqlite.DB
	Tokens     *auth.Store
	Verifier   *auth.Verifier
	BlobStore  cas.Store
	Events     *events.Log
	Queue      *jobs.Queue
	Ledger     *corestore.Store
	Members    *membership.Store
	Identities *deviceauth.Store
	SelfPeerID string
	// Material is nil on a node with no peer identity (a test that builds
	// none): no sibling can be dialled.
	Material *mtls.Material
	// Notify is the shared notify plane (ADR-0102), nil when unconfigured.
	Notify *notify.EnqueueClient

	// Blobs is the client blob route (GET/HEAD /blobs/{hash}), with the
	// partial-source and transfer-ensure wiring only the client route carries.
	Blobs *blobs.Handler
	// PersonalState is the encrypted personal-state plane's device API (§38,
	// §42, ADR-0049).
	PersonalState *personalstateapi.API
}

// Routes is what a service adds to the client API server.
type Routes struct {
	// API mounts behind the authenticated /api/v1 group; Public mounts
	// outside it, on their own trust roots (ADR-0040). The core appends
	// device self-enrolment to Public.
	API, Public []httpapi.MountFunc
	// Sessions validates web-login sessions (ADR-0053); nil means this node
	// mints none.
	Sessions httpapi.SessionValidator
	// PlacementDrift reports two-site vault placement drift on GET
	// /api/v1/system (ADR-0114); nil means the service keeps no placement.
	PlacementDrift func(context.Context) (drift.Placement, error)
	// Collectors are registered on the server's own registry, so they ride
	// /metrics behind the same credential as everything else.
	Collectors []prometheus.Collector
	// Media is the external media toolchain this service resolved (ffmpeg,
	// ffprobe, pdftoppm; ADR-0023), reported by GET /api/v1/system. Only a
	// service that uses it resolves it (heyarr's); nil reports none, which is
	// the truth for a node that does no media work (#959).
	Media []httpapi.ToolInfo
}

// PeerDeps is what a service's peer-surface sources are built from: the peer
// surface's own ledger and event log over the controller database. A service
// that needs the media catalog builds it from DB and Events itself (#959).
type PeerDeps struct {
	Config config.Config
	Log    *slog.Logger
	DB     *sqlite.DB
	Events *events.Log
	Ledger *corestore.Store
	// SelfPeerID is this node's peer id, bound once by the core so a route
	// that names this controller never takes the value from a request.
	SelfPeerID string
}

// BeatDeps is what a service's beats run on: the queue and event log every
// beat shares, and this node's identity and peer fabric.
type BeatDeps struct {
	Config config.Config
	Log    *slog.Logger

	DB      *sqlite.DB
	Events  *events.Log
	Queue   *jobs.Queue
	Self    identity.Identity
	Members *membership.Store
	// Material and PeerHealth are nil on a node with no peer surface.
	Material   *mtls.Material
	PeerHealth *health.Tracker
	// BackupInterval is the peer-sync RPO interval the backup and
	// personal-state beats run on (§49), validated at config load.
	BackupInterval time.Duration
}
