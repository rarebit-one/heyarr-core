package mediacmd

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil"
	"github.com/rarebit-one/heyarr-core/internal/testutil/storefixture"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// purgeFixture is the store fixture (internal/testutil/storefixture) with the
// legacy vault pins `vault purge` retires.
type purgeFixture struct{ *storefixture.Fixture }

func newPurgeFixture(t *testing.T) *purgeFixture {
	return &purgeFixture{storefixture.New(t)}
}

// The legacy vault rows are written by SQL, as a media node's database already
// holds them: nothing on the media profile writes a pin any more (#823), and
// the vault's writers are Mnemosyne's placement store (#958), which heyarr
// does not link.

// pinVault stores bytes as a legacy vault blob: its blobs row, this node's
// present replica and its placement pin, with no asset, the way a media node
// held vault data before the split (#823).
func (f *purgeFixture) pinVault(contents string) string {
	f.T.Helper()
	desc, err := f.Store.Put(f.T.Context(), strings.NewReader(contents))
	if err != nil {
		f.T.Fatal(err)
	}
	hash := desc.Hash.String()
	f.withLegacyRows(func(tx *sql.Tx, self, now string) error {
		if _, err := tx.Exec(`INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, ?, ?)`,
			hash, desc.Size, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, verified_at, updated_at)
			VALUES (?, ?, 'present', ?, ?, ?)`, hash, self, desc.Size, now, now); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO placement_pins (blob_hash, peer_id, created_at) VALUES (?, ?, ?)`,
			hash, self, now)
		return err
	})
	return hash
}

// pinUntracked stores bytes the way a pre-#659 vault upload left them: the
// bytes and this node's placement pin with no blobs row, aged past the grace
// window, so that only the pin keeps the untracked sweep off them.
func (f *purgeFixture) pinUntracked(contents string) string {
	f.T.Helper()
	desc, err := f.Store.Put(f.T.Context(), strings.NewReader(contents))
	if err != nil {
		f.T.Fatal(err)
	}
	hash := desc.Hash.String()
	f.withLegacyRows(func(tx *sql.Tx, self, now string) error {
		_, err := tx.Exec(`INSERT INTO placement_pins (blob_hash, peer_id, created_at) VALUES (?, ?, ?)`,
			hash, self, now)
		return err
	})
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(f.BlobFile(hash), old, old); err != nil {
		f.T.Fatal(err)
	}
	return hash
}

