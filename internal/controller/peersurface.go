package controller

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	peercatalog "github.com/rarebit-one/heyarr-core/fabric/peer/catalog"
	"github.com/rarebit-one/heyarr-core/fabric/peer/endpoint"
	"github.com/rarebit-one/heyarr-core/fabric/peer/identity"
	"github.com/rarebit-one/heyarr-core/fabric/peer/mtls"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/manifests"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/pieces"
	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	"github.com/rarebit-one/heyarr-core/internal/catalogtomb"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/leases"
	"github.com/rarebit-one/heyarr-core/internal/peer/backupsync"
	"github.com/rarebit-one/heyarr-core/internal/peer/health"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/peer/reachability"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/replication"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaces"
	psstore "github.com/rarebit-one/heyarr-core/internal/personalstate/store"
)

// snapshotSource adapts the catalog to the peer surface's contract (§52,
// M4-13).
//
// The controller id is bound HERE, once, rather than travelling in from the
// request. A snapshot names the controller it came from so that one restored
// from another deployment's backup (§51, §82) is recognisable as somebody
// else's — which it would not be if the value could be supplied by whoever
// asked for the snapshot.
type snapshotSource struct {
	cat  *catalog.Catalog
	self string
}

func (s snapshotSource) BuildSnapshot(
	ctx context.Context, peerID string, holding int64, full bool,
) (*peercatalog.Snapshot, error) {
	return s.cat.BuildSnapshot(ctx, catalog.SnapshotRequest{
		PeerID:       peerID,
		ControllerID: s.self,
		Holding:      holding,
		Full:         full,
	})
}

// peerManifests adapts the catalog to the peer surface's manifest route
// (§20, ADR-0034, M5-05).
//
// # Two reads, and neither of them writes
//
// It asks the catalogue for §16's three-state answer and, only when that
// answer is "present", for the manifest itself. Both are SELECTs on the reader
// pool. There is no branch here that produces a manifest, records a decision
// or enqueues a chunk_blob job, and there must never be: this adapter sits
// behind a route any pinned member can call, so a generate-on-demand path here
// would let one request make this node read a 20 GB blob off its disks
// (ADR-0034).
//
// The reason the state is read FIRST rather than inferring it from a missing
// manifest is the whole of §16: "no manifest" and "these bytes were decided
// never to need one" are different facts, and the log line the handler writes
// says which — which is the difference between an operator seeing a chunker
// that never ran and one seeing a policy working as intended.
type peerManifests struct{ cat *catalog.Catalog }

var _ peerapi.ManifestSource = peerManifests{}

// ChunkManifest satisfies [peerapi.ManifestSource].
func (p peerManifests) ChunkManifest(
	ctx context.Context, blob hashing.Hash,
) (manifests.Manifest, manifests.State, error) {
	state, err := p.cat.ChunkManifestState(ctx, blob)
	switch {
	case errors.Is(err, catalog.ErrManifestBlobUnknown):
		// The catalogue has never heard of these bytes. Translated into the
		// peer surface's own sentinel, because the route answers it
		// differently from "no manifest" and the destination acts on the
		// difference.
		return manifests.Manifest{}, "", fmt.Errorf("%w: %w", peerapi.ErrNoSuchBlob, err)
	case err != nil:
		return manifests.Manifest{}, "", err
	}
	if state != manifests.StatePresent {
		// The answer, not a condition to resolve.
		return manifests.Manifest{}, state, nil
	}
	m, found, err := p.cat.ChunkManifest(ctx, blob)
	if err != nil {
		return manifests.Manifest{}, "", err
	}
	if !found {
		// A manifest discarded between the two reads. ADR-0034 makes that a
		// supported operation at any moment, so it is reported as the state it
		// now genuinely is rather than as an error — and certainly not by
		// regenerating what somebody just deleted.
		return manifests.Manifest{}, manifests.StateUndecided, nil
	}
	return m, manifests.StatePresent, nil
}

