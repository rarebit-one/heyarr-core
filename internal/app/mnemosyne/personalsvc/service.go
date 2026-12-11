// Package personalsvc is Mnemosyne's half of the controller (ADR-0107, #757):
// vault blob upload, placement pins and their status, the peer-membership
// routes and the device tombstone, two-site placement drift and offers, and the
// placement and pin-expiry beats. The profile-neutral core (internal/controller)
// builds everything both binaries serve and hands it here through
// service.RouteDeps; only cmd/mnemosyne links this package, which
// scripts/link-guard.sh checks.
package personalsvc

import (
	"context"
	"fmt"
	"log/slog"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	personalstateapi "github.com/rarebit-one/heyarr-core/internal/api/personalstate"
	"github.com/rarebit-one/heyarr-core/internal/api/trust"
	"github.com/rarebit-one/heyarr-core/internal/api/vaultblob"
	"github.com/rarebit-one/heyarr-core/internal/api/vaultplacement"
	"github.com/rarebit-one/heyarr-core/internal/controller/beat"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/discovery"
	"github.com/rarebit-one/heyarr-core/internal/drift"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
	psstore "github.com/rarebit-one/heyarr-core/internal/personalstate/store"
)

// Service is Mnemosyne's personal service. The zero value is ready to use.
type Service struct{}

var _ service.Service = Service{}

// openLedger opens the shared ledger the personal service's beats and drift
// read run on (#959), not the media catalog: this node's self peer, and the
// media definition Mnemosyne's schema calls for — NoMedia, since its database
// is on its own fabric and personal chains (#975).
func openLedger(db *sqlite.DB, eventLog *events.Log, peerName, peerSite string, log *slog.Logger) (*corestore.Store, error) {
	return corestore.OpenChainLedger(db, eventLog, peerName, peerSite, log, schemaset.For(true).Media())
}

// New returns Mnemosyne's personal service, for controller.New.
func New() Service { return Service{} }

// Discovery announces Mnemosyne as `_mnemosyne._tcp` (ADR-0107, #758), so a
// heyarr client browsing `_heyarr._tcp` never finds it.
func (Service) Discovery() discovery.Service { return discovery.ServicePersonal }

// PrepareSchema converges nothing: Mnemosyne owns no configuration-owned rows.
// Library reconcile and quality-profile seeding are heyarr's media control
// plane (owner decision, #961) — a library here would queue scans no Mnemosyne
// worker runs, and the profiles would never be read — so config.Validate
// refuses a `libraries:` block on this profile. Rows an earlier release seeded
// into a Mnemosyne database are left where they are, inert: nothing reads
// them, and deleting them is not worth a migration that can only lose data.
func (Service) PrepareSchema(context.Context, service.SchemaDeps) error { return nil }

// PeerFanOut is nil: Mnemosyne evaluates no siblings' acquire ops (ADR-0119 is
// media fan-out), so the peer fan-out route answers 503 (#959).
func (Service) PeerFanOut(service.PeerDeps) peerapi.FanOutSource { return nil }

// PeerCatalogOps is nil: the editorial catalog op log is media (ADR-0073), and
// a pushed delete op would remove works from a Mnemosyne database. The peer
// catalog-ops route answers 503 (#975).
func (Service) PeerCatalogOps(service.PeerDeps) peerapi.CatalogOpSource { return nil }

// PeerCatalogSnapshots is nil: the §52 catalog snapshot's body is the media
// catalogue, which a Mnemosyne database does not hold once it runs on its own
// schema chains. The peer snapshot route answers 503 (#975).
func (Service) PeerCatalogSnapshots(service.PeerDeps) peerapi.SnapshotSource { return nil }

// PeerPlacements answers a sibling asking which blobs it wants kept there:
// two-site vault placement (ADR-0114).
func (Service) PeerPlacements(d service.PeerDeps) peerapi.PlacementSource {
	store, err := placementstore.New(placementstore.Options{DB: d.DB, Events: d.Events, Ledger: d.Ledger})
	if err != nil {
		// Only a peer surface with no database gets here; it offers no
		// placements, and the route answers 503.
		return nil
	}
	return newPlacementOffers(d.Ledger, store, d.Config.Placement.Siblings)
}

