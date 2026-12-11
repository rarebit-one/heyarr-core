// Package psharness is a running controller with the encrypted personal-state
// API and the vault byte path, a real software device, and an authenticated
// client: the fixture the shared CLI's space tests (internal/cli) and
// Mnemosyne's vault command tests (internal/app/mnemosyne/vaultcmd) both drive
// (#957). Nothing on the invariant-critical path is faked: changes are
// encrypted on the device, the controller stores ciphertext in a real
// database, and vault bytes go into a real CAS.
//
// Only tests import it.
package psharness

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/device"
	"github.com/rarebit-one/void-which-binds-go/encryption"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	psapi "github.com/rarebit-one/heyarr-core/internal/api/personalstate"
	"github.com/rarebit-one/heyarr-core/internal/api/vaultblob"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
	psclient "github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/custody"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaceopen"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaces"
	psstore "github.com/rarebit-one/heyarr-core/internal/personalstate/store"
)

// Harness is a running controller and the device a test acts as.
type Harness struct {
	T      *testing.T
	Ctx    context.Context
	Client *apiclient.Client
	// Mgr holds the keys of every space CreateSpace made, at the epoch it
	// made them.
	Mgr       *psclient.Manager
	DeviceDir string
	// Config, Addr and Token let a test drive the real cobra commands against
	// the same controller.
	Config, Addr, Token string
	// Pins is what the vault upload route recorded and was asked to confirm.
	Pins *Pins
	// Spaces is the controller's personal-state store, for a test that
	// arranges a space the device API could not (one wrapped for someone
	// else).
	Spaces *psstore.Store
}

// New starts a controller. Its device token carries read and write; pass
// extra scopes (admin, which the rotate route requires) when a test needs
// them.
func New(t *testing.T, extra ...auth.Scope) *Harness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	// The personal-state plane is Mnemosyne's, and its database is on
	// Mnemosyne's own fabric and personal chains (#975), so the harness builds
	// that schema: what a Mnemosyne command run against it expects.
	dbPath := filepath.Join(dir, "heyarr.db")
	db, err := sqlite.Open(ctx, sqlite.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := (schemaset.Split{}).Prepare(ctx, db); err != nil {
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
	pins := &Pins{}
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

	// The database is named rather than derived, so a host-administration
	// command (`space export-recovery`) opens it under either binary's root:
	// the mnemosyne root would derive mnemosyne.db.
	cfgPath := filepath.Join(dir, "cli.yaml")
	body := "data_dir: " + dir + "\ndatabase:\n  path: " + dbPath + "\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Harness{
		T: t, Ctx: ctx, Client: c, Mgr: psclient.New(), DeviceDir: deviceDir,
		Config: cfgPath, Addr: controller.URL, Token: created.Secret, Pins: pins, Spaces: psStore,
	}
}

// Pins is a vaultblob.Pinner that keeps no pins — there is no catalogue
// here, and nothing in these tests collects garbage — but remembers what it
// was asked to confirm, so a test can prove a write confirms its uploads.
type Pins struct {
	mu        sync.Mutex
	confirmed []string
}

// RecordVaultUpload records nothing.
func (*Pins) RecordVaultUpload(context.Context, string, int64, string, placementstore.UploadPin, func(context.Context) error) error {
	return nil
}

// ConfirmUploadPins answers every blob as confirmed.
func (p *Pins) ConfirmUploadPins(_ context.Context, _ string, blobs []string, _ string, _ bool) ([]placementstore.ConfirmResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]placementstore.ConfirmResult, len(blobs))
	for i, b := range blobs {
		p.confirmed = append(p.confirmed, b)
		out[i] = placementstore.ConfirmResult{BlobHash: b, Status: placementstore.ConfirmConfirmed}
	}
	return out, nil
}

// Confirmed is every blob confirmed so far, in order.
func (p *Pins) Confirmed() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.confirmed...)
}

// CLIArgs is the command line for one `space`/`vault`-style command against
// this controller, as the device in DeviceDir: the group's --device-dir after
// the group name, the client flags after the verb.
func (h *Harness) CLIArgs(group, verb string, args ...string) []string {
	return append([]string{
		"--config", h.Config, group, "--device-dir", h.DeviceDir, verb,
		"--addr", h.Addr, "--token", h.Token,
	}, args...)
}

// CreateSpace mints a personal space wrapped for this device and registers it
// with the controller, returning its id. Mgr is left open on the space.
func (h *Harness) CreateSpace() string {
	h.T.Helper()
	priv, err := device.NewStore(device.StoreOptions{Dir: h.DeviceDir})
	if err != nil {
		h.T.Fatal(err)
	}
	pk, err := priv.LoadEncryptionKey()
	if err != nil {
		h.T.Fatal(err)
	}
	recip, err := psclient.ParseRecipient(encryption.FormatPublicKey(pk.PublicKey().Bytes()))
	if err != nil {
		h.T.Fatal(err)
	}
	sp, wrapped, err := h.Mgr.Create(spaces.KindPersonal, time.Now().UTC(), []psclient.Recipient{recip})
	if err != nil {
		h.T.Fatal(err)
	}
	req := apiclient.CreateSpaceRequest{ID: sp.ID, Kind: string(sp.Kind)}
	for _, w := range wrapped {
		req.WrappedKeys = append(req.WrappedKeys, apiclient.WrappedKeyInput{Recipient: w.Recipient, Wrapped: w.Wrapped})
	}
	if _, err := h.Client.CreateSpace(h.Ctx, req); err != nil {
		h.T.Fatal(err)
	}
	return sp.ID
}

// Custody is the custody backend of the device in DeviceDir.
func (h *Harness) Custody() psclient.Custody {
	h.T.Helper()
	cust, err := custody.Select(custody.Options{DeviceDir: h.DeviceDir})
	if err != nil {
		h.T.Fatal(err)
	}
	return cust
}

// AddSecondRecipient wraps the space's CURRENT key, at its current epoch, for
// a fresh X25519 key too (ADR-0103), so a rotation has someone to revoke while
// this device remains. It returns the recipient id to revoke.
func (h *Harness) AddSecondRecipient(spaceID string) string {
	h.T.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		h.T.Fatal(err)
	}
	id := encryption.FormatPublicKey(priv.PublicKey().Bytes())
	h.AddRecipient(spaceID, id)
	return id
}

// AddRecipient wraps the space's CURRENT key, at its current epoch, for the
// recipient id — the recipient-add path of ADR-0103.
func (h *Harness) AddRecipient(spaceID, id string) {
	h.T.Helper()
	recip, err := psclient.ParseRecipient(id)
	if err != nil {
		h.T.Fatal(err)
	}
	mgr, found, err := spaceopen.Open(h.Ctx, h.Client, h.Custody(), spaceID)
	if err != nil {
		h.T.Fatal(err)
	}
	if !found {
		h.T.Fatalf("this device cannot read space %s", spaceID)
	}
	key, _ := mgr.SpaceKey(spaceID)
	epoch, _ := mgr.Epoch(spaceID)
	wrapped, err := encryption.Seal(key, recip.Key)
	if err != nil {
		h.T.Fatal(err)
	}
	if err := h.Client.RewrapKeys(h.Ctx, spaceID, []apiclient.WrappedKeyInput{{Recipient: recip.ID, Wrapped: wrapped, Epoch: epoch}}); err != nil {
		h.T.Fatal(err)
	}
}
