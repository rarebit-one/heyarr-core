package mediacmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/testutil/apiharness"
)

// newHeyarrTree is heyarr's command tree as far as this package's tests need
// it: the shared root and commands and this package's. The assembly itself —
// heyarr's loader, `device mcp` and `device gateway`, the roles — is tested
// in internal/app/heyarr, which this package cannot import.
func newHeyarrTree(opts cli.Options) *cobra.Command {
	return cli.NewRoot(opts, cli.Heyarr, func(opts cli.Options, configPath *string) []*cobra.Command {
		return append(cli.CommonCommands(opts, configPath), Commands(opts, configPath)...)
	})
}

func run(t *testing.T, ctx context.Context, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errb bytes.Buffer
	cmd := newHeyarrTree(cli.Options{Stdout: &out, Stderr: &errb, ShutdownGrace: 2 * time.Second})
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(ctx)
	return out.String(), errb.String(), err
}

// apiHarness is the real API fixture (internal/testutil/apiharness) with
// heyarr's tree pointed at it.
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

// mustRun executes a command and fails the test if it did not succeed.
func (h *apiHarness) mustRun(args ...string) string {
	h.T.Helper()
	out, errOut, err := h.run(args...)
	if err != nil {
		h.T.Fatalf("heyarr %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}