// Routes builds Mnemosyne's client API: blob content serving, vault blob
// upload, placement pins, the personal-state plane — and the peer-membership
// routes (/peers, #762) and the device tombstone. The rest of the resource API
// (works, assets, libraries, jobs, tokens, devices, events, sessions) is not
// mounted, nor are the scanner, ingest, search, acquisition, identification,
// render, relay, transcode, compat adapters, MCP and web login.
//
// Peers are the exception because the fabric they name is built here too: the
// mTLS peer surface, the encrypted-state replication beat, reconcile_peer and
// replicate_blob all run on Mnemosyne, and a sibling becomes a destination for
// any of them only through a membership record — which `mnemosyne peers add`
// writes over the client API, exactly as heyarr's does. Tokens stay CLI-only:
// `token create` opens the database directly.
//
// The device tombstone (DELETE /identities/devices, #914) is the second
// exception: a device's admission outlives its uninstalled app, and the
// tombstone is how this peer stops honouring it before it expires. Users are
// still pinned from the host (`admin user pin`), so the rest of the identity
// admin surface stays unmounted.
func (Service) Routes(_ context.Context, d service.RouteDeps) (service.Routes, error) {
	vaultMounts, err := vaultRoutes(d)
	if err != nil {
		return service.Routes{}, err
	}
	peersAPI, err := peersAPI(d)
	if err != nil {
		return service.Routes{}, err
	}
	drift, err := placementDrift(d)
	if err != nil {
		return service.Routes{}, err
	}
	api := append([]httpapi.MountFunc{d.Blobs.Mount}, vaultMounts...)
	api = append(api, d.PersonalState.Mount, peersAPI.MountPeers, peersAPI.MountDeviceRevocation)
	return service.Routes{API: api, PlacementDrift: drift}, nil
}

