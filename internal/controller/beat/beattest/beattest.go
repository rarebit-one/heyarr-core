// Package beattest is a beat clock a test drives by hand. It is imported only
// from tests, by every package that starts beats (#757).
package beattest

import (
	"testing"
	"time"
)

// Ticker is a beat clock a test drives by hand. Its channel is unbuffered, so
// a send completes only when the beat takes it — and a SECOND send completes
// only once the pass the first one started has returned, which is what lets a
// test assert on a pass's effects without sleeping.
type Ticker struct {
	tick    chan time.Time
	stopped chan struct{}
	// Interval is the interval the beat asked for; Made counts the tickers
	// it made.
	Interval time.Duration
	Made     int
}

// New returns a ticker no beat has taken yet.
func New() *Ticker {
	return &Ticker{tick: make(chan time.Time), stopped: make(chan struct{})}
}

// NewTicker is the beat.Ticker a beat under test is given.
func (f *Ticker) NewTicker(interval time.Duration) (<-chan time.Time, func()) {
	f.Interval = interval
	f.Made++
	return f.tick, func() { close(f.stopped) }
}

// Fire delivers one tick, failing the test if the beat is not listening.
func (f *Ticker) Fire(t *testing.T) {
	t.Helper()
	select {
	case f.tick <- time.Now():
	case <-time.After(10 * time.Second):
		t.Fatal("the beat never took a tick while its context was live")
	}
}

// AwaitStop waits for the beat to release its ticker, then proves it no
// longer listens on it.
func (f *Ticker) AwaitStop(t *testing.T) {
	t.Helper()
	select {
	case <-f.stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the beat did not stop its ticker after its context was cancelled")
	}
	select {
	case f.tick <- time.Now():
		t.Error("the beat took a tick after its context was cancelled")
	default:
	}
}
