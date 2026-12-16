// Package mediasvc is heyarr's half of the controller (ADR-0107, #757): the
// resource API, MCP, the renderer and relay routes, the compatibility adapters,
// web login, the streaming leg, and the acquisition, enrichment and catalog-sync
// beats. The profile-neutral core (internal/controller) builds everything both
// binaries serve and hands it here through service.RouteDeps; only cmd/heyarr
// links this package, which scripts/link-guard.sh checks.
package mediasvc

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rarebit-one/void-which-binds-go/hashing"
	vbrelay "github.com/rarebit-one/void-which-binds-go/relay"

	"github.com/rarebit-one/heyarr-core/fabric/peer/identity"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/api/dlna"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/mcp"
	"github.com/rarebit-one/heyarr-core/internal/api/opds"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	"github.com/rarebit-one/heyarr-core/internal/api/relay"
	"github.com/rarebit-one/heyarr-core/internal/api/render"
	"github.com/rarebit-one/heyarr-core/internal/api/resources"
	"github.com/rarebit-one/heyarr-core/internal/api/subsonic"
	"github.com/rarebit-one/heyarr-core/internal/api/weblogin"
	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	"github.com/rarebit-one/heyarr-core/internal/catalogtomb"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/discovery"
	"github.com/rarebit-one/heyarr-core/internal/downloads"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/indexers"
	"github.com/rarebit-one/heyarr-core/internal/media"
	"github.com/rarebit-one/heyarr-core/internal/media/ffmpeg"
	"github.com/rarebit-one/heyarr-core/internal/media/hls"
	"github.com/rarebit-one/heyarr-core/internal/media/probe"
	"github.com/rarebit-one/heyarr-core/internal/peer/catalogsync"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client/cruciform"
	"github.com/rarebit-one/heyarr-core/internal/providers"
	"github.com/rarebit-one/heyarr-core/internal/providers/musicbrainz"
	"github.com/rarebit-one/heyarr-core/internal/providers/openlibrary"
	"github.com/rarebit-one/heyarr-core/internal/providers/opensubtitles"
	"github.com/rarebit-one/heyarr-core/internal/providers/podcast"
	"github.com/rarebit-one/heyarr-core/internal/providers/tmdb"
	"github.com/rarebit-one/heyarr-core/internal/providers/tvdb"
	"github.com/rarebit-one/heyarr-core/internal/providers/webfeed"
	"github.com/rarebit-one/heyarr-core/internal/providers/youtube"
)

// Service is heyarr's media service. The zero value is ready to use.
type Service struct{}

var _ service.Service = Service{}

// New returns heyarr's media service, for controller.New.
func New() Service { return Service{} }

// Discovery announces heyarr as `_heyarr._tcp` (ADR-0094, #758).
func (Service) Discovery() discovery.Service { return discovery.ServiceMedia }

// PeerFanOut answers a sibling asking what this node did with the acquire ops
// it signed: media fan-out (ADR-0119), heyarr's alone.
func (Service) PeerFanOut(d service.PeerDeps) peerapi.FanOutSource {
	cat, err := mediaCatalog(d.Config, d.DB, d.Events, d.Log)
	if err != nil {
		// Only a peer surface with no database gets here; it answers no
		// fan-out asks, and the route answers 503. Said, not silent.
		if d.Log != nil {
			d.Log.Error("peer fan-out: opening the media catalog failed; the fan-out route will answer 503", "error", err)
		}
		return nil
	}
	return fanOutAnswers{cat: cat, site: d.Config.Peer.Site}
}

// mediaCatalog opens heyarr's media catalog over the controller database.
// The core hands every service the shared ledger (#959); the media catalog,
// with its works, libraries, wants and providers, is heyarr's to open.
func mediaCatalog(cfg config.Config, db *sqlite.DB, eventLog *events.Log, log *slog.Logger) (*catalog.Catalog, error) {
	return catalog.New(catalog.Options{
		DB: db, Events: eventLog, PeerName: cfg.Peer.Name, PeerSite: cfg.Peer.Site, Logger: log,
	})
}

