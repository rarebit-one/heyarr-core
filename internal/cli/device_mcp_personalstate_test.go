// The Personal MCP's read verbs are tested against a REAL controller — a real
// database and the real encrypted personal-state API — and a REAL device decrypt
// path. Nothing on the invariant-critical path is mocked: each CRDT type is
// genuinely encrypted client-side, pushed as ciphertext, and decrypted on the
// device by the production SpaceReader — the decrypt path heyarr's Personal MCP
// reads through (its adapter is internal/app/heyarr/devicecmd). The decisive
// assertion is over the CIPHERTEXT AT REST — the exact bytes the controller stores for these
// spaces' changes — which must never contain the personal-state plaintext
// (Invariant 6, §72), mirroring the gateway's own boundary test.
package cli

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/device"
	"github.com/rarebit-one/void-which-binds-go/encryption"

	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	psapi "github.com/rarebit-one/heyarr-core/internal/api/personalstate"
	"github.com/rarebit-one/heyarr-core/internal/api/vaultblob"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	psclient "github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/custody"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaces"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	psstore "github.com/rarebit-one/heyarr-core/internal/personalstate/store"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// psHarness is a running controller with the encrypted personal-state API, a
// real device, and an authenticated client — everything the read verbs need.
type psHarness struct {
	t         *testing.T
	ctx       context.Context
	client    *apiclient.Client
	mgr       *psclient.Manager
	deviceDir string
	// config, addr and token let a test drive the real cobra commands (h.cli)
	// against the same controller.
	config, addr, token string
	// pins is what the vault upload route recorded and was asked to confirm.
	pins *noPin
}

