package corestore

import (
	"context"
	"fmt"
	"sort"

	"github.com/rarebit-one/heyarr-core/internal/domain/replication"
	"github.com/rarebit-one/heyarr-core/internal/events"
)

// Peer convergence (§19, §57, M4-08). It left the media catalog (#959) so the
// personal worker's reconcile runs on the ledger; the canonical set it diffs
// against is the store's Media's.
//
// # This file is the EDGE, and the diff is in the domain
//
// The same division reconcile.go makes: everything here is a query, and the
// decision is a pure function in internal/domain/replication. What lives here
// is the mapping FROM rows TO the two sets that function takes — the canonical
// blob set, and what each peer is known to hold — and nothing here decides
// anything.
//
// # RequiredPeers is reused deliberately
//
// The Full Peer set is the same one the media catalog's placement evaluation
// uses (its reconcile.go). It is §19's whole placement policy and it is correct: every peer
// in `full` mode holds everything. What changes in this milestone is not the
// query but its result — it returns two rows for the first time, and every
// branch downstream of it that was written against a hypothetical second peer
// finally runs against a real one.
//
// §34's placement policies are a later milestone. There is no policy table
// here and there must not be one until there is.

// PeerConvergence is what one reconciliation cycle's diff concluded, before
// any work is enqueued.
//
// It is a value rather than a side effect so that "what does the fabric look
// like" can be asked without changing anything — which is what makes the
// convergence property testable across cycles rather than inferred from a log.
type PeerConvergence struct {
	// Scope is the peer this cycle was restricted to, or empty for the whole
	// fabric.
	Scope string
	// Peers are the Full Peers this cycle considered, in id order.
	Peers []string
	// Desired is the size of the canonical blob set — §19's
	// desired_blob_set(peer) for a Full Peer.
	Desired int
	// Gaps is every (blob, peer) the desired set requires and no peer
	// inventory accounts for, in deterministic order.
	Gaps []replication.Gap
	// Missing counts self-pins left out of Gaps because this node has no
	// `blobs` row for the pinned blob AND the content store confirms the bytes
	// are not held (#720). Planning such a pin produces a replicate_blob job
	// that fails permanently every cycle ("unknown blob, not held"), and the
	// next reconcile cycle plans it again, forever. The pin stays; it is
	// planned once the blob is known or held again.
	Missing int
	// Offered counts pins naming ANOTHER peer that this node holds and does
	// not plan (ADR-0114). Replication is a destination pull, so such a pin is
	// the destination's to act on: it learns it by asking this node
	// (POST /peer/v1/placements) and plans the pull in its own queue. A
	// replicate_blob here would name a destination this queue must refuse,
	// and be replanned every cycle.
	Offered int
	// OfferedBlobs is the blobs a peer is about to pull from here, deduplicated:
	// offered pins whose peer lacks the blob, plus uploads (self-pins held here)
	// a configured placement sibling lacks (ADR-0114).
	// The destination pulls them, but only the SOURCE has the bytes to chunk
	// (§16, ADR-0034): a large blob with no manifest can only move whole, and a
	// whole pull that outlasts the peer client's timeout never completes. So the
	// source's cycle chunks what it offers, as it chunks what it is about to send.
	OfferedBlobs []string
}

