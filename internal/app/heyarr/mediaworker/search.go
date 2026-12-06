package mediaworker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
	"github.com/rarebit-one/heyarr-core/internal/domain/policy"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/providers"
	"github.com/rarebit-one/heyarr-core/internal/worker"
)

// The search job (§60, §63, M3-12) — where the two lanes of this milestone
// meet.
//
// # It orchestrates and decides nothing
//
// It asks the registry for candidates, hands them to M3-04's evaluator, stores
// what came back, and drives M3-03's machine from the answer. There is no
// second opinion here about what is better: if this file ever needed one, that
// would be a finding about the evaluator rather than a place to add a
// heuristic, because two notions of "better" drift and then "why did it take
// that one" has two answers.
//
// # A search that finds nothing is not a failure
//
// It is a modelled edge with its own transition, and the handler returns nil.
// Failing the job would put it into retry backoff, which turns an unavailable
// release into an indexer hammering loop — and the release is not going to
// become available because Heyarr asked more often. Backing off belongs on the
// SCHEDULE that enqueues searches, not on the job that runs one.
//
// # A search that finds twelve unacceptable releases is not a failure either
//
// It leaves twelve explained rejections and returns to rest. §60 keeps
// explainable rejection reasons among the things Heyarr retains precisely
// because a want that goes quiet with no record is the failure mode of the
// software it replaces.

// candidateLimit bounds what one search asks each indexer for.
//
// Not a limit anyone meets — a real search returns tens — but a bound on what
// a misconfigured or hostile indexer can make the evaluator score, and what
// one search can put in the candidates table. §63's scorer is linear in
// candidates times rules, and both sides of that are attacker-influenced.
const candidateLimit = 200

// candidateRetention is how long a superseded candidate set is kept.
//
// Long enough that "why did it pick that release, last Tuesday" is answerable
// from the rows rather than only from the event log; short enough that a
// library of wants nobody searches any more does not accumulate forever.
//
// The event log keeps the DECISION permanently — acquisition.search_completed
// records what was found and what was chosen — so what expires here is the
// per-candidate detail, which is the part that is bulky and the part that
// stops being interesting once the search that produced it is stale.
const candidateRetention = 30 * 24 * time.Hour

// SearchStore is the part of the catalog the search handler uses. A
// *catalog.Catalog satisfies it; the handler depends on no more than it calls.
type SearchStore interface {
	AcquisitionRepairHeld(ctx context.Context, desiredItemID string) (bool, error)
	AdvanceAcquisition(ctx context.Context, desiredItemID string, t acquisition.Transition, detail string) (catalog.AcquisitionRecord, error)
	BlockedKeys(ctx context.Context, desiredItemID string) (map[string]catalog.BlockedRelease, error)
	PruneCandidates(ctx context.Context, olderThan time.Time) (int64, error)
	RecordSearch(ctx context.Context, desiredItemID string, ranked []acquisition.Ranked, incumbent acquisition.Incumbent) (catalog.SearchOutcome, error)
	SearchContextFor(ctx context.Context, desiredItemID string) (catalog.SearchContext, error)
}

