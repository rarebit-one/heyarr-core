package controller

// Profile-routing tests (ADR-0107).
//
// Each test case builds a real controller (against a migrated test database)
// over the service the binary serving that profile assembles (testService,
// #757), walks the chi router with chi.Walk, and asserts that exactly the
// expected routes are present or absent. Table-driven over the two profiles:
//
//  1. Personal profile — the personal-state plane, vault blob upload, vault
//     placement pins, blob content serving, the peer-membership routes
//     (#762) and the device tombstone (#914); nothing else from the resource
//     API.
//  2. Media profile — the full media route table, and no vault upload or
//     placement routes: the vault is Mnemosyne's (#754). Blob content serving
//     stays.
//
// The test intentionally shares infrastructure with openapi_test.go: it uses
// routeSet and normalisePath from that file (both unexported, same package).
// The fixture uses newTestHandler as a template.

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// newProfileHandler builds a real server handler for the given config.  It
// follows newTestHandler's approach: real (in-memory) database, no health
// tracker, the router walked immediately after construction.
func newProfileHandler(t *testing.T, cfg config.Config) *Controller {
	t.Helper()
	dir := t.TempDir()
	cfg.DataDir = dir
	cfg.Database.Path = filepath.Join(dir, "heyarr.db")
	cfg.CAS.Root = filepath.Join(dir, "cas")
	cfg.HTTP.Addr = "127.0.0.1:0"
	cfg.HTTP.UnixSocket = ""
	return New(cfg, slog.New(slog.DiscardHandler), testService(cfg))
}

// writeSchema builds the database c's profile runs on: heyarr's legacy chain
// from the migrated template, and Mnemosyne's own fabric and personal chains
// through its schema set (#975), so Mnemosyne's profile tests run on the
// database a fresh Mnemosyne has, with no media tables.
func writeSchema(t *testing.T, c *Controller) {
	t.Helper()
	if c.cfg.Profile != config.ProfilePersonal {
		testdb.WriteMigrated(t, c.cfg.Database.Path)
		return
	}
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: c.cfg.Database.Path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := c.schema().Prepare(t.Context(), db); err != nil {
		t.Fatalf("preparing %s's schema: %v", c.schema().Name(), err)
	}
}

// buildRouteSet migrates the database, opens it, and returns the route set
// for the given controller.  It is the profile-test analogue of newTestHandler.
func buildRouteSet(t *testing.T, c *Controller) map[string]bool {
	t.Helper()
	ctx := context.Background()
	writeSchema(t, c)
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
	return routeSet(t, srv.Handler())
}

// routeContaining returns the routes in rs that contain the given fragment.
func routeContaining(rs map[string]bool, fragment string) []string {
	var out []string
	for r := range rs {
		if strings.Contains(r, fragment) {
			out = append(out, r)
		}
	}
	return out
}

// TestProfileRouting is the table-driven test.
func TestProfileRouting(t *testing.T) {
	tests := []struct {
		name string
		cfg  func() config.Config

		// Routes that MUST be present (checked by path fragment).
		mustHave []string
		// Routes that MUST be absent (checked by path fragment).
		mustAbsent []string
	}{
		{
			name: "personal profile: has blob serving and vault routes",
			cfg: func() config.Config {
				cfg := config.MnemosyneDefaults()
				cfg.Vault.Enabled = true
				return cfg
			},
			mustHave: []string{
				"/api/v1/blobs",            // blob content GET/HEAD
				"/api/v1/vault/blobs",      // vault blob upload (PUT)
				"/api/v1/vault/placements", // placement pins
				"/api/v1/spaces",           // personal-state plane
				// Peer membership (#762): the fabric runs on this profile, and
				// `mnemosyne peers add` enrols a sibling over the client API.
				"/api/v1/peers",
				"/api/v1/peers/{id}",
				"/api/v1/peers/{id}/reconcile",
				// The device tombstone (#914): `mnemosyne device revoke`.
				"/api/v1/identities/devices/{key}",
				"/enrol",   // device enrolment
				"/healthz", // health
				"/metrics", // metrics
				"/readyz",  // readiness
			},
			mustAbsent: []string{
				"/api/v1/works",    // library (media profile only)
				"/api/v1/assets",   // assets (media profile only)
				"/api/v1/jobs",     // scheduler (media profile only)
				"/compat/subsonic", // compat adapters (media profile only)
				"/compat/opds",     // compat adapters (media profile only)
				// The rest of resources.API is not mounted on the personal
				// profile. Tokens are minted by the CLI, which opens the database
				// directly; devices, events and sessions are media-client surface.
				"/api/v1/tokens",  // resources.API only
				"/api/v1/devices", // resources.API only
				"/api/v1/events",  // resources.API only (SSE stream)
				"/api/v1/session", // resources.API only
				// Users are pinned on the host (`admin user pin`), not over HTTP.
				"/api/v1/identities/users",
			},
		},
		{
			name: "media profile: the library, and no vault",
			cfg:  config.Defaults,
			mustHave: []string{
				"/api/v1/blobs",  // blob content serving stays: it serves the library
				"/api/v1/spaces", // personal-state plane stays, for media state
				"/api/v1/works",  // library
				"/api/v1/assets", // assets
				"/enrol",         // device enrolment
				"/healthz",
				"/readyz",
				"/metrics",
			},
			mustAbsent: []string{
				"/api/v1/vault/blobs",      // the vault is Mnemosyne's (#754)
				"/api/v1/vault/placements", // and so are placement pins
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newProfileHandler(t, tc.cfg())
			routes := buildRouteSet(t, c)

			for _, fragment := range tc.mustHave {
				found := routeContaining(routes, fragment)
				if len(found) == 0 {
					t.Errorf("profile %q: expected a route containing %q but found none\nall routes: %v",
						c.cfg.Profile, fragment, routeList(routes))
				}
			}
			for _, fragment := range tc.mustAbsent {
				found := routeContaining(routes, fragment)
				if len(found) > 0 {
					t.Errorf("profile %q: expected no route containing %q but found: %v",
						c.cfg.Profile, fragment, found)
				}
			}
		})
	}
}

// routeList returns the route set as a sorted slice, for diagnostic output.
func routeList(rs map[string]bool) []string {
	out := make([]string, 0, len(rs))
	for r := range rs {
		out = append(out, r)
	}
	// sort for determinism
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
