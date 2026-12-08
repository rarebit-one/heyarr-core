//go:build rehearsal

package rehearsal

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
)

var (
	dbPath  = flag.String("db", "", "the checkpointed database snapshot to rehearse on (read only)")
	workDir = flag.String("work", "", "an empty directory, not the snapshot's, for the working copy and the report")
)

func TestRehearseAdoption(t *testing.T) {
	if *dbPath == "" || *workDir == "" {
		t.Fatal("pass -args -db=<snapshot> -work=<empty directory>")
	}
	report, err := baseline.Rehearse(t.Context(), *dbPath, *workDir)
	out, merr := json.MarshalIndent(report, "", "  ")
	if merr != nil {
		t.Fatal(merr)
	}
	path := filepath.Join(*workDir, "rehearsal-report.json")
	if werr := os.WriteFile(path, append(out, '\n'), 0o600); werr != nil {
		t.Fatal(werr)
	}
	t.Logf("report (%s):\n%s", path, out)
	if err != nil {
		t.Fatalf("the rehearsal could not run: %v", err)
	}
	if !report.OK() {
		t.Fatal("the rehearsal did not pass; see the report")
	}
}
