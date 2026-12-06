package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func run(t *testing.T, ctx context.Context, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errb bytes.Buffer
	newRoot := newHeyarrTree
	if commandGroup(args) == "vault" {
		// The vault client is Mnemosyne's alone (#754): heyarr's tree has no
		// `vault`, so a test driving it goes through the binary that serves it.
		newRoot = newMnemosyneTree
	}
	cmd := newRoot(Options{Stdout: &out, Stderr: &errb, ShutdownGrace: 2 * time.Second})
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(ctx)
	return out.String(), errb.String(), err
}

// commandGroup is the first positional argument: the top-level command.
func commandGroup(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--config" || a == "-c" || a == "--addr" || a == "--token" || a == "--token-file":
			i++ // a flag that takes the next argument as its value
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

func TestVersionJSON(t *testing.T) {
	out, _, err := run(t, context.Background(), "version", "--json")
	if err != nil {
		t.Fatalf("version --json: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, out)
	}
	for _, key := range []string{"version", "commit", "date", "go_version"} {
		if _, ok := got[key]; !ok {
			t.Errorf("missing key %q in %v", key, got)
		}
	}
}

func TestVersionHuman(t *testing.T) {
	out, _, err := run(t, context.Background(), "version")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.HasPrefix(out, "heyarr ") {
		t.Errorf("version output = %q", out)
	}
}

func TestUnknownCommandIsAnError(t *testing.T) {
	if _, _, err := run(t, context.Background(), "nope"); err == nil {
		t.Error("unknown command succeeded")
	}
}

func TestConfigPrintResolvesLayers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "heyarr.yaml")
	if err := os.WriteFile(path, []byte("data_dir: /srv/heyarr\npeer:\n  name: peer-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEYARR_PEER__SITE", "site-a")

	out, _, err := run(t, context.Background(), "--config", path, "config", "print")
	if err != nil {
		t.Fatalf("config print: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("config print is not valid JSON: %v\n%s", err, out)
	}
	peer, _ := got["Peer"].(map[string]any)
	if peer["Name"] != "peer-a" {
		t.Errorf("peer.name = %v, want the file value", peer["Name"])
	}
	if peer["Site"] != "site-a" {
		t.Errorf("peer.site = %v, want the environment value", peer["Site"])
	}
}

func TestConfigPrintSurfacesValidationErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "heyarr.yaml")
	body := "data_dir: /srv/heyarr\nhttp:\n  addr: \"0.0.0.0:7777\"\n  auth:\n    enabled: false\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, context.Background(), "--config", path, "config", "print")
	if err == nil {
		t.Fatal("config print accepted an unauthenticated public bind")
	}
	if !strings.Contains(err.Error(), "refusing to start") {
		t.Errorf("error = %q, want the ADR-0011 refusal", err)
	}
}
