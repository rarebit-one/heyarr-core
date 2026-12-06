// Package storefixture is a configuration file with a migrated database and a
// content store behind it, so a host-administration command — fsck and gc
// (internal/cli), heyarr's vault purge (internal/app/heyarr/mediacmd, #955) —
// can be driven end to end rather than through a seam.
//
// Only tests import it.
package storefixture

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// Fixture is a config file plus a database and a store behind it, so
// the CLI can be driven end to end rather than through a seam.
type Fixture struct {
	T          *testing.T
	ConfigPath string
	Dir        string
	Store      *cas.FS
}

// New makes a fixture in a temporary directory.
func New(t *testing.T) *Fixture {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "heyarr.yaml")
	body := "data_dir: " + dir + "\npeer:\n  name: test\n  site: test-site\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := cas.OpenFS(filepath.Join(dir, "cas"))
	if err != nil {
		t.Fatal(err)
	}
	return &Fixture{T: t, ConfigPath: path, Dir: dir, Store: store}
}

// Seed puts bytes in the store and, when tracked, records the blob and an asset
// that references it. It goes through the real schema, so the reference count
// the collector reads is the one the database computes.
func (f *Fixture) Seed(contents string, tracked bool) string {
	f.T.Helper()
	desc, err := f.Store.Put(f.T.Context(), strings.NewReader(contents))
	if err != nil {
		f.T.Fatal(err)
	}
	if !tracked {
		return desc.Hash.String()
	}

	dbPath := filepath.Join(f.Dir, "heyarr.db")
	testdb.WriteMigrated(f.T, dbPath)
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
	if _, err := cat.SelfPeer(f.T.Context()); err != nil {
		f.T.Fatal(err)
	}

	const ts = "2026-08-20T00:00:00Z"
	exec := func(query string, args ...any) {
		f.T.Helper()
		if _, err := db.Writer().ExecContext(f.T.Context(), query, args...); err != nil {
			f.T.Fatalf("%s: %v", strings.SplitN(strings.TrimSpace(query), "\n", 2)[0], err)
		}
	}
	id := desc.Hash.Hex()[:8]
	exec(`INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, ?, ?)`, desc.Hash.String(), desc.Size, ts)
	exec(`INSERT INTO libraries (id, name, content_type, created_at) VALUES (?, ?, 'movie', ?)
		ON CONFLICT (name) DO NOTHING`, "lib-"+id, "movies-"+id, ts)
	exec(`INSERT INTO works (id, content_type, work_key, title, sort_title, created_at, updated_at)
		VALUES (?, 'movie', ?, 'Seeded', 'seeded', ?, ?)`, "work-"+id, "movie:seeded:"+id, ts, ts)
	exec(`INSERT INTO editions (id, work_id, edition_key, created_at) VALUES (?, ?, '', ?)`,
		"edition-"+id, "work-"+id, ts)
	exec(`INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash, source_path,
			role, filename, identification_source, created_at, updated_at)
		VALUES (?, ?, ?, 'managed', ?, ?, 'primary', 'seeded.mkv', 'seeded', ?, ?)`,
		"asset-"+id, "edition-"+id, "lib-"+id, desc.Hash.String(), "/seeded/"+id+".mkv", ts, ts)
	return desc.Hash.String()
}

// BlobFile is the path the store holds hash's bytes at, found by walking the
// store rather than assuming its layout.
func (f *Fixture) BlobFile(hash string) string {
	f.T.Helper()
	hex := hash[len("blake3:"):]
	var found string
	err := filepath.WalkDir(f.Store.Root(), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Name() == hex && strings.Contains(path, filepath.Join("blobs", "blake3")) {
			found = path
		}
		return nil
	})
	if err != nil {
		f.T.Fatal(err)
	}
	if found == "" {
		f.T.Fatalf("no file in the store for %s", hash)
	}
	return found
}
