package controller

import (
	"testing"

	"github.com/rarebit-one/heyarr-core/fabric/peer/identity"
)

// The deps the core hands a service's peer routes carry this node's peer id
// (#975). heyarr's catalog snapshot names its controller with it, and an empty
// one makes every snapshot request fail, so a deps literal that dropped it
// would turn heyarr's snapshot route into a 500 for every Full Peer.
func TestPeerDepsCarryThisNodesPeerID(t *testing.T) {
	cfg := testConfig(t)
	c := New(cfg, discard(), testService(cfg))
	d := c.peerDeps(nil, nil, nil, identity.Identity{PeerID: "self-peer"})
	if d.SelfPeerID != "self-peer" {
		t.Errorf("SelfPeerID = %q, want this node's peer id", d.SelfPeerID)
	}
	if d.Log == nil || d.Config.Database.Path != cfg.Database.Path {
		t.Errorf("the peer deps lost the controller's config or logger: %+v", d)
	}
}
