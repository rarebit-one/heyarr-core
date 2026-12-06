package cli

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/auth"
	psclient "github.com/rarebit-one/heyarr-core/internal/personalstate/client"
)

// TestRekeyRacingRotationsConflict: two devices open at the same epoch and both
// rotate. The first lands; the second is refused by the controller's
// compare-and-swap and reports a conflict to retry, and the space is left as
// the first rotation made it.
func TestRekeyRacingRotationsConflict(t *testing.T) {
	h := newPSHarness(t, auth.ScopeAdmin)
	spaceID := h.createSpace()
	other := h.addSecondRecipient(spaceID)

	first, err := openSpace(h.ctx, h.client, h.custody(), spaceID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := openSpace(h.ctx, h.client, h.custody(), spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rekeyOpenSpace(h.ctx, h.client, first, spaceID, nil); err != nil {
		t.Fatalf("first rotation: %v", err)
	}
	_, err = rekeyOpenSpace(h.ctx, h.client, second, spaceID, []string{other})
	if !errors.Is(err, errKeyEpochConflict) {
		t.Fatalf("second rotation = %v, want errKeyEpochConflict", err)
	}
	keys, err := h.client.SpaceKeys(h.ctx, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if keys.KeyEpoch != 1 || !wrappedFor(keys.WrappedKeys, other) {
		t.Fatalf("after the race = epoch %d, other kept %v; want the first rotation's state", keys.KeyEpoch, wrappedFor(keys.WrappedKeys, other))
	}
	// Re-opening and rotating again is the documented retry, and it lands.
	if _, err := h.rekey(spaceID, other); err != nil {
		t.Fatalf("the retry: %v", err)
	}
}

// TestRekeyRefusesARecipientAddedMidRotation (#703): a device reads the
// recipients and builds its rotation; before it lands, another client adds a
// recipient through the re-wrap path, which does not move the epoch. The epoch
// compare-and-swap alone would let the rotation land and drop the newcomer's
// wrap as stale, locking the new device out without a word. The controller
// compares the recipient set too: the rotation is refused, the newcomer keeps
// its copy, and running the rotation again re-wraps it.
func TestRekeyRefusesARecipientAddedMidRotation(t *testing.T) {
	h := newPSHarness(t, auth.ScopeAdmin)
	spaceID := h.createSpace()
	revoked := h.addSecondRecipient(spaceID)

	mgr, err := openSpace(h.ctx, h.client, h.custody(), spaceID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := prepareRekey(h.ctx, h.client, mgr, spaceID, []string{revoked})
	if err != nil {
		t.Fatal(err)
	}
	added := h.addSecondRecipient(spaceID) // another client, between the read and the rotation

	_, err = pending.commit(h.ctx, h.client)
	if !errors.Is(err, errRecipientsChanged) || !strings.Contains(err.Error(), "run the rotation again") {
		t.Fatalf("rotation after a concurrent add = %v, want errRecipientsChanged", err)
	}
	keys, err := h.client.SpaceKeys(h.ctx, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if keys.KeyEpoch != 0 || !wrappedFor(keys.WrappedKeys, added) || !wrappedFor(keys.WrappedKeys, revoked) {
		t.Fatalf("after the refusal = epoch %d, wraps %+v; want epoch 0 with the added and the revoked copies intact", keys.KeyEpoch, keys.WrappedKeys)
	}

	view, err := h.rekey(spaceID, revoked)
	if err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if view.KeyEpoch != 1 || !slices.Contains(view.Remaining, added) {
		t.Fatalf("retry view = %+v, want epoch 1 keeping the added recipient", view)
	}
	keys, err = h.client.SpaceKeys(h.ctx, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if !wrappedFor(keys.WrappedKeys, added) || wrappedFor(keys.WrappedKeys, revoked) {
		t.Fatalf("after the retry = %+v, want the added recipient re-wrapped and the revoked gone", keys.WrappedKeys)
	}
}

// TestRekeyRefusesARecipientRemovedMidRotation (#703): the mirror case. A
// device builds a rotation that keeps a recipient; before it lands, another
// client removes that recipient. Landing it would hand the removed recipient
// the new key and reverse the revocation, so it is refused and the removed
// recipient gets nothing.
func TestRekeyRefusesARecipientRemovedMidRotation(t *testing.T) {
	h := newPSHarness(t, auth.ScopeAdmin)
	spaceID := h.createSpace()
	removed := h.addSecondRecipient(spaceID)

	mgr, err := openSpace(h.ctx, h.client, h.custody(), spaceID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := prepareRekey(h.ctx, h.client, mgr, spaceID, nil) // keeps everyone
	if err != nil {
		t.Fatal(err)
	}
	if err := h.client.RevokeKey(h.ctx, spaceID, removed); err != nil { // another client
		t.Fatal(err)
	}

	if _, err := pending.commit(h.ctx, h.client); !errors.Is(err, errRecipientsChanged) {
		t.Fatalf("rotation after a concurrent removal = %v, want errRecipientsChanged", err)
	}
	keys, err := h.client.SpaceKeys(h.ctx, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if keys.KeyEpoch != 0 || wrappedFor(keys.WrappedKeys, removed) {
		t.Fatalf("after the refusal = epoch %d, wraps %+v; want epoch 0 and the removed recipient still without a copy", keys.KeyEpoch, keys.WrappedKeys)
	}

	if _, err := h.rekey(spaceID); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	keys, err = h.client.SpaceKeys(h.ctx, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if keys.KeyEpoch != 1 || wrappedFor(keys.WrappedKeys, removed) || len(keys.WrappedKeys) != 1 {
		t.Fatalf("after the retry = epoch %d, wraps %+v; want epoch 1 with only this device", keys.KeyEpoch, keys.WrappedKeys)
	}
}

// TestOpenSpaceRefusesAnIncompleteHistory: a space rotated twice, opened with
// one of its two history rows missing, is refused rather than opened with the
// content before the gap silently unreadable (ADR-0103).
func TestOpenSpaceRefusesAnIncompleteHistory(t *testing.T) {
	h := newPSHarness(t, auth.ScopeAdmin)
	spaceID := h.createSpace()
	other := h.addSecondRecipient(spaceID)
	if _, err := h.rekey(spaceID, other); err != nil {
		t.Fatal(err)
	}
	if _, err := h.rekey(spaceID, h.addSecondRecipient(spaceID)); err != nil {
		t.Fatal(err)
	}
	keys, err := h.client.SpaceKeys(h.ctx, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	history, err := h.client.KeyHistory(h.ctx, spaceID)
	if err != nil || len(history) != 2 {
		t.Fatalf("history = %d rows (%v), want 2", len(history), err)
	}
	m := psclient.New()
	partial := []psclient.HistoryEntry{{Epoch: history[1].Epoch, SealedPrev: history[1].SealedPrev}}
	err = m.OpenWithHistory(spaceID, keys.WrappedKeys[0].Wrapped, keys.KeyEpoch, partial, h.custody())
	if !errors.Is(err, psclient.ErrIncompleteHistory) {
		t.Fatalf("open with a missing row = %v, want ErrIncompleteHistory", err)
	}
}