// SearchHandler runs one want's search.
// grabs is the queue the follow-up grab is written to. It is the same
// interface the ingest and probe follow-ups use, and nil is tolerated so a
// search can still be exercised without one (see enqueueGrab).
func SearchHandler(
	reg *providers.Registry, cat SearchStore, grabs ProbeEnqueuer, log *slog.Logger,
) worker.HandlerFunc {
	return func(ctx context.Context, job jobs.Job) error {
		payload, err := worker.DecodePayload[acquisition.SearchPayload](job)
		if err != nil {
			return err
		}
		if payload.DesiredItemID == "" {
			return errors.New("worker: search_release needs a desired item")
		}

		// The prune runs here, on every search, and it is GLOBAL rather than
		// scoped to this want. Replacement already bounds the table in the
		// normal path; what accumulates is the last set belonging to wants
		// nobody searches any more, which a per-want prune can never reach.
		if n, err := cat.PruneCandidates(ctx, time.Now().UTC().Add(-candidateRetention)); err != nil {
			// Not fatal. Failing to tidy must not stop a search from running:
			// the table growing is a slow problem and a search not happening
			// is an immediate one.
			log.Warn("could not prune superseded candidates", "error", err)
		} else if n > 0 {
			log.Info("pruned superseded candidates", "rows", n)
		}

		held, err := cat.AcquisitionRepairHeld(ctx, payload.DesiredItemID)
		if err != nil {
			return err
		}
		if held {
			return nil
		}
		sc, err := cat.SearchContextFor(ctx, payload.DesiredItemID)
		if err != nil {
			return err
		}

		// A retry can find the want in SEARCHING after the first worker lost its
		// lease. Resume the same durable search without recording another
		// transition. Other active phases belong to different work.
		if sc.State.Phase != acquisition.PhaseSearching {
			if _, err := acquisition.Advance(sc.State.Phase, acquisition.TransitionSearch); err != nil {
				log.Info("skipping a search: something is already in flight",
					"desired_item_id", payload.DesiredItemID, "phase", string(sc.State.Phase))
				return nil
			}
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionSearch, ""); err != nil {
				if errors.Is(err, catalog.ErrRepairHold) {
					return nil
				}
				return err
			}
		}

		query := providers.Query{
			ComicIssue:  sc.ComicIssue != nil,
			Title:       sc.Title,
			Artist:      sc.Artist,
			Year:        sc.Year,
			ContentType: sc.ContentType,
			Limit:       candidateLimit,
		}
		if sc.RecordingID != "" {
			// A recording may appear on later releases and compilations.
			query.Year = 0
		}
		if sc.Platform != "" {
			// A ROM is searched by its title alone (ADR-0121 §4): a year is not
			// part of its identity, and No-Intro and Redump names carry none, so
			// "Title YYYY" would only miss releases. A descriptor may still
			// record one on the Work for display.
			query.Year = 0
		}
		if sc.IsEpisode {
			// An item-scoped series want carries the season/episode into the
			// search, so the indexer is asked for the episode rather than the
			// series (ADR-0093 §1). The gate below is what actually enforces it.
			query.Season, query.Episode = sc.Season, sc.Episode
		}
		result, err := reg.Search(ctx, query)
		if err != nil {
			// No indexer at all should be unreachable — the job is
			// capability-routed on `indexer`, so a node with none never claims
			// it (ADR-0025). If it happens anyway, return the want to rest
			// rather than leaving it stuck in SEARCHING forever.
			if _, ferr := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionFail, err.Error()); ferr != nil {
				return ferr
			}
			return fmt.Errorf("worker: searching for %s: %w", payload.DesiredItemID, err)
		}
		for _, f := range result.Failures {
			// Visible rather than fatal. One indexer being down must not
			// discard what the others returned (§60 keeps operational
			// visibility), and it must not be silent either.
			log.Warn("an indexer could not answer",
				"provider", f.Provider, "detail", f.Detail,
				"desired_item_id", payload.DesiredItemID)
		}

		answered := result.Consulted - len(result.Failures)

		// EVERY indexer failed. That is not a search that found nothing, it is
		// a search that did not happen (#239).
		//
		// Recording it as TransitionNoCandidates would advance the want's
		// search schedule on the strength of a look nobody took — so a want
		// whose indexers are all down waits out the full `missing` cadence
		// having learned nothing, and its durable detail reads as a definitive
		// "not out there" (#130's cadence).
		//
		// So the want returns to rest via the SAME failure edge an unreachable
		// registry takes, and the job FAILS so the reason reaches last_error
		// and the queue retries on a backoff rather than on the beat.
		if answered == 0 && result.Consulted > 0 {
			detail := fmt.Sprintf("no indexer could be reached (%d tried)", result.Consulted)
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionFail, detail); err != nil {
				return err
			}
			log.Warn("a search could not reach any indexer",
				"desired_item_id", payload.DesiredItemID, "tried", result.Consulted)
			// An outage, not a dead end (§557): every indexer being unreachable
			// is a property of the moment, so mark it transient and let the
			// queue retry patiently rather than spending the attempt cap on a
			// blip and stranding the want until someone runs `jobs retry`.
			return fmt.Errorf("%w: worker: searching for %s: %s", jobs.ErrTransient, payload.DesiredItemID, detail)
		}

		// The season fallback (#938). An episode that was only ever released
		// inside a season pack never answers its own "<Title> SxxEyy" search, so
		// when that search left nothing this want could take, ask once more for
		// the season and keep what could contain the episode. The pack then goes
		// through the same blocklist, gate and scorer as everything else, and its
		// ingest links each file to its own episode (ADR-0093 §3.2).
		if sc.IsEpisode && sc.Season > 0 {
			takeable, err := anyTakeable(ctx, cat, payload.DesiredItemID, sc, result.Candidates)
			if err != nil {
				return err
			}
			if !takeable {
				seasonQuery := query
				seasonQuery.Episode, seasonQuery.SeasonPack = 0, true
				packs, perr := reg.Search(ctx, seasonQuery)
				switch {
				case perr != nil:
					// Not fatal: the episode search's answer stands on its own.
					log.Warn("a season search could not run",
						"desired_item_id", payload.DesiredItemID, "error", perr)
				default:
					for _, f := range packs.Failures {
						log.Warn("an indexer could not answer a season search",
							"provider", f.Provider, "detail", f.Detail,
							"desired_item_id", payload.DesiredItemID)
					}
					var added int
					result.Candidates, added = mergeContaining(result.Candidates, packs.Candidates, sc.Season, sc.Episode)
					log.Info("a season search ran for an episode with nothing takeable",
						"desired_item_id", payload.DesiredItemID,
						"season", sc.Season, "episode", sc.Episode, "added", added)
				}
			}
		}

		if len(result.Candidates) == 0 {
			// Nothing found. A modelled edge, recorded so the want does not go
			// quiet — RecordSearch emits even with nothing to store, which is
			// the only trace an empty search leaves.
			if _, err := cat.RecordSearch(ctx, payload.DesiredItemID, nil, sc.Held()); err != nil {
				if errors.Is(err, catalog.ErrRepairHold) {
					return nil
				}
				return err
			}
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionNoCandidates,
				noCandidatesDetail(answered, len(result.Failures))); err != nil {
				return err
			}
			log.Info("a search found nothing",
				"desired_item_id", payload.DesiredItemID,
				"answered", answered, "failed", len(result.Failures))
			return nil
		}

		// Releases that already failed for this want are removed BEFORE the
		// scorer sees them (M3-13).
		//
		// Before rather than after, because the scorer's job is "is this good
		// enough" and a blocked release may well be excellent — it simply did
		// not survive contact with reality last time. Letting it score and
		// then discarding the winner would mean the recorded explanation names
		// a release that was never in the running.
		//
		// This is what breaks the loop: without it a bad release is selected,
		// fails, is blocked, and is selected again by the next search, because
		// RecordSearch replaces the candidate set and a mark stored there
		// would have gone with it.
		blocked, err := cat.BlockedKeys(ctx, payload.DesiredItemID)
		if err != nil {
			return err
		}
		considered, skipped := excludeBlocked(result.Candidates, blocked)
		if skipped > 0 {
			log.Info("a search skipped releases that failed before",
				"desired_item_id", payload.DesiredItemID, "skipped", skipped)
		}
		if len(considered) == 0 {
			// Everything on offer has failed before. Distinct from finding
			// nothing: the indexers answered, and every answer is one this
			// want has already tried and been let down by.
			if _, err := cat.RecordSearch(ctx, payload.DesiredItemID, nil, sc.Held()); err != nil {
				if errors.Is(err, catalog.ErrRepairHold) {
					return nil
				}
				return err
			}
			// CANDIDATES_FOUND first, then REJECT_ALL — the same two edges the
			// ordinary all-rejected path takes, because that is what happened:
			// the indexers offered releases and every one was refused. Going
			// straight to reject_all is illegal from SEARCHING, and rightly
			// so: nothing can be rejected before candidates are found.
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionCandidatesFound,
				fmt.Sprintf("%d candidate(s), all previously failed", skipped)); err != nil {
				return err
			}
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionRejectAll,
				fmt.Sprintf("%d candidate(s), all previously failed", skipped)); err != nil {
				return err
			}
			log.Info("a search found only releases that have already failed",
				"desired_item_id", payload.DesiredItemID, "skipped", skipped)
			return nil
		}

		// The season/episode containment gate (ADR-0093 §2), before §63's
		// scorer and in the same spirit as excludeBlocked: it decides membership
		// in the running, not quality. For an episode want it keeps only the
		// releases that could contain the wanted episode — the exact episode, or
		// a pack for that season — and rejects a different season, a different
		// episode and a whole-series pack WITH a durable reason rather than
		// dropping them, so an operator can read why. Only survivors reach the
		// scorer; quality never again decides across seasons.
		var ranked []acquisition.Ranked
		switch {
		case sc.ComicIssue != nil:
			matcher, matchErr := identification.NewComicIssueMatcher(*sc.ComicIssue)
			if matchErr != nil {
				return fmt.Errorf("invalid comic issue matcher: %w", matchErr)
			}
			var plausible []acquisition.ReleaseCandidate
			for _, c := range considered {
				if matcher.MatchesName(c.Title) {
					plausible = append(plausible, c)
				} else {
					ranked = append(ranked, acquisition.RejectedByMatch(c, acquisition.Reason{
						Rule: "comic.issue", Section: acquisition.SectionMatch, Result: acquisition.ResultFail,
						Detail: "release title does not identify the requested series and single issue",
					}))
				}
			}
			ranked = append(ranked, acquisition.EvaluateAll(plausible, sc.Profile)...)
			acquisition.SortRanked(ranked)
		case sc.RecordingID != "":
			var plausible []acquisition.ReleaseCandidate
			for _, c := range considered {
				if identification.MusicReleaseCouldContain(c.Title, sc.Title, sc.Artist) {
					plausible = append(plausible, c)
				} else {
					ranked = append(ranked, acquisition.RejectedByMatch(c, acquisition.Reason{
						Rule: "recording.title_artist", Section: acquisition.SectionMatch,
						Result: acquisition.ResultFail,
						Detail: "release title does not identify the requested artist with the song or a likely album, or names an alternate performance",
					}))
				}
			}
			ranked = append(ranked, acquisition.EvaluateAll(plausible, sc.Profile)...)
			acquisition.SortRanked(ranked)
		case sc.IsEpisode:
			survivors, rejected := gateSeasonEpisode(considered, sc.Title, sc.Year, sc.Season, sc.Episode)
			if len(rejected) > 0 {
				log.Info("a search rejected releases that cannot contain the wanted episode",
					"desired_item_id", payload.DesiredItemID,
					"season", sc.Season, "episode", sc.Episode, "rejected", len(rejected))
			}
			ranked = acquisition.EvaluateAll(survivors, sc.Profile)
			ranked = append(ranked, rejected...)
			acquisition.SortRanked(ranked)
		case sc.Platform != "":
			survivors, rejected := gateROMPlatform(considered, sc.Platform, sc.Title)
			survivors = withROMRegions(survivors)
			if len(rejected) > 0 {
				log.Info("a search rejected releases that are not for the wanted platform",
					"desired_item_id", payload.DesiredItemID,
					"platform", sc.Platform, "rejected", len(rejected))
			}
			ranked = acquisition.EvaluateAll(survivors, sc.Profile)
			ranked = append(ranked, rejected...)
			acquisition.SortRanked(ranked)
		default:
			// §63's scorer, and nothing else decides.
			ranked = acquisition.EvaluateAll(considered, sc.Profile)
		}

		outcome, err := cat.RecordSearch(ctx, payload.DesiredItemID, ranked, sc.Held())
		if err != nil {
			if errors.Is(err, catalog.ErrRepairHold) {
				return nil
			}
			return err
		}
		if outcome.CoveredBy != "" {
			// The release this want would take is already being fetched for
			// another want of the same work — a season pack, or a two-episode
			// file — and one transfer serves both (#938). Taking it again would
			// hand the download client a duplicate. This want rests; when that
			// transfer is ingested its files are linked to every episode they
			// hold, and reconciliation satisfies this want from them.
			detail := fmt.Sprintf("%s is already being fetched for want %s", outcome.CoveredRelease, outcome.CoveredBy)
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionCandidatesFound, detail); err != nil {
				return err
			}
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionRejectAll, detail); err != nil {
				return err
			}
			log.Info("a search left its release to the sibling already fetching it",
				"desired_item_id", payload.DesiredItemID, "sibling", outcome.CoveredBy,
				"release", outcome.CoveredRelease)
			return nil
		}
		if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
			acquisition.TransitionCandidatesFound,
			fmt.Sprintf("%d candidate(s), %d acceptable", outcome.Found, outcome.Acceptable)); err != nil {
			return err
		}

		if outcome.SelectedCandidateID == "" {
			// Found things, took none. The rejections are already durable —
			// that is the deliverable — and the want returns to rest.
			if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
				acquisition.TransitionRejectAll,
				fmt.Sprintf("%d candidate(s), none acceptable", outcome.Found)); err != nil {
				return err
			}
			log.Info("a search found nothing acceptable",
				"desired_item_id", payload.DesiredItemID, "candidates", outcome.Found)
			return nil
		}

		if _, err := cat.AdvanceAcquisition(ctx, payload.DesiredItemID,
			acquisition.TransitionSelect,
			fmt.Sprintf("selected %s", outcome.SelectedCandidateID)); err != nil {
			return err
		}
		// And hand it to a download client. Before #225 the handler stopped
		// at the line above, which is why SELECTED was where wants went to
		// rest rather than a step on the way to bytes.
		enqueueGrab(ctx, grabs, payload.DesiredItemID, outcome.SelectedCandidateID, log)

		log.Info("a search selected a release",
			"desired_item_id", payload.DesiredItemID,
			"candidate", outcome.SelectedCandidateID,
			"candidates", outcome.Found, "acceptable", outcome.Acceptable)
		return nil
	}
}

