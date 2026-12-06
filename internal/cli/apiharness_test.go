package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/testutil/apiharness"
)

// apiHarness is the real API fixture (internal/testutil/apiharness) with this
// package's command trees pointed at it: heyarr's shared commands through run,
// Mnemosyne's through mustRunMnemosyne. heyarr's media commands are tested
// against the same fixture in internal/app/heyarr/mediacmd (#955).
type apiHarness struct{ *apiharness.Harness }

func newAPIHarness(t *testing.T, opts ...apiharness.Option) *apiHarness {
	t.Helper()
	return &apiHarness{apiharness.New(t, opts...)}
}

// seed writes the fixture catalog (apiharness.Harness.Seed).
func (h *apiHarness) seed() *apiHarness {
	h.Seed()
	return h
}

// run executes a CLI command against the harness.
func (h *apiHarness) run(args ...string) (stdout, stderr string, err error) {
	h.T.Helper()
	return run(h.T, context.Background(), h.Args(args...)...)
}

// mustRunMnemosyne executes a command through the mnemosyne root command and
// fails the test if it did not succeed.
func (h *apiHarness) mustRunMnemosyne(args ...string) string {
	h.T.Helper()
	out, errOut, err := runMnemosyneCmd(h.T, context.Background(), h.Args(args...)...)
	if err != nil {
		h.T.Fatalf("mnemosyne %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}

// mustRun executes a command and fails the test if it did not succeed.
func (h *apiHarness) mustRun(args ...string) string {
	h.T.Helper()
	out, errOut, err := h.run(args...)
	if err != nil {
		h.T.Fatalf("heyarr %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}
