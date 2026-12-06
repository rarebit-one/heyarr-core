package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/testutil"
	"github.com/rarebit-one/heyarr-core/internal/testutil/apiharness"
)

// ---------------------------------------------------------------------------
// --json golden shapes, one per shared command
// ---------------------------------------------------------------------------
//
// The --json output is a contract with whatever scripts it. Every command has a
// golden file so that a field renamed, dropped or re-nested is a failing test
// rather than a broken pipeline somebody finds a week later. Identifiers the
// test does not control and timestamps are normalised (see normalise, which
// token_test.go also uses); everything else is asserted byte for byte.

func TestPeersListJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("peers", "list", "--json")
	testutil.Golden(t, "testdata/peers_list.json", []byte(normalise(out)))
}

func TestEventsTailJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	ctx := context.Background()
	for _, e := range []struct{ kind, subject, id string }{
		{"content.library.created", "library", apiharness.LibFilmsID},
		{"content.asset.created", "asset", apiharness.Asset1ID},
		{"blob.created", "blob", apiharness.Blob1Hash},
	} {
		if _, err := h.Events.Emit(ctx, e.kind, e.subject, e.id,
			map[string]any{"id": e.id}); err != nil {
			t.Fatal(err)
		}
	}

	out := h.mustRun("events", "tail", "--after", "0", "--limit", "3", "--json")
	testutil.Golden(t, "testdata/events_tail.json", []byte(normalise(out)))
}

// ---------------------------------------------------------------------------
// --wait
// ---------------------------------------------------------------------------

// A job that is already terminal must return immediately. Waiting for an event
// that was emitted an hour ago is a hang, and it is the most common way to
// wait on a job that finished quickly.
func TestWaitingOnAnAlreadyFinishedJobReturnsImmediately(t *testing.T) {
	h := newAPIHarness(t).seed()
	c := h.Client(t)

	// No poll backstop at all: if this passes, it passed on the state read,
	// which is the thing being asserted.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	result, err := c.WaitForJobs(ctx, []string{apiharness.JobDeadID}, client.WaitOptions{PollInterval: 0})
	if err != nil {
		t.Fatalf("waiting on a finished job: %v", err)
	}
	if !result.Failed() || result.Dead != 1 {
		t.Errorf("result = %+v, want one dead job", result)
	}
}

