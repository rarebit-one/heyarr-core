package mediaworker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/providers"
	"github.com/rarebit-one/heyarr-core/internal/worker"
)

// orphanDownloadGrace is how long a QUEUED/DOWNLOADING want may go unseen in its
// download client before the poll concludes the transfer is gone and fails the
// want back to idle (so it can be re-acquired). It must exceed a couple of poll
// intervals: a still-running download refreshes its row every pass, so it never
// goes stale, and the window only absorbs a single transient read that omits a
// transfer that still exists.
const orphanDownloadGrace = 5 * time.Minute

// stuckGrabGrace is how long a want may sit at idle carrying a failed transfer
// before the poll concludes its grab is wedged and re-drives it. It need only
// outlast the moment of failure — nothing else moves an idle want that holds a
// troubled row — but a short grace keeps the sweep from racing the same pass
// that failed it.
const stuckGrabGrace = 2 * time.Minute

// stuckIngestGrace is how long a want may sit in VERIFYING or INGESTING before
// the watchdog re-drives its ingest. It must comfortably exceed a legitimate
// verify-and-import of a large file (minutes, even under contention), because a
// genuine ingest that IS running holds its dedupe key live throughout — so the
// re-enqueue is a no-op for those and only reaches wants with no job at all.
const stuckIngestGrace = 20 * time.Minute

// strandedSelectionGrace is how long a want may rest in SELECTED with no grab
// job before the poll queues one again (#801), and how long after a grab died
// before it is queued again. It paces a client outage: the ordinary retries
// spend their attempt cap in about a minute, so without the second half a
// client that stays down would leave a dead grab per want on every beat.
const strandedSelectionGrace = 15 * time.Minute

// PollDownloadsStore is the part of the catalog the download poll uses. A
// *catalog.Catalog satisfies it; the handler depends on no more than it calls.
type PollDownloadsStore interface {
	Acquisition(ctx context.Context, desiredItemID string) (catalog.AcquisitionRecord, error)
	AcquisitionByExternal(ctx context.Context, provider, externalID string) (catalog.Acquisition, error)
	AdvanceAcquisition(ctx context.Context, desiredItemID string, t acquisition.Transition, detail string) (catalog.AcquisitionRecord, error)
	BlockRelease(ctx context.Context, b catalog.BlockedRelease) (bool, error)
	BlockTransferRelease(ctx context.Context, desiredItemID, provider, externalID string, phases []acquisition.Phase, detail string, reason catalog.BlockReason) (bool, error)
	ClearSearchSchedule(ctx context.Context, desiredItemID string) error
	DropAcquisition(ctx context.Context, desiredItemID string) error
	DropAcquisitionOf(ctx context.Context, desiredItemID, provider, externalID string) (bool, error)
	OrphanedDownloads(ctx context.Context, grace time.Duration) ([]catalog.OrphanedDownload, error)
	RecordAcquisition(ctx context.Context, a catalog.Acquisition) (bool, error)
	RepairSatisfiedRowlessDownloads(ctx context.Context, grace time.Duration) (int, error)
	SearchContextFor(ctx context.Context, desiredItemID string) (catalog.SearchContext, error)
	StuckGrabs(ctx context.Context, grace time.Duration) ([]catalog.StuckGrab, error)
	StuckIngests(ctx context.Context, grace time.Duration) ([]catalog.StuckIngest, error)
	StrandedSelections(ctx context.Context, grace time.Duration) ([]catalog.StrandedSelection, error)
}

