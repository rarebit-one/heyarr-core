package catalog_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/peer/inventory"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// Model a range-sized placement claim against a large peer inventory.
func BenchmarkIncrementalInventoryLargePeer(b *testing.B) {
	db := testdb.Migrated(b)
	clock := fixedClock{t: observed}
	log, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
	if err != nil {
		b.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{DB: db, Events: log, PeerName: "test", PeerSite: "test-site", Clock: clock})
	if err != nil {
		b.Fatal(err)
	}
	_, err = db.Writer().Exec(`INSERT INTO peers (id,name,site,mode,is_self,created_at,enrolled_at) VALUES (?, 'remote-peer', 'site-b', 'full', 0, ?, ?)`, remotePeer, stamp, stamp)
	if err != nil {
		b.Fatal(err)
	}
	_, err = db.Writer().Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<85000) INSERT INTO blobs (hash,size,first_seen_at) SELECT 'blake3:' || printf('%064x',i),1024,? FROM n`, stamp)
	if err != nil {
		b.Fatal(err)
	}
	_, err = db.Writer().Exec(`INSERT INTO replicas (blob_hash,peer_id,state,bytes_present,reported_at,updated_at) SELECT hash,?,'present',1024,?,? FROM blobs`, remotePeer, stamp, stamp)
	if err != nil {
		b.Fatal(err)
	}
	entries := make([]inventory.Entry, 5300)
	for i := range entries {
		entries[i] = present(fmt.Sprintf("blake3:%064x", i+1), 1024)
	}
	b.ResetTimer()
	for i := range b.N {
		_, err = cat.ReconcileInventory(context.Background(), remotePeer, report(inventory.ModeIncremental, observed.Add(time.Duration(i)*time.Second), entries...))
		if err != nil {
			b.Fatal(err)
		}
	}
}
