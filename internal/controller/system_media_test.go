package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// systemMedia builds the real server for cfg's service, through newServer
// as the controller does, and returns the raw `media` member of an
// authenticated GET /api/v1/system.
func systemMedia(t *testing.T, cfg config.Config) json.RawMessage {
	t.Helper()
	ctx := context.Background()
	c := newProfileHandler(t, cfg)
	testdb.WriteMigrated(t, c.cfg.Database.Path)
	db, err := sqlite.Open(ctx, sqlite.Options{Path: c.cfg.Database.Path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	blobStore, err := cas.OpenFS(c.cfg.CAS.Root)
	if err != nil {
		t.Fatal(err)
	}
	srv, _, err := c.newServer(t.Context(), db, blobStore, 4, nil, "peer-under-test", nil, nil)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	tokens, err := auth.NewStore(auth.StoreOptions{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	created, err := tokens.Create(ctx, "reader", []auth.Scope{auth.ScopeRead}, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system", nil)
	req.Header.Set("Authorization", "Bearer "+created.Secret)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system = %d\n%s", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	media, ok := body["media"]
	if !ok {
		t.Fatalf("GET /api/v1/system has no media member:\n%s", rec.Body.String())
	}
	return media
}

// 🔴 The media toolchain on GET /api/v1/system (#959): heyarr's service
// resolves it and the controller reports what the service returned, every
// tool even when absent; Mnemosyne resolves none and reports an empty list,
// never null.
func TestSystemReportsTheServicesMediaToolchain(t *testing.T) {
	t.Run("heyarr lists every tool", func(t *testing.T) {
		cfg := config.Defaults()
		// No toolchain on PATH or configured: the tools are still listed,
		// unavailable, which is what an operator needs to see.
		cfg.Media.FFprobePath, cfg.Media.FFmpegPath, cfg.Media.PdftoppmPath = "", "", ""
		var tools []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(systemMedia(t, cfg), &tools); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, tool := range tools {
			seen[tool.Name] = true
		}
		for _, name := range []string{"ffprobe", "ffmpeg", "pdftoppm"} {
			if !seen[name] {
				t.Errorf("heyarr's /api/v1/system does not list %s: %v", name, tools)
			}
		}
	})
	t.Run("Mnemosyne reports an empty list", func(t *testing.T) {
		cfg := config.MnemosyneDefaults()
		if got := string(systemMedia(t, cfg)); got != "[]" {
			t.Errorf("Mnemosyne's /api/v1/system media = %s, want []", got)
		}
	})
}