// PollDownloadsHandler asks every download client what it is doing and drives
// §64's pipeline from the answer (§58, M3-10).
//
// # It only ever sees Heyarr's own transfers
//
// Downloader.Transfers filters on the label before this handler sees anything.
// The operator's own torrents are not merely skipped here, they are absent —
// so there is no path through this code that can act on one.
//
// # Idempotent, and silent when nothing changed
//
// It will be re-run (invariant 9). Running it twice over an unchanged queue
// writes the same rows the second time and emits nothing: a poll on a timer
// that emitted per pass would turn the event log into a heartbeat, and an event
// stream that is mostly noise is one nobody follows.
//
// # One bad client does not stop the pass
//
// A download client that is unreachable is logged and skipped, not returned as
// an error. Failing the job would mean one unreachable client stops every other
// one from being polled, and would put the pass into a backoff that reports the
// same thing more slowly.
func PollDownloadsHandler(
	reg *providers.Registry, cat PollDownloadsStore, ingests ProbeEnqueuer, log *slog.Logger,
) worker.HandlerFunc {
	return func(ctx context.Context, _ jobs.Job) error {
		clients := reg.Downloaders()
		if len(clients) == 0 {
			// No download client configured. A supported deployment
			// (ADR-0025), not an error, and not worth a log line per pass.
			return nil
		}

		var advanced, failed int
		// The clients that actually answered this pass. A want is only concluded
		// gone if the client that owns it answered and did not list it: an
		// unreachable client's transfers go unrefreshed but still exist, and
		// failing them because we could not ask would be the outage inventing a
		// loss.
		responded := make(map[string]bool, len(clients))
		for _, client := range clients {
			if ctx.Err() != nil {
				// The lease is tied to this context. Stopping mid-pass is safe
				// rather than wasteful: each transfer's conclusion is committed
				// as it is reached, and the next pass re-derives the rest.
				return nil
			}

			transfers, err := client.Transfers(ctx)
			if err != nil {
				failed++
				log.Warn("could not read a download client's queue",
					"provider", client.Name(), "error", err)
				continue
			}
			responded[client.Name()] = true

			for _, t := range transfers {
				n, err := reconcileTransfer(ctx, cat, ingests, client, t, log)
				if err != nil {
					failed++
					log.Warn("could not reconcile a transfer",
						"provider", client.Name(), "transfer", t.ID, "error", err)
					continue
				}
				advanced += n
			}
		}

		// A want stuck in QUEUED/DOWNLOADING whose transfer the client no longer
		// reports is a download removed out from under Heyarr: the client's
		// completion events never arrive, so nothing else moves it. Fail it back
		// to idle so it becomes eligible to re-acquire, instead of leaving it
		// parked forever. Runs after the present transfers are recorded above, so
		// every still-running download already has a fresh last_seen_at.
		a, f := sweepOrphanedDownloads(ctx, cat, responded, log)
		advanced += a
		failed += f

		// Older shared-transfer collisions could leave a satisfied want queued
		// without any acquisition. Repair only after the grab grace, without
		// touching its selection, the shared transfer, or unsatisfied wants.
		// An unsatisfied rowless collision remains for operator review: resetting
		// it here could repeatedly select a sibling's existing transfer.
		repaired, err := cat.RepairSatisfiedRowlessDownloads(ctx, orphanDownloadGrace)
		if err != nil {
			log.Warn("could not repair satisfied rowless downloads", "error", err)
			failed++
		}

		// The other end of the pipeline: wants whose download finished but whose
		// ingest wedged. Independent of whether any client answered this pass —
		// the bytes are already local — so it runs unconditionally.
		reingested := sweepStuckIngests(ctx, cat, ingests, log)

		// A grab that never fetched — a tracker that refused the infohash, a
		// magnet that resolved to nothing — fails the release back to idle but
		// leaves the want carrying a troubled row and its dead selection, where
		// no in-flight phase holds it and only the backed-off search beat would
		// ever look. Re-drive it: block the release and clear its backoff so a
		// fresh search picks another. Unconditional for the same reason the
		// ingest sweep is — the failure is settled in the row, not in whether a
		// client answered this pass.
		redriven, rf := sweepStuckGrabs(ctx, cat, log)
		failed += rf

		// A want whose grab died on its attempt cap — the download client was
		// down for longer than the retries — rests in SELECTED, where neither
		// the search beat nor the sweep above looks (#801). Queue its grab
		// again, paced by the grace.
		requeued, sf := sweepStrandedSelections(ctx, cat, ingests, log)
		redriven += requeued
		failed += sf

		// Logged only when something happened. A pass over a steady queue is
		// the normal case and should be invisible.
		if advanced > 0 || failed > 0 || reingested > 0 || redriven > 0 || repaired > 0 {
			log.Info("polled download clients",
				"clients", len(clients), "advanced", advanced, "failed", failed,
				"reingested", reingested, "redriven", redriven, "rowless_repaired", repaired)
		}
		return nil
	}
}

