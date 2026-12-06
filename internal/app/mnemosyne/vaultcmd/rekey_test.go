package vaultcmd

// The vault over a re-keyed space (ADR-0103), through the real commands:
// moved here from internal/cli's space_rekey_test.go with the vault client
// (#957). The rotation tests that need no vault client stay there.

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/rarebit-one/void-which-binds-go/hashing"
	"github.com/rarebit-one/void-which-binds-go/recovery"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spacerecover"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultframe"
)

// wrappedFor reports whether keys hold a copy for recipient.
func wrappedFor(keys []apiclient.WrappedKey, recipient string) bool {
	for _, k := range keys {
		if k.Recipient == recipient {
			return true
		}
	}
	return false
}

// TestRekeyVaultSpaceKeepsEveryFile is #698 fixed (ADR-0103): re-keying a VAULT
// space revokes a recipient without losing a byte. A file pushed before the
// rotation (sealed under epoch 0) and one pushed after (epoch 1) both pull back
// byte-identical through the real commands, the drive still lists both because
// nothing was compacted, the revoked recipient's copy is gone, and the space is
// at epoch 1.
func TestRekeyVaultSpaceKeepsEveryFile(t *testing.T) {
	h := newHarness(t)
	spaceID := h.CreateSpace()
	other := h.AddSecondRecipient(spaceID)

	fileA := bytes.Repeat([]byte("before the rotation\n"), 9000) // several frames
	fileB := []byte("after the rotation")
	h.vaultPushFile(spaceID, "docs/a.txt", fileA)

	view, err := h.rekey(spaceID, other)
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	if view.KeyEpoch != 1 || len(view.Revoked) != 1 || view.Revoked[0] != other || len(view.Remaining) != 1 {
		t.Fatalf("rekey view = %+v", view)
	}

	h.vaultPushFile(spaceID, "docs/b.txt", fileB)

	if got := h.vaultPull(spaceID, "docs/a.txt"); !bytes.Equal(got, fileA) {
		t.Fatalf("the pre-rotation file pulled back as %d bytes, want %d identical", len(got), len(fileA))
	}
	if got := h.vaultPull(spaceID, "docs/b.txt"); !bytes.Equal(got, fileB) {
		t.Fatalf("the post-rotation file pulled back as %q", got)
	}
	if got := h.vaultLs(spaceID); len(got) != 2 || got[0] != "docs/a.txt" || got[1] != "docs/b.txt" {
		t.Fatalf("vault ls = %v, want both files", got)
	}

	keys, err := h.Client.SpaceKeys(h.Ctx, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if keys.KeyEpoch != 1 {
		t.Fatalf("server key_epoch = %d, want 1", keys.KeyEpoch)
	}
	if wrappedFor(keys.WrappedKeys, other) || len(keys.WrappedKeys) != 1 || keys.WrappedKeys[0].Epoch != 1 {
		t.Fatalf("wraps after rekey = %+v, want only this device's, at epoch 1", keys.WrappedKeys)
	}
	if changes, err := h.Client.Changes(h.Ctx, spaceID); err != nil || len(changes) != 2 {
		t.Fatalf("changes = %d (%v), want both drive writes (nothing compacted)", len(changes), err)
	}
	if _, ok, err := h.Client.Snapshot(h.Ctx, spaceID); err != nil || ok {
		t.Fatalf("a re-key pushed a snapshot (%v, %v)", ok, err)
	}
}

// TestRekeyKeepsARacingWritersChange is the second hole #700's review found: a
// device that opened the space before a rotation still holds the old key and
// can seal a change — and a vault file — under it after the rotation landed. A
// fresh reader at the new epoch must still read both, through the history.
func TestRekeyKeepsARacingWritersChange(t *testing.T) {
	h := newHarness(t)
	spaceID := h.CreateSpace()
	other := h.AddSecondRecipient(spaceID)

	writer, err := cli.OpenSpace(h.Ctx, h.Client, h.Custody(), spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := writer.Epoch(spaceID); e != 0 {
		t.Fatalf("writer opened at epoch %d", e)
	}

	if _, err := h.rekey(spaceID, other); err != nil {
		t.Fatal(err)
	}

	// The stale writer seals a file and the drive change recording it under
	// the epoch-0 key, exactly as `vault push` would have a moment earlier.
	old, _ := writer.SpaceKey(spaceID)
	plain := []byte("written by a device still at epoch 0")
	var content bytes.Buffer
	m, err := vaultframe.Seal(old, bytes.NewReader(plain), &content)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Client.PutVaultBlob(h.Ctx, m.Content, bytes.NewReader(content.Bytes())); err != nil {
		t.Fatal(err)
	}
	sealed, err := vaultframe.SealManifest(old, m)
	if err != nil {
		t.Fatal(err)
	}
	mh := hashing.New()
	_, _ = mh.Write(sealed)
	manifestID := mh.Sum().String()
	if err := h.Client.PutVaultBlob(h.Ctx, manifestID, bytes.NewReader(sealed)); err != nil {
		t.Fatal(err)
	}
	drive, changes, err := loadDrive(h.Ctx, h.Client, writer, spaceID)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := drive.Put("late.txt", manifestID, m.PlaintextSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := statesync.EncodeChange(writer, spaceID, protocol.Heads(changes), ch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Client.PutChange(h.Ctx, ec); err != nil {
		t.Fatal(err)
	}

	// A fresh reader opens at epoch 1 and reads the stale writer's file.
	reader, err := cli.OpenSpace(h.Ctx, h.Client, h.Custody(), spaceID)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := reader.Epoch(spaceID); e != 1 {
		t.Fatalf("reader opened at epoch %d, want 1", e)
	}
	if got := h.vaultPull(spaceID, "late.txt"); !bytes.Equal(got, plain) {
		t.Fatalf("the racing writer's file pulled back as %q", got)
	}
}

// TestRekeyedVaultRecoversFromABlob: the whole recovery chain over a re-keyed
// vault (ADR-0022, ADR-0103). A vault wrapped for a recovery key is re-keyed
// (the recovery key re-wrapped at epoch 1), a recovery blob is exported, and a
// brand-new device recovers from the paper secret and the blob alone — and pulls
// both the file sealed before the rotation and the one after, byte-identical.
func TestRekeyedVaultRecoversFromABlob(t *testing.T) {
	h := newHarness(t)
	secret, err := recovery.GenerateSecret()
	if err != nil {
		t.Fatal(err)
	}
	recID, err := spacerecover.RecipientID(secret)
	if err != nil {
		t.Fatal(err)
	}
	spaceID := h.CreateSpace()
	h.AddRecipient(spaceID, recID)
	other := h.AddSecondRecipient(spaceID)

	fileA := bytes.Repeat([]byte("sealed at epoch 0\n"), 5000)
	fileB := []byte("sealed at epoch 1")
	h.vaultPushFile(spaceID, "a.bin", fileA)
	if view, err := h.rekey(spaceID, other); err != nil || view.KeyEpoch != 1 {
		t.Fatalf("rekey = %+v, %v", view, err)
	}
	h.vaultPushFile(spaceID, "b.bin", fileB)

	dir := t.TempDir()
	blob := filepath.Join(dir, "recovery.blob")
	if _, _, err := run(t, h.Ctx, "--config", h.Config, "space", "export-recovery", "--out", blob, "--recipient", recID); err != nil {
		t.Fatalf("export-recovery: %v", err)
	}
	secretFile := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte(secret.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(dir, "fresh-device")
	if _, _, err := run(t, h.Ctx, "device", "generate", "--device-dir", fresh, "--name", "fresh"); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := run(t, h.Ctx, "--config", h.Config, "space", "--device-dir", fresh, "recover",
		"--secret-file", secretFile, "--from-blob", blob, "--rewrap"); err != nil {
		t.Fatalf("recover --from-blob --rewrap: %v (%s)", err, stderr)
	}

	h.DeviceDir = fresh // read as the recovered device from here on
	if got := h.vaultPull(spaceID, "a.bin"); !bytes.Equal(got, fileA) {
		t.Fatalf("the recovered device pulled the pre-rotation file as %d bytes", len(got))
	}
	if got := h.vaultPull(spaceID, "b.bin"); !bytes.Equal(got, fileB) {
		t.Fatalf("the recovered device pulled the post-rotation file as %q", got)
	}
}