// vaultRoutes builds the vault upload and placement routes that sit beside the
// core's blob route.
func vaultRoutes(d service.RouteDeps) ([]httpapi.MountFunc, error) {
	// A restricted principal (ADR-0104) stores vault content only while it
	// holds a write grant on some space. The grant store is a second handle
	// over the personal-state tables, stateless over the pools like every other
	// one here.
	grants, err := psstore.New(psstore.Options{Writer: d.DB.Writer(), Reader: d.DB.Reader(), Events: d.Events})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the space-grant store: %w", err)
	}
	// A read-floor device may upload, confirm and pin while it is a writing
	// member of some space (ADR-0128): its user a member, the device holding
	// the space's current key.
	memberWrites, err := personalstateapi.NewMemberWriteAuthority(grants, d.Identities)
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	// The placement pins (ADR-0096), in the same database as the ledger: the
	// store both vault routes below write them through (#958).
	placements, err := placementstore.New(placementstore.Options{DB: d.DB, Events: d.Events, Ledger: d.Ledger})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the placement store: %w", err)
	}

	// The vault content ingest path (ADR-0021, ADR-0096): a client uploads a
	// pre-encrypted ciphertext blob, and the peer stores it and pins it to itself
	// so GC retains it (a vault blob has no assets row). Reads ride the shared
	// blobs GET route; only the write is vault-specific.
	vaultBlobHandler, err := vaultblob.New(vaultblob.Options{
		Store:    d.BlobStore,
		Pinner:   placements,
		SelfPeer: d.SelfPeerID,
		Logger:   d.Log,
		Grants:   grants,
		Members:  memberWrites,
		// Off by default during rollout (ADR-0096 amendment, #714).
		ProvisionalPins: d.Config.Placement.ProvisionalUploadPins,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	// The cross-site placement-pin route (ADR-0096). A device says a vault blob
	// should live on a peer OTHER than the one it uploaded to — the pin the
	// convergence union turns into a replication target — and takes it back when
	// its retention policy lets the blob go. It writes only opaque (blob, peer)
	// pairs to the same database, so it is the placement counterpart to
	// vaultBlobHandler above, which pins an upload to THIS node.
	vaultPlacementHandler, err := vaultplacement.New(vaultplacement.Options{
		Pinner:  placements,
		Logger:  d.Log,
		Grants:  grants,
		Members: memberWrites,
		// Where a blob is wanted and held (ADR-0114), for a client waiting
		// until a blob is safe at both sites.
		Status: placementStatus{store: placements, siblings: d.Config.Placement.Siblings},
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}
	return []httpapi.MountFunc{vaultBlobHandler.Mount, vaultPlacementHandler.Mount}, nil
}

// peersAPI builds the trust routes (internal/api/trust): the peer-membership
// routes (#762) and the device tombstone (#914), the same handlers heyarr's
// resource API mounts in its own table (#954).
//
// It is deliberately not heyarr's resource API, which carries the library, the
// render route and the playback machinery a node with no library has no use
// for. What the peer routes need is the membership store (enrolment and
// revocation) and the job queue (reconcile on demand, and cancelling the
// transfers queued to a removed peer). Not the ledger: a peer's catalog-snapshot
// state is the media catalogue's (ADR-0131), which Mnemosyne's own chains do
// not build, and the trust API reports none when it has no ledger (#975). The
// device tombstone needs only the identity store.
func peersAPI(d service.RouteDeps) (*trust.API, error) {
	api, err := trust.New(trust.Options{
		DB:         d.DB,
		Jobs:       d.Queue,
		Membership: d.Members,
		Identities: d.Identities,
		Logger:     d.Log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}
	return api, nil
}

// placementDrift reports two-site vault placement drift (ADR-0114, #662). Only
// a node with placement siblings has a two-site vault to report on.
func placementDrift(d service.RouteDeps) (func(context.Context) (drift.Placement, error), error) {
	if len(d.Config.Placement.Siblings) == 0 {
		return nil, nil
	}
	driftLedger, err := openLedger(d.DB, d.Events, d.Config.Peer.Name, d.Config.Peer.Site, d.Log)
	if err != nil {
		return nil, fmt.Errorf("controller: opening the ledger for placement drift: %w", err)
	}
	driftStore, err := placementstore.New(placementstore.Options{DB: d.DB, Events: d.Events, Ledger: driftLedger})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the placement store for placement drift: %w", err)
	}
	siblings := d.Config.Placement.Siblings
	return func(ctx context.Context) (drift.Placement, error) {
		pc, err := driftStore.PlacementDrift(ctx, siblings)
		if err != nil {
			return drift.Placement{}, err
		}
		return drift.ComparePlacement(drift.Placement{
			Uploads: pc.Uploads, UploadsBehind: pc.UploadsBehind,
			Taken: pc.Taken, TakenBehind: pc.TakenBehind, TakenUnservable: pc.TakenUnservable,
		}), nil
	}, nil
}

// StartBeats starts Mnemosyne's beats on the serving context: two-site
// placement with the siblings it names, and the expiry of unconfirmed vault
// upload pins. The core starts the beats both services share (backup,
// personal-state replication, retention and the device write leases) after
// these.
func (Service) StartBeats(ctx context.Context, d service.BeatDeps) error {
	cfg := d.Config
	placementInterval, err := cfg.PlacementInterval()
	if err != nil {
		return err
	}
	startSiblingPlacement(ctx, d.DB, d.Events, placementInterval,
		cfg.Placement.Siblings, cfg.Peer.Name, cfg.Peer.Site, d.Log, d.Material, d.Members)
	// Unconfirmed vault upload pins (ADR-0096 amendment, #714): the vault is
	// Mnemosyne's alone (#754), and the beat runs only while
	// placement.provisional_upload_pins is on.
	startPinExpiry(ctx, d.DB, d.Events, cfg.Placement.ProvisionalUploadPins,
		cfg.Peer.Name, cfg.Peer.Site, d.Log, beat.Wall)
	return nil
}
