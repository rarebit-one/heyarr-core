package recover_test

import (
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/events"
	recover "github.com/rarebit-one/heyarr-core/internal/peer/recover"
	"github.com/rarebit-one/heyarr-core/internal/persistence/backup"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
)

// backupOfSet takes a signed backup of a database the given set prepared,
// after mutate (when non-nil) has had its way with it.
func backupOfSet(t *testing.T, set schemaset.Set, mutate func(db *sqlite.DB)) (string, backup.Manifest, []byte) {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(dir, "control.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := set.Prepare(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(db)
	}
	log, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Emit(t.Context(), "test.seed", "s", "before-loss", nil); err != nil {
		t.Fatal(err)
	}
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	art, err := backup.Take(t.Context(), backup.TakeOptions{
		DB: db, Events: log, SourcePeerID: "peer-a", Signer: priv, Dir: filepath.Join(dir, "backups"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return art.Dir, art.Manifest, priv.Seed()
}

func fetchWith(t *testing.T, set schemaset.Set, dir string, m backup.Manifest, seed []byte) (recover.Plan, error) {
	t.Helper()
	return recover.Fetch(t.Context(), recover.FetchOptions{
		Schema: set, Fetcher: fetcher{bundleDir: dir, manifest: m}, IdentitySeed: seed, WorkDir: t.TempDir(),
	})
}

// A legacy backup at the adoptable head (version 83, including private covers) is not "too new" for a
// split binary whose chains start at 1 (#975): the dry run admits it and the
// restore adopts it.
func TestASplitBinaryRecoversALegacyBackup(t *testing.T) {
	dir, m, seed := backupOfSet(t, schemaset.Legacy{}, nil)
	if m.SchemaVersion != 83 {
		t.Fatalf("the legacy backup's manifest says %d, want 83", m.SchemaVersion)
	}
	plan, err := fetchWith(t, schemaset.Split{}, dir, m, seed)
	if err != nil {
		t.Fatalf("a split binary's dry run refused a legacy-83 backup: %v", err)
	}
	dataDir := t.TempDir()
	if err := recover.Apply(t.Context(), plan, seed, recover.ApplyOptions{DataDir: dataDir, Schema: schemaset.Split{}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: sqlite.DataDirFor(dataDir)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if fenced, err := baseline.Fenced(t.Context(), db.Reader()); err != nil || !fenced {
		t.Errorf("the restored database is not fenced: %v, %v", fenced, err)
	}
	if missing, err := (schemaset.Split{}).Unapplied(t.Context(), db); err != nil || len(missing) != 0 {
		t.Errorf("the restored database was not adopted: unapplied %v, %v", missing, err)
	}
}

// A split node's own backup carries the fence as its manifest version. A
// split binary admits it by its chains; a legacy binary refuses it as too new
// in the dry run, before anything is installed.
func TestASplitBackupIsAdmittedBySplitAndRefusedByLegacy(t *testing.T) {
	dir, m, seed := backupOfSet(t, schemaset.Split{}, nil)
	if m.SchemaVersion != baseline.FenceVersion {
		t.Fatalf("the split backup's manifest says %d, want the fence %d", m.SchemaVersion, baseline.FenceVersion)
	}
	if _, err := fetchWith(t, schemaset.Split{}, dir, m, seed); err != nil {
		t.Errorf("a split binary refused a split node's own backup: %v", err)
	}
	if _, err := fetchWith(t, schemaset.Legacy{}, dir, m, seed); !errors.Is(err, recover.ErrSchemaTooNew) {
		t.Errorf("a legacy binary's dry run on a split backup = %v, want ErrSchemaTooNew", err)
	}
}

// A split backup with a chain newer than this binary is refused as too new.
func TestASplitBinaryRefusesANewerSplitBackup(t *testing.T) {
	dir, m, seed := backupOfSet(t, schemaset.Split{}, func(db *sqlite.DB) {
		if _, err := db.Writer().ExecContext(t.Context(),
			`INSERT INTO `+baseline.PersonalVersionTable+` (version_id, is_applied) VALUES (9, 1)`); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := fetchWith(t, schemaset.Split{}, dir, m, seed); !errors.Is(err, recover.ErrSchemaTooNew) {
		t.Errorf("a split binary's dry run on a newer split backup = %v, want ErrSchemaTooNew", err)
	}
}

// A legacy backup short of the adoptable head is refused in the dry run —
// Prepare would refuse to adopt it after installing — and not as "too new".
func TestASplitBinaryRefusesALegacyBackupThatWillNotAdopt(t *testing.T) {
	dir, m, seed := backupOfSet(t, schemaset.Legacy{}, func(db *sqlite.DB) {
		if _, err := db.Writer().ExecContext(t.Context(), `DELETE FROM goose_db_version WHERE version_id = 82`); err != nil {
			t.Fatal(err)
		}
	})
	_, err := fetchWith(t, schemaset.Split{}, dir, m, seed)
	if err == nil || errors.Is(err, recover.ErrSchemaTooNew) || !errors.Is(err, baseline.ErrNotAdoptable) {
		t.Errorf("a split dry run on a legacy backup short of the head = %v, want ErrNotAdoptable (not ErrSchemaTooNew)", err)
	}
}