// The ordering that makes --wait correct: subscribe, THEN look. AfterSubscribe
// runs in the window between the two, so this test makes the job finish
// precisely there. With the subscription opened after the state read instead,
// the transition happens while nothing is listening and the wait never ends —
// which is what the deadline below catches.
func TestWaitSubscribesBeforeItReadsState(t *testing.T) {
	h := newAPIHarness(t).seed()
	c := h.Client(t)

	queued, err := h.Jobs.Enqueue(context.Background(), jobs.EnqueueOptions{
		Type: "scan_library", Payload: map[string]string{"root_id": apiharness.RootID},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	result, err := c.WaitForJobs(ctx, []string{queued.ID}, client.WaitOptions{
		// Zero, deliberately: with a backstop poll this test would pass even
		// with the subscription opened last, and would be asserting nothing.
		PollInterval:   0,
		AfterSubscribe: func() { h.KillJob(queued.ID) },
	})
	if err != nil {
		t.Fatalf("the wait did not end: %v", err)
	}
	if result.Dead != 1 {
		t.Errorf("result = %+v, want the job that died in the window to be reported dead", result)
	}
}

// A dropped-events notice must not be read as "the job is fine". The wait
// re-reads the job rather than assuming, which is what this asserts: with a
// subscriber buffer of one, the flood of events below is guaranteed to drop
// some, and the wait must still end with the right answer.
func TestWaitSurvivesADroppedEventsNotice(t *testing.T) {
	h := newAPIHarness(t, apiharness.WithStreamBuffer(1))
	h.seed()
	c := h.Client(t)

	queued, err := h.Jobs.Enqueue(context.Background(), jobs.EnqueueOptions{
		Type: "scan_library", Payload: map[string]string{"root_id": apiharness.RootID},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	flooded := make(chan struct{})
	go func() {
		defer close(flooded)
		for i := 0; i < 200; i++ {
			if _, err := h.Events.Emit(ctx, "system.scan.progress", "scan_run", apiharness.RootID,
				map[string]any{"root_id": apiharness.RootID, "state": "running"}); err != nil {
				return
			}
		}
		h.KillJob(queued.ID)
	}()

	result, err := c.WaitForJobs(ctx, []string{queued.ID}, client.WaitOptions{
		PollInterval: 50 * time.Millisecond,
	})
	<-flooded
	if err != nil {
		t.Fatalf("the wait did not survive a gap notice: %v", err)
	}
	if result.Dead != 1 {
		t.Errorf("result = %+v, want the dead job reported", result)
	}
}

// ---------------------------------------------------------------------------
// Credentials
// ---------------------------------------------------------------------------

// The documented precedence, asserted rather than described: --token, then
// $HEYARR_TOKEN, then --token-file, then <data_dir>/cli.token.
func TestTokenPrecedence(t *testing.T) {
	h := newAPIHarness(t, apiharness.WithAPIAuth)
	h.seed()
	ctx := context.Background()

	good, err := h.Tokens.Create(ctx, "cli", []auth.Scope{auth.ScopeRead}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Nothing at all is refused, and says so rather than showing an empty list.
	if _, _, err := h.run("peers", "list"); err == nil {
		t.Error("an unauthenticated call succeeded against an authenticated API")
	}

	// The flag.
	h.mustRun("peers", "list", "--token", good.Secret)

	// The environment, with no flag.
	t.Setenv(TokenEnvVar, good.Secret)
	h.mustRun("peers", "list")

	// The flag beats the environment: a wrong environment must not break an
	// explicit credential.
	t.Setenv(TokenEnvVar, "heyarr_pat_not_a_token")
	h.mustRun("peers", "list", "--token", good.Secret)

	// The file, once the environment is out of the way.
	t.Setenv(TokenEnvVar, "")
	file := filepath.Join(h.DataDir, "token.txt")
	if err := os.WriteFile(file, []byte(good.Secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.mustRun("peers", "list", "--token-file", file)

	// And the ambient default in the data directory.
	if err := os.WriteFile(filepath.Join(h.DataDir, DefaultTokenFile), []byte(good.Secret), 0o600); err != nil {
		t.Fatal(err)
	}
	h.mustRun("peers", "list")

	// A token file named explicitly and not readable is a mistake worth
	// stopping for, unlike the ambient default not existing.
	if _, _, err := h.run("peers", "list", "--token-file", filepath.Join(h.DataDir, "nope")); err == nil {
		t.Error("a missing --token-file was ignored")
	}
}

// No command may take a credential as a positional argument: it would be in
// the shell history, in `ps`, and in the CI log.
func TestNoCommandTakesATokenPositionally(t *testing.T) {
	root := newHeyarrTree(Options{})
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		use := cmd.Use
		if strings.Contains(use, "<token>") || strings.Contains(use, "[token]") {
			t.Errorf("%s takes a token as an argument: %q", cmd.CommandPath(), use)
		}
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(root)
}

// The unix socket is the default transport, so at least one end-to-end run
// goes over it rather than over the TCP listener every other test uses.
func TestTheCLITalksOverTheUnixSocket(t *testing.T) {
	h := newAPIHarness(t).seed()
	socket := h.ServeUnix(t)

	out, _, err := run(t, context.Background(),
		"--config", h.ConfigPath, "--addr", "unix://"+socket, "peers", "list", "--json")
	if err != nil {
		t.Fatalf("peers list over the socket: %v", err)
	}
	var peers []client.Peer
	if err := json.Unmarshal([]byte(out), &peers); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(peers) != 1 || !peers[0].IsSelf {
		t.Errorf("peers over the socket = %+v, want the one self peer", peers)
	}
}
