package mediaworker

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/domain/desired"
	"github.com/rarebit-one/heyarr-core/internal/domain/followed"
	"github.com/rarebit-one/heyarr-core/internal/domain/secret"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/providers"
	"github.com/rarebit-one/heyarr-core/internal/providers/httpjson"
	"github.com/rarebit-one/heyarr-core/internal/providers/transporterr"
	"github.com/rarebit-one/heyarr-core/internal/worker"
)

// subtitleProfileName is the seeded profile a projected subtitle want is judged
// by (ADR-0085) — a subtitle is accepted on its bytes, not a video quality bar.
const subtitleProfileName = "subtitle"

// The poll_source job (§55, M12) — one feed round-trip for one followed source.
//
// # It enumerates and projects, and archives nothing itself
//
// This is the follow pipeline's whole seam: it asks the source's feed adapter
// what items it now has, records each as a byte-less Item (ADR-0056), and
// projects each new item onto an item-scoped DesiredItem. From there the EXISTING
// acquisition pipeline — the search beat, the grab, the ingest — archives it
// untouched, which is the point of ADR-0057: following = enumerate + project +
// get out of the way. Nothing here searches, grabs or ingests.
//
// # A poll that finds nothing new is not a failure
//
// Like the search job, an empty poll is a modelled outcome, not an error: the
// source is between seasons, and it will not emit sooner because Heyarr asked
// again. The backoff lives on the SCHEDULE (RecordPollOutcome), not on the job's
// retry — a failed enumeration retries on the queue's backoff, a fruitless one
// backs off on the feed-poll cadence.
//
// # Idempotent (invariant 9)
//
// It will be re-run. UpsertItem is keyed on the source-stable item key, so a
// re-poll re-presents the same items without duplicating rows; and
// CreateDesiredItem is refused on a duplicate (target, profile), which the loop
// treats as "already projected" rather than an error. So a poll that crashed
// after some items but before others completes cleanly on its next run.

// idNamespaced is a feed adapter whose ref is a stable external-catalogue id (a
// TMDB or TVDB series id) rather than a URL, reporting which id space it belongs
// to. The TV metadata adapters implement it so a followed series' ref can be
// recorded as its work's external id; the podcast/channel/rss adapters, whose
// ref is a feed URL, do not.
type idNamespaced interface {
	IDNamespace() string
}

// PollSourceStore is the part of the catalog the source poll uses. A
// *catalog.Catalog satisfies it; the handler depends on no more than it calls.
type PollSourceStore interface {
	CreateDesiredItem(ctx context.Context, item desired.Item) (catalog.DesiredItemRecord, error)
	DesiredItemForItem(ctx context.Context, itemID, profileID string) (string, bool, error)
	FollowSource(ctx context.Context, id string) (catalog.StoredSource, error)
	ProfileIDByName(ctx context.Context, name string) (string, bool, error)
	RecordDirectRelease(ctx context.Context, desiredItemID string, cand acquisition.ReleaseCandidate) (bool, error)
	RecordPollOutcome(ctx context.Context, sourceID string, foundNew bool, now time.Time) error
	UpsertItem(ctx context.Context, workID string, fi followed.FeedItem) (catalog.Item, bool, error)
	WriteWorkExternalID(ctx context.Context, workID, source, value string) error
}