// reconcileTransfer moves one transfer's want along §64's pipeline.
//
// Returns how many state transitions it caused, so the caller can log a pass
// that did something and stay quiet about one that did not.
func reconcileTransfer(
	ctx context.Context, cat PollDownloadsStore, ingests ProbeEnqueuer, client providers.Downloader,
	t providers.Transfer, log *slog.Logger,
) (int, error) {
	provider := client.Name()
	existing, err := cat.AcquisitionByExternal(ctx, provider, t.ID)
	switch {
	case errors.Is(err, catalog.ErrNoAcquisitionRow):
		// A transfer carrying Heyarr's label that Heyarr has no row for.
		//
		// This is what a restart looks like from the other side: the daemon
		// kept the transfer, the row was lost, or an operator moved the
		// database. It is NOT an error and it must not be adopted either —
		// adopting it would attach somebody else's Heyarr's work to a want of
		// ours, which is the same class of mistake the label prevents, arriving
		// from a different direction.
		//
		// So it is reported and left alone. The transfer keeps running and an
		// operator can see it in the client.
		log.Info("a labelled transfer has no acquisition row",
			"provider", provider, "transfer", t.ID, "name", t.Name)
		return 0, nil
	case err != nil:
		return 0, err
	}

	// The row is refreshed on every pass regardless of whether the pipeline
	// moves: progress is a fact worth having between transitions, and it is
	// what makes "stuck since Tuesday" visible.
	updated := catalog.TransferToAcquisition(
		existing.ID, existing.DesiredItemID, provider, t, existing.LocalPath)
	if _, err := cat.RecordAcquisition(ctx, updated); err != nil {
		return 0, err
	}

	if t.Executable {
		if n, handled, err := refuseProgramTransfer(ctx, cat, client, existing, t, log); handled || err != nil {
			return n, err
		}
	}

	if t.Held {
		if err := startHeldTransfer(ctx, cat, client, existing, t, log); err != nil {
			return 0, err
		}
	}

	// existing.BytesDone is last pass's figure — RecordAcquisition above has
	// just overwritten the row with this pass's, so it is captured here, before,
	// to let advancePipeline tell a stuck transfer from one still pulling bytes.
	return advancePipeline(ctx, cat, ingests, provider, existing.DesiredItemID, t, existing.BytesDone, log)
}

// startHeldTransfer starts a transfer the client is holding stopped before it
// ever ran (#882): added stopped because the client's own default said so,
// which left grabs at 0% for weeks with the want reading QUEUED throughout.
//
// Only while the want is in flight on THIS transfer — its row names it (the
// caller found it by it) and the phase is QUEUED or DOWNLOADING. A want Heyarr
// failed, blocked or moved on from is not waiting on the transfer, and a
// labelled transfer with no row never reaches here: neither is Heyarr's to
// start. Which transfers count as held is the client's call (Transfer.Held),
// and it excludes one an operator stopped after it ran. Starting changes no
// phase, so no event: the transfer's first fetched bytes move the want as
// they always do. A failed start is logged and left for the next poll.
func startHeldTransfer(
	ctx context.Context, cat PollDownloadsStore, client providers.Downloader,
	acq catalog.Acquisition, t providers.Transfer, log *slog.Logger,
) error {
	s, ok := client.(providers.Starter)
	if !ok {
		return nil
	}
	state, err := cat.Acquisition(ctx, acq.DesiredItemID)
	if err != nil {
		return err
	}
	if p := state.State.Phase; p != acquisition.PhaseQueued && p != acquisition.PhaseDownloading {
		return nil
	}
	if err := s.Start(ctx, t.ID); err != nil {
		log.Warn("could not start a transfer the client is holding stopped; the next poll retries",
			"provider", client.Name(), "transfer", t.ID, "error", err)
		return nil
	}
	log.Info("started a transfer the client had added stopped",
		"provider", client.Name(), "transfer", t.ID, "desired_item_id", acq.DesiredItemID)
	return nil
}