// peerLookup adapts the membership store to the transport's trust root.
//
// It is here rather than in either package on purpose. fabric/peer/mtls must
// stay free of the control plane's storage — `heyarr peers ping` dials a peer
// with one key read from the API and has no database at all — and
// internal/peer/membership must stay free of the transport, so that the
// question "is this key a member" cannot acquire a TLS-shaped answer. The
// controller is the one place that already holds both.
type peerLookup struct{ store *membership.Store }

// Lookup answers the transport's question with the trust root's answer.
//
// It queries every time, because the store does. There is nothing memoised
// here and there must never be: ADR-0012 makes revocation the deletion of a
// record and leaves no CRL, so a cache in this adapter would be a revocation
// window nobody chose — invisible in every test where nobody is removed.
func (l peerLookup) Lookup(ctx context.Context, publicKey []byte) (mtls.Peer, error) {
	m, err := l.store.Lookup(ctx, publicKey)
	switch {
	case errors.Is(err, membership.ErrNotAMember):
		// Translated, not wrapped-and-forgotten: the transport branches on its
		// own error, and a refusal that arrived as "some database error" would
		// be reported as an unavailable trust root, which fails closed but
		// tells the operator the wrong thing.
		return mtls.Peer{}, fmt.Errorf("%w: %w", mtls.ErrNotAMember, err)
	case err != nil:
		return mtls.Peer{}, err
	}
	return mtls.Peer{PeerID: m.PeerID, Name: m.Name, PublicKey: m.PublicKey}, nil
}

// returnPathProber answers the peer surface's reachback route (#186,
// ADR-0037): can this node reach the peer that is asking?
//
// The address it dials is THIS node's own membership record for that peer, and
// never anything the caller supplied — see peerapi.ReturnPathProber for why.
//
// # Why it is a transport dial and not a request
//
// The obvious implementation asks the peer's own surface for its identity,
// exactly as the outbound leg does. It cannot be that, and the reason is
// ORDERING. Enrolment is two operators running two commands, and between the
// first and the second the far node has not enrolled this one yet: a
// credentialled probe would be refused at the handshake, be read as an
// unreachable return path, and refuse the very enrolment that would have made
// it work. The check would then be impossible to satisfy in the order the
// documentation prescribes.
//
// So the question asked here is the one the pairing actually turns on: do
// packets get through in this direction. A completed TCP connection to the
// address recorded for that peer answers it, needs no credential on either
// end, and is unaffected by which half of the enrolment has happened. It is
// not evidence that the far end is well, and it is not meant to be — identity
// is already settled by the connection this probe was requested over.
//
// /healthz is deliberately not used, though internal/peer/health probes it for
// read routing. A peer's recorded endpoint is its mTLS peer surface, which
// answers no plaintext HTTP at all; probing it that way reports every real
// peer as unreachable, which is exactly what this route must not do.
type returnPathProber struct {
	store   *membership.Store
	timeout time.Duration
}

// returnPathTimeout bounds one dial. The caller is waiting on this inside its
// own enrolment, so it is short: an address that has not completed a TCP
// handshake in five seconds is not one the return flows will be using.
const returnPathTimeout = 5 * time.Second

func (p returnPathProber) ProbeReturnPath(
	ctx context.Context, peerID string,
) (reachability.Result, string, error) {
	member, err := p.store.Get(ctx, peerID)
	switch {
	case errors.Is(err, membership.ErrUnknownPeer):
		// Authenticated by certificate and pinned by the trust root, yet not
		// a row here. That is an operator problem rather than a network one,
		// and reporting it as unreachable would refuse an enrolment for the
		// wrong reason.
		return reachability.ResultUnknown, "", nil
	case err != nil:
		return reachability.ResultUnknown, "", err
	}
	if member.Endpoint == "" {
		return reachability.ResultUnknown, "", nil
	}
	address, ok := dialAddress(member.Endpoint)
	if !ok {
		// A unix:// endpoint, or something no normalisation rescues. A peer on
		// this host has no return path to prove, and a malformed row is a
		// configuration fault rather than a network one. Neither is evidence.
		return reachability.ResultUnknown, member.Endpoint, nil
	}

	timeout := p.timeout
	if timeout <= 0 {
		timeout = returnPathTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return reachability.ResultUnreachable, member.Endpoint, nil
	}
	_ = conn.Close()
	return reachability.ResultReachable, member.Endpoint, nil
}