// PollSourceHandler runs one source's poll. reg resolves the feed adapter, cat
// stores items and wants, and grabs is the queue a fresh want's reconciliation
// is enqueued to (nil-tolerant, so a poll is exercisable without one).
func PollSourceHandler(
	reg *providers.Registry, cat PollSourceStore, grabs *jobs.Queue, log *slog.Logger,
) worker.HandlerFunc {
	return func(ctx context.Context, job jobs.Job) error {
		payload, err := worker.DecodePayload[followed.PollSourcePayload](job)
		if err != nil {
			return err
		}
		if payload.SourceID == "" {
			return errors.New("worker: poll_source needs a source")
		}

		src, err := cat.FollowSource(ctx, payload.SourceID)
		if err != nil {
			// The source was unfollowed between the beat enqueueing this and the
			// worker claiming it. Nothing to poll; the job is done.
			if errors.Is(err, catalog.ErrNoFollowSource) {
				log.Info("skipping a poll: the source is gone", "source_id", payload.SourceID)
				return nil
			}
			return err
		}

		provider, err := feedProviderFor(reg, src.Type)
		if err != nil {
			// No adapter for this source's type. A node with NO metadata adapter
			// should be unreachable — the job is capability-routed on `metadata`,
			// so a node with none never claims it (ADR-0025) — and a node missing
			// only THIS type's adapter is the misrouted-job case. Either way, fail
			// so the queue retries rather than silently recording a poll that never
			// looked.
			return fmt.Errorf("worker: polling %s: %w", payload.SourceID, err)
		}

		items, err := provider.Enumerate(ctx, src.FeedRef)
		if err != nil {
			// A failed enumeration is a call failure, not an empty feed (see
			// providers.FeedProvider). Fail the job so it retries on the queue's
			// backoff, and do NOT advance the poll schedule — a poll that did not
			// happen must not count as one that found nothing.
			return classifyPollFailure(fmt.Errorf("worker: enumerating source %s: %w", payload.SourceID, err))
		}

		// Record the series' catalogue id on its work, so identification-dependent
		// features can find it. TV identification is TVDB-first (ADR-0058) and
		// leaves a work with NO external id when TVDB is not the configured
		// adapter — yet the followed source has carried the id in feed_ref all
		// along, and the subtitle-fetch (DueSubtitleFetches) gates on the work
		// having a tmdb/imdb external id, so captions never fetch without it.
		// The feed adapter names the id space its ref belongs to (tmdb/tvdb); a
		// podcast or channel adapter, whose ref is a URL, does not and is skipped.
		// Idempotent (WriteWorkExternalID no-ops on conflict), so it runs every
		// poll harmlessly and self-heals a source followed before this existed on
		// that source's next poll.
		if src.Type == followed.TypeTVSeries {
			if ns, ok := provider.(idNamespaced); ok {
				if idSource := ns.IDNamespace(); idSource != "" {
					if werr := cat.WriteWorkExternalID(ctx, src.WorkID, idSource, src.FeedRef); werr != nil {
						log.Warn("could not record a series' external id from its follow",
							"source_id", payload.SourceID, "work", src.WorkID,
							"id_source", idSource, "error", werr)
					}
				}
			}
		}

		// Resolve the subtitle profile once, only when this source wants subtitles
		// (ADR-0085 §6). Its absence is not a poll failure — a node whose profiles
		// have not seeded yet should still archive the primary items — so a missing
		// profile logs and disables subtitle projection for this pass rather than
		// failing the whole poll.
		subtitleProfileID := ""
		if len(src.WantSubtitles) > 0 {
			id, ok, perr := cat.ProfileIDByName(ctx, subtitleProfileName)
			if perr != nil {
				return fmt.Errorf("worker: resolving the subtitle profile for source %s: %w", payload.SourceID, perr)
			}
			if ok {
				subtitleProfileID = id
			} else {
				log.Warn("a followed source wants subtitles but the subtitle profile is not seeded; skipping subtitle projection",
					"source_id", payload.SourceID)
			}
		}

		now := time.Now().UTC()
		var discovered, projected int
		for _, fi := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			item, created, err := cat.UpsertItem(ctx, src.WorkID, fi)
			if err != nil {
				return fmt.Errorf("worker: recording an item for source %s: %w", payload.SourceID, err)
			}
			if created {
				discovered++
			}
			if !shouldProject(src, fi) {
				continue
			}
			want := src.ProjectWant(item.ID)
			rec, err := cat.CreateDesiredItem(ctx, want)
			wantID := rec.Item.ID
			switch {
			case err == nil:
				projected++
			case catalog.IsDuplicateWant(err):
				// Already projected on a previous poll. The want exists, but a poll
				// that crashed after creating it may not have started its
				// acquisition — so resume rather than skip (invariant 9). Look the
				// want up, because CreateDesiredItem does not hand back the id on a
				// duplicate, and let the acquisition kick-off below run idempotently.
				id, ok, lerr := cat.DesiredItemForItem(ctx, item.ID, src.QualityProfileID)
				if lerr != nil {
					return fmt.Errorf("worker: resolving a projected want for source %s: %w",
						payload.SourceID, lerr)
				}
				if !ok {
					// The want was created under a different profile, or removed
					// between the duplicate and this read. Nothing to resume.
					continue
				}
				wantID = id
			default:
				return fmt.Errorf("worker: projecting a want for source %s: %w",
					payload.SourceID, err)
			}

			// Beside the primary want, project a subtitle want per configured
			// language (ADR-0085 §6). Idempotent on re-poll (a duplicate is an
			// already-projected want, skipped); the fetch driver acquires each once
			// this episode's video is held. No acquisition kick-off here — a
			// subtitle want is direct-route and driven by the subtitle beat.
			if subtitleProfileID != "" {
				for _, sub := range src.ProjectSubtitleWants(item.ID, subtitleProfileID) {
					if _, serr := cat.CreateDesiredItem(ctx, sub); serr != nil && !catalog.IsDuplicateWant(serr) {
						return fmt.Errorf("worker: projecting a subtitle want for source %s: %w",
							payload.SourceID, serr)
					}
				}
			}

			if err := startAcquisition(ctx, cat, grabs, src, item, fi, wantID, log); err != nil {
				return fmt.Errorf("worker: starting acquisition for source %s: %w",
					payload.SourceID, err)
			}
		}

		// The authoritative schedule: a poll that discovered a new item resets the
		// cadence to its floor, one that did not backs it off. "Discovered" is a
		// NEW Item row, not a projected want — a from_now source's back-catalogue
		// is discovered on the first poll without being projected, and that is
		// still the feed emitting content the cadence should track.
		if err := cat.RecordPollOutcome(ctx, payload.SourceID, discovered > 0, now); err != nil {
			return fmt.Errorf("worker: recording the poll outcome for %s: %w", payload.SourceID, err)
		}

		log.Info("polled a followed source",
			"source_id", payload.SourceID, "items", len(items),
			"discovered", discovered, "projected", projected)
		return nil
	}
}