// refuseProgramTransfer stops a transfer whose every file is a program (#819)
// as soon as its file list is known, rather than letting it finish, seed, and
// fail at ingest.
//
// A game want is exempt: its payload is installers (ADR-0120). One already
// VERIFYING or INGESTING is ingest's to refuse.
//
// # The order is the design
//
// The client's removal is the one step that cannot be undone, and the
// transfer, while the client lists it, is what brings the poll back here. So
// everything durable is written BEFORE the removal, and a failure there
// returns with the transfer in place for the next poll to retry:
//
//  1. The search schedule is cleared (for an in-flight want), so the want
//     searches at once when it reaches idle.
//  2. The release is blocked, in one transaction that first checks the want
//     is still in the phase sampled and its row still names this transfer,
//     so a search running in parallel cannot make it block the wrong release.
//  3. The transfer is removed with its data: a program nobody wants on disk,
//     which would otherwise keep seeding.
//  4. Only then is an in-flight want failed to idle, which is what makes it
//     searchable (the search beat takes only idle wants). If this step is
//     lost, the orphan sweep fails the want later, and the block from step 2
//     still keeps the search off the program.
//  5. The row is dropped last, and only while it still names this transfer.
//
// An idle want (an earlier pass whose removal failed, or a node-local ingest
// failure before the file list was known) runs the same steps without 1 and 4.
// One a search has just taken (SEARCHING to SELECTED) runs only 3 and 5. Its
// row still names this transfer, but its selection may already be the new
// pick, so nothing is blocked. Returns handled=false when the rule does not
// apply.
func refuseProgramTransfer(
	ctx context.Context, cat PollDownloadsStore, client providers.Downloader,
	acq catalog.Acquisition, t providers.Transfer, log *slog.Logger,
) (applied int, handled bool, err error) {
	sc, err := cat.SearchContextFor(ctx, acq.DesiredItemID)
	if err != nil {
		return 0, false, err
	}
	if sc.ContentType == identification.Game {
		return 0, false, nil
	}
	state, err := cat.Acquisition(ctx, acq.DesiredItemID)
	if err != nil {
		return 0, false, err
	}
	phase := state.State.Phase
	cause := fmt.Errorf("%w: every file in %q is a program, not %s",
		errExecutablePayload, t.Name, contentKind(sc.ContentType))
	switch phase {
	case acquisition.PhaseQueued, acquisition.PhaseDownloading:
		if err := cat.ClearSearchSchedule(ctx, acq.DesiredItemID); err != nil {
			return 0, true, err
		}
		fallthrough
	case acquisition.PhaseIdle:
		ours, err := cat.BlockTransferRelease(ctx, acq.DesiredItemID, client.Name(), t.ID,
			[]acquisition.Phase{phase}, cause.Error(), catalog.BlockVerificationFailed)
		if err != nil {
			return 0, true, err
		}
		if !ours {
			// The want moved on between the two reads: the next poll re-judges it.
			return 0, true, nil
		}
	case acquisition.PhaseSearching, acquisition.PhaseCandidatesFound, acquisition.PhaseSelected:
		// An idle want a search has just taken. Its row still names this
		// transfer (a row is replaced only when the next grab queues), but its
		// selection may already be the search's new pick, so no block is
		// written: blocking the selection could name the wrong release. The
		// program is removed now, before the grab replaces the row and takes
		// with it the only thing that leads back here. If a search ever picks
		// the program again, the in-flight path refuses and blocks it.
	default:
		return 0, false, nil
	}

	if r, ok := client.(providers.Remover); ok {
		if err := r.Remove(ctx, t.ID, true); err != nil {
			log.Warn("refused a program's release but could not remove its transfer; the next poll retries",
				"provider", client.Name(), "transfer", t.ID, "error", err)
			return 0, true, nil
		}
	}

	if phase == acquisition.PhaseQueued || phase == acquisition.PhaseDownloading {
		if _, err := cat.AdvanceAcquisition(ctx, acq.DesiredItemID,
			acquisition.TransitionFail, cause.Error()); err != nil {
			return 0, true, err
		}
		applied = 1
		log.Warn("refused a release whose payload is a program",
			"desired_item_id", acq.DesiredItemID, "transfer", t.ID, "cause", cause)
	}
	if _, err := cat.DropAcquisitionOf(ctx, acq.DesiredItemID, client.Name(), t.ID); err != nil {
		log.Warn("refused a program's release but could not drop its transfer row",
			"desired_item_id", acq.DesiredItemID, "error", err)
	}
	return applied, true, nil
}