// PrepareSchema converges the rows heyarr's configuration owns, after the core
// has migrated: the `libraries:` block becomes libraries and library roots with
// a scan queued for each, and the default quality profiles are seeded (§62).
// Both are media control-plane configuration, so they are heyarr's alone;
// Mnemosyne runs neither (#961).
func (Service) PrepareSchema(ctx context.Context, d service.SchemaDeps) error {
	// The libraries block is control-plane configuration, so the controller
	// owns turning it into rows — and the scan that follows is a job, because
	// the worker that runs it may be another process entirely (§4, ADR-0002).
	// A misconfigured library is a startup failure — discovering it hours later
	// when a scan silently never happens is much more expensive.
	if err := reconcileLibraries(ctx, d.DB, d.Config, d.Log); err != nil {
		return err
	}

	// Quality profiles are seeded before anything else can want them (§62,
	// M3-01). A Heyarr with no profiles is one where the first interesting
	// thing you can do — want something — requires authoring JSON against a
	// vocabulary you have not read.
	//
	// It converges on the profile name and never overwrites, so an operator
	// who tunes a default keeps their tuning across every restart.
	return seedQualityProfiles(ctx, d.DB, d.Config, d.Log)
}

// PeerPlacements is nil: heyarr keeps no two-site vault placement (ADR-0114),
// so the peer placement route answers 503.
func (Service) PeerPlacements(service.PeerDeps) peerapi.PlacementSource { return nil }

// Routes builds heyarr's client API: the resource API, the blob route, MCP and
// the personal-state plane (for heyarr's own media state — playlists, starred,
// history, reading position) behind the bearer guard, and the renderer route,
// the pairing relay, the HLS presentation, the compatibility adapters and web
// login outside it.
//
// It serves no vault (ADR-0107, #754): no vault blob upload and no placement
// pins, which are Mnemosyne's. Blob content serving (GET/HEAD) stays: it
// serves the library.
func (s Service) Routes(ctx context.Context, d service.RouteDeps) (service.Routes, error) {
	// The media toolchain (ADR-0023) is heyarr's alone: Mnemosyne does no media
	// work and does not link it (#959). Resolved here, before anything is
	// served, so a misconfigured path stops startup rather than being
	// discovered later, and so GET /api/v1/system can report what this node
	// can actually do. An absent toolchain is not an error.
	toolchain, err := media.Resolve(context.Background(), media.Options{
		FFprobePath:  d.Config.Media.FFprobePath,
		FFmpegPath:   d.Config.Media.FFmpegPath,
		PdftoppmPath: d.Config.Media.PdftoppmPath,
		Logger:       d.Log,
	})
	if err != nil {
		return service.Routes{}, fmt.Errorf("controller: %w", err)
	}
	legs, collectors, err := streamingLegs(ctx, d, toolchain)
	if err != nil {
		return service.Routes{}, err
	}
	api, secret, err := s.resourceAPI(ctx, d, legs)
	if err != nil {
		return service.Routes{}, err
	}
	mcpServer, err := s.mcpServer(d, api)
	if err != nil {
		return service.Routes{}, err
	}
	renderMounts, err := s.renderAndRelayRoutes(d, secret)
	if err != nil {
		return service.Routes{}, err
	}
	compatMounts, err := s.compatAdapters(d, secret)
	if err != nil {
		return service.Routes{}, err
	}
	routes := service.Routes{
		API: []httpapi.MountFunc{api.Mount, d.Blobs.Mount, mcpServer.Mount, d.PersonalState.Mount},
		// The HLS presentation (ADR-0126) is the second capability-addressed
		// route: a Cast receiver fetches it with no credential, as a television
		// fetches the render route.
		Public:     append(append(renderMounts, api.MountHLS), compatMounts...),
		Collectors: collectors,
		Media:      mediaInfo(toolchain),
	}
	login, err := webLogin(d)
	if err != nil {
		return service.Routes{}, err
	}
	if login != nil {
		routes.Public = append(routes.Public, login.Mount)
		routes.Sessions = login.Sessions()
	}
	return routes, nil
}

