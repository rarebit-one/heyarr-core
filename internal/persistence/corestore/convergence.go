package corestore

import (
	"context"
	"fmt"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/domain/replication"
)

// Placement pins and taken placements as the rest of the system reads them
// (ADR-0096, ADR-0114): the pin union convergence plans on top of the
// canonical-set diff, and the restricted-read check that a blob is vault
// ciphertext. They left the media catalog (#958) with the writes, so the
// personal service's reconcile and blob routes can be built on the ledger.
// The canonical-set diff itself (live assets) stays the media catalog's
// PlanPeerConvergence, which calls PinGaps.

// PlacementPin is one recorded pin: a ciphertext blob a peer should hold
// (ADR-0096). It is the (blob, peer) pair and nothing else — the table carries a
// created_at, but a placement decision does not depend on when the pin was made.
type PlacementPin struct {
	BlobHash string
	PeerID   string
}

// AllPlacementPins is every placement pin, in deterministic order.
//
// It is what convergence unions on top of the canonical-set diff: a pin says a
// blob belongs on a peer even when no live asset does (a vault blob has no
// `assets` row, ADR-0096), so the pins are the second source of "what a peer
// should hold" that PlanPeerConvergence consults after replication.Diff. Ordered
// by blob then peer so the union it feeds stays as deterministic as the diff.
func (c *Store) AllPlacementPins(ctx context.Context) ([]PlacementPin, error) {
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT blob_hash, peer_id FROM placement_pins ORDER BY blob_hash, peer_id`)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the placement pins: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []PlacementPin
	for rows.Next() {
		var p PlacementPin
		if err := rows.Scan(&p.BlobHash, &p.PeerID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// IsVaultBlob reports whether a blob is a vault blob: pinned to some peer
// (ADR-0096) or taken from a sibling site (ADR-0114), and referenced by no
// media record (the store's MediaReferences: on the media catalog an asset, a
// scanned library file or a ready thumbnail). It is what confines a restricted
// principal's blob reads to ciphertext (ADR-0104): media is never a vault blob,
// even if someone pins its hash.
//
// Both halves are read in one read transaction. A media check that cannot
// answer is an error, never a yes: the caller refuses the read.
func (c *Store) IsVaultBlob(ctx context.Context, blobHash string) (bool, error) {
	tx, err := c.db.Reader().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("catalog: checking whether %s is a vault blob: %w", blobHash, err)
	}
	defer func() { _ = tx.Rollback() }()
	var placed bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM placement_pins WHERE blob_hash = ?)
		    OR EXISTS (SELECT 1 FROM peer_placements WHERE blob_hash = ?)`,
		blobHash, blobHash).Scan(&placed); err != nil {
		return false, fmt.Errorf("catalog: checking whether %s is a vault blob: %w", blobHash, err)
	}
	if !placed {
		return false, nil
	}
	media, err := c.mediaRefs(ctx, tx, blobHash)
	if err != nil {
		return false, fmt.Errorf("catalog: checking whether %s is a vault blob: %w", blobHash, err)
	}
	return !media, nil
}

// The pin union: PinGaps turns the placement pins into replication gaps, unioned on top of the
// canonical-set diff (ADR-0096).
//
// A pin is a gap when its peer is THIS node, this node is one of the cycle's
// required Full Peers — the `required` set, already scoped — and it does not
// already hold the blob. A placement taken from a sibling (peer_placements,
// ADR-0114) is a self-pin here.
//
// A pin naming ANOTHER peer is never a gap here (ADR-0114). Replication is a
// destination pull (ADR-0030), so this node's queue cannot run a transfer whose
// destination is someone else; planning one produced a job refused every cycle.
// The destination learns the pin by asking this node and plans the pull itself.
// Such a pin is counted as Offered when this node holds the blob.
// A pin naming a peer that is not a Full Peer (or is out of this cycle's scope)
// is ignored: §34's placement policies are unbuilt, and a pin to a partial or
// cache peer has no policy that says it should hold anything.
//
// `have` is the gaps the diff already produced. A blob that is BOTH pinned and
// canonical would otherwise be emitted twice — once by the diff, once here — so
// the pair is skipped when the diff already named it. The queue's dedupe key
// would collapse the duplicate jobs regardless, but a doubled gap would inflate
// the under-replicated count this cycle reports and is worth not producing.
//
// # A pin for a blob this node has no row for (#658)
//
// Pins carry no foreign keys (migration 00050), so a pin can name a blob the
// catalogue has never recorded, and a replica of it cannot be recorded either.
// For ANOTHER peer that pin is skipped and counted: the transfer it would plan
// ends in a refused insert, every cycle. For THIS node it is still planned: the
// bytes may be here already — a vault upload recorded before #658 wrote only
// the pin — and the replicate_blob handler adopts a held blob it has no row
// for, which is how such a node heals without an operator.