// excludeBlocked removes releases this want has already been let down by.
//
// Returns what survived and how many were removed, so a search that skipped
// everything can say so rather than looking like a search that found nothing —
// two situations that need very different responses from an operator.
func excludeBlocked(
	candidates []acquisition.ReleaseCandidate, blocked map[string]catalog.BlockedRelease,
) ([]acquisition.ReleaseCandidate, int) {
	if len(blocked) == 0 {
		return candidates, 0
	}
	out := make([]acquisition.ReleaseCandidate, 0, len(candidates))
	var skipped int
	for _, c := range candidates {
		if _, isBlocked := blocked[c.Provider+"\x00"+c.ID]; isBlocked {
			skipped++
			continue
		}
		out = append(out, c)
	}
	return out, skipped
}

// gateSeasonEpisode keeps only the candidates that could contain the wanted
// episode and returns the rest as rejected rankings that carry a durable match
// reason (ADR-0093 §2).
//
// It reuses the scanner's parser to read each release title's season/episode —
// one reading of a title, not a second — and hands the numbers to the domain's
// GateEpisode, which owns the verdict and the reason codes so the gate and its
// tests share one vocabulary. The parse lives here rather than in the
// acquisition package because candidate.go's boundary is that a release title
// is never parsed there (ADR-0091).
//
// A rejected candidate is REPORTED, not dropped: it becomes a Ranked whose
// evaluation is not accepted and carries the one match reason, so it is stored
// alongside the quality rejections and "why was an S03 pack refused for an
// S01E01 want" has an answer. It is never scored and never selectable.
func gateSeasonEpisode(
	candidates []acquisition.ReleaseCandidate, workTitle string, year, season, episode int,
) (survivors []acquisition.ReleaseCandidate, rejected []acquisition.Ranked) {
	for _, c := range candidates {
		rel := identification.ParseReleaseSeasonEpisode(c.Title)
		reason, kept := acquisition.GateEpisode(season, episode, rel.Determined, rel.Season, rel.Episodes)
		if !kept {
			rejected = append(rejected, acquisition.RejectedByMatch(c, reason))
			continue
		}
		if !identification.SeriesReleaseTitleMatches(c.Title, workTitle, year) {
			rejected = append(rejected, acquisition.RejectedByMatch(c, acquisition.Reason{
				Rule: "series.title", Section: acquisition.SectionMatch, Result: acquisition.ResultFail,
				Detail: "the release name does not identify the requested series",
			}))
			continue
		}
		survivors = append(survivors, c)
	}
	return survivors, rejected
}