// webLogin stands up the Void-Which-Binds QR web-login (ADR-0053), a distinct
// trust root — a browser/TV that holds no device cert, logging in through a
// device that does — which feeds TWO of httpapi's seams at once: its /login +
// /signin routes join the public mounts, and its broker becomes the
// SessionValidator that accepts the tokens it mints. It is nil when
// renderBaseURL returns "": with no render surface there is nothing for the QR
// to dial back to. (Mnemosyne has no web login at all.)
func webLogin(d service.RouteDeps) (*weblogin.Handler, error) {
	base := renderBaseURL(d.Config)
	if base == "" {
		return nil, nil
	}
	opts := weblogin.Options{
		Identities: d.Identities,
		Base:       base,
		Logger:     d.Log,
	}
	// The shared notify plane (ADR-0102) carries the push login and the
	// cruciform-offload unwrap wake. It is additive to the QR: unconfigured, the
	// login is the QR flow and an unwrap wake wakes nobody.
	if plane := d.Notify; plane != nil {
		opts.LoginWaker, opts.UnwrapWaker = plane, plane
		// The URL is logged so an operator can see which plane wakes go to; the
		// bearer never is.
		d.Log.Info("web login wakes go through the notify plane", "notify_url", plane.Base)
	} else {
		d.Log.Info("no notify plane configured (notify.url): web login is QR-only and unwrap wakes wake nobody")
	}
	loginHandler, err := weblogin.New(opts)
	if err != nil {
		return nil, fmt.Errorf("controller: standing up web login: %w", err)
	}
	return loginHandler, nil
}

// streamingLegs builds the device-aware streaming leg's arms (ADR-0069):
// ffmpeg for the repackage and ffprobe for an on-demand probe, each only when
// this node resolved it. Absent, the plan still answers and says why
// (ADR-0023). The active-streams gauge comes back with them.
func streamingLegs(ctx context.Context, d service.RouteDeps, toolchain media.Toolchain) (streamLegs, []prometheus.Collector, error) {
	var legs streamLegs
	var collectors []prometheus.Collector
	if toolchain.FFmpeg.Available {
		streamer, err := ffmpeg.NewStreamer(ffmpeg.StreamerOptions{
			FFmpegPath: toolchain.FFmpeg.Path, MaxConcurrent: d.Config.Media.StreamConcurrency, Logger: d.Log,
		})
		if err != nil {
			return streamLegs{}, nil, fmt.Errorf("controller: %w", err)
		}
		legs.streamer = streamer
		// The active-streams gauge (ADR-0069), on the server's own registry so
		// it rides /metrics behind the same credential as everything else.
		collectors = append(collectors, prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: "heyarr", Subsystem: "playback", Name: "streams_active",
			Help: "On-the-fly repackage streams running now, one ffmpeg each.",
		}, func() float64 { return float64(streamer.Active()) }))
	}
	if toolchain.FFprobe.Available {
		prober, err := probe.New(probe.Options{FFprobePath: toolchain.FFprobe.Path, Logger: d.Log})
		if err != nil {
			return streamLegs{}, nil, fmt.Errorf("controller: %w", err)
		}
		legs.prober = prober
	}
	// The seekable presentation of the same repackage (ADR-0126) needs both
	// arms — ffmpeg to make segments, ffprobe to find where to cut — and a
	// directory to keep the segments a player has not fetched yet.
	if legs.streamer != nil && toolchain.FFprobe.Available && d.Config.Media.HLSCacheDir != "" {
		index, err := hls.NewIndexer(toolchain.FFprobe.Path, d.Log)
		if err != nil {
			return streamLegs{}, nil, fmt.Errorf("controller: %w", err)
		}
		legs.hls, err = hls.New(hls.Options{Root: d.Config.Media.HLSCacheDir, Runner: legs.streamer, Index: index, Logger: d.Log})
		if err != nil {
			return streamLegs{}, nil, fmt.Errorf("controller: %w", err)
		}
		go legs.hls.Run(ctx, hlsSweepInterval)
	}
	return legs, collectors, nil
}

// streamLegs carries the streaming leg's optional arms into the resource API. Either
// may be nil; the resource API treats nil as "this node cannot".
type streamLegs struct {
	streamer *ffmpeg.Streamer
	prober   *probe.Prober
	hls      *hls.Manager
}

// hlsSweepInterval is how often idle HLS runs and sessions are looked for.
// Well inside hls.DefaultProducerIdle, so a paused player's slot comes back
// within seconds of the idle limit rather than a whole interval after it.
const hlsSweepInterval = 10 * time.Second