// PinCounts is what PinGaps counted, for the convergence plan.
type PinCounts struct {
	// Missing is the pins that cannot be planned: no source holds the bytes.
	Missing int
	// Offered is the other peers' pins this node can serve.
	Offered int
	// OfferedBlobs is the blobs this node should chunk, because a Full Peer
	// of the cycle is about to pull them from here.
	OfferedBlobs []string
}

// LocalHolder reports whether this node's content store holds a blob's bytes.
// A self-pin for a blob with no blobs row is planned only when it does (#720).
// *cas.Store satisfies it.
type LocalHolder interface {
	Has(ctx context.Context, h hashing.Hash) (bool, error)
}

// PinGaps is the pin union for one convergence cycle: required is the cycle's
// Full Peers, held what each holds, have the gaps the canonical-set diff
// already produced, siblings this node's placement.siblings (ADR-0114) and
// local its content store, or nil.
func (c *Store) PinGaps(
	ctx context.Context, required []string, held replication.Holdings, have []replication.Gap,
	siblings []string, local LocalHolder,
) ([]replication.Gap, PinCounts, error) {
	var counts PinCounts
	pins, err := c.AllPlacementPins(ctx)
	if err != nil {
		return nil, counts, err
	}
	self, err := c.SelfPeer(ctx)
	if err != nil {
		return nil, counts, err
	}
	taken, err := c.takenPlacementHashes(ctx)
	if err != nil {
		return nil, counts, err
	}
	takenSet := make(map[string]struct{}, len(taken))
	for _, h := range taken {
		takenSet[h] = struct{}{}
		pins = append(pins, PlacementPin{BlobHash: h, PeerID: self})
	}
	if len(pins) == 0 {
		return nil, counts, nil
	}
	known, err := c.pinnedBlobsKnown(ctx)
	if err != nil {
		return nil, counts, err
	}

	full := make(map[string]struct{}, len(required))
	for _, id := range required {
		full[id] = struct{}{}
	}
	already := make(map[string]struct{}, len(have))
	for _, g := range have {
		already[g.BlobHash+"\x00"+g.PeerID] = struct{}{}
	}

	var out []replication.Gap
	offeredSeen := map[string]struct{}{}
	for _, p := range pins {
		if p.PeerID != self {
			// Another peer's pin: that peer asks for it and pulls it
			// (ADR-0114). Counted when this node can offer it.
			if _, holds := held[self][p.BlobHash]; holds {
				counts.Offered++
				// Chunking work only while that peer, a Full Peer of this
				// cycle, still lacks it: a satisfied placement is never pulled.
				_, isFull := full[p.PeerID]
				_, theyHold := held[p.PeerID][p.BlobHash]
				if _, seen := offeredSeen[p.BlobHash]; isFull && !theyHold && !seen {
					offeredSeen[p.BlobHash] = struct{}{}
					counts.OfferedBlobs = append(counts.OfferedBlobs, p.BlobHash)
				}
			}
			continue
		}
		// An upload's self-pin is offered to every configured sibling too
		// (ADR-0114): one a sibling of this cycle lacks is one it is about to
		// pull from here, and only this node can chunk it. A placement taken
		// from a sibling is not offered on, so it is not chunked for that reason.
		if _, holds := held[self][p.BlobHash]; holds && len(siblings) > 0 {
			if _, isTaken := takenSet[p.BlobHash]; !isTaken && lackedBy(held, full, siblings, p.BlobHash) {
				if _, seen := offeredSeen[p.BlobHash]; !seen {
					offeredSeen[p.BlobHash] = struct{}{}
					counts.OfferedBlobs = append(counts.OfferedBlobs, p.BlobHash)
				}
			}
		}
		if _, isFull := full[p.PeerID]; !isFull {
			// A pin to a non-Full peer, a peer outside this cycle's scope, or a
			// peer that is no longer a member: `required` is read from `peers`.
			continue
		}
		if _, holds := held[p.PeerID][p.BlobHash]; holds {
			continue
		}
		if _, isTaken := takenSet[p.BlobHash]; isTaken && !heldElsewhere(held, self, p.BlobHash) {
			// Taken from a sibling that no longer holds it, and nobody else
			// does: there is no source to pull from, and a transfer planned
			// now would fail and be planned again every cycle. The placement
			// stays; it is planned once a source holds it again.
			counts.Missing++
			continue
		}
		if _, ok := known[p.BlobHash]; !ok {
			// Self-pin, no blobs row: plan it only when the bytes are held,
			// so the adoption path can run (#658). When the bytes are ALSO not
			// held (#720) the job fails with ErrPermanent and the next cycle
			// plans it again forever — skip it and count it as Missing.
			if local != nil {
				h, err := hashing.Parse(p.BlobHash)
				if err != nil {
					// A stored hash that cannot be parsed is a data error;
					// treat it the same way as not held rather than hard-fail
					// the whole cycle.
					counts.Missing++
					continue
				}
				held, err := local.Has(ctx, h)
				if err != nil {
					return nil, counts, fmt.Errorf("catalog: checking local hold for blob %s: %w", p.BlobHash, err)
				}
				if !held {
					counts.Missing++
					continue
				}
			}
		}
		key := p.BlobHash + "\x00" + p.PeerID
		if _, dup := already[key]; dup {
			continue
		}
		already[key] = struct{}{}
		out = append(out, replication.Gap{BlobHash: p.BlobHash, PeerID: p.PeerID})
	}
	return out, counts, nil
}

