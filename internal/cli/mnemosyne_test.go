package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// runMnemosyneCmd runs the mnemosyne command tree with the given args and
// returns stdout, stderr and the error. It is the mnemosyne analogue of run().
func runMnemosyneCmd(t *testing.T, ctx context.Context, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errb bytes.Buffer
	cmd := newMnemosyneTree(Options{Stdout: &out, Stderr: &errb, ShutdownGrace: 2 * time.Second})
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(ctx)
	return out.String(), errb.String(), err
}

// TestMnemosyneVersionHuman sanity-checks that the mnemosyne binary produces
// its own version prefix, not heyarr's.
func TestMnemosyneVersionHuman(t *testing.T) {
	out, _, err := runMnemosyneCmd(t, context.Background(), "version")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.HasPrefix(out, "mnemosyne ") {
		t.Errorf("version output = %q, want mnemosyne prefix", out)
	}
}

// TestMnemosyneCarriesSpaceMembers: the shared `space` tree, members verbs
// included (ADR-0108), is mounted under the mnemosyne root too — the
// personal-state plane is Mnemosyne's, so the verbs that drive it must be.
func TestMnemosyneCarriesSpaceMembers(t *testing.T) {
	out, stderr, err := runMnemosyneCmd(t, context.Background(), "space", "members", "--help")
	if err != nil {
		t.Fatalf("space members --help: %v\n%s", err, stderr)
	}
	for _, verb := range []string{"list", "add", "remove"} {
		if !strings.Contains(out, "\n  "+verb+" ") {
			t.Errorf("mnemosyne space members lacks %q:\n%s", verb, out)
		}
	}
}

// TestMnemosyneCarriesSpaceWrap: `space wrap`, which gives a newly paired
// device of the same user the keys of the spaces it lacks (ADR-0049), is
// mounted under the mnemosyne root, where those spaces live.
func TestMnemosyneCarriesSpaceWrap(t *testing.T) {
	out, stderr, err := runMnemosyneCmd(t, context.Background(), "space", "--help")
	if err != nil {
		t.Fatalf("space --help: %v\n%s", err, stderr)
	}
	if !strings.Contains(out, "\n  wrap ") {
		t.Errorf("mnemosyne space lacks wrap:\n%s", out)
	}
}