// casBlobLocator hands the resource API a blob's local path (ADR-0069). The
// same shape the worker's remux store has, kept here rather than imported from
// the worker because roles share nothing in-process (invariant 4).
type casBlobLocator struct{ store cas.Store }

func (l casBlobLocator) SourcePath(ctx context.Context, blobHash string) (string, error) {
	h, err := hashing.Parse(blobHash)
	if err != nil {
		return "", err
	}
	return l.store.LocalPath(ctx, h)
}

// resourceAPI builds the resource API over the provider registry, the
// catalog op log and the renderer secret, and starts its progress beat. The
// secret is returned because the renderer and DLNA routes sign with it too.
func (s *Service) resourceAPI(ctx context.Context, d service.RouteDeps, legs streamLegs) (*resources.API, []byte, error) {
	// The provider registry, from configuration. Validation already happened
	// at config load — a malformed endpoint or a missing credential stopped
	// this process before it opened a database — so this cannot fail for a
	// reason an operator can act on.
	resolvedProviders, err := providers.Validate(d.Config.Providers)
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}
	// ADR-0014, at the other end of the ladder. Checked before the registry is
	// built so a refusal names the configuration rather than arriving after a
	// provider has been registered and reported.
	if err := checkDownloadPaths(d.Config, resolvedProviders, d.Log); err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}
	providerRegistry, err := providers.BuildWith(resolvedProviders, d.Log, nil,
		providers.Chain(indexers.Constructor, downloads.Constructor, tvdb.Constructor, tmdb.Constructor, podcast.Constructor, youtube.Constructor, webfeed.Constructor, opensubtitles.Constructor, musicbrainz.Constructor, openlibrary.Constructor))
	if err != nil {
		return nil, nil, fmt.Errorf("controller: building the provider registry: %w", err)
	}

	// The renderer capability secret (ADR-0040), read before the resource API
	// because that is what mints the URLs.
	secret, err := render.EnsureSecret(d.Config.DataDir)
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}

	// The editorial catalog op log a work's deletion emits to (ADR-0073, #449).
	// The store is stateless over the pools, so the peer surface constructs its
	// own; both write the same tables through the single writer. The signer is
	// this peer's identity key — load-failure is not fatal: a node with no
	// identity yet simply deletes locally, and emitWorkDeleteOp skips the op.
	catalogTomb, err := catalogtomb.New(catalogtomb.Options{Writer: d.DB.Writer(), Reader: d.DB.Reader()})
	if err != nil {
		return nil, nil, fmt.Errorf("controller: opening the catalog-tombstone store: %w", err)
	}
	catalogSigner, err := identity.Signer(d.Config.DataDir)
	if err != nil {
		d.Log.Debug("no identity key for catalog delete ops; deletes stay local", "error", err)
		catalogSigner = nil
	}
	// The on-demand force-sync behind POST /api/v1/catalog/sync. It needs the
	// peer surface's certificate to dial a sibling, so it is wired only when this
	// node has one; without it the route answers 503 (a single-site node).
	var (
		catalogSync resources.CatalogSyncTrigger
		// The siblings' outcomes for this site's acquire ops, asked over the
		// peer surface when acquisition status is read (ADR-0119 #924
		// amendment). Wired with the same certificate, for the same reason.
		fanOutPeek resources.SiblingFanOut
	)
	if d.Material != nil {
		catalogSync = catalogsync.NewSyncer(
			catalogTomb,
			catalogsync.NewClient(d.Material, d.Log),
			catalogSiblings{members: d.Members, self: d.SelfPeerID},
			d.Log)
		fanOutPeek = newSiblingFanOut(d.Material, d.Members, d.Log)
	}

	// ADR-0111: the site map. Validate already parsed it at startup, so an
	// error here means the config changed underneath us; fail rather than
	// silently run single-site.
	sites, err := config.ParseSites(d.Config.Sites, d.Config.Peer.Site)
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}

	cat, err := mediaCatalog(d.Config, d.DB, d.Events, d.Log)
	if err != nil {
		return nil, nil, fmt.Errorf("controller: opening the catalog: %w", err)
	}
	apiOpts := resources.Options{
		GuestRendererUDNs: d.Config.HTTP.Guest.RendererUDNs,
		AudioLanguages:    d.Config.Media.AudioLanguages,
		DB:                d.DB,
		Jobs:              d.Queue,
		Events:            d.Events,
		Tokens:            d.Tokens,
		Catalog:           cat,
		Providers:         providerRegistry,
		Membership:        d.Members,
		Identities:        d.Identities,
		Logger:            d.Log,

		CatalogTombstones: catalogTomb,
		CatalogSigner:     catalogSigner,
		CatalogSync:       catalogSync,
		SiblingFanOut:     fanOutPeek,

		RenderSecret:        secret,
		RenderBaseURL:       rendererBaseURL(d.Config),
		RenderPublicBaseURL: renderBaseURL(d.Config),
		SelfPeerID:          d.SelfPeerID,

		Blobs: casBlobLocator{store: d.BlobStore},

		Sites:          sites,
		SsdpSearchAddr: strings.TrimSpace(d.Config.Renderers.SsdpSearchAddr),
		LinkCapacities: buildLinkCapacities(d.Config.SiteLinks),
		RouteHeadroom:  d.Config.Route.Headroom,
	}
	// Typed nils must not become non-nil interfaces: "no streamer" has to
	// stay nil all the way down (ADR-0069).
	if legs.streamer != nil {
		apiOpts.Streamer = legs.streamer
	}
	if legs.prober != nil {
		apiOpts.Prober = legs.prober
	}
	if legs.hls != nil {
		apiOpts.HLS = legs.hls
	}
	api, err := resources.New(apiOpts)
	if err != nil {
		return nil, nil, fmt.Errorf("controller: %w", err)
	}
	// The progress producer (§68, ADR-0024). It is what finally emits
	// session transitions: until now the consumption state machine had no
	// producer at all, so every session stayed at "created".
	api.StartProgressBeat(ctx)

	return api, secret, nil
}

