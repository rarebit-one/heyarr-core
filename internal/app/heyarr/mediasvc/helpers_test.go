package mediasvc

// The helpers heyarr's beat tests share with the controller core's tests
// (internal/controller); copied, since tests cannot share unexported helpers
// across packages.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/controller"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir = dir
	cfg.Database.Path = filepath.Join(dir, "heyarr.db")
	cfg.CAS.Root = filepath.Join(dir, "cas")
	// Port ZERO, and this line is why the suite is hermetic.
	//
	// config.Defaults() carries the real listen address, 127.0.0.1:7777. A
	// test that overrode only the data directory therefore contended for the
	// port a RUNNING heyarr holds, so `go test ./...` on a machine that is
	// also serving would fail — reproducibly, at low load, on both a branch
	// and its merge base (#220). CI never saw it because hosted runners are
	// clean, which is the worst way for a test to be wrong.
	cfg.HTTP.Addr = "127.0.0.1:0"
	return cfg
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newController is the controller heyarr runs: the core over this service.
func newController(cfg config.Config, log *slog.Logger) *controller.Controller {
	return controller.New(cfg, log, New())
}

func waitForMigratedDatabase(t *testing.T, path string) {
	t.Helper()
	// Poll the file rather than opening the database. Opening in a tight loop
	// makes every attempt queue on busy_timeout, which starves the very
	// migration this is waiting for — the wait causes the thing it detects.
	//
	// 30s, not 10s, for the reason downloadbeat_test.go gives (#744): this is a
	// liveness bound, not a latency claim, and under -race on a loaded shard
	// controller startup can take that long (#716). A missing database still
	// fails.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			time.Sleep(50 * time.Millisecond) // let the migration commit
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the controller never created its database")
}

func realFabric(t *testing.T) *membership.Store {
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
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	store, err := membership.New(membership.Options{
		DB: db, Events: eventLog, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}
