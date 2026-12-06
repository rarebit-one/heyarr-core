package vaultcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/testutil/psharness"
)

// newTree is Mnemosyne's command tree as its assembly builds it, short of the
// roles: the shared commands and this package's `vault`. (internal/app/mnemosyne
// cannot be imported here: it imports this package.)
func newTree(opts cli.Options) *cobra.Command {
	return cli.NewRoot(opts, cli.Mnemosyne, func(opts cli.Options, configPath *string) []*cobra.Command {
		return append(cli.CommonCommands(opts, configPath), New(opts, configPath))
	})
}

func run(t *testing.T, ctx context.Context, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errb bytes.Buffer
	cmd := newTree(cli.Options{Stdout: &out, Stderr: &errb, ShutdownGrace: 2 * time.Second})
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(ctx)
	return out.String(), errb.String(), err
}

// harness is the shared personal-state fixture (internal/testutil/psharness)
// with the vault and rotation commands driven through the real tree.
type harness struct{ *psharness.Harness }

func newHarness(t *testing.T) harness {
	t.Helper()
	return harness{psharness.New(t, auth.ScopeAdmin)}
}

// cli runs one `space`/`vault` command against the controller as the device
// in DeviceDir.
func (h harness) cli(group, verb string, args ...string) (string, error) {
	h.T.Helper()
	out, stderr, err := run(h.T, h.Ctx, h.CLIArgs(group, verb, args...)...)
	if err != nil {
		return out, fmt.Errorf("%w (stderr: %s)", err, stderr)
	}
	return out, nil
}

// vaultPushFile writes data to a temp file and pushes it through `vault push`.
func (h harness) vaultPushFile(spaceID, vaultPath string, data []byte) {
	h.T.Helper()
	f := filepath.Join(h.T.TempDir(), "upload")
	if err := os.WriteFile(f, data, 0o600); err != nil {
		h.T.Fatal(err)
	}
	if _, err := h.cli("vault", "push", "--space", spaceID, "--path", vaultPath, f); err != nil {
		h.T.Fatalf("vault push %s: %v", vaultPath, err)
	}
}

// vaultPull reads a vault path back through `vault pull` — a fresh process'
// worth of state: it opens the space from scratch, history and all.
func (h harness) vaultPull(spaceID, vaultPath string) []byte {
	h.T.Helper()
	out, err := h.cli("vault", "pull", spaceID, vaultPath)
	if err != nil {
		h.T.Fatalf("vault pull %s: %v", vaultPath, err)
	}
	return []byte(out)
}

// vaultLs lists the vault's live paths through `vault ls --json`.
func (h harness) vaultLs(spaceID string) []string {
	h.T.Helper()
	out, err := h.cli("vault", "ls", spaceID, "--json")
	if err != nil {
		h.T.Fatal(err)
	}
	var entries []vaultEntryView
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		h.T.Fatalf("vault ls --json: %v\n%s", err, out)
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, e.Path)
	}
	sort.Strings(paths)
	return paths
}

// rotateView is the --json shape of `space rotate`.
type rotateView struct {
	SpaceID   string   `json:"space_id"`
	Revoked   []string `json:"revoked"`
	Remaining []string `json:"remaining"`
	KeyEpoch  int      `json:"key_epoch"`
}

// rekey re-keys the space through `space rotate`, revoking the named
// recipients. `space rotate` needs someone to revoke, so with none named it
// adds a throwaway recipient and revokes that: the space still moves to its
// next epoch and this device stays.
func (h harness) rekey(spaceID string, revoke ...string) (rotateView, error) {
	h.T.Helper()
	if len(revoke) == 0 {
		revoke = []string{h.AddSecondRecipient(spaceID)}
	}
	args := []string{spaceID, "--json"}
	for _, r := range revoke {
		args = append(args, "--revoke", r)
	}
	out, err := h.cli("space", "rotate", args...)
	if err != nil {
		return rotateView{}, err
	}
	var v rotateView
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return rotateView{}, fmt.Errorf("space rotate --json: %w\n%s", err, out)
	}
	return v, nil
}
