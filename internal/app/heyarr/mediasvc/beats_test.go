package mediasvc

import (
	"context"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/controller/beat"
	"github.com/rarebit-one/heyarr-core/internal/controller/beat/beattest"
	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/downloads"
	"github.com/rarebit-one/heyarr-core/internal/providers"
)

// Every heyarr beat runs on the clock it is handed, at its own interval,
// and stops with its context. The job-type rows pin each beat's startup
// decision: reconciliation, provider health and the download poll enqueue at
// startup; the upgrade scan deliberately waits for its first tick.
func TestEveryBeatRunsOnItsInjectedTicker(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		start    func(ctx context.Context, h *beatHarness, newTicker beat.Ticker)
		// jobType, when set, is counted before and after the first tick.
		jobType               string
		atStartup, afterATick int
	}{
		{
			name: "reconciliation", interval: reconcileInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startReconciliation(ctx, h.queue, nil, discard(), nt)
			},
			jobType: acquisition.ReconcileJobType, atStartup: 1, afterATick: 1,
		},
		{
			name: "upgrade scan", interval: upgradeScanInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startUpgradeScan(ctx, h.queue, discard(), nt)
			},
			jobType: acquisition.UpgradeScanJobType, atStartup: 0, afterATick: 1,
		},
		{
			name: "provider health", interval: providerHealthInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startProviderHealth(ctx, h.queue, discard(), nt)
			},
			jobType: providers.HealthJobType, atStartup: 1, afterATick: 1,
		},
		{
			name: "download poll", interval: downloadPollInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startDownloadPoll(ctx, []providers.Entry{fakeDownloadClient(t.TempDir())}, h.queue, discard(), nt)
			},
			jobType: downloads.PollJobType, atStartup: 1, afterATick: 1,
		},
		{
			name: "search", interval: searchBeatInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startSearchBeat(ctx, h.cat, h.queue, discard(), nt)
			},
		},
		{
			name: "follow", interval: followBeatInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startFollowBeat(ctx, h.cat, h.queue, discard(), nt)
			},
		},
		{
			name: "subtitle", interval: subtitleBeatInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startSubtitleBeat(ctx, h.cat, h.queue, discard(), nt)
			},
		},
		{
			name: "enrich", interval: enrichBeatInterval,
			start: func(ctx context.Context, h *beatHarness, nt beat.Ticker) {
				startEnrichBeat(ctx, h.cat, h.queue, discard(), nt)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBeatHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			clock := beattest.New()
			tc.start(ctx, h, clock.NewTicker)
			if clock.Made != 1 || clock.Interval != tc.interval {
				t.Fatalf("made %d tickers at %v, want one at %v", clock.Made, clock.Interval, tc.interval)
			}
			if tc.jobType != "" {
				if got := countJobs(t, h, tc.jobType); got != tc.atStartup {
					t.Errorf("%s jobs at startup = %d, want %d", tc.jobType, got, tc.atStartup)
				}
			}

			clock.Fire(t)
			clock.Fire(t) // the first tick's pass has returned
			if tc.jobType != "" {
				if got := countJobs(t, h, tc.jobType); got != tc.afterATick {
					t.Errorf("%s jobs after a tick = %d, want %d", tc.jobType, got, tc.afterATick)
				}
			}

			cancel()
			clock.AwaitStop(t)
		})
	}
}

func countJobs(t *testing.T, h *beatHarness, jobType string) int {
	t.Helper()
	var n int
	if err := h.db.Reader().QueryRowContext(t.Context(),
		`SELECT count(*) FROM jobs WHERE type = ?`, jobType).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