// feedProviderFor resolves the metadata provider a source of the given type is
// enumerated through — the adapter that ServesType(t), in routing order.
//
// # It routes by source type, not to whichever adapter is first
//
// Now that four source types are implemented (tv_series, podcast,
// youtube_channel, rss_feed) a deployment can configure more than one metadata
// adapter, so "the first CapabilityMetadata provider" is no longer a safe
// shortcut: it would enumerate a podcast feed through the TVDB adapter, which
// answers nothing and presents as a dead feed. Each adapter declares which type
// it serves (providers.FeedProvider.ServesType), and this returns the one that
// serves this source's type. With a single adapter configured the match is
// trivially that adapter's own type; the routing earns its place the moment
// there are two.
//
// A source whose type no adapter serves is an error the poll must see, not an
// empty enumeration: it means the node polling this source has no adapter for it
// (a misrouted job, or an adapter removed from config), and failing lets the
// queue retry elsewhere rather than silently recording a poll that never looked.
func feedProviderFor(reg *providers.Registry, t followed.Type) (providers.FeedProvider, error) {
	feeds := reg.FeedProviders()
	if len(feeds) == 0 {
		return nil, fmt.Errorf("%w: %s", providers.ErrNoProvider, providers.CapabilityMetadata)
	}
	for _, fp := range feeds {
		if fp.ServesType(t) {
			return fp, nil
		}
	}
	return nil, fmt.Errorf("%w: no metadata adapter serves %q", providers.ErrNoProvider, t)
}

// shouldProject decides whether an enumerated item becomes a want now, honouring
// the source's backfill policy. full projects the whole catalogue; from_now
// projects only what the source emitted after it was followed — an item with no
// publish date cannot be shown to be after, so from_now leaves it for a later
// poll rather than backfilling an undated catalogue. Projection itself is
// idempotent, so re-projecting an already-wanted item is a no-op.
func shouldProject(src catalog.StoredSource, fi followed.FeedItem) bool {
	if src.Backfill == followed.BackfillFull {
		return true
	}
	if fi.PublishedAt.IsZero() {
		return false
	}
	return !fi.PublishedAt.Before(src.CreatedAt)
}

