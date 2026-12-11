package worker

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/schemaset"
)

// There is no minimum schema version to keep up to date here. A worker requires
// every migration compiled into its own binary to have been applied — the same
// set the controller from the same release applies (sqlite.UnappliedMigrations).
// A hand-maintained constant sat at 7 for forty-odd migrations, which made the
// guard below a guard against a database nobody has had since milestone 1; a
// worker started against a half-migrated database does not fail at startup, it
// fails on the first job, hours later, having already told the operator it was
// healthy.
//
// Upgrade order follows from it: the controller first, since it owns the schema
// (§7, ADR-0003). A worker from an older build than the database is fine —
// migrations it does not know about are not its requirement. A worker from a
// NEWER build than the controller waits for SchemaWait and then refuses, naming
// what is missing, rather than running handlers against columns that are not
// there.

// SchemaWait bounds how long the worker waits for the controller to migrate.
// The roles start concurrently (ADR-0002) and the controller is the slow one
// precisely because it migrates, so some wait is normal and an unbounded one is
// a hang nobody can diagnose.
const SchemaWait = 2 * time.Minute

// schemaPollInterval is how often the wait re-checks. Polling for the condition
// rather than sleeping a fixed duration: a fixed wait is a bet on machine
// speed, and every one of those bets in this repo has eventually lost on CI.
const schemaPollInterval = 100 * time.Millisecond

// DatabaseOptions opens the database as a long-running role: a write stuck
// behind another process's lock fails after ServiceWriteWait, not the one
// minute a one-shot command waits (#910). Both the full and the personal
// worker use it.
func DatabaseOptions(path string, log *slog.Logger) sqlite.Options {
	return sqlite.Options{Path: path, Logger: log, WriteWait: sqlite.ServiceWriteWait}
}

// WaitForSchema blocks until the controller has applied every migration of
// set this worker's binary knows about, polling for the condition rather than
// sleeping.
func WaitForSchema(ctx context.Context, db *sqlite.DB, set schemaset.Set, log *slog.Logger, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	last := -1
	for {
		missing, err := set.Unapplied(ctx, db)
		if err == nil && len(missing) == 0 {
			return nil
		}
		if err == nil && len(missing) != last {
			log.Info("waiting for the controller to migrate the schema",
				"unapplied", len(missing), "first", missing[0].String(), "last", missing[len(missing)-1].String())
			last = len(missing)
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("worker: schema was not ready within %s: %w", wait, err)
			}
			return fmt.Errorf("worker: after %s the database is still missing %d migration(s) this worker needs "+
				"(%s) — is a controller from this release or newer running against %s?",
				wait, len(missing), describeVersions(missing), db.Path())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("worker: waiting for the schema: %w", ctx.Err())
		case <-time.After(schemaPollInterval):
		}
	}
}

// describeVersions renders a list of migration versions for an error message,
// eliding the middle of a long one: "00041, 00042, ... 00054 (14)".
func describeVersions(versions []schemaset.Migration) string {
	format := func(vs []schemaset.Migration) string {
		parts := make([]string, len(vs))
		for i, v := range vs {
			parts[i] = v.String()
		}
		return strings.Join(parts, ", ")
	}
	if len(versions) <= 5 {
		return format(versions)
	}
	return fmt.Sprintf("%s, ... %s (%d)", format(versions[:2]), format(versions[len(versions)-1:]), len(versions))
}

// Owner identifies this worker in leases. It must be unique per process: two
// workers sharing an owner can renew each other's leases, which is a way to run
// the same job twice with nothing in the log to say so.
func Owner() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "worker"
	}
	return fmt.Sprintf("%s/%d/%s", host, os.Getpid(), uuid.Must(uuid.NewV7()).String()[:8])
}
