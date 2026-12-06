package heyarr

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/testutil/rolelog"
)

// TestHeyarrHasNoVaultCommand: the vault client moved to Mnemosyne (#754).
// heyarr's `vault` holds only the legacy purge (#823), so a client verb is
// still an unknown command.
func TestHeyarrHasNoVaultCommand(t *testing.T) {
	var out, errb bytes.Buffer
	cmd := NewRootCommand(cli.Options{Stdout: &out, Stderr: &errb})
	cmd.SetArgs([]string{"vault", "ls"})
	if err := cmd.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("heyarr vault: err = %v, want unknown command", err)
	}

	// The purge is still heyarr's: a media node that has not run it yet keeps
	// the lever (#823, #957), and it is all heyarr's `vault` holds.
	vault, _, err := NewRootCommand(cli.Options{}).Find([]string{"vault"})
	if err != nil || vault.Name() != "vault" {
		t.Fatalf("heyarr has no vault command: %v", err)
	}
	var names []string
	for _, c := range vault.Commands() {
		names = append(names, c.Name())
	}
	if len(names) != 1 || names[0] != "purge" {
		t.Errorf("heyarr vault verbs = %v, want only purge", names)
	}
}

// The M1-02 acceptance criterion: each role starts, logs a structured line
// carrying version and commit, and exits cleanly when its context is cancelled.
//
// It waits for the role's own "started" line rather than sleeping a fixed
// duration. A fixed wait is a bet on machine speed, and it lost as soon as the
// core schema migration got bigger: on a slow CI runner the cancel arrived
// mid-migration, the controller correctly reported a clean stop during startup,
// and the test failed looking for a line that was never going to appear.
func TestRolesStartAndStopCleanly(t *testing.T) {
	for _, role := range []string{"controller", "worker", "peer", "all"} {
		t.Run(role, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "heyarr.yaml")
			// http.addr is pinned to port ZERO. Without it this inherits
			// config.Defaults()' real listen address and contends for the port
			// a RUNNING heyarr holds, so the suite fails on any machine that
			// is also serving (#220). peer.listen is left empty, which
			// disables that listener and needs no port at all.
			body := "data_dir: " + filepath.Join(dir, "data") +
				"\nhttp:\n  addr: 127.0.0.1:0\npeer:\n  name: test\nlog:\n  format: json\n"
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			errb := &rolelog.Buffer{}
			ctx, cancel := context.WithCancel(context.Background())

			cmd := NewRootCommand(cli.Options{Stdout: &out, Stderr: errb, ShutdownGrace: 2 * time.Second})
			cmd.SetArgs([]string{"--config", path, role})

			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(ctx) }()

			// Wait until every role this command runs has reported itself up
			// — or until the command exits, whichever happens first.
			//
			// Watching `done` here is the difference between "the role failed
			// to start, and here is its error" and "never saw 'controller
			// started' in the logs", which is a true statement that sends the
			// reader looking for a missing log line rather than a failed bind
			// (#220).
			for _, want := range startupLines(role) {
				rolelog.WaitFor(t, errb, want, done)
			}
			cancel()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("%s exited with %v\n%s", role, err, errb.String())
				}
				logs := errb.String()
				rolelog.Assert(t, logs, "heyarr starting")
				rolelog.Assert(t, logs, "heyarr stopped")
				// Every startup line carries build identity, so a support
				// question never begins with "which build is that".
				rolelog.Assert(t, logs, `"version"`)
				rolelog.Assert(t, logs, `"commit"`)
				for _, want := range expectedRoleLogs(role) {
					rolelog.Assert(t, logs, want)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("%s did not exit within 30s of cancellation\n%s", role, errb.String())
			}
		})
	}
}

// startupLines is what must appear before the role set is fully up.
func startupLines(role string) []string {
	if role == "all" {
		return []string{"controller started", "worker started", "peer started"}
	}
	return []string{role + " started"}
}

