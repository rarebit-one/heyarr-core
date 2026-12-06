package mediasvc

import (
	"context"
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/controller/beat"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
)

// StartBeats starts heyarr's beats on the serving context: reconciliation and
// the upgrade scan, fan-out and peer-pull acquisition, provider health, the
// per-want search, follow, subtitle, store, enrich and cover beats, the
// download poll and the catalog op-log sync. The core starts the beats both
// services share (backup, personal-state replication, retention and the
// device write leases) after these.
func (Service) StartBeats(ctx context.Context, d service.BeatDeps) error {
	cfg, log, queue := d.Config, d.Log, d.Queue

	startReconciliation(ctx, queue, d.PeerHealth, log, beat.Wall)
	startUpgradeScan(ctx, queue, log, beat.Wall)
	// Fan-out acquisition (ADR-0119): apply siblings' acquire ops on a beat.
	if cfg.Acquisition.FanOut {
		fanOutInterval, _ := cfg.FanOutInterval()
		startFanOutBeat(ctx, queue, fanOutInterval, log, beat.Wall)
	}
	// Peer-pull (ADR-0119 amendment, #833): publish and land holds on the
	// same interval, for the libraries acquisition.peer_pull names.
	if cfg.Acquisition.PeerPull.Enabled() {
		peerPullInterval, _ := cfg.FanOutInterval()
		startPeerPullBeat(ctx, queue, peerPullInterval, log, beat.Wall)
	}
	// The provider health beat (#164). Same queue and the same serving
	// context: it is ongoing work and it must stop when the controller does.
	// See healthbeat.go for why a minute, why it runs on a degraded node, and
	// why its interval is also the capabilities cache's refresh rate.
	startProviderHealth(ctx, queue, log, beat.Wall)

	// The search beat (#130). It needs a catalog as well as a queue — unlike
	// the two sweeps above, it asks a per-want question before enqueueing
	// anything — and it shares the core's event log so the job transitions it
	// causes land in the same stream as everything else (§76, ADR-0009).
	beatCatalog, err := catalog.New(catalog.Options{
		DB: d.DB, Events: d.Events,
		PeerName: cfg.Peer.Name, PeerSite: cfg.Peer.Site, Logger: log,
	})
	if err != nil {
		return fmt.Errorf("controller: opening the catalog for the search beat: %w", err)
	}

	// Multi-episode files acquired before asset_items existed (#939): link each
	// to the further episodes its name spells, so those episodes' wants are
	// satisfied by bytes already held instead of being searched for. Idempotent
	// (zero after the first start) and not fatal: a failure leaves those wants
	// exactly as they were, and the next start tries again.
	if n, err := beatCatalog.BackfillFurtherEpisodes(ctx); err != nil {
		if ctx.Err() == nil {
			log.Warn("could not link multi-episode files to their further episodes", "error", err)
		}
	} else if n > 0 {
		log.Info("linked multi-episode files to their further episodes", "links", n)
	}

	startSearchBeat(ctx, beatCatalog, queue, log, beat.Wall)

	// The follow beat (§55, M12). The search beat's sibling: it asks a per-source
	// question — "what does this feed have now" — before enqueueing a poll, so it
	// needs the same catalog and shares the same queue and event log. Its polls
	// project item-scoped wants that the search beat above then drives. See
	// followbeat.go for why it mirrors the search beat and where it deliberately
	// differs (the poll outcome is stored, not derived from a resting state).
	startFollowBeat(ctx, beatCatalog, queue, log, beat.Wall)

	// The subtitle fetch beat (ADR-0085). A direct-route sibling of the search
	// beat: it enqueues a provider fetch for each subtitle want whose video is
	// held but whose caption is missing, on a quota-respecting cadence the fetch
	// job itself paces. See subtitlebeat.go.
	startSubtitleBeat(ctx, beatCatalog, queue, log, beat.Wall)
	startStoreBeat(ctx, beatCatalog, queue, log, beat.Wall)

	// The enrich beat (ADR-0087): it enqueues an enrich_work job for each held
	// music/book Work that is under-enriched (no cover and/or no canonical id), on
	// a gentle cadence the enrich job itself paces via a backoff schedule. See
	// enrichbeat.go.
	startEnrichBeat(ctx, beatCatalog, queue, log, beat.Wall)

	// The cover beat (ADR-0105): look inside each held book's own file once for
	// its cover — an EPUB's declared image, a PDF's first page. See coverbeat.go.
	startCoverBeat(ctx, beatCatalog, queue, log, beat.Wall)

	// The download poll beat (#247). Same queue and the same serving context.
	// See downloadbeat.go for why fifteen seconds rather than the health
	// beat's minute, why the startup pass is the important one, and why this
	// beat asks the configuration first where the health beat does not.
	startDownloadPoll(ctx, cfg.Providers, queue, log, beat.Wall)

	// The editorial catalog op-log converges between the two controllers of an
	// active-active pair by default (ADR-0073, #449): this beat runs the same
	// /peer/v1/catalog/ops exchange the route runs on demand, on a cadence, so a
	// work deleted at one site reaches the other without an operator. It shares
	// the backup cadence for the reason the state beat does — both are peer-sync
	// RPO intervals — and is a no-op on a single-site node with no peer surface.
	startCatalogOpsSync(ctx, d.DB, d.BackupInterval, d.Self.PeerID, log, d.Material, d.Members)
	return nil
}