// sweepOrphanedDownloads fails wants whose transfer has vanished from a client
// that answered this pass, returning them to idle so a fresh search can run.
//
// Without this, a torrent removed in the client's own UI (or lost to a restart)
// left the want in DOWNLOADING forever: PollDownloadsHandler only ever iterates
// the transfers a client currently reports, so a transfer that is simply gone is
// never the subject of any transition, and no other loop looks for wants whose
// download disappeared.
//
// The catalog restricts candidates to rows unseen for orphanDownloadGrace, so a
// still-running download (refreshed every pass) is never a candidate; this only
// adds the gate that the owning client actually answered this pass.
func sweepOrphanedDownloads(
	ctx context.Context, cat PollDownloadsStore, responded map[string]bool, log *slog.Logger,
) (advanced, failed int) {
	if len(responded) == 0 {
		return 0, 0
	}
	orphans, err := cat.OrphanedDownloads(ctx, orphanDownloadGrace)
	if err != nil {
		log.Warn("could not list orphaned downloads", "error", err)
		return 0, 1
	}
	for _, o := range orphans {
		if ctx.Err() != nil {
			return advanced, failed
		}
		if !responded[o.Provider] {
			// Its client did not answer this pass; we cannot tell a removed
			// transfer from an unreachable client, so leave it for a pass that can.
			continue
		}
		if _, err := cat.AdvanceAcquisition(ctx, o.DesiredItemID,
			acquisition.TransitionFail, "transfer absent from download client"); err != nil {
			failed++
			log.Warn("could not fail an orphaned download",
				"desired_item_id", o.DesiredItemID, "provider", o.Provider, "error", err)
			continue
		}
		if err := cat.DropAcquisition(ctx, o.DesiredItemID); err != nil {
			// The want already moved to idle; a lingering acquisition row is
			// harmless (the next grab replaces it) but worth a line.
			log.Warn("failed an orphaned download but could not drop its row",
				"desired_item_id", o.DesiredItemID, "error", err)
		}
		// Due a search now, not when its backoff says (#888). The backoff
		// was set by the search that chose this transfer, and for a want
		// that already holds bytes it can be a day out: the want sat idle
		// with "transfer absent" and nothing chose again. The release is NOT
		// blocked — a transfer lost to a client restart is still a good one,
		// and a person who removed it because it was bad blocks it, which
		// now removes the transfer too.
		if err := cat.ClearSearchSchedule(ctx, o.DesiredItemID); err != nil {
			log.Warn("failed an orphaned download but could not clear its search backoff",
				"desired_item_id", o.DesiredItemID, "error", err)
		}
		advanced++
		log.Info("failed a want whose transfer left the download client",
			"desired_item_id", o.DesiredItemID, "provider", o.Provider,
			"external_id", o.ExternalID, "name", o.ExternalName, "phase", string(o.Phase))
	}
	return advanced, failed
}

// sweepStuckIngests re-drives wants wedged in VERIFYING/INGESTING — a download
// that finished but whose ingest never completed and is not being retried.
//
// The counterpart to sweepOrphanedDownloads at the far end of the pipeline: an
// orphaned download lost its transfer BEFORE importing and is failed back to
// idle to re-acquire; a stuck ingest HAS its bytes and just needs the import
// re-run, so it is re-enqueued rather than failed. The ingest was queued once,
// on the transition into VERIFYING (see enqueueAcquisitionIngest); if that job
// was later lost — a crash mid-lease, a node OOM (this host has done both) — the
// want sits in INGESTING forever with no job. Nothing else looks for that.
//
// Re-enqueue is idempotent by construction (ADR-0008's partial-unique index):
// a still-running verify/ingest holds its dedupe key and the re-enqueue no-ops,
// while a want whose job is gone gets a fresh one. So this reaches exactly the
// wedged wants and leaves working ones alone; the grace in StuckIngests keeps it
// off a verify that is simply slow.
func sweepStuckIngests(
	ctx context.Context, cat PollDownloadsStore, ingests ProbeEnqueuer, log *slog.Logger,
) (reingested int) {
	stuck, err := cat.StuckIngests(ctx, stuckIngestGrace)
	if err != nil {
		log.Warn("could not list stuck ingests", "error", err)
		return 0
	}
	for _, s := range stuck {
		if ctx.Err() != nil {
			return reingested
		}
		enqueueAcquisitionIngest(ctx, ingests, s.DesiredItemID, log)
		reingested++
		log.Info("re-drove a wedged ingest",
			"desired_item_id", s.DesiredItemID, "phase", string(s.Phase))
	}
	return reingested
}

