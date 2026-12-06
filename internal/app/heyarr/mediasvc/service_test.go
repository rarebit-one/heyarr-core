package mediasvc

import (
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/discovery"
)

// TestDiscoveryIsHeyarr pins the DNS-SD service heyarr announces as (#758):
// exactly what the media profile announced before the core was split from its
// services (#757).
func TestDiscoveryIsHeyarr(t *testing.T) {
	if got := New().Discovery(); got != discovery.ServiceMedia {
		t.Errorf("heyarr announces as %+v, want %+v", got, discovery.ServiceMedia)
	}
}

// TestHeyarrOffersNoPlacement: the peer placement route answers 503 on heyarr,
// which keeps no two-site vault placement (ADR-0114).
func TestHeyarrOffersNoPlacement(t *testing.T) {
	if got := New().PeerPlacements(service.PeerDeps{}); got != nil {
		t.Errorf("heyarr offers placements %T, want none", got)
	}
}