// lackedBy reports whether one of the given peers, a Full Peer of this cycle,
// does not hold the blob present.
func lackedBy(held replication.Holdings, full map[string]struct{}, peers []string, blob string) bool {
	for _, peer := range peers {
		if _, isFull := full[peer]; !isFull {
			continue
		}
		if _, ok := held[peer][blob]; !ok {
			return true
		}
	}
	return false
}

// heldElsewhere reports whether a peer other than self holds the blob present.
func heldElsewhere(held replication.Holdings, self, blob string) bool {
	for peer, blobs := range held {
		if peer == self {
			continue
		}
		if _, ok := blobs[blob]; ok {
			return true
		}
	}
	return false
}

// takenPlacementHashes is every blob this node took from a sibling
// (ADR-0114), deduplicated across sources, in hash order.
func (c *Store) takenPlacementHashes(ctx context.Context) ([]string, error) {
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT DISTINCT blob_hash FROM peer_placements ORDER BY blob_hash`)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the taken placements: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// pinnedBlobsKnown is the set of pinned blobs the catalogue has a row for.
func (c *Store) pinnedBlobsKnown(ctx context.Context) (map[string]struct{}, error) {
	rows, err := c.db.Reader().QueryContext(ctx, `
		SELECT p.blob_hash FROM placement_pins p JOIN blobs b ON b.hash = p.blob_hash
		UNION
		SELECT pp.blob_hash FROM peer_placements pp JOIN blobs b ON b.hash = pp.blob_hash`)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the pinned blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]struct{}{}
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		out[hash] = struct{}{}
	}
	return out, rows.Err()
}