// newPSHarness's device token carries read and write; pass extra scopes (admin,
// which the rotate route requires) when a test needs them.
func newPSHarness(t *testing.T, extra ...auth.Scope) *psHarness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	dbPath := filepath.Join(dir, "heyarr.db")
	testdb.WriteMigrated(t, dbPath)
	db, err := sqlite.Open(ctx, sqlite.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	authStore, err := auth.NewStore(auth.StoreOptions{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := auth.NewVerifier(auth.VerifierOptions{Store: authStore})
	if err != nil {
		t.Fatal(err)
	}
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	psStore, err := psstore.New(psstore.Options{Writer: db.Writer(), Reader: db.Reader(), Events: eventLog})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := psapi.New(psapi.Options{Store: psStore, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	// The vault's byte path: ciphertext uploads into a real CAS, read back over
	// the shared blob-content route (ADR-0096). The pin is recorded nowhere —
	// there is no catalogue here, and nothing in these tests collects garbage.
	casStore, err := cas.OpenFS(filepath.Join(dir, "cas"))
	if err != nil {
		t.Fatal(err)
	}
	pins := &noPin{}
	vaultBlobs, err := vaultblob.New(vaultblob.Options{Store: casStore, Pinner: pins, SelfPeer: "peer-self"})
	if err != nil {
		t.Fatal(err)
	}
	blobContent, err := blobs.New(blobs.Options{Store: casStore, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.DataDir = dir
	cfg.HTTP.Auth.Enabled = true
	cfg.HTTP.Addr = "127.0.0.1:0"
	cfg.HTTP.UnixSocket = ""

	srv, err := httpapi.New(httpapi.Options{
		Config: cfg, Logger: slog.New(slog.DiscardHandler), DB: db, Verifier: verifier, Events: eventLog,
		Build:              buildinfo.Info{Version: "test", Commit: "abc", Date: "2026-08-01T00:00:00Z"},
		SchemaVersion:      4,
		KnownSchemaVersion: 4,
		Mount:              []httpapi.MountFunc{ps.Mount, vaultBlobs.Mount, blobContent.Mount},
	})
	if err != nil {
		t.Fatal(err)
	}
	controller := httptest.NewServer(srv.Handler())
	t.Cleanup(controller.Close)

	created, err := authStore.Create(ctx, "device", append([]auth.Scope{auth.ScopeRead, auth.ScopeWrite}, extra...), nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := apiclient.New(apiclient.Options{Addr: controller.URL, Token: created.Secret})
	if err != nil {
		t.Fatal(err)
	}

	deviceDir := filepath.Join(dir, "device")
	ds, err := device.NewStore(device.StoreOptions{Dir: deviceDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Generate("test-device", false); err != nil {
		t.Fatal(err)
	}
	if _, err := ds.LoadEncryptionKey(); err != nil {
		t.Fatal(err)
	}
	mgr := psclient.New()

	cfgPath := filepath.Join(dir, "cli.yaml")
	if err := os.WriteFile(cfgPath, []byte("data_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &psHarness{
		t: t, ctx: ctx, client: c, mgr: mgr, deviceDir: deviceDir,
		config: cfgPath, addr: controller.URL, token: created.Secret, pins: pins,
	}
}

// noPin is a vaultblob.Pinner that keeps no pins — there is no catalogue
// here, and nothing in these tests collects garbage — but remembers what it
// was asked to confirm, so a test can prove a write confirms its uploads.
type noPin struct {
	mu        sync.Mutex
	confirmed []string
}

func (*noPin) RecordVaultUpload(context.Context, string, int64, string, catalog.UploadPin, func(context.Context) error) error {
	return nil
}

// ConfirmUploadPins answers every blob as confirmed.
func (p *noPin) ConfirmUploadPins(_ context.Context, _ string, blobs []string, _ string, _ bool) ([]catalog.ConfirmResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]catalog.ConfirmResult, len(blobs))
	for i, b := range blobs {
		p.confirmed = append(p.confirmed, b)
		out[i] = catalog.ConfirmResult{BlobHash: b, Status: catalog.ConfirmConfirmed}
	}
	return out, nil
}

func (p *noPin) confirmedBlobs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.confirmed...)
}

// cli runs one `space`/`vault`-style command through the real cobra tree against
// the harness controller, as this harness device. The group's --device-dir is
// added after the group name; the client flags after the verb.
func (h *psHarness) cli(group, verb string, args ...string) (string, error) {
	h.t.Helper()
	full := append([]string{
		"--config", h.config, group, "--device-dir", h.deviceDir, verb,
		"--addr", h.addr, "--token", h.token,
	}, args...)
	out, stderr, err := run(h.t, h.ctx, full...)
	if err != nil {
		return out, fmt.Errorf("%w (stderr: %s)", err, stderr)
	}
	return out, nil
}

// createSpace mints a space wrapped for this device and registers it with the
// controller, returning its id. The manager is left open on the space.
func (h *psHarness) createSpace() string {
	h.t.Helper()
	priv, err := device.NewStore(device.StoreOptions{Dir: h.deviceDir})
	if err != nil {
		h.t.Fatal(err)
	}
	pk, err := priv.LoadEncryptionKey()
	if err != nil {
		h.t.Fatal(err)
	}
	recip, err := psclient.ParseRecipient(encryption.FormatPublicKey(pk.PublicKey().Bytes()))
	if err != nil {
		h.t.Fatal(err)
	}
	sp, wrapped, err := h.mgr.Create(spaces.KindPersonal, time.Now().UTC(), []psclient.Recipient{recip})
	if err != nil {
		h.t.Fatal(err)
	}
	req := apiclient.CreateSpaceRequest{ID: sp.ID, Kind: string(sp.Kind)}
	for _, w := range wrapped {
		req.WrappedKeys = append(req.WrappedKeys, apiclient.WrappedKeyInput{Recipient: w.Recipient, Wrapped: w.Wrapped})
	}
	if _, err := h.client.CreateSpace(h.ctx, req); err != nil {
		h.t.Fatal(err)
	}
	return sp.ID
}

// pushChanges encrypts a batch of CRDT changes under the space key and pushes
// each as ciphertext, chaining the causal parents — the ordinary device flow.
func pushChanges[T any](h *psHarness, spaceID string, changes []T) {
	h.t.Helper()
	var parents []string
	for _, ch := range changes {
		ec, err := statesync.EncodeChange(h.mgr, spaceID, parents, ch)
		if err != nil {
			h.t.Fatal(err)
		}
		id, err := h.client.PutChange(h.ctx, ec)
		if err != nil {
			h.t.Fatal(err)
		}
		parents = []string{id}
	}
}

// assertNoPlaintextAtRest fetches the controller's stored ciphertext for a space
// and asserts none of the secret plaintext strings appear in it — the §72 claim
// applied to each new CRDT type's own space.
func (h *psHarness) assertNoPlaintextAtRest(spaceID string, secrets ...string) {
	h.t.Helper()
	changes, err := h.client.Changes(h.ctx, spaceID)
	if err != nil {
		h.t.Fatal(err)
	}
	if len(changes) == 0 {
		h.t.Fatalf("space %s holds no changes at rest — the at-rest check would be vacuous", spaceID)
	}
	for _, ec := range changes {
		for _, secret := range secrets {
			if bytes.Contains(ec.Ciphertext, []byte(secret)) {
				h.t.Errorf("controller ciphertext for %s contains plaintext %q (Invariant 6, §72 VIOLATED)", spaceID, secret)
			}
		}
	}
}

func (h *psHarness) reader() SpaceReader {
	cust, err := custody.Select(custody.Options{DeviceDir: h.deviceDir})
	if err != nil {
		h.t.Fatalf("selecting software custody: %v", err)
	}
	return NewSpaceReader(h.ctx, h.client, cust)
}

// TestPersonalMCPReaderStarredIsDecryptedOnDevice: a genuinely-encrypted starred
// set is read back decrypted, in recency order, and the controller never held
// the plaintext item ids.
func TestPersonalMCPReaderStarredIsDecryptedOnDevice(t *testing.T) {
	h := newPSHarness(t)
	spaceID := h.createSpace()

	s := crdt.NewStarSet()
	var changes []crdt.StarChange
	for _, item := range []string{"tr:SECRET-alpha", "tr:SECRET-bravo"} {
		changes = append(changes, s.Star(item))
	}
	pushChanges(h, spaceID, changes)

	got, err := h.reader().Starred(spaceID)
	if err != nil {
		t.Fatal(err)
	}
	// Most-recently-starred first: bravo was starred after alpha.
	want := []string{"tr:SECRET-bravo", "tr:SECRET-alpha"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("Starred = %v, want %v", got, want)
	}
	h.assertNoPlaintextAtRest(spaceID, "tr:SECRET-alpha", "tr:SECRET-bravo")
}

// TestPersonalMCPReaderHistoryIsDecryptedOnDevice: a genuinely-encrypted play
// history is read back decrypted into recent/frequent/now-playing, and the
// controller never held the plaintext item ids.
func TestPersonalMCPReaderHistoryIsDecryptedOnDevice(t *testing.T) {
	h := newPSHarness(t)
	spaceID := h.createSpace()

	log := crdt.NewPlayLog()
	var changes []crdt.PlayChange
	// alpha played twice, bravo once, bravo most recent.
	for _, item := range []string{"tr:SECRET-alpha", "tr:SECRET-alpha", "tr:SECRET-bravo"} {
		changes = append(changes, log.Record(item))
	}
	pushChanges(h, spaceID, changes)

	hist, err := h.reader().PlayLog(spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if now, _ := hist.NowPlaying(); now != "tr:SECRET-bravo" {
		t.Errorf("NowPlaying = %q, want tr:SECRET-bravo", now)
	}
	if recent := hist.Recent(); len(recent) == 0 || recent[0].ID != "tr:SECRET-bravo" {
		t.Errorf("Recent = %+v, want tr:SECRET-bravo first", recent)
	}
	if frequent := hist.Frequent(); len(frequent) == 0 || frequent[0].ID != "tr:SECRET-alpha" || frequent[0].Count != 2 {
		t.Errorf("Frequent = %+v, want tr:SECRET-alpha count 2 first", frequent)
	}
	h.assertNoPlaintextAtRest(spaceID, "tr:SECRET-alpha", "tr:SECRET-bravo")
}

// TestPersonalMCPReaderReadingPositionIsDecryptedOnDevice: a genuinely-encrypted
// reading position is read back decrypted, latest write wins, and the controller
// never held the plaintext locator or publication id.
func TestPersonalMCPReaderReadingPositionIsDecryptedOnDevice(t *testing.T) {
	h := newPSHarness(t)
	spaceID := h.createSpace()

	pos := crdt.NewReadingPositions()
	var changes []crdt.PositionChange
	changes = append(changes, pos.Set("pub:SECRET-dune", "epubcfi(/6/2)"))
	changes = append(changes, pos.Set("pub:SECRET-dune", "epubcfi(/6/SECRET-14)"))
	pushChanges(h, spaceID, changes)

	positions, err := h.reader().ReadingPositions(spaceID)
	if err != nil {
		t.Fatal(err)
	}
	got := positions.All()
	if len(got) != 1 || got[0].PubID != "pub:SECRET-dune" || got[0].Position != "epubcfi(/6/SECRET-14)" {
		t.Errorf("ReadingPositions = %+v, want the latest position for pub:SECRET-dune", got)
	}
	h.assertNoPlaintextAtRest(spaceID, "pub:SECRET-dune", "SECRET-14")
}