// sweepStuckGrabs re-drives wants stranded at idle after a failed grab — the
// grab-side analogue of BlockRelease's verify loop (§64, M3-13).
//
// A poll fails a release the download client could not fetch (a tracker that
// refused the infohash, a magnet that resolved to nothing) back to idle
// (advancePipeline's error branch) but leaves the troubled acquisition row and
// the selected candidate in place. From idle nothing re-drives the want:
// reconcile only sets satisfaction, sweepOrphanedDownloads only looks at
// in-flight phases, and the search beat both waits out the failed search's
// backoff (up to a day) AND would re-select the very release that just failed.
// The want sits missing forever, or loops on one dead release — the download
// counterpart of an ingest wedged with no job.
//
// The recovery is BlockRelease's: block the release that would not fetch so the
// search stops choosing it, drop its transfer row, and clear the search
// schedule so a fresh search runs now and picks a DIFFERENT candidate. Each
// failing release is blocked in turn until a fetchable one is found or the want
// runs out of candidates — convergence, not a loop. StuckGrabs only returns
// wants that HAVE a selected candidate to block and whose row still carries the
// trouble, so this reaches exactly the wedged wants and its grace keeps it off a
// want that only just fell back.
func sweepStuckGrabs(
	ctx context.Context, cat PollDownloadsStore, log *slog.Logger,
) (redriven, failed int) {
	stuck, err := cat.StuckGrabs(ctx, stuckGrabGrace)
	if err != nil {
		log.Warn("could not list stuck grabs", "error", err)
		return 0, 1
	}
	for _, g := range stuck {
		if ctx.Err() != nil {
			return redriven, failed
		}
		created, err := cat.BlockRelease(ctx, catalog.BlockedRelease{
			DesiredItemID: g.DesiredItemID,
			Provider:      g.Provider,
			CandidateID:   g.CandidateID,
			Title:         g.Title,
			Detail:        g.Trouble,
			Reason:        catalog.BlockGrabFailed,
		})
		if err != nil {
			failed++
			log.Warn("could not block a stuck grab's release",
				"desired_item_id", g.DesiredItemID, "candidate_id", g.CandidateID, "error", err)
			continue
		}
		// Drop the failed transfer row either way — it keeps the want out of the
		// next sweep whether or not this pass wrote the block.
		if err := cat.DropAcquisition(ctx, g.DesiredItemID); err != nil {
			log.Warn("blocked a stuck grab's release but could not drop its transfer row",
				"desired_item_id", g.DesiredItemID, "error", err)
		}
		if !created {
			// The release was already blocked yet came back selected — the
			// search chose a blocked release, which it must not. Do NOT clear the
			// backoff: re-driving into the same forbidden pick would hot-loop the
			// sweep. The dropped row keeps it out of the next pass, and the
			// anomaly is surfaced rather than papered over.
			log.Warn("a stuck grab's release was already blocked but was selected again",
				"desired_item_id", g.DesiredItemID, "provider", g.Provider,
				"candidate_id", g.CandidateID)
			continue
		}
		if err := cat.ClearSearchSchedule(ctx, g.DesiredItemID); err != nil {
			log.Warn("blocked a stuck grab's release but could not clear its search schedule",
				"desired_item_id", g.DesiredItemID, "error", err)
		}
		redriven++
		log.Info("re-drove a want whose grab was wedged at idle",
			"desired_item_id", g.DesiredItemID, "provider", g.Provider,
			"candidate_id", g.CandidateID, "title", g.Title, "trouble", g.Trouble)
	}
	return redriven, failed
}

