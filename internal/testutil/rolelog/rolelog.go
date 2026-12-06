// Package rolelog is how a test watches a role command's log: a buffer it can
// read while the process is still writing, and a wait for a readiness line
// that notices the process dying while it waits. It is shared by the tests of
// both binaries' assemblies (internal/app/heyarr, internal/app/mnemosyne).
package rolelog

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

// Buffer lets the test read stderr while the process is still writing it, so
// it can wait for a readiness line instead of guessing a duration.
type Buffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// WaitFor waits for a line, and notices the process dying while it waits.
//
// The second half is the point. Without it, a role that failed to START —
// losing a port race, most obviously — reported as "never saw 'controller
// started' in the logs": true, and a sentence that sends the reader looking
// for a missing log line rather than a failed bind (#220).
//
// The `done` parameter is not optional and there is no variant without it. A
// first attempt added this as a sibling on the assumption that other callers
// had no exit channel to pass; there were no other callers, and a helper that
// can silently wait out a dead process is not worth keeping around for one.
func WaitFor(t *testing.T, b *Buffer, want string, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(b.String(), want) {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("the command exited before logging %q: %v\n--- logs ---\n%s",
				want, err, b.String())
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("never saw %q in the logs\n--- logs ---\n%s", want, b.String())
}

// Assert fails the test unless logs contain want.
func Assert(t *testing.T, logs, want string) {
	t.Helper()
	if !strings.Contains(logs, want) {
		t.Errorf("logs do not contain %q\n--- logs ---\n%s", want, logs)
	}
}
