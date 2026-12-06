// Package beat is the shape every controller beat shares: an optional pass at
// startup, then a pass per tick until the serving context ends. It sits apart
// from the controller core so that the beats a service adds on top of the core
// (internal/app/*, #757) run on exactly the same loop as the core's own.
package beat

import (
	"context"
	"log/slog"
	"time"
)

// Ticker makes a beat's clock: the channel it fires on at the given interval,
// and the stop that releases it. Production passes Wall; a test passes a
// channel it drives by hand, so a beat is observed taking a tick rather than
// slept out.
type Ticker func(interval time.Duration) (tick <-chan time.Time, stop func())

// Wall is the real clock every beat runs on outside a test.
func Wall(interval time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(interval)
	return ticker.C, ticker.Stop
}

// Beat describes one of the controller's periodic loops. Every beat has the
// same shape — an optional pass at startup, then a pass per tick until the
// serving context ends — and differs only in what a pass does and what its
// started line says.
type Beat struct {
	// Name is what the started line calls it: "<name> beat started".
	Name     string
	Interval time.Duration
	// Startup runs Pass("startup") synchronously before the beat starts.
	// Whether a restart is a reason to run is each beat's own decision — see
	// the upgrade scan and the backup beat for the ones that deliberately wait.
	Startup bool
	// StartupInBackground runs that startup pass first thing on the beat's
	// goroutine instead, before it takes a tick, so Start returns at once.
	// For a pass that dials siblings: an unreachable one must not hold up the
	// controller's startup for a dial timeout.
	StartupInBackground bool
	// Attrs are logged on the started line after "interval".
	Attrs []any
	// Pass is one unit of the beat's work; reason is "startup" or "beat".
	Pass func(reason string)
}

// Start runs b: its startup pass (if any) now, or first on its goroutine when
// StartupInBackground, then one pass per tick of a ticker made by newTicker, in
// its own goroutine, until ctx is done — at which point the ticker is stopped.
// A pass is never fatal; the beat logs its own failures and the next tick tries
// again.
func Start(ctx context.Context, log *slog.Logger, newTicker Ticker, b Beat) {
	if b.Startup && !b.StartupInBackground {
		b.Pass("startup")
	}
	tick, stop := newTicker(b.Interval)
	go func() {
		defer stop()
		if b.Startup && b.StartupInBackground && ctx.Err() == nil {
			b.Pass("startup")
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick:
				b.Pass("beat")
			}
		}
	}()
	log.Info(b.Name+" beat started", append([]any{"interval", b.Interval}, b.Attrs...)...)
}

// CadencePass adapts a peer-sync cycle — the backup, personal-state, placement
// and catalog-ops beats — to a beat's pass. Its warning is the one those beats
// have always logged through backup.RunCadence, kept word for word.
func CadencePass(ctx context.Context, cycle func(context.Context) error, log *slog.Logger) func(string) {
	return func(string) {
		if err := cycle(ctx); err != nil {
			log.Warn("periodic control-plane backup failed; the next tick will try again", "error", err)
		}
	}
}