// sweepStrandedSelections queues a grab again for each want stranded in
// SELECTED with no grab job to move it (#801).
//
// GrabReleaseHandler returns an ordinary error for a client that is down or
// refusing, so an outage longer than the attempt window walks the grab to
// dead and leaves the want SELECTED. Nothing else re-queues a SELECTED want,
// so it waited for a `jobs retry` by hand. The re-queued grab grabs whatever
// the want selects when it runs, and the queue dedupes it against a grab
// queued in the meantime.
//
// The release is NOT blocked, unlike sweepStuckGrabs: a dead grab job says
// the client could not be reached or would not take it, not that the release
// is unfetchable, and blocking a good release for an outage would lose it.
func sweepStrandedSelections(
	ctx context.Context, cat PollDownloadsStore, q ProbeEnqueuer, log *slog.Logger,
) (requeued, failed int) {
	stranded, err := cat.StrandedSelections(ctx, strandedSelectionGrace)
	if err != nil {
		log.Warn("could not list wants stranded in selected", "error", err)
		return 0, 1
	}
	for _, s := range stranded {
		if ctx.Err() != nil {
			return requeued, failed
		}
		if err := queueGrab(ctx, q, s.DesiredItemID, s.CandidateID); err != nil {
			failed++
			log.Warn("could not queue the grab for a want stranded in selected",
				"desired_item_id", s.DesiredItemID, "candidate_id", s.CandidateID, "error", err)
			continue
		}
		requeued++
		log.Info("queued the grab again for a want stranded in selected",
			"desired_item_id", s.DesiredItemID, "candidate_id", s.CandidateID)
	}
	return requeued, failed
}

// advancePipeline applies the §64 transition this transfer's state implies.
//
// Each edge is applied only when the machine is in a phase that admits it —
// the state machine refuses the rest, and a refusal here is expected rather
// than exceptional: a poll pass sees the same completed transfer many times
// and must move it exactly once.
func advancePipeline(
	ctx context.Context, cat PollDownloadsStore, ingests ProbeEnqueuer,
	provider, desiredItemID string, t providers.Transfer, prevBytesDone int64, log *slog.Logger,
) (int, error) {
	state, err := cat.Acquisition(ctx, desiredItemID)
	if err != nil {
		return 0, err
	}

	// The edges this transfer's state implies, in order — PLURAL, because a
	// transfer can move further between two passes than one edge covers.
	//
	// A finished transfer asks for `downloaded`, which is legal only from
	// DOWNLOADING. A want in QUEUED never saw `start_download`, so applying a
	// single edge refused it silently and the want stayed in QUEUED with a
	// completed download on disk, forever, looking exactly like a transfer
	// still running (#253).
	//
	// That is not a corner: the poll runs on a beat, and any download that
	// starts and finishes inside one interval is NEVER observed in progress.
	// It only became reachable when #225 gave anything the ability to put a
	// want into QUEUED in the first place.
	var wants []acquisition.Transition
	var detail string
	switch {
	case t.Done:
		// Complete → to VERIFYING, never straight to ingest: a client's claim of
		// completion is a claim by a third party about bytes it fetched from
		// strangers (invariant 1), which Heyarr hashes for itself.
		//
		// This comes BEFORE the error case ON PURPOSE. A finished transfer has
		// the bytes, and a stale tracker-error string does not un-download them:
		// a torrent whose one dead tracker set Error while its working trackers
		// carried it to 100% must ingest, not be thrown away for the string.
		// Verification is the gate that a completed-but-bad download hits, not
		// this.
		//
		// `start_download` is included and is RECORDED when it applies, even
		// though nobody watched bytes move. The alternative — skipping it —
		// leaves a hole in the phase sequence, and §64's edges are what the
		// event log is made of. The detail says which happened, so the history
		// is continuous AND honest.
		wants = []acquisition.Transition{
			acquisition.TransitionStartDownload, acquisition.TransitionDownloaded,
		}
	case t.Error != "" && t.BytesDone <= prevBytesDone:
		// Errored AND making no progress since the last pass: a transfer that is
		// genuinely stuck — a dead tracker with no reachable peers, or a release
		// the client could never start (BytesDone still 0). Fail it back to idle
		// so a fresh search picks another.
		//
		// The `<= prevBytesDone` guard is what stops a TRANSIENT error from
		// throwing away a download that is still moving. stall.go surfaces a
		// per-tracker rejection ("info hash is not authorized") as the transfer's
		// Error even when other trackers are serving it and bytes are flowing;
		// failing on the string alone abandoned a viable download, and once the
		// want was at idle the completing transfer was orphaned there and never
		// ingested (Alien Earth E7). A dead tracker among several does not stop a
		// torrent that is still pulling bytes, so only a stalled one is failed.
		wants, detail = []acquisition.Transition{acquisition.TransitionFail}, t.Error
	case t.BytesDone > 0:
		// Progress — bytes advanced since the last pass, or arrived for the first
		// time — with or without a transient error still on the transfer. Keep it
		// downloading; the error is recorded as trouble on the row (above) but is
		// not acted on while the bytes move.
		wants = []acquisition.Transition{acquisition.TransitionStartDownload}
	default:
		// Not done, no fresh bytes, and either no error or an error with nothing
		// yet fetched-and-moving: waiting in the queue. Nothing to apply.
		return 0, nil
	}

	var applied int
	var reachedVerifying bool
	for _, want := range wants {
		if _, err := state.State.Apply(want); err != nil {
			// Illegal from here, which is the normal case on a repeat pass:
			// the transfer is still complete and the want moved on three
			// passes ago. Not an error and not worth logging.
			continue
		}
		if want == acquisition.TransitionFail && state.State.Content == acquisition.SatisfactionSatisfied {
			// A satisfied want's grab is an upgrade, and the stuck-grab sweep
			// never looks at one: a satisfied want keeps the row of the transfer
			// that satisfied it, and a seeding transfer's tracker error must not
			// block the release it holds. So the dead upgrade is blocked here,
			// while the want is still in flight and its row names this transfer,
			// or the next upgrade search picks it again: grab, hours of nothing,
			// fail, re-pick (#830). Blocked before the fail, so a lost fail
			// still leaves the block in place.
			if _, err := cat.BlockTransferRelease(ctx, desiredItemID, provider, t.ID,
				[]acquisition.Phase{state.State.Phase}, detail, catalog.BlockGrabFailed); err != nil {
				return applied, err
			}
		}
		edgeDetail := detail
		if want == acquisition.TransitionStartDownload && t.Done {
			edgeDetail = "already complete when first observed"
		}
		rec, err := cat.AdvanceAcquisition(ctx, desiredItemID, want, edgeDetail)
		if err != nil {
			return applied, err
		}
		state = rec
		applied++
		if want == acquisition.TransitionDownloaded {
			reachedVerifying = true
		}
		log.Info("a transfer advanced its acquisition",
			"desired_item_id", desiredItemID, "transition", string(want),
			"detail", edgeDetail)
	}
	if applied == 0 {
		return 0, nil
	}

	// Reaching VERIFYING is what schedules the hash (M3-13).
	//
	// A JOB rather than doing it here, because hashing a 40 GB file inside the
	// poll would stall progress reporting for every other transfer, and a
	// lease sized for a poll would expire in the middle of it. It is also how
	// roles are allowed to talk at all (invariant 4).
	//
	// Enqueued only on the transition, not on every pass that sees a completed
	// transfer — the dedupe key makes a repeat harmless, but queueing one per
	// beat would fill the queue with work that is already done.
	// On what ACTUALLY applied, not on what was intended: a pass that walked
	// only start_download has not reached VERIFYING and has nothing to hash.
	if reachedVerifying && ingests != nil {
		enqueueAcquisitionIngest(ctx, ingests, desiredItemID, log)
	}
	return applied, nil
}