// gateROMPlatform keeps only the candidates whose name spells out the wanted
// ROM platform and returns the rest as rejected rankings carrying a durable
// match reason (ADR-0121 §4). It is gateSeasonEpisode's twin: the scanner side
// reads the title (identification.ParseReleasePlatform), the domain's
// GatePlatform owns the verdict and the codes, and a rejection is reported,
// never silently dropped.
func gateROMPlatform(
	candidates []acquisition.ReleaseCandidate, platform, workTitle string,
) (survivors []acquisition.ReleaseCandidate, rejected []acquisition.Ranked) {
	for _, c := range candidates {
		rel := identification.ParseReleasePlatformFor(c.Title, workTitle)
		reason, kept := acquisition.GatePlatform(platform, rel.Determined, rel.Platform, rel.Spelled)
		if kept {
			survivors = append(survivors, c)
			continue
		}
		rejected = append(rejected, acquisition.RejectedByMatch(c, reason))
	}
	return survivors, rejected
}

// withROMRegions records on each ROM candidate the regions its name tags
// (ADR-0121 §5), as a derived set the `region` preference ranks by. The title
// is read here for the same reason the platform gate reads it here: a release
// title is never parsed in the acquisition package (ADR-0091). An attribute the
// indexer already asserted is left alone, and each candidate gets its own copy
// of the map so the provider's result is not mutated.
func withROMRegions(candidates []acquisition.ReleaseCandidate) []acquisition.ReleaseCandidate {
	out := make([]acquisition.ReleaseCandidate, 0, len(candidates))
	for _, c := range candidates {
		regions := identification.ParseReleaseRegions(c.Title)
		if _, asserted := c.Attributes[policy.AttrRegion]; len(regions) > 0 && !asserted {
			attrs := make(acquisition.Attributes, len(c.Attributes)+1)
			for k, v := range c.Attributes {
				attrs[k] = v
			}
			attrs[policy.AttrRegion] = policy.Texts(regions...).AsDerived()
			c.Attributes = attrs
		}
		out = append(out, c)
	}
	return out
}

