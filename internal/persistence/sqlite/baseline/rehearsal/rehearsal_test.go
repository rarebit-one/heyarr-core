//go:build rehearsal

package rehearsal

import (
	"flag"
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
	report, out, err := baseline.RehearseAndRecord(t.Context(), *dbPath, *workDir)
	if err != nil {
		t.Fatalf("the rehearsal could not run, and wrote no report: %v", err)
	}
	t.Logf("report (%s):\n%s", filepath.Join(*workDir, baseline.ReportName), out)
	if !report.OK() {
		t.Fatal("the rehearsal did not pass; see the report")
	}
}