// dialAddress reduces a recorded endpoint to the host:port a probe dials, or
// reports that there is nothing dialable in it.
func dialAddress(recorded string) (string, bool) {
	normalised, err := endpoint.Normalise(recorded)
	if err != nil {
		return "", false
	}
	u, err := url.Parse(normalised)
	if err != nil || u.Scheme != endpoint.Scheme || u.Host == "" {
		return "", false
	}
	if u.Port() == "" {
		return net.JoinHostPort(u.Hostname(), "443"), true
	}
	return u.Host, true
}

// newPeerSurface builds this node's mTLS peer listener (§26, ADR-0012, M4-05).
//
// It is always constructed and binds nothing unless peer.listen is set. That
// asymmetry is deliberate: constructing it proves at every startup that the
// identity on disk can produce a certificate, while binding it is an explicit
// decision by an operator who has a second site. A single-node deployment —
// `heyarr all` on a laptop, and the split-process acceptance path — therefore
// needs no certificate configuration of any kind, which is a requirement
// rather than a convenience: loopback must never have to authenticate itself
// to itself.
func (c *Controller) newPeerSurface(
	db *sqlite.DB, self identity.Identity, members *membership.Store, blobStore cas.Store,
	material *mtls.Material, peerHealth *health.Tracker,
) (*peerapi.Server, error) {
	// The catalog behind the peer surface's inventory route (M4-07) and its
	// catalog-snapshot route (§52, M4-13).
	//
	// A peer runs no control plane and cannot write control-plane rows
	// directly (ADR-0029): it reports what its disk holds, and the
	// controller's single writer records that. This is that writer — and it is
	// also the reader the snapshot is built from, which is why ONE catalog
	// serves both directions rather than two: the inventory a peer reports and
	// the snapshot it is issued are two views of the same state, and two
	// catalogs would be two event logs recording halves of one conversation.
	//
	// It gets its own event log for the same reason every other construction
	// in this file does — one log per process would be tidier and is a
	// refactor rather than this issue.
	peerEvents, err := events.New(events.Options{
		Writer: db.Writer(), Reader: db.Reader(), Logger: c.log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the event log for the peer surface: %w", err)
	}
	peerCatalog, err := catalog.New(catalog.Options{
		DB: db, Events: peerEvents,
		PeerName: c.cfg.Peer.Name, PeerSite: c.cfg.Peer.Site, Logger: c.log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the catalog for the peer surface: %w", err)
	}

	// Byte serving on the peer fabric (M4-09). The SAME handler the client API
	// mounts, over the same store, differing only in the credential that
	// reaches it — ADR-0013's "a contract, not an endpoint" is the reason there
	// is one handler here rather than a replication-shaped second one.
	//
	// This is the only place in the process where a replica's bytes leave the
	// machine, and the controller's own API is not on that path: a destination
	// dials this listener directly (ADR-0030, §32).
	blobHandler, err := blobs.New(blobs.Options{Store: blobStore, Logger: c.log})
	if err != nil {
		return nil, fmt.Errorf("controller: building the peer surface's blob handler: %w", err)
	}

	// Where this node holds control-plane backups pushed to it by the peers it
	// trusts (§50, M7-03). A different directory from the catalog snapshot, and
	// held inert — the store opens nothing it receives as a control plane.
	controlBackups := backupsync.NewStore(backupsync.ReceivedPathFor(c.cfg.DataDir), c.cfg.Backup.PeerRetain)

	// This peer's access leases, served for siblings to cache ahead of an outage
	// (§54, ADR-0048, #285). Signed with this node's identity, so a sibling
	// verifies them against the key it already pinned (ADR-0012) with no reach
	// back — the cross-site property. The same store's trust widens to enrolled
	// peers (Siblings), so it also honours a sibling's leases here.
	leaseSigner, err := identity.Signer(c.cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("controller: loading the identity key for access leases: %w", err)
	}
	leaseStore, err := leases.New(leases.Options{
		Writer: db.Writer(), Reader: db.Reader(), Events: peerEvents,
		Signer: leaseSigner, Siblings: siblingKeys{store: members},
	})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the access-lease store: %w", err)
	}

	// The encrypted personal-state sync backend (§42, §44, ADR-0049). Its own
	// single-writer store over the same controller database (ADR-0003 holds — one
	// writer per database, shared with the rest of the controller); it moves
	// ciphertext the peer cannot read. Wrapped in an adapter that translates the
	// store's not-found into the peer surface's own sentinel, so peerapi imports
	// no persistence.
	psStore, err := psstore.New(psstore.Options{Writer: db.Writer(), Reader: db.Reader(), Events: peerEvents})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the personal-state store for the peer surface: %w", err)
	}

	// The editorial catalog op log a sibling converges with (ADR-0073, #449).
	// Its own stateless handle over the same pools as the client API's — both
	// write catalog_ops through the single writer; the G-set converges however
	// the two instances interleave.
	catalogTomb, err := catalogtomb.New(catalogtomb.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		return nil, fmt.Errorf("controller: opening the catalog-tombstone store for the peer surface: %w", err)
	}

	// Two-site vault placement (ADR-0114): Mnemosyne's service answers a
	// sibling asking which blobs it wants kept there. heyarr's offers none, and
	// its route answers 503.
	peerDeps := service.PeerDeps{Config: c.cfg, DB: db, Events: peerEvents, Catalog: peerCatalog}
	placements := c.svc.PeerPlacements(peerDeps)
	// What this node did with the acquire ops a sibling signed (ADR-0119 #924
	// amendment): media fan-out, heyarr's service's. Mnemosyne's answers none,
	// and its route answers 503.
	fanOut := c.svc.PeerFanOut(peerDeps)

	srv, err := peerapi.New(peerapi.Options{
		Addr:       c.cfg.Peer.Listen,
		Material:   material,
		Members:    peerLookup{store: members},
		SelfPeerID: self.PeerID,
		// The encrypted personal-state sync routes (§42, §44). Opaque changes
		// only; the peer never decrypts one.
		State:         personalStateBackend{store: psStore},
		Inventory:     peerCatalog,
		ControlBackup: controlBackups,
		Snapshots:     snapshotSource{cat: peerCatalog, self: self.PeerID},
		ReturnPath:    returnPathProber{store: members},
		Blobs:         blobHandler,
		// The peer surface's own liveness observation (#184). Without it a
		// remote peer — which holds no bearer token and so never reaches the
		// client API's guard — could talk to this node all day without its
		// stored health ever leaving `unknown`.
		Liveness: peerLiveness(peerHealth),
		// The description of those same bytes (M5-05). The SAME catalogue the
		// inventory and snapshot routes use, read-only — one store of record,
		// and a manifest route reading a second one would be a second opinion
		// about what this node holds.
		Manifests: peerManifests{cat: peerCatalog},
		// What this node holds of a blob, whole or in part (M6, ADR-0042).
		// The same store the content route serves from, so availability and
		// bytes cannot disagree about what is here.
		Pieces: peerPieces{store: blobStore},
		// Whether this node takes part in swarms at all (§27, ADR-0042, #266).
		//
		// Default true, and the config method rather than the raw field so an
		// unmentioned key and a zero Peer mean the same thing. Turning it off
		// makes this node a WEB SEED: the content route is untouched, whole
		// blobs are served exactly as before, and the piece routes say so
		// permanently rather than looking broken.
		WebSeedOnly: !c.cfg.Peer.ServesPieces(),
		// This peer's access leases, for a sibling to cache (§54, #285). The
		// route serves signed tokens; a sibling verifies each against the
		// issuer's pinned key, not against this peer that served them.
		Leases: leaseStore,
		// The editorial catalog op log the two sites converge on (ADR-0073,
		// #449). GET/POST /catalog/ops exchange the G-set; each op is signed and
		// re-verified, so a sibling push writes no state it could not sign for.
		CatalogOps: catalogTomb,
		Placements: placements,
		FanOut:     fanOut,
		Logger:     c.log,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}
	return srv, nil
}

// siblingKeys adapts the peer membership store to leases.SiblingKeys: the pinned
// public keys of enrolled peers, which a lease may be verified against
// (ADR-0012). Self is excluded — a peer's own key is the lease signer, which the
// lease store adds itself; a malformed key is skipped rather than trusted.
type siblingKeys struct{ store *membership.Store }

func (s siblingKeys) PeerKeys(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	members, err := s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]ed25519.PublicKey, len(members))
	for _, m := range members {
		if m.IsSelf || len(m.PublicKey) != ed25519.PublicKeySize {
			continue
		}
		keys[identity.FormatPublicKey(m.PublicKey)] = m.PublicKey
	}
	return keys, nil
}

