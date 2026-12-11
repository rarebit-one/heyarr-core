package mediasvc

import (
	"context"

	peercatalog "github.com/rarebit-one/heyarr-core/fabric/peer/catalog"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	"github.com/rarebit-one/heyarr-core/internal/catalogtomb"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
)

// PeerCatalogOps is the editorial catalog op log a sibling converges with
// (ADR-0073, #449): its own stateless handle over the same pools as the client
// API's. Both write catalog_ops through the single writer, and the G-set
// converges however the two instances interleave.
func (Service) PeerCatalogOps(d service.PeerDeps) peerapi.CatalogOpSource {
	if d.DB == nil {
		return nil
	}
	store, err := catalogtomb.New(catalogtomb.Options{Writer: d.DB.Writer(), Reader: d.DB.Reader()})
	if err != nil {
		// Said, not silent: the route answers 503 rather than the peer surface
		// refusing to start over the media op log.
		if d.Log != nil {
			d.Log.Error("peer catalog ops: opening the catalog-tombstone store failed; the catalog-ops route will answer 503", "error", err)
		}
		return nil
	}
	return store
}

// PeerCatalogSnapshots builds the catalog snapshot an attached Full Peer reads
// (§52, M4-13) from the peer surface's ledger.
func (Service) PeerCatalogSnapshots(d service.PeerDeps) peerapi.SnapshotSource {
	if d.Ledger == nil {
		return nil
	}
	return snapshotSource{ledger: d.Ledger, self: d.SelfPeerID}
}

// snapshotSource adapts the ledger to the peer surface's snapshot contract.
//
// The controller id is bound HERE, once, rather than travelling in from the
// request. A snapshot names the controller it came from so that one restored
// from another deployment's backup (§51, §82) is recognisable as somebody
// else's — which it would not be if the value could be supplied by whoever
// asked for the snapshot.
type snapshotSource struct {
	ledger *corestore.Store
	self   string
}

func (s snapshotSource) BuildSnapshot(
	ctx context.Context, peerID string, holding int64, full bool,
) (*peercatalog.Snapshot, error) {
	return s.ledger.BuildSnapshot(ctx, corestore.SnapshotRequest{
		PeerID:       peerID,
		ControllerID: s.self,
		Holding:      holding,
		Full:         full,
	})
}
