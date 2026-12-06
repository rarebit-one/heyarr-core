package mediacmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/cli"
)

// rendererAPI is the controller's /api/v1/renderers surface as these commands
// see it: one known renderer, and a record of what was asked of it. The
// transport itself (internal/renderer, the controller's routes) is tested
// where it lives; this pins that the commands reach it through the shared
// client flags (cli.ClientFlags) from outside internal/cli (#955).
type rendererAPI struct {
	requests []string
}

const testUDN = "uuid:renderer-1"

func (a *rendererAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.requests = append(a.requests, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/renderers":
		_, _ = w.Write([]byte(`{"renderers":[{"udn":"` + testUDN + `","name":"Living Room TV"}]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/renderers/"+testUDN+"/play":
		_, _ = w.Write([]byte(`{"playing":"A Film","on":"Living Room TV","session_id":"s1","decision":"direct"}`))
	case strings.HasPrefix(r.URL.Path, "/api/v1/renderers/"+testUDN+"/"):
		_, _ = w.Write([]byte(`{"renderer":"Living Room TV","state":"PLAYING","playing":true,"elapsed_seconds":90}`))
	default:
		http.NotFound(w, r)
	}
}

// newTestRoot is heyarr's root as far as this package's commands go: the
// shared root (--config and its resolution) and Commands.
func newTestRoot(stdout, stderr *bytes.Buffer) *cobra.Command {
	return cli.NewRoot(cli.Options{Stdout: stdout, Stderr: stderr}, cli.Heyarr,
		func(opts cli.Options, configPath *string) []*cobra.Command { return Commands(opts, configPath) })
}

func TestTransportCommandsReachTheController(t *testing.T) {
	api := &rendererAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "heyarr.yaml")
	if err := os.WriteFile(configPath, []byte("data_dir: "+dir+"\npeer:\n  name: test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		args        []string
		wantRequest string
		wantJSON    map[string]any
		wantText    string
	}{
		{
			name:        "play",
			args:        []string{"play", "asset-1", "living room", "--json"},
			wantRequest: "POST /api/v1/renderers/" + testUDN + "/play",
			wantJSON:    map[string]any{"playing": "A Film", "on": "Living Room TV", "session_id": "s1", "decision": "direct"},
		},
		{
			name:        "play human",
			args:        []string{"play", "asset-1", "living room"},
			wantRequest: "POST /api/v1/renderers/" + testUDN + "/play",
			wantText:    "playing A Film\n  on          Living Room TV\n  session     s1\n  decision    direct\n",
		},
		{
			name:        "pause",
			args:        []string{"renderers", "pause", "living room", "--json"},
			wantRequest: "POST /api/v1/renderers/" + testUDN + "/pause",
			wantJSON:    map[string]any{"renderer": "Living Room TV", "state": "PLAYING", "playing": true, "elapsed_seconds": 90.0},
		},
		{
			name:        "seek",
			args:        []string{"renderers", "seek", testUDN, "1:30", "--json"},
			wantRequest: "POST /api/v1/renderers/" + testUDN + "/seek",
			wantJSON:    map[string]any{"renderer": "Living Room TV", "state": "PLAYING", "playing": true, "elapsed_seconds": 90.0},
		},
		{
			name:        "status human",
			args:        []string{"renderers", "status", "living room"},
			wantRequest: "GET /api/v1/renderers/" + testUDN + "/status",
			wantText:    "  renderer    Living Room TV\n  state       PLAYING\n  position    0:01:30\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api.requests = nil
			var stdout, stderr bytes.Buffer
			root := newTestRoot(&stdout, &stderr)
			root.SetArgs(append([]string{"--config", configPath, "--addr", srv.URL}, tc.args...))
			if err := root.ExecuteContext(context.Background()); err != nil {
				t.Fatalf("%v: %v\nstderr: %s", tc.args, err, stderr.String())
			}
			if got := api.requests[len(api.requests)-1]; got != tc.wantRequest {
				t.Errorf("last request = %q, want %q (all: %v)", got, tc.wantRequest, api.requests)
			}
			if tc.wantJSON != nil {
				var got map[string]any
				if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
					t.Fatalf("--json output is not JSON: %v\n%s", err, stdout.String())
				}
				gotB, _ := json.Marshal(got)
				wantB, _ := json.Marshal(tc.wantJSON)
				if !bytes.Equal(gotB, wantB) {
					t.Errorf("--json = %s, want %s", gotB, wantB)
				}
			}
			if tc.wantText != "" && stdout.String() != tc.wantText {
				t.Errorf("output = %q, want %q", stdout.String(), tc.wantText)
			}
		})
	}
}
