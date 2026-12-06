package mnemosyne

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/testutil/rolelog"
)

// TestMnemosyneRolesStartAndStopCleanly checks that each role subcommand starts
// its expected roles, logs the structured startup lines that contain build
// identity, and exits cleanly when its context is cancelled.
//
// The table covers:
//
//	serve — controller only (personal profile).
//	worker — PersonalWorker only (GC, convergence, blob transfer).
//	all — both roles in one process; the operator default used by the
//	       systemd unit and the homelab-ops Nix module.
func TestMnemosyneRolesStartAndStopCleanly(t *testing.T) {
	cases := []struct {
		role         string
		startLines   []string // must appear before cancel
		stopLines    []string // must appear after cancel
		startingLine string   // top-level startup log line
		stoppingLine string   // top-level stop log line
	}{
		{
			role:         "serve",
			startLines:   []string{"controller started"},
			stopLines:    []string{"controller stopped"},
			startingLine: "mnemosyne starting",
			stoppingLine: "mnemosyne stopped",
		},
		{
			// The worker subcommand logs its own top-level lines
			// ("mnemosyne worker starting" / "mnemosyne worker stopped")
			// rather than the shared "mnemosyne starting" / "mnemosyne stopped"
			// that serve and all emit. The serve/all path goes through
			// runServe/runAll; the worker path goes through the separate
			// runWorker, which mirrors the worker binary's own log convention.
			role:         "worker",
			startLines:   []string{"mnemosyne worker started"},
			stopLines:    []string{"mnemosyne worker stopped"},
			startingLine: "mnemosyne worker starting",
			stoppingLine: "mnemosyne worker stopped",
		},
		{
			// "all" is the operator default: controller + worker in one process.
			// Both role-specific start and stop lines must appear, and the
			// top-level log pair is the shared "mnemosyne starting" / "mnemosyne
			// stopped" from runAll.
			role:         "all",
			startLines:   []string{"controller started", "mnemosyne worker started"},
			stopLines:    []string{"controller stopped", "mnemosyne worker stopped"},
			startingLine: "mnemosyne starting",
			stoppingLine: "mnemosyne stopped",
		},
	}

	for _, tc := range cases {
		t.Run(tc.role, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mnemosyne.yaml")
			// Pin http.addr to port 0 to avoid contending with any running
			// mnemosyne or heyarr instance. peer.listen is empty, which
			// disables that listener entirely.
			body := "data_dir: " + filepath.Join(dir, "data") +
				"\nhttp:\n  addr: 127.0.0.1:0\npeer:\n  name: test\nlog:\n  format: json\n"
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			errb := &rolelog.Buffer{}
			ctx, cancel := context.WithCancel(context.Background())

			cmd := NewRootCommand(cli.Options{Stdout: &out, Stderr: errb, ShutdownGrace: 2 * time.Second})
			cmd.SetArgs([]string{"--config", path, tc.role})

			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(ctx) }()

			for _, want := range tc.startLines {
				rolelog.WaitFor(t, errb, want, done)
			}
			cancel()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("%s exited with %v\n%s", tc.role, err, errb.String())
				}
				logs := errb.String()
				rolelog.Assert(t, logs, tc.startingLine)
				rolelog.Assert(t, logs, tc.stoppingLine)
				rolelog.Assert(t, logs, `"version"`)
				rolelog.Assert(t, logs, `"commit"`)
				for _, want := range tc.stopLines {
					rolelog.Assert(t, logs, want)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("%s did not exit within 30s of cancellation\n%s", tc.role, errb.String())
			}
		})
	}
}

// TestMnemosyneDeviceHasNoMCPOrGateway: `device mcp` and `device gateway` serve
// heyarr's media state (playlists, starred, history), so Mnemosyne's `device`
// tree does not carry them (#757) — and cmd/mnemosyne does not link them
// (scripts/link-guard.list). The rest of `device` is shared.
func TestMnemosyneDeviceHasNoMCPOrGateway(t *testing.T) {
	root := NewRootCommand(cli.Options{})
	device, _, err := root.Find([]string{"device"})
	if err != nil || device.Name() != "device" {
		t.Fatalf("mnemosyne has no device command: %v", err)
	}
	var names []string
	for _, c := range device.Commands() {
		names = append(names, c.Name())
		if c.Name() == "mcp" || c.Name() == "gateway" {
			t.Errorf("mnemosyne device carries %q", c.Name())
		}
	}
	// The shared subcommands are all still there.
	for _, want := range []string{"generate", "list", "show", "remove", "revoke", "seal-tpm", "pair-offload", "enrol"} {
		if !slices.Contains(names, want) {
			t.Errorf("mnemosyne device lacks %q (has %v)", want, names)
		}
	}
}

// TestMnemosyneVaultCarriesTheClient: `mnemosyne vault` is the vault client
// (internal/app/mnemosyne/vaultcmd, #957), with its custody flags inherited by
// every verb, and none of heyarr's legacy purge (#823), which is host
// administration for a media node.
func TestMnemosyneVaultCarriesTheClient(t *testing.T) {
	root := NewRootCommand(cli.Options{})
	vault, _, err := root.Find([]string{"vault"})
	if err != nil || vault.Name() != "vault" {
		t.Fatalf("mnemosyne has no vault command: %v", err)
	}
	var names []string
	for _, c := range vault.Commands() {
		names = append(names, c.Name())
	}
	slices.Sort(names)
	if want := []string{"get-ref", "ls", "pull", "push", "put-ref"}; !slices.Equal(names, want) {
		t.Errorf("mnemosyne vault verbs = %v, want %v", names, want)
	}
	for _, flag := range []string{"device-dir", "unwrapper", "sealed-key", "pin-file"} {
		if vault.PersistentFlags().Lookup(flag) == nil {
			t.Errorf("mnemosyne vault lacks --%s", flag)
		}
	}
}

// TestMnemosyneHasNoRenderersOrPlay: renderer discovery and control and `play`
// are heyarr's (internal/app/heyarr/mediacmd, #955); cmd/mnemosyne carries
// neither, and links neither the renderer stack nor the playback domain
// (scripts/link-guard.list).
func TestMnemosyneHasNoRenderersOrPlay(t *testing.T) {
	root := NewRootCommand(cli.Options{})
	for _, c := range root.Commands() {
		if c.Name() == "renderers" || c.Name() == "play" {
			t.Errorf("mnemosyne carries %q", c.Name())
		}
	}
}
