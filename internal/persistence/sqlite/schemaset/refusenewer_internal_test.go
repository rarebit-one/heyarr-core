package schemaset

import (
	"errors"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemachain"
)

// A newer build's gap-filler can sit below a version this binary embeds, so
// "newer than this binary" is any applied version it does not embed, not only
// one above its highest. Admit must refuse it as Prepare's Up would, or a
// recovery installs a backup and then fails half-way.
func TestRefuseNewerCatchesAGapFillerThisBinaryLacks(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "c.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ns := schemachain.Namespace{Table: "test_chain", FS: fstest.MapFS{
		"00001_a.sql": {Data: []byte("-- +goose Up\nCREATE TABLE a (id INTEGER);\n")},
		"00004_d.sql": {Data: []byte("-- +goose Up\nCREATE TABLE d (id INTEGER);\n")},
	}}
	c, err := schemachain.New(db.Writer(), ns)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if err := refuseNewer(ctx, c, "test"); err != nil {
		t.Fatalf("a chain holding only what this binary embeds: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO test_chain (version_id, is_applied) VALUES (3, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := refuseNewer(ctx, c, "test"); !errors.Is(err, sqlite.ErrSchemaNewerThanBinary) {
		t.Errorf("a gap-filler below the highest known: %v, want ErrSchemaNewerThanBinary", err)
	}
}