func expectedRoleLogs(role string) []string {
	switch role {
	case "all":
		return []string{
			"controller started", "worker started", "peer started",
			"controller stopped", "worker stopped", "peer stopped",
		}
	default:
		return []string{role + " started", role + " stopped"}
	}
}

// A role refusing to start on bad configuration must do so before anything
// listens or writes.
func TestRoleRefusesBadConfigBeforeStarting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "heyarr.yaml")
	if err := os.WriteFile(path, []byte("data_dir: relative/path\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	stderr := &rolelog.Buffer{}
	cmd := NewRootCommand(cli.Options{Stdout: &out, Stderr: stderr, ShutdownGrace: 2 * time.Second})
	cmd.SetArgs([]string{"--config", path, "all"})
	err := cmd.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("all started with an invalid data_dir")
	}
	if strings.Contains(stderr.String(), "heyarr starting") {
		t.Error("the process logged a startup line before rejecting the configuration")
	}
}

// TestHeyarrRefusesThePersonalProfile: heyarr links only the media service
// (#757), so a personal-profile configuration — Mnemosyne's — is refused at
// role start rather than served with the media routes.
func TestHeyarrRefusesThePersonalProfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "heyarr.yaml")
	body := "data_dir: " + filepath.Join(dir, "data") +
		"\nprofile: personal\nhttp:\n  addr: 127.0.0.1:0\npeer:\n  name: test\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"controller", "worker", "peer", "all"} {
		t.Run(role, func(t *testing.T) {
			var out, errb bytes.Buffer
			cmd := NewRootCommand(cli.Options{Stdout: &out, Stderr: &errb, ShutdownGrace: 2 * time.Second})
			cmd.SetArgs([]string{"--config", path, role})
			err := cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), "run mnemosyne") {
				t.Fatalf("heyarr %s on a personal profile: err = %v, want the refusal naming mnemosyne", role, err)
			}
			if strings.Contains(errb.String(), "controller started") {
				t.Errorf("heyarr %s started a controller before refusing:\n%s", role, errb.String())
			}
		})
	}
}

// TestHeyarrDeviceCarriesMCPAndGateway: `device mcp` and `device gateway` serve
// heyarr's media state and stay in its tree; Mnemosyne's has neither (#757).
func TestHeyarrDeviceCarriesMCPAndGateway(t *testing.T) {
	root := NewRootCommand(cli.Options{})
	for _, sub := range []string{"mcp", "gateway"} {
		cmd, _, err := root.Find([]string{"device", sub})
		if err != nil || cmd.Name() != sub {
			t.Errorf("heyarr device %s: found %v (err %v), want the command", sub, cmd.CommandPath(), err)
		}
	}
}

// TestHeyarrCarriesRenderersAndPlay: renderer discovery and control and `play`
// are heyarr's (internal/app/heyarr/mediacmd, #955), wired into its root.
func TestHeyarrCarriesRenderersAndPlay(t *testing.T) {
	root := NewRootCommand(cli.Options{})
	for _, path := range [][]string{
		{"play"},
		{"renderers", "discover"},
		{"renderers", "pause"},
		{"renderers", "resume"},
		{"renderers", "stop"},
		{"renderers", "seek"},
		{"renderers", "status"},
	} {
		cmd, _, err := root.Find(path)
		if err != nil || cmd.Name() != path[len(path)-1] {
			t.Errorf("heyarr %s: found %q (err %v), want the command", strings.Join(path, " "), cmd.CommandPath(), err)
		}
	}
}

// TestNoCommandTakesATokenPositionally walks heyarr's whole tree, the media
// commands included (internal/cli walks the shared ones): a credential as a
// positional argument would be in the shell history, in `ps`, and in the CI
// log.
func TestNoCommandTakesATokenPositionally(t *testing.T) {
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		if strings.Contains(cmd.Use, "<token>") || strings.Contains(cmd.Use, "[token]") {
			t.Errorf("%s takes a token as an argument: %q", cmd.CommandPath(), cmd.Use)
		}
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(NewRootCommand(cli.Options{}))
}
