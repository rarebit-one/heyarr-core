package beat

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/controller/beat/beattest"
)

// Start runs the startup pass before it returns, a "beat" pass per tick,
// and stops its ticker with its context; a beat that opts out of the startup
// pass waits for its first tick; a beat that runs it in the background runs it
// before it takes its first tick.
func TestStartBeat(t *testing.T) {
	for _, mode := range []struct{ startup, background bool }{{true, false}, {false, false}, {true, true}} {
		startup := mode.startup
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var reasons []string
		pass := func(reason string) {
			mu.Lock()
			defer mu.Unlock()
			reasons = append(reasons, reason)
		}
		seen := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(reasons)
		}

		clock := beattest.New()
		Start(ctx, slog.New(slog.DiscardHandler), clock.NewTicker, Beat{
			Name: "test", Interval: time.Minute, Startup: startup,
			StartupInBackground: mode.background, Pass: pass,
		})
		var want []string
		if startup {
			want = []string{"startup"}
		}
		if got := seen(); !mode.background && !slices.Equal(got, want) {
			t.Fatalf("startup=%v: passes before any tick = %v, want %v", startup, got, want)
		}
		if clock.Interval != time.Minute {
			t.Errorf("startup=%v: ticker made at %v, want the beat's interval", startup, clock.Interval)
		}

		clock.Fire(t)
		clock.Fire(t) // returns only once the first tick's pass has finished
		want = append(want, "beat")
		if got := seen(); len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			t.Fatalf("startup=%v: passes after two ticks = %v, want a prefix of %v", startup, got, want)
		}

		cancel()
		clock.AwaitStop(t)
	}
}