// peerMaterial builds this node's certificate material.
//
// It is separate from newPeerSurface because two things need it and one of
// them is built first: the peer LISTENER presents it, and the health probe
// DIALS with it (#184). Deriving it twice would be two certificates for one
// identity, which is not wrong so much as it is two places to get a lifetime
// wrong.
func (c *Controller) peerMaterial(self identity.Identity) (*mtls.Material, error) {
	// The private half, read here and nowhere else in the controller. It never
	// reaches Identity, a log field or a response body — it exists to sign one
	// certificate that is regenerated in memory and never written down.
	priv, err := identity.Signer(c.cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("controller: loading this peer's private key: %w", err)
	}
	material, err := mtls.NewMaterial(mtls.MaterialOptions{
		PrivateKey: priv,
		PeerID:     self.PeerID,
	})
	if err != nil {
		return nil, fmt.Errorf("controller: %w", err)
	}
	return material, nil
}

// peerLiveness converts a possibly-absent tracker into the interface the peer
// surface takes, for the reason liveness() does it for the client API: a typed
// nil pointer in an interface is not a nil interface, and the guard would read
// it as present and panic on the first peer request.
func peerLiveness(t *health.Tracker) peerapi.Liveness {
	if t == nil {
		return nil
	}
	return t
}

// peerPieces reports what this node holds of a blob, whole or in part — the
// question that makes a swarm possible (§23, ADR-0042, ADR-0043).
//
// # Two sources of truth, and they answer different halves
//
// A blob this node holds COMPLETELY is in the store, and its availability is
// every piece. A blob this node is still FETCHING has a sparsely written
// partial and a bitset beside it recording which pieces landed. There is no
// third case: a blob is held, being fetched, or unknown here.
//
// The store is asked first, because a complete blob's answer does not depend on
// any record having survived. A crash between the last piece landing and the
// bitset being written leaves a complete blob and a stale bitset, and asking
// the bitset first would report that blob as incomplete — which would have a
// peer fetch pieces of something this node could have served whole.
//
// # It computes nothing
//
// The geometry comes from the blob's SIZE, which the store already knows, so
// answering never reads a byte of content. That is what makes this safe behind
// a route any pinned member can call: a GET that had to read a 20 GB blob to
// answer would be a remote denial of service, exactly as ADR-0034 says of
// generating a manifest on demand.
type peerPieces struct{ store cas.Store }

