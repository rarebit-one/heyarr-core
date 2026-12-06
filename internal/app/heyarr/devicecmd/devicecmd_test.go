package devicecmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/void-which-binds-go/device"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
)

// newTree is heyarr's `device` tree as its assembly builds it: the shared
// commands with this package's two added. (internal/app/heyarr cannot be
// imported here: it imports this package.)
func newTree(opts cli.Options) *cobra.Command {
	return cli.NewRoot(opts, cli.Heyarr, func(opts cli.Options, configPath *string) []*cobra.Command {
		return cli.CommonCommands(opts, configPath, MCP, Gateway)
	})
}

// generateDevice makes a software device key in dir through the shared
// `device generate`.
func generateDevice(t *testing.T, dir string) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newTree(cli.Options{Stdout: &out, Stderr: &errOut})
	cmd.SetArgs([]string{"device", "generate", "--device-dir", dir, "--name", "laptop", "--json"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("device generate: %v\n%s", err, errOut.String())
	}
}

// runMCP drives `heyarr device mcp` over its real stdio transport.
func runMCP(t *testing.T, dir string, requests ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newTree(cli.Options{Stdout: &out, Stderr: &errOut, ShutdownGrace: 2 * time.Second})
	cmd.SetArgs([]string{"device", "mcp", "--device-dir", dir})
	cmd.SetIn(strings.NewReader(strings.Join(requests, "\n") + "\n"))
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("device mcp: %v", err)
	}
	return out.String() + errOut.String()
}

// TestDeviceMCPIsLocalAndPublishesExactlyItsTools.
func TestDeviceMCPIsLocalAndPublishesExactlyItsTools(t *testing.T) {
	dir := deviceDir(t)
	generateDevice(t, dir)

	var out, errOut bytes.Buffer
	cmd := newTree(cli.Options{Stdout: &out, Stderr: &errOut, ShutdownGrace: 2 * time.Second})
	cmd.SetArgs([]string{"device", "mcp", "--device-dir", dir})
	cmd.SetIn(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"))
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("device mcp: %v", err)
	}

	var reply struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &reply); err != nil {
		t.Fatalf("stdout is not one JSON-RPC message: %v\n%s", err, out.String())
	}
	var names []string
	for _, tool := range reply.Result.Tools {
		names = append(names, tool.Name)
	}
	want := []string{"device_generate", "device_list", "device_remove", "device_show"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("the personal MCP publishes %v, want exactly %v", names, want)
	}
	// Diagnostics go to stderr. On this transport a stray line of prose on
	// stdout is a protocol error.
	if !strings.Contains(errOut.String(), "personal mcp") {
		t.Errorf("nothing was reported on stderr:\n%s", errOut.String())
	}
}

// keyMaterial returns every spelling of the private key currently on disk, or
// nothing if there is no key there right now.
//
// It is called after EVERY invocation rather than once at the start, because
// `device generate --force` replaces the key: a scan whose needles came only
// from the first key would look for a secret the command under test no longer
// has, and would pass while printing the new one in full. That is exactly how
// this test passed its own sabotage the first time it was written.
func keyMaterial(t *testing.T, dir string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, device.KeyFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	fileText := strings.TrimSpace(string(raw))
	seedHex := fileText[strings.IndexByte(fileText, ':')+1:]
	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatalf("the key file is not the shape this test assumes: %v", err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return map[string]string{
		"the seed in hex":        seedHex,
		"the key file verbatim":  fileText,
		"the private key in hex": hex.EncodeToString(priv),
		"the seed as raw bytes":  string(seed),
	}
}

// deviceDir is a config-directory-shaped temporary directory. It is NEVER a
// data directory: that distinction is the point of half the tests below.
func deviceDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "config", "heyarr", "device")
}

// TestPersonalMCPNeverPrintsThePrivateKey is the MCP door of internal/cli's
// TestNoDeviceCommandEverPrintsThePrivateKey: everything `device mcp` writes,
// over its real transport, is scanned for the key material.
func TestPersonalMCPNeverPrintsThePrivateKey(t *testing.T) {
	dir := deviceDir(t)
	generateDevice(t, dir)
	needles := keyMaterial(t, dir)
	if len(needles) < 4 {
		t.Fatalf("only %d needles were collected, so this scan proves little", len(needles))
	}

	captured := runMCP(t, dir,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"device_list","arguments":{}}}`,
	)
	if !strings.Contains(captured, "ed25519:") {
		t.Fatalf("no public key appears in the captured output, so the scan proves nothing:\n%s", captured)
	}
	for what, needle := range needles {
		if needle == "" {
			t.Fatalf("the %s needle is empty, so this assertion would prove nothing", what)
		}
		if strings.Contains(captured, needle) {
			t.Errorf("%s appears in `device mcp` output:\n%s", what, captured)
		}
	}
}

// The adapter's conversions: the play log and reading positions the shared
// decrypt path (cli.SpaceReader, tested against a real controller there) merges
// on the device, in the shapes the MCP's read tools answer with.
func TestPlayHistoryIsTheLogsViews(t *testing.T) {
	log := crdt.NewPlayLog()
	log.Apply(log.Record("tr:alpha"), log.Record("tr:alpha"), log.Record("tr:bravo"))

	got := playHistory(log)
	if got.NowPlaying != "tr:bravo" {
		t.Errorf("NowPlaying = %q, want tr:bravo", got.NowPlaying)
	}
	if len(got.Recent) != 2 || got.Recent[0] != "tr:bravo" || got.Recent[1] != "tr:alpha" {
		t.Errorf("Recent = %v, want [tr:bravo tr:alpha]", got.Recent)
	}
	if len(got.Frequent) != 2 || got.Frequent[0].ID != "tr:alpha" || got.Frequent[0].Count != 2 {
		t.Errorf("Frequent = %+v, want tr:alpha twice first", got.Frequent)
	}
}

func TestReadingPositionsAreTheLatestWrites(t *testing.T) {
	pos := crdt.NewReadingPositions()
	pos.Apply(pos.Set("pub:dune", "page 3"), pos.Set("pub:dune", "page 7"))

	got := readingPositions(pos)
	if len(got) != 1 || got[0].PubID != "pub:dune" || got[0].Position != "page 7" {
		t.Errorf("reading positions = %+v, want pub:dune at page 7", got)
	}
}
