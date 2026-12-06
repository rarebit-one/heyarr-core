package personalsvc

import (
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/discovery"
)

// TestDiscoveryIsMnemosyne pins the DNS-SD service Mnemosyne announces as
// (#758): a Mnemosyne node must not show up to heyarr clients browsing
// `_heyarr._tcp`.
func TestDiscoveryIsMnemosyne(t *testing.T) {
	got := New().Discovery()
	if got != discovery.ServicePersonal {
		t.Errorf("Mnemosyne announces as %+v, want %+v", got, discovery.ServicePersonal)
	}
	if name := got.Name(); name != "_mnemosyne._tcp.local." {
		t.Errorf("Mnemosyne announces %q, want _mnemosyne._tcp.local.", name)
	}
}