// mcpServer builds the MCP surface over the resource API.
func (s *Service) mcpServer(d service.RouteDeps, api *resources.API) (*mcp.Server, error) {
	// MCP mounts on the SAME authenticated router (§71, ADR-0019), so it
	// inherits the middleware chain, the request correlation and the `read`
	// scope floor rather than standing up a second server that would have to
	// re-earn all three. Its per-tool scope check turns that floor into a
	// contract.
	//
	// It is handed the resource API rather than the database for the write
	// intents: wanting content is one intent with two front doors, and two
	// implementations of it would drift silently.
	mcpServer, err := mcp.New(mcp.Options{
		DB:        d.DB,
		Resources: api,
		Jobs:      d.Queue,
		Logger:    d.Log,
		Version:   buildinfo.Get().Version,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	return mcpServer, nil
}

// renderAndRelayRoutes builds the unauthenticated renderer route and the two
// device-pairing relays — public mounts, in that order.
func (s *Service) renderAndRelayRoutes(d service.RouteDeps, secret []byte) ([]httpapi.MountFunc, error) {
	// The renderer route (ADR-0040). Its signing secret belongs to the node
	// that serves the bytes, so a capability is only valid here — which is why
	// this milestone mints one only for a replica on this node.
	renderHandler, err := render.New(render.Options{
		Blobs:  d.Blobs,
		Secret: secret,
		Logger: d.Log,
		// The same public origin the DIDL URLs use, so the serve side can build
		// an absolute CaptionInfo.sec URL for a Samsung set (ADR-0040).
		RenderBaseURL: rendererBaseURL(d.Config),
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	// The device-pairing relay (§40, ADR-0022, ADR-0038, ADR-0066): void-which-binds-go's
	// dumb, ephemeral, in-memory store-and-forward that two devices exchange
	// through so one that can vouch for the identity admits a new one — the
	// protocol `heyarr pair`, the void-which-binds CLI and the phone all speak, so this
	// node is the rendezvous for its own devices without a separately-run
	// `void-which-binds relay`. It is mounted publicly, like the renderer route, because
	// a device being paired has no credential and the relay grants no authority.
	// It carries the pairing default slots plus the cruciform-offload live path's
	// slots (its one-time pairing `confirm` and the recurring unwrap request/
	// response), so one node relay is the rendezvous for both device enrolment and
	// offload unwraps (ADR-0098). The relay stays a dumb, opaque store either way.
	relayV1Handler := relay.New(relay.Options{Logger: d.Log, Types: nodeRelayTypes()})

	return []httpapi.MountFunc{renderHandler.Mount, relayV1Handler.Mount}, nil
}

// nodeRelayTypes is the slot allow-list of the node's /pair/v1 relay: void-which-binds-go's
// pairing set (relay.DefaultTypes — commit, reveal, cert and, since ADR-0012,
// the signed `refuse`) plus the cruciform-offload slots. Building on DefaultTypes
// is what makes a void-which-binds-go bump carry a new pairing slot to the node.
func nodeRelayTypes() []string {
	return append(append([]string{}, vbrelay.DefaultTypes...),
		append(cruciform.RelayPairTypes, cruciform.RelayUnwrapTypes...)...)
}

// compatAdapters builds the OpenSubsonic, OPDS and DLNA adapters — public
// mounts, in that order.
func (s *Service) compatAdapters(d service.RouteDeps, secret []byte) ([]httpapi.MountFunc, error) {
	// The OpenSubsonic compatibility adapter (§70, M11). Like the renderer and
	// relay it is a PUBLIC mount: a Subsonic client cannot present a Heyarr
	// bearer credential, so the adapter authenticates in the protocol's own
	// terms — mapping the password onto the same tokens the API uses — rather
	// than sitting behind the /api/v1 bearer guard that would 401 it. It reads
	// the server-readable catalogue and delegates byte serving to the blob route;
	// it never touches the encrypted personal-state plane (§72).
	subsonicHandler, err := subsonic.New(subsonic.Options{
		DB:            d.DB,
		Auth:          d.Verifier,
		Blobs:         d.Blobs,
		ServerVersion: buildinfo.Get().Version,
		Logger:        d.Log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	// The OPDS compatibility adapter (§69, §70, M11). The publications
	// counterpart to the OpenSubsonic adapter, and a PUBLIC mount for the same
	// reason: an OPDS reader cannot present a Heyarr bearer credential the
	// group's way, so it authenticates with HTTP Basic — mapping the password
	// onto the same tokens the API uses. It reads the server-readable
	// publication catalogue and delegates byte serving to the blob route; it never
	// touches the encrypted personal-state plane (§72).
	opdsHandler, err := opds.New(opds.Options{
		DB:     d.DB,
		Auth:   d.Verifier,
		Blobs:  d.Blobs,
		Logger: d.Log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	// The DLNA/UPnP ContentDirectory MediaServer (§70, #202). A public mount
	// like render/pair/subsonic/opds: a television or speaker browses it with no
	// credential, and the res URLs it hands out are render capabilities, so the
	// device fetches bytes from the unauthenticated render route. It shares the
	// render signing secret so the URLs it mints verify there. Its BaseURL — the
	// advertised origin a device dials — is left empty here and travels with the
	// deferred SSDP advertisement work; a control point given the description URL
	// browses and plays without it.
	dlnaHandler, err := dlna.New(dlna.Options{
		DB:           d.DB,
		RenderSecret: secret,
		Logger:       d.Log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}

	return []httpapi.MountFunc{subsonicHandler.Mount, opdsHandler.Mount, dlnaHandler.Mount}, nil
}

// buildLinkCapacities converts the config.SiteLink slice into the map the
// render-route planner consumes (ADR-0111 §R2). Keys are normalised
// (lexicographically sorted) site pairs so lookup is order-independent.
func buildLinkCapacities(links []config.SiteLink) map[[2]string]float64 {
	if len(links) == 0 {
		return nil
	}
	out := make(map[[2]string]float64, len(links))
	for _, l := range links {
		key := l.Sites
		if key[0] > key[1] {
			key[0], key[1] = key[1], key[0]
		}
		out[key] = l.Mbit
	}
	return out
}

// mediaInfo renders a resolved toolchain for GET /api/v1/system.
//
// The mapping lives here rather than in internal/media so that the media
// package stays free of the API's wire shape, and in heyarr's service rather
// than in the HTTP package so that the HTTP foundation does not import the
// toolchain to describe it, and the core links none of it (#959).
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