// noCandidatesDetail is what a want durably records when a search found
// nothing.
//
// # Why the failures have to be in it
//
// The log line is transient and the want's detail is not. An operator asking
// "why has this never been acquired?" three days later reads the want, not last
// Tuesday's journal — and "nothing was found" and "we could not look" lead to
// completely different actions: wait, or go fix the indexer.
//
// The old text said "N indexer(s) had nothing" using the CONSULTED count, which
// includes every indexer that failed. A want whose only healthy indexer
// returned nothing, and whose other one timed out three times, was
// indistinguishable from a want where both looked properly (#239).
//
// This codebase makes exactly that distinction everywhere else on purpose:
// /providers separates an absent checked_at from healthy: false, §56's axes
// report `unknown` rather than `false`, and `system drift` reports `unknown`
// rather than `current` when it could not compare (#132). The want's detail was
// the one place that collapsed them, in the direction that reads as a
// definitive negative.
func noCandidatesDetail(answered, failed int) string {
	if failed == 0 {
		return fmt.Sprintf("%d indexer(s) had nothing", answered)
	}
	return fmt.Sprintf("%d of %d indexer(s) answered with nothing; %d could not be reached",
		answered, answered+failed, failed)
}

// anyTakeable reports whether an episode search's answer already holds a
// release this want could take: one that survives the blocklist, the
// season/episode gate and the profile, and — for an upgrade search — is better
// than what is held. It is the same pipeline the handler runs below, asked
// early, so the season fallback (#938) runs exactly when the episode search
// would otherwise end in nothing.
func anyTakeable(
	ctx context.Context, cat SearchStore, desiredItemID string, sc catalog.SearchContext,
	candidates []acquisition.ReleaseCandidate,
) (bool, error) {
	if len(candidates) == 0 {
		return false, nil
	}
	blocked, err := cat.BlockedKeys(ctx, desiredItemID)
	if err != nil {
		return false, err
	}
	considered, _ := excludeBlocked(candidates, blocked)
	survivors, _ := gateSeasonEpisode(considered, sc.Title, sc.Year, sc.Season, sc.Episode)
	_, ok := acquisition.BestOver(acquisition.EvaluateAll(survivors, sc.Profile), sc.Held())
	return ok, nil
}

// mergeContaining adds to an episode search's candidates the season search's
// releases that could contain the wanted episode — a pack for its season, or a
// multi-episode file that spells it — and drops the rest: the season's other
// episodes would only be rejected by the gate, and storing a rejection for each
// of them would bury the one explanation that matters. A release both searches
// returned is kept once. Returns the merged list and how many were added.
func mergeContaining(
	have, more []acquisition.ReleaseCandidate, season, episode int,
) ([]acquisition.ReleaseCandidate, int) {
	seen := make(map[string]bool, len(have))
	for _, c := range have {
		seen[c.Provider+"\x00"+c.ID] = true
	}
	var added int
	for _, c := range more {
		key := c.Provider + "\x00" + c.ID
		if seen[key] || !identification.ParseReleaseSeasonEpisode(c.Title).ContainsEpisode(season, episode) {
			continue
		}
		seen[key] = true
		have = append(have, c)
		added++
	}
	return have, added
}