// startAcquisition begins acquiring a projected item's bytes, by the route the
// item's shape implies (§64, M12 Phase 2).
//
// An item the feed handed a direct enclosure URL — a podcast episode — is
// acquired WITHOUT a search: RecordDirectRelease records the enclosure as the
// want's single, pre-selected release and walks it to SELECTED, and the ordinary
// grab (§64's SELECTED → QUEUED) fetches it over KindHTTP. An item with no
// enclosure — a TV episode — rests in MISSING and the search pipeline finds its
// release; reconciliation is kicked now for the same immediacy WantContent gives
// an operator.
//
// The choice is read off the ITEM (does the feed know where the bytes are?), not
// off the source type, so a later direct-URL source reuses this seam untouched.
// Idempotent (invariant 9): RecordDirectRelease no-ops on a want already past
// MISSING, so a re-poll drives nothing twice and enqueues no duplicate grab.
func startAcquisition(
	ctx context.Context, cat PollSourceStore, grabs *jobs.Queue,
	src catalog.StoredSource, item catalog.Item, fi followed.FeedItem,
	wantID string, log *slog.Logger,
) error {
	enclosure := fi.EnclosureURL()
	if enclosure == "" {
		// No bytes location from the feed — the search pipeline finds the release.
		enqueuePollReconcile(ctx, grabs, wantID, log)
		return nil
	}
	selected, err := cat.RecordDirectRelease(ctx, wantID, directReleaseCandidate(src, item, fi, enclosure))
	if err != nil {
		return err
	}
	if selected {
		// SELECTED now; hand it to a download client exactly as the search beat
		// does. enqueueGrab is best-effort and idempotent (GrabDedupeKey), so a
		// re-poll's fresh selection cannot double-grab.
		enqueueGrab(ctx, grabs, wantID, item.ItemKey, log)
	}
	return nil
}

// directReleaseCandidate turns a feed item's enclosure into the release the want
// acquires. The candidate id is the source-stable item key (a podcast GUID), so
// it is the same release across polls; the enclosure URL is the Source the grab
// hands to KindHTTP, held as a secret.Value because a private feed's enclosure
// can carry a token exactly as a private tracker's magnet does.
func directReleaseCandidate(
	src catalog.StoredSource, item catalog.Item, fi followed.FeedItem, enclosure string,
) acquisition.ReleaseCandidate {
	return acquisition.ReleaseCandidate{
		ID:       item.ItemKey,
		Title:    fi.Title,
		Provider: string(src.Type),
		Source:   secret.Value(enclosure),
		// An enclosure is the payload itself, never a .torrent (#836).
		Protocol: acquisition.ProtocolDirect,
	}
}

// enqueuePollReconcile kicks a fresh want's reconciliation now rather than
// waiting for the search beat, the same immediacy WantContent gives an operator's
// want. Best-effort: the beat picks it up regardless, so a briefly-unavailable
// queue costs latency, not correctness.
func enqueuePollReconcile(ctx context.Context, queue *jobs.Queue, desiredItemID string, log *slog.Logger) {
	if queue == nil {
		return
	}
	if _, err := queue.Enqueue(ctx, jobs.EnqueueOptions{
		Type:      acquisition.ReconcileJobType,
		Payload:   acquisition.ReconcilePayload{DesiredItemID: desiredItemID},
		DedupeKey: acquisition.ReconcileDedupeKey + ":" + desiredItemID,
	}); err != nil {
		log.Warn("could not enqueue reconciliation for a projected want",
			"desired_item_id", desiredItemID, "error", err)
	}
}

// classifyPollFailure marks a failed enumeration as transient or permanent
// where it can name which (#670), and leaves it on the attempt cap otherwise.
//
//   - An outage clears on its own: a timeout, a refused or reset connection,
//     a name that did not resolve, HTTP 408, 429 or any 5xx. Transient: the
//     poll retries on the long backoff instead of dying after five quick
//     attempts during an outage.
//   - The source itself is wrong: HTTP 404 or 410 (the feed is gone), 401 or
//     403 (the credential is refused, and stays refused until someone changes
//     it), or a body that is not well-formed XML. Permanent: the same input
//     gives the same answer, so the attempts are not spent relearning it.
//   - Anything else, 406 included, keeps the default: a misclassified broken
//     job retrying forever is the costlier mistake (jobs.ErrTransient).
func classifyPollFailure(err error) error {
	var status *httpjson.Error
	if errors.As(err, &status) {
		switch code := status.Status; {
		case code == http.StatusRequestTimeout, code == http.StatusTooManyRequests, code >= 500:
			return fmt.Errorf("%w: %w", jobs.ErrTransient, err)
		case code == http.StatusNotFound, code == http.StatusGone,
			code == http.StatusUnauthorized, code == http.StatusForbidden:
			return fmt.Errorf("%w: %w", jobs.ErrPermanent, err)
		}
		return err
	}
	var syntax *xml.SyntaxError
	if errors.As(err, &syntax) {
		return fmt.Errorf("%w: %w", jobs.ErrPermanent, err)
	}
	if transporterr.Transient(err) {
		return fmt.Errorf("%w: %w", jobs.ErrTransient, err)
	}
	return err
}