// PlanPeerConvergence diffs the desired blob set against what the peers hold.
//
// Read-only, by design and not by accident. A cycle that decided nothing must
// leave nothing behind, and a planner that wrote as it went could not be run
// twice in a test to prove the second run found less.
//
// scope restricts the cycle to one peer; empty means every Full Peer. A scope
// naming a peer that is not a Full Peer yields no peers and no gaps rather
// than an error: a peer removed or demoted between enqueue and run is an
// ordinary race, and failing the job would retry it five times to no purpose.
func (c *Store) PlanPeerConvergence(ctx context.Context, scope string) (PeerConvergence, error) {
	// The single-peer answer requiredPeers also returns is placement's to
	// report, not convergence's: a fabric of one peer simply has nothing to
	// converge, which the empty gap set below already says plainly.
	required, _, err := c.RequiredPeers(ctx)
	if err != nil {
		return PeerConvergence{}, err
	}
	if scope != "" {
		kept := required[:0:0]
		for _, id := range required {
			if id == scope {
				kept = append(kept, id)
			}
		}
		required = kept
	}

	plan := PeerConvergence{Scope: scope, Peers: required}
	if len(required) == 0 {
		return plan, nil
	}

	canonical, err := c.canonicalBlobs(ctx)
	if err != nil {
		return PeerConvergence{}, err
	}
	plan.Desired = len(canonical)

	held, err := c.presentReplicas(ctx)
	if err != nil {
		return PeerConvergence{}, err
	}

	peers := make([]replication.Peer, 0, len(required))
	for _, id := range required {
		// Every id here came out of a query filtered on mode = 'full', so the
		// mode is not re-read: it is a property of the query, and carrying it
		// back out of the row would invite the two to disagree.
		peers = append(peers, replication.Peer{ID: id, Mode: replication.ModeFull})
	}
	plan.Gaps = replication.Diff(peers, canonical, held)

	// The pin union (ADR-0096). replication.Diff answered "what does the
	// canonical blob set — every blob a live asset accounts for — require", and a
	// vault blob is deliberately absent from it: it has no `assets` row for
	// canonicalBlobs to find. A placement pin is the OTHER thing that makes a
	// blob belong on a peer, so the pins are unioned in here, AFTER the diff and
	// per-(blob, peer) — never by adding a pinned hash to the flat `canonical`
	// set, which would fan every pin to ALL Full Peers and replicate a device's
	// one-peer pin across the whole fabric (the thing ADR-0096 forbids).
	pinGaps, counts, err := c.PinGaps(ctx, required, held, plan.Gaps, c.placementSiblings, c.localStore)
	if err != nil {
		return PeerConvergence{}, err
	}
	plan.Missing = counts.Missing
	plan.Offered = counts.Offered
	plan.OfferedBlobs = counts.OfferedBlobs
	if len(pinGaps) > 0 {
		plan.Gaps = append(plan.Gaps, pinGaps...)
		// Re-sort to preserve Diff's deterministic (blob, peer) order across the
		// union, which the per-cycle bound in replication.Bound depends on: a
		// prefix of a randomly ordered list would defer a different arbitrary
		// subset every cycle instead of finishing what it started.
		sort.Slice(plan.Gaps, func(i, j int) bool {
			if plan.Gaps[i].BlobHash != plan.Gaps[j].BlobHash {
				return plan.Gaps[i].BlobHash < plan.Gaps[j].BlobHash
			}
			return plan.Gaps[i].PeerID < plan.Gaps[j].PeerID
		})
	}
	return plan, nil
}

// canonicalBlobs is the canonical blob set: every blob a live media record
// still accounts for, from the store's Media (Media.DesiredBlobsQuery; on a
// media node and on a shared-chain database, live assets — see MediaTables
// for why assets and not the blobs table). Under a no-media claim it probes
// for media rows first, like the integrity read.
func (c *Store) canonicalBlobs(ctx context.Context) ([]string, error) {
	if err := c.probeNoMediaRead(ctx); err != nil {
		return nil, err
	}
	rows, err := c.db.Reader().QueryContext(ctx, c.media.DesiredBlobsQuery())
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the canonical blob set: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		out = append(out, hash)
	}
	return out, rows.Err()
}

// IsBlobDesired reports whether this node still accounts for a blob through a
// live media record (on a media node, a live asset) — §19's canonical blob set
// membership, asked for one hash rather than materialised as a set.
//
// # It is the load-bearing gate on ensure-on-GET (#371)
//
// A client GET for a blob this node desires but does not hold may idempotently
// start the transfer that fetches it (Option A, the decision on #371). The DoS
// this opens if left ungated is a GET that makes a node fetch ARBITRARY content
// by asking for it, so the enqueue is allowed ONLY when this returns true: the
// node is starting the fetch of a thing it had already decided it wants, at the
// moment a player reaches for it — not fetching on request. A hash nobody
// desires still 404s and starts nothing.
//
// # It asks canonicalBlobs's predicate, and that is the point
//
// The same rule that puts a blob in the replication desired set (the Media's
// DesiredBlobsQuery: on a media node a live asset naming it, ADR-0020's linked
// assets excluded by construction, whose bytes have not gone missing) is the
// rule that lets a GET start its transfer (its DesiredSQL). The Media defines
// both side by side, so the gate and the set answer out of one predicate: a
// blob a reconcile cycle would replicate is exactly a blob a GET may ensure,
// and no third notion of "desired" can grow between them.
func (c *Store) IsBlobDesired(ctx context.Context, blobHash string) (bool, error) {
	if err := c.probeNoMediaRead(ctx); err != nil {
		return false, err
	}
	var desired bool
	if err := c.db.Reader().QueryRowContext(ctx, `SELECT `+c.media.DesiredSQL("?1"), blobHash).Scan(&desired); err != nil {
		return false, fmt.Errorf("catalog: checking whether a blob is desired: %w", err)
	}
	return desired, nil
}