// pieceProgressReader is the half of the store this adapter needs that
// cas.Store does not declare.
//
// A narrow interface asserted at the call site rather than a method added to
// cas.Store, because piece progress is M6's business and every other
// implementation of Store — and every test double — would otherwise have to
// grow a method it will never use. A store that does not offer it simply has no
// in-flight transfers to report, which is the honest answer for one that cannot
// stage them.
type pieceProgressReader interface {
	LoadPieceProgress(blob hashing.Hash) (string, error)
}

// partialPieceReader adds the lock-free read a serving node needs. Separate
// from pieceProgressReader because reporting and serving are different
// capabilities and a store might honestly offer one without the other.
type partialPieceReader interface {
	LoadPieceProgress(blob hashing.Hash) (string, error)
	ReadPartialAt(blob hashing.Hash, b []byte, off int64) (int, error)
}

var _ peerapi.PieceSource = peerPieces{}

// PieceAvailability satisfies [peerapi.PieceSource].
func (p peerPieces) PieceAvailability(
	ctx context.Context, blob hashing.Hash,
) (string, bool, error) {
	if p.store == nil {
		return "", false, nil
	}

	// Held whole? Then every piece, derived from the size.
	desc, err := p.store.Stat(ctx, blob)
	switch {
	case err == nil:
		g, gerr := pieces.For(desc.Size)
		if gerr != nil {
			// A zero-length blob has no pieces. Reported as "nothing to
			// exchange" rather than as an error: it is a real blob and a
			// session that wanted it should fetch it whole.
			return "", false, nil //nolint:nilerr // an empty blob is not a fault
		}
		have := pieces.NewAvailability(g.Count())
		for i := range g.Count() {
			have.Add(i)
		}
		return pieces.Encode(g, have), true, nil
	case errors.Is(err, cas.ErrNotFound):
		// Fall through to the in-flight case.
	default:
		return "", false, err
	}

	// Being fetched? Then whatever the bitset says, which is a HINT and is
	// carried verbatim — this adapter does not parse it, because ADR-0041
	// keeps a piece a transport detail and the control plane does not learn
	// what one is.
	reader, ok := p.store.(pieceProgressReader)
	if !ok {
		// No staging, so nothing in flight to report.
		return "", false, nil
	}
	progress, err := reader.LoadPieceProgress(blob)
	if err != nil {
		return "", false, err
	}
	if progress == "" {
		// Neither held nor in flight, or in flight with nothing landed yet.
		// The route answers 404 for the first; this collapses the second into
		// it, and that is a deliberate simplification — a peer with nothing
		// yet has nothing to offer either way, and distinguishing them would
		// mean keeping a record of transfers that have produced nothing.
		return "", false, nil
	}
	return progress, true, nil
}

