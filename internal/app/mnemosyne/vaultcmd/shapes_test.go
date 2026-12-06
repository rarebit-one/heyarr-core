package vaultcmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/testutil"
)

// jsonKeys is the sorted top-level keys of a JSON object.
func jsonKeys(t *testing.T, out string) []string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, out)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// TestVaultOutputShapes pins what `mnemosyne vault` prints, the contract a
// script or an executor's runner reads. `ls` is deterministic, so it is a
// golden file, as JSON and as the human table; `push` and `put-ref` name
// blobs and changes whose ids differ on every run (the frames are sealed under
// fresh nonces), so their keys are pinned instead.
func TestVaultOutputShapes(t *testing.T) {
	h := newHarness(t)
	spaceID := h.CreateSpace()

	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("twelve bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := h.cli("vault", "push", "--space", spaceID, "--path", "docs/a.txt", f, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonKeys(t, out), []string{"change_id", "content_blob", "manifest_blob", "path", "size", "space_id"}; !slices.Equal(got, want) {
		t.Errorf("vault push --json keys = %v, want %v", got, want)
	}

	objFile := filepath.Join(t.TempDir(), "obj.json")
	if err := os.WriteFile(objFile, []byte(`{"v":1,"type":"answer"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = h.cli("vault", "put-ref", "--space", spaceID, objFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonKeys(t, out), []string{"change_id", "manifest_blob", "object_id", "path", "ref", "size", "space_id"}; !slices.Equal(got, want) {
		t.Errorf("vault put-ref keys = %v, want %v", got, want)
	}
	var put vaultPutRefView
	if err := json.Unmarshal([]byte(out), &put); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(put.Ref, "hv1:"+spaceID+"/") {
		t.Errorf("put-ref ref = %q, want an object ref in space %s", put.Ref, spaceID)
	}

	// The object put-ref wrote reads back by its ref.
	got, err := h.cli("vault", "get-ref", put.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if got != `{"v":1,"type":"answer"}` {
		t.Errorf("get-ref = %q, want the object put-ref sealed", got)
	}

	// ls: the object id is random, so it is normalised to a placeholder of the
	// same length, which keeps the table's columns where they were.
	normalise := func(s string) string {
		return strings.ReplaceAll(s, put.ObjectID, "00000000-0000-4000-8000-000000000000")
	}
	out, err = h.cli("vault", "ls", spaceID, "--json")
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "testdata/vault_ls.json", []byte(normalise(out)))
	out, err = h.cli("vault", "ls", spaceID)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "testdata/vault_ls.txt", []byte(normalise(out)))
}