// presentReplicas is what every peer is known to hold.
//
// `present` only, the same rule replicasOf applies and for the same reason: a
// pending replica is bytes that have not arrived, and a corrupt one is bytes
// that arrived wrong and are quarantined (ADR-0018). Counting either as held
// would make the fabric report convergence it has not reached — and a `missing`
// row, which is a peer telling us it lost the bytes, is the very case
// reconciliation exists to notice.
func (c *Store) presentReplicas(ctx context.Context) (replication.Holdings, error) {
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT peer_id, blob_hash FROM replicas WHERE state = 'present'`)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the present replicas: %w", err)
	}
	defer func() { _ = rows.Close() }()

	held := replication.Holdings{}
	for rows.Next() {
		var peerID, hash string
		if err := rows.Scan(&peerID, &hash); err != nil {
			return nil, err
		}
		if held[peerID] == nil {
			held[peerID] = map[string]struct{}{}
		}
		held[peerID][hash] = struct{}{}
	}
	return held, rows.Err()
}

// PeerReconcileSummary is what one cycle did, as the cycle event carries it.
type PeerReconcileSummary struct {
	// Scope is the peer the cycle was restricted to, or empty for the fabric.
	Scope string
	// Peers is how many Full Peers the cycle considered.
	Peers int
	// Desired is the size of the canonical blob set.
	Desired int
	// UnderReplicated is how many (blob, peer) pairs the diff found.
	UnderReplicated int
	// InFlight is how many of those already had a live replicate_blob job, so
	// this cycle correctly did nothing about them.
	InFlight int
	// Enqueued is how many replicate_blob jobs this cycle created.
	Enqueued int
	// Deferred is how many gaps the per-cycle bound left for a later cycle.
	// Reported rather than dropped: a cycle that hit its bound has NOT
	// converged, and a summary that omitted this would look exactly like one
	// that had.
	Deferred int
	// Missing is how many self-pins were skipped because this node has no
	// blobs row for the blob AND confirmed the bytes are not held (#720).
	// Planning them would produce jobs that fail permanently every cycle.
	Missing int
}

// RecordPeerReconciled emits sync.reconciled — one event per cycle.
//
// One event, carrying counts, and never one per enqueued job: job.enqueued
// already reports that, per job, and repeating it here would say the same thing
// twice in two vocabularies. See the "No per-blob events during replication"
// note in internal/events.
//
// A cycle that decided to do nothing still emits. "We looked and everything is
// where it should be" is the outcome an operator most needs and the only one
// that leaves no job rows behind to prove it happened — and it is also the
// observation that distinguishes a converged fabric from a reconciler that has
// silently stopped running.
func (c *Store) RecordPeerReconciled(ctx context.Context, s PeerReconcileSummary) error {
	// The subject is this node: the cycle is something the controller did,
	// and the peers it decided about are counted in the payload. A cycle
	// scoped to one peer names it in `scope` rather than in the subject, so
	// that every sync.reconciled event is the same shape and a subscriber can
	// read the series without branching.
	self, err := c.SelfPeer(ctx)
	if err != nil {
		return err
	}
	scope := s.Scope
	if scope == "" {
		scope = "fabric"
	}
	if _, err := c.events.Emit(ctx, events.TypeSyncReconciled, "peer", self, map[string]any{
		"scope":            scope,
		"peers":            s.Peers,
		"desired":          s.Desired,
		"under_replicated": s.UnderReplicated,
		"in_flight":        s.InFlight,
		"enqueued":         s.Enqueued,
		"deferred":         s.Deferred,
		"missing":          s.Missing,
	}); err != nil {
		return fmt.Errorf("catalog: recording a peer reconciliation cycle: %w", err)
	}
	return nil
}

// RequiredPeers is §56's Full Peer target set, and whether that set is this
// node alone.
//
// Every peer in `full` mode, which is the whole of placement policy until
// §34's placement policies land. Until then "every full peer holds everything"
// is the §19 full-replica default, and saying so here is more honest than
// inventing a policy table nothing writes.
//
// ## The single-peer answer, and why it is read here
//
// This returned exactly one peer in every deployment that existed before
// Milestone 4, and it still does in most of them: a Heyarr on one machine is a
// supported, permanent configuration, not a stage on the way to something. In
// that deployment placement is satisfied the moment content is and `converging`
// is unreachable — not because replication worked, but because there is nowhere
// for bytes to converge to.
//
// `soleSelf` is that condition, and it is the value the API's `unproven` field
// is computed from (ADR-0027, M4-11). It is read from the same row set as the
// target set, in the same query, because the two answers have to be about the
// same fabric: computing them from separate reads would let a peer enrolled
// between them make the pair disagree.
func (c *Store) RequiredPeers(ctx context.Context) (peers []string, soleSelf bool, err error) {
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT id, is_self FROM peers WHERE mode = 'full' ORDER BY id`)
	if err != nil {
		return nil, false, fmt.Errorf("catalog: reading the full peers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	var selves int
	for rows.Next() {
		var id string
		var isSelf int
		if err := rows.Scan(&id, &isSelf); err != nil {
			return nil, false, err
		}
		out = append(out, id)
		selves += isSelf
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	// One member, and it is this node. Both halves matter: a target set of one
	// peer that is NOT this node is a real replication question with a real
	// answer, and calling that unproven would be the same lie in the other
	// direction.
	return out, len(out) == 1 && selves == 1, nil
}