// ReadPiece satisfies [peerapi.PieceSource].
//
// # The one place a wrong availability record hurts somebody else
//
// Everywhere else in M6 a bitset that overstates costs a wasted request and is
// caught by the destination's own verification. Here it would put half-written
// or absent bytes on the wire under the name of a piece. So this checks
// availability BEFORE reading, and the check is against the same record the
// availability route reports — not a second opinion that could disagree with
// what this node just told the caller it had.
//
// The ordering rule that makes the partial case safe is stated on
// cas.ReadPartialAt: a piece is recorded AFTER its bytes are written, so "the
// bitset says landed" implies "fully written", and a reader consulting the
// bitset first cannot observe a torn piece.
func (p peerPieces) ReadPiece(
	ctx context.Context, blob hashing.Hash, index int,
) ([]byte, error) {
	if p.store == nil {
		return nil, peerapi.ErrNoSuchPiece
	}

	// Held whole? Read the range straight out of the store. This is also §27's
	// web seed: a piece is a byte range, and a complete blob can serve any of
	// them.
	desc, err := p.store.Stat(ctx, blob)
	switch {
	case err == nil:
		g, gerr := pieces.For(desc.Size)
		if gerr != nil {
			return nil, peerapi.ErrNoSuchPiece
		}
		off, length, rerr := g.Range(index)
		if rerr != nil {
			return nil, peerapi.ErrNoSuchPiece
		}
		rsc, _, oerr := p.store.Open(ctx, blob)
		if oerr != nil {
			return nil, oerr
		}
		defer func() { _ = rsc.Close() }()
		if _, serr := rsc.Seek(off, io.SeekStart); serr != nil {
			return nil, serr
		}
		buf := make([]byte, length)
		if _, rerr := io.ReadFull(rsc, buf); rerr != nil {
			return nil, rerr
		}
		return buf, nil
	case errors.Is(err, cas.ErrNotFound):
		// Fall through to the in-flight case.
	default:
		return nil, err
	}

	// Being fetched? Serve only what the record says landed.
	reader, ok := p.store.(partialPieceReader)
	if !ok {
		return nil, peerapi.ErrNoSuchPiece
	}
	encoded, err := reader.LoadPieceProgress(blob)
	if err != nil {
		return nil, err
	}
	if encoded == "" {
		return nil, peerapi.ErrNoSuchPiece
	}

	// The geometry comes from the SIZE the record carries, not from a length
	// this node could measure: a partial's length is a high-water mark and says
	// nothing about the blob's true size (ADR-0043). The size is what makes the
	// division exact, including the short last piece.
	g, have, err := pieces.Decode(encoded)
	if err != nil {
		return nil, err
	}
	if !have.Has(index) {
		return nil, peerapi.ErrNoSuchPiece
	}
	off, length, err := g.Range(index)
	if err != nil {
		return nil, peerapi.ErrNoSuchPiece
	}
	buf := make([]byte, length)
	if _, err := reader.ReadPartialAt(blob, buf, off); err != nil {
		return nil, err
	}
	return buf, nil
}

