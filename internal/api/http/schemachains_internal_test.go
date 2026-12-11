package httpapi

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/drift"
)

// The scalar is the fabric chain's (#975), so a personal chain left behind
// turns a "current" scalar into "behind", naming the chain.
func TestAChainLeftBehindIsDrift(t *testing.T) {
	current := drift.CompareSchema(2, 2)
	chains := []SchemaChain{
		{Chain: "fabric", Applied: 2, Known: 2, Unapplied: []int64{}},
		{Chain: "personal", Applied: 1, Known: 3, Unapplied: []int64{2, 3}},
	}
	got := chainsBehind(current, chains)
	if got.Status != drift.StatusBehind || got.MigrationsBehind != 2 || !strings.Contains(got.Detail, "personal") {
		t.Errorf("chainsBehind = %+v, want behind by 2 naming the personal chain", got)
	}
	if got := chainsBehind(current, chains[:1]); got != current {
		t.Errorf("no chain behind changed the report: %+v", got)
	}
	if ahead := drift.CompareSchema(2, 3); chainsBehind(ahead, chains) != ahead {
		t.Error("a report that is not current was rewritten")
	}
}

// A node on the legacy chain alone reports no schema_chains at all, so
// heyarr's GET /api/v1/system body is byte for byte what it was.
func TestALegacyNodeReportsNoChains(t *testing.T) {
	b, err := json.Marshal(SystemInfo{SchemaVersion: 81})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "schema_chains") {
		t.Errorf("a legacy node's body names schema_chains: %s", b)
	}
}

// Chains that could not be read make the schema drift unknown, never current.
func TestUnreadChainsAreUnknownDrift(t *testing.T) {
	got := withChains(drift.CompareSchema(2, 2), nil, errors.New("reader pool busy"))
	if got.Status != drift.StatusUnknown || !strings.Contains(got.Detail, "reader pool busy") {
		t.Errorf("withChains on a read error = %+v, want unknown naming the error", got)
	}
}