// enqueueAcquisitionIngest queues the hash-and-ingest for a completed transfer.
//
// A failure to enqueue is logged and swallowed rather than failing the poll.
// The transfer is complete and the state is recorded; losing the whole pass
// because a follow-up could not be queued would trade every other transfer's
// progress for this one's next step, and the next beat re-enqueues it anyway.
func enqueueAcquisitionIngest(
	ctx context.Context, ingests ProbeEnqueuer, desiredItemID string, log *slog.Logger,
) {
	if _, err := ingests.Enqueue(ctx, jobs.EnqueueOptions{
		Type:      acquisition.IngestJobType,
		Payload:   acquisition.IngestPayload{DesiredItemID: desiredItemID},
		DedupeKey: acquisition.IngestDedupeKey(desiredItemID),
	}); err != nil {
		log.Warn("could not queue the ingest for a completed acquisition",
			"desired_item_id", desiredItemID, "error", err)
	}
}

// NewAcquisitionID mints an identifier for an acquisition row.
//
// Here rather than inline so that the one place a UUIDv7 is minted for this
// table is greppable (ADR-0017).
func NewAcquisitionID() string { return uuid.Must(uuid.NewV7()).String() }

// downloadClientNames lists the configured download clients, for the startup
// log — the same reasoning as indexerNames.
func downloadClientNames(reg *providers.Registry) []string {
	var out []string
	for _, p := range reg.Route(providers.CapabilityDownload) {
		out = append(out, p.Name())
	}
	return out
}