// personalStateBackend adapts the personal-state store to peerapi.StateStore. Its
// only job beyond forwarding is to translate the store's ErrUnknownSpace into the
// peer surface's own ErrNoSuchSpace sentinel, so the peer API package needs no
// import of persistence to answer a 404 for a space it does not hold. Everything
// it moves is opaque: it never decrypts a change.
type personalStateBackend struct{ store *psstore.Store }

func (p personalStateBackend) HeadsFor(ctx context.Context, spaceID string) ([]string, error) {
	// The pinned base's frontier rides with the heads, so a sibling does not
	// resend what this peer compacted (#682).
	heads, err := p.store.OfferedHeads(ctx, spaceID)
	return heads, translateStateErr(err)
}

func (p personalStateBackend) ChangesFor(ctx context.Context, spaceID string) ([]protocol.EncryptedChange, error) {
	changes, err := p.store.ChangesFor(ctx, spaceID)
	return changes, translateStateErr(err)
}

func (p personalStateBackend) PutChange(ctx context.Context, ch protocol.EncryptedChange) error {
	return translateStateErr(p.store.PutChange(ctx, ch))
}

func (p personalStateBackend) PutSpace(ctx context.Context, spaceID, kind string) error {
	_, err := p.store.PutSpace(ctx, spaceID, spaces.Kind(kind))
	return translateStateErr(err)
}

func (p personalStateBackend) PutWrappedKey(ctx context.Context, spaceID, recipient string, wrapped []byte, epoch int) error {
	_, err := p.store.PutWrappedKey(ctx, spaceID, recipient, wrapped, epoch)
	return translateStateErr(err)
}

func (p personalStateBackend) PutKeyHistory(ctx context.Context, spaceID string, epoch int, sealedPrev []byte) error {
	return translateStateErr(p.store.PutKeyHistory(ctx, spaceID, epoch, sealedPrev))
}

func (p personalStateBackend) LatestSnapshotFor(ctx context.Context, spaceID string) (protocol.EncryptedSnapshot, bool, error) {
	snap, ok, err := p.store.LatestSnapshotFor(ctx, spaceID)
	return snap, ok, translateStateErr(err)
}

