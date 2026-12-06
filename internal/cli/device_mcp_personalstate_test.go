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
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/auth"
	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	psclient "github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/custody"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	"github.com/rarebit-one/heyarr-core/internal/testutil/psharness"
)

// psHarness is a running controller with the encrypted personal-state API, a
// real device, and an authenticated client — everything the read verbs need.
// It is the shared fixture (internal/testutil/psharness, which Mnemosyne's
// vault command tests drive too) under the names this package's tests use.
type psHarness struct {
	shared    *psharness.Harness
	t         *testing.T
	ctx       context.Context
	client    *apiclient.Client
	mgr       *psclient.Manager
	deviceDir string
	// config, addr and token let a test drive the real cobra commands (h.cli)
	// against the same controller.
	config, addr, token string
}

// newPSHarness's device token carries read and write; pass extra scopes (admin,
// which the rotate route requires) when a test needs them.
func newPSHarness(t *testing.T, extra ...auth.Scope) *psHarness {
	t.Helper()
	s := psharness.New(t, extra...)
	return &psHarness{
		shared: s, t: t, ctx: s.Ctx, client: s.Client, mgr: s.Mgr, deviceDir: s.DeviceDir,
		config: s.Config, addr: s.Addr, token: s.Token,
	}
}

// cli runs one `space`-style command through the real cobra tree against the
// harness controller, as this harness device.
func (h *psHarness) cli(group, verb string, args ...string) (string, error) {
	h.t.Helper()
	out, stderr, err := run(h.t, h.ctx, h.shared.CLIArgs(group, verb, args...)...)
	if err != nil {
		return out, fmt.Errorf("%w (stderr: %s)", err, stderr)
	}
	return out, nil
}

// createSpace mints a space wrapped for this device and registers it with the
// controller, returning its id. The manager is left open on the space.
func (h *psHarness) createSpace() string {
	h.t.Helper()
	return h.shared.CreateSpace()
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