// takeFromSibling stores bytes as a placement a sibling handed this node before
// the split (ADR-0114): the sibling's peer row, the blob's row, this node's
// present replica and the taken placement, with no pin and no asset.
func (f *purgeFixture) takeFromSibling(contents string) string {
	f.T.Helper()
	desc, err := f.Store.Put(f.T.Context(), strings.NewReader(contents))
	if err != nil {
		f.T.Fatal(err)
	}
	hash := desc.Hash.String()
	f.withLegacyRows(func(tx *sql.Tx, self, now string) error {
		if _, err := tx.Exec(`INSERT INTO peers (id, name, site, mode, is_self, created_at, enrolled_at)
			VALUES (?, 'sibling', 'site-b', 'full', 0, ?, ?) ON CONFLICT (id) DO NOTHING`,
			legacySibling, now, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, ?, ?)`,
			hash, desc.Size, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, verified_at, updated_at)
			VALUES (?, ?, 'present', ?, ?, ?)`, hash, self, desc.Size, now, now); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO peer_placements (source_peer_id, blob_hash, size, received_at)
			VALUES (?, ?, ?, ?)`, legacySibling, hash, desc.Size, now)
		return err
	})
	return hash
}

// legacySibling is the peer a legacy taken placement came from.
const legacySibling = "01990000-0000-7000-8000-00000sibling"

// withLegacyRows opens the fixture's database and runs fn in one transaction
// with this node's peer id. seed writes a fresh template every time; this
// keeps whatever is there, so seed the library media first and pin the vault
// blobs after.
func (f *purgeFixture) withLegacyRows(fn func(tx *sql.Tx, self, now string) error) {
	f.T.Helper()
	dbPath := filepath.Join(f.Dir, "heyarr.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		testdb.WriteMigrated(f.T, dbPath)
	}
	db, err := sqlite.Open(f.T.Context(), sqlite.Options{Path: dbPath})
	if err != nil {
		f.T.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		f.T.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{DB: db, Events: eventLog, PeerName: "test", PeerSite: "test-site"})
	if err != nil {
		f.T.Fatal(err)
	}
	self, err := cat.SelfPeer(f.T.Context())
	if err != nil {
		f.T.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := db.InTx(f.T.Context(), func(tx *sql.Tx) error { return fn(tx, self, now) }); err != nil {
		f.T.Fatal(err)
	}
}

// hasBlob is whether the store still holds a file for hash, walking the store
// the way blobFile does rather than assuming its layout.
func (f *purgeFixture) hasBlob(hash string) bool {
	f.T.Helper()
	hex := hash[len("blake3:"):]
	found := false
	err := filepath.WalkDir(f.Store.Root(), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Name() == hex && strings.Contains(path, filepath.Join("blobs", "blake3")) {
			found = true
		}
		return nil
	})
	if err != nil {
		f.T.Fatal(err)
	}
	return found
}

// legacyRows counts the rows a purge retires and the releases it records, by
// cause.
func (f *purgeFixture) legacyRows(query string, args ...any) int {
	f.T.Helper()
	db, err := sqlite.Open(f.T.Context(), sqlite.Options{Path: filepath.Join(f.Dir, "heyarr.db")})
	if err != nil {
		f.T.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.Reader().QueryRowContext(f.T.Context(), query, args...).Scan(&n); err != nil {
		f.T.Fatal(err)
	}
	return n
}

func (f *purgeFixture) pinCount() int {
	f.T.Helper()
	db, err := sqlite.Open(f.T.Context(), sqlite.Options{Path: filepath.Join(f.Dir, "heyarr.db")})
	if err != nil {
		f.T.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.Reader().QueryRowContext(f.T.Context(), "SELECT count(*) FROM placement_pins").Scan(&n); err != nil {
		f.T.Fatal(err)
	}
	return n
}

// The whole operator path on a media node (#823): a purge without --yes
// changes nothing, a real one releases the legacy vault blob, and gc with
// --honour-releases then reclaims it after the window, while library media in
// the same store stays.
func TestVaultPurgeReleasesLegacyVaultForGC(t *testing.T) {
	f := newPurgeFixture(t)
	media := f.Seed("library media", true)
	vault := f.pinVault("legacy vault ciphertext")
	ctx := context.Background()

	out, _, err := run(t, ctx, "--config", f.ConfigPath, "vault", "purge")
	if err != nil {
		t.Fatalf("vault purge: %v\n%s", err, out)
	}
	if !strings.Contains(out, "dry run") || !strings.Contains(out, "would be released   1") {
		t.Fatalf("the dry run did not report the legacy pin:\n%s", out)
	}
	if n := f.pinCount(); n != 1 {
		t.Fatalf("the dry run changed the pins: %d left, want 1", n)
	}

	out, _, err = run(t, ctx, "--config", f.ConfigPath, "vault", "purge", "--yes")
	if err != nil {
		t.Fatalf("vault purge --yes: %v\n%s", err, out)
	}
	if !strings.Contains(out, "released            1") || !strings.Contains(out, "heyarr gc --honour-releases --apply") {
		t.Fatalf("the purge did not report the release and the next steps:\n%s", out)
	}
	if n := f.pinCount(); n != 0 {
		t.Fatalf("pins left after the purge: %d", n)
	}

	// A second run is a no-op.
	out, _, err = run(t, ctx, "--config", f.ConfigPath, "vault", "purge", "--yes")
	if err != nil || !strings.Contains(out, "nothing to purge") {
		t.Fatalf("a second purge was not a no-op (%v):\n%s", err, out)
	}

	// gc: the first applying sweep starts the window, the next reclaims.
	if _, _, err := run(t, ctx, "--config", f.ConfigPath, "gc", "--honour-releases", "--apply"); err != nil {
		t.Fatal(err)
	}
	out, _, err = run(t, ctx, "--config", f.ConfigPath, "gc", "--honour-releases", "--apply", "--grace", "1ns")
	if err != nil {
		t.Fatalf("gc: %v\n%s", err, out)
	}
	if f.hasBlob(vault) {
		t.Fatalf("the released legacy vault blob is still in the store:\n%s", out)
	}
	if !strings.Contains(out, "reclaimed           1") {
		t.Fatalf("gc did not report reclaiming the released blob:\n%s", out)
	}
	if !f.hasBlob(media) {
		t.Fatalf("library media was reclaimed:\n%s", out)
	}
}

// A pre-#659 vault upload has bytes and a pin but no blobs row (#823). The
// purge adopts the bytes before it releases them, so the first gc after it only
// starts the grace window; without the adoption that sweep would judge the bytes
// as untracked by their age and unlink them at once.
func TestVaultPurgeAdoptsPreRowBytesSoGCWaitsOutTheWindow(t *testing.T) {
	f := newPurgeFixture(t)
	media := f.Seed("library media", true)
	vault := f.pinUntracked("pre-659 vault ciphertext")
	ctx := context.Background()

	out, _, err := run(t, ctx, "--config", f.ConfigPath, "vault", "purge", "--yes")
	if err != nil {
		t.Fatalf("vault purge --yes: %v\n%s", err, out)
	}
	if !strings.Contains(out, "adopted             1") || !strings.Contains(out, "released            1") {
		t.Fatalf("the purge did not adopt and release the untracked bytes:\n%s", out)
	}

	out, _, err = run(t, ctx, "--config", f.ConfigPath, "gc", "--honour-releases", "--apply")
	if err != nil {
		t.Fatalf("gc: %v\n%s", err, out)
	}
	if !f.hasBlob(vault) {
		t.Fatalf("the first gc after the purge unlinked the adopted bytes before the window:\n%s", out)
	}

	out, _, err = run(t, ctx, "--config", f.ConfigPath, "gc", "--honour-releases", "--apply", "--grace", "1ns")
	if err != nil {
		t.Fatalf("gc: %v\n%s", err, out)
	}
	if f.hasBlob(vault) {
		t.Fatalf("the released bytes are still in the store after the window:\n%s", out)
	}
	if !f.hasBlob(media) {
		t.Fatalf("library media was reclaimed:\n%s", out)
	}
}

// The --json shapes of a dry run and a real run are a contract (#823).
func TestVaultPurgeJSON(t *testing.T) {
	f := newPurgeFixture(t)
	f.Seed("library media", true)
	f.pinVault("legacy vault ciphertext")
	f.pinUntracked("pre-659 vault ciphertext")
	ctx := context.Background()

	out, _, err := run(t, ctx, "--config", f.ConfigPath, "vault", "purge", "--json")
	if err != nil {
		t.Fatalf("vault purge --json: %v\n%s", err, out)
	}
	testutil.Golden(t, "testdata/vault_purge.json", []byte(out))

	out, _, err = run(t, ctx, "--config", f.ConfigPath, "vault", "purge", "--yes", "--json")
	if err != nil {
		t.Fatalf("vault purge --yes --json: %v\n%s", err, out)
	}
	testutil.Golden(t, "testdata/vault_purge_applied.json", []byte(out))
}

// A media node that took placements from a sibling before the split still
// purges them (#823, #958): heyarr's purge retires every taken placement and
// releases each blob nothing else wants, cause withdrawn, in the transaction
// that removed it, while a pin and library media are handled as before. The
// placement store that writes these rows on the personal profile is not in
// heyarr's link graph; this path is the catalog's and stays heyarr's.
func TestVaultPurgeRetiresLegacyTakenPlacements(t *testing.T) {
	f := newPurgeFixture(t)
	media := f.Seed("library media", true)
	taken := f.takeFromSibling("ciphertext a sibling placed here")
	pinned := f.pinVault("legacy vault ciphertext")
	ctx := context.Background()

	out, _, err := run(t, ctx, "--config", f.ConfigPath, "vault", "purge", "--yes")
	if err != nil {
		t.Fatalf("vault purge --yes: %v\n%s", err, out)
	}
	if !strings.Contains(out, "placements retired  1") || !strings.Contains(out, "released            2") {
		t.Fatalf("the purge did not retire the taken placement and release both blobs:\n%s", out)
	}
	if n := f.legacyRows(`SELECT count(*) FROM peer_placements`); n != 0 {
		t.Fatalf("%d taken placements left after the purge", n)
	}
	for blob, cause := range map[string]string{taken: "withdrawn", pinned: "unpinned"} {
		if n := f.legacyRows(`SELECT count(*) FROM blob_releases WHERE blob_hash = ? AND cause = ?`, blob, cause); n != 1 {
			t.Errorf("%s: %d releases with cause %s, want 1", blob, n, cause)
		}
	}
	if n := f.legacyRows(`SELECT count(*) FROM blob_releases WHERE blob_hash = ?`, media); n != 0 {
		t.Error("library media was released")
	}
	if n := f.legacyRows(`SELECT count(*) FROM events WHERE type = 'sync.placements_exchanged' AND subject_id = ?`, legacySibling); n != 1 {
		t.Errorf("%d sync.placements_exchanged events for the sibling, want 1", n)
	}
}

func TestVaultPurgeRefusesThePersonalProfile(t *testing.T) {
	f := newPurgeFixture(t)
	body, err := os.ReadFile(f.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.ConfigPath, append(body, []byte("profile: personal\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	f.pinVault("a device's live vault blob")

	_, _, err = run(t, context.Background(), "--config", f.ConfigPath, "vault", "purge", "--yes")
	if err == nil || !strings.Contains(err.Error(), "personal profile") {
		t.Fatalf("vault purge on the personal profile = %v, want a refusal", err)
	}
	if n := f.pinCount(); n != 1 {
		t.Fatalf("the refused purge changed the pins: %d left, want 1", n)
	}
}