func (p personalStateBackend) PutSnapshot(ctx context.Context, snap protocol.EncryptedSnapshot) error {
	return translateStateErr(p.store.PutSnapshot(ctx, snap))
}

func (p personalStateBackend) HeldChanges(ctx context.Context, spaceID string, ids []string) ([]string, error) {
	held, err := p.store.HeldChanges(ctx, spaceID, ids)
	return held, translateStateErr(err)
}

func (p personalStateBackend) Base(ctx context.Context, spaceID string) (protocol.EncryptedSnapshot, bool, error) {
	base, ok, err := p.store.Base(ctx, spaceID)
	return base, ok, translateStateErr(err)
}

func (p personalStateBackend) PinBase(ctx context.Context, spaceID, snapshotID string) (bool, error) {
	pinned, err := p.store.PinBase(ctx, spaceID, snapshotID)
	return pinned, translateStateErr(err)
}

// translateStateErr maps the store's sentinels into the peer surface's own, so
// peerapi answers 404/409/400 without importing persistence: an unknown space
// becomes ErrNoSuchSpace; a wrap at a superseded or unreached key epoch, or a
// forked history row, becomes its key-epoch sentinel (ADR-0103); and a malformed
// push (bad kind, empty recipient, wrapped or sealed bytes, a bad epoch) becomes
// ErrInvalidState.
func translateStateErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, psstore.ErrUnknownSpace):
		return peerapi.ErrNoSuchSpace
	case errors.Is(err, psstore.ErrStaleKeyEpoch),
		// A replicated copy for an executor this node has not granted the
		// space (ADR-0104) is skipped like a superseded one: never resurrected.
		errors.Is(err, psstore.ErrServiceRecipientUngranted):
		return fmt.Errorf("%w: %w", peerapi.ErrKeySuperseded, err)
	case errors.Is(err, psstore.ErrFutureKeyEpoch):
		return fmt.Errorf("%w: %w", peerapi.ErrKeyEpochAhead, err)
	case errors.Is(err, psstore.ErrKeyHistoryConflict):
		return fmt.Errorf("%w: %w", peerapi.ErrKeyHistoryFork, err)
	case errors.Is(err, psstore.ErrUnknownSnapshot):
		return fmt.Errorf("%w: %w", peerapi.ErrSnapshotNotHeld, err)
	case errors.Is(err, psstore.ErrBaseNotCovering):
		return fmt.Errorf("%w: %w", peerapi.ErrBaseNotCovering, err)
	case errors.Is(err, spaces.ErrUnknownKind),
		errors.Is(err, psstore.ErrEmptyRecipient),
		errors.Is(err, psstore.ErrEmptyWrapped),
		errors.Is(err, psstore.ErrEmptySealedPrev),
		errors.Is(err, psstore.ErrInvalidKeyEpoch):
		return fmt.Errorf("%w: %w", peerapi.ErrInvalidState, err)
	default:
		return err
	}
}

// fullPeerLister enumerates the trusted Full Peers encrypted personal state
// replicates to (§37, §45). It is read fresh every reconcile — a peer removed
// from membership simply stops appearing, which is the whole of ADR-0012's
// revocation. It mirrors backupsync.FullPeerTargets, in replication's own Target
// type so that package need not import the CAS-replication one.
type fullPeerLister struct {
	members *membership.Store
	self    string
}

func (l fullPeerLister) FullPeerTargets(ctx context.Context) ([]replication.Target, error) {
	ms, err := l.members.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("controller: listing peers for personal-state replication: %w", err)
	}
	var targets []replication.Target
	for _, m := range ms {
		if m.IsSelf || m.Mode != "full" {
			continue
		}
		targets = append(targets, replication.Target{
			Peer:     mtls.Peer{PeerID: m.PeerID, Name: m.Name, PublicKey: m.PublicKey},
			Endpoint: m.Endpoint,
		})
	}
	return targets, nil
}
