package trust

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rarebit-one/heyarr-core/fabric/peer/endpoint"
	"github.com/rarebit-one/heyarr-core/fabric/peer/identity"
	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/paging"
	"github.com/rarebit-one/heyarr-core/internal/api/problem"
	"github.com/rarebit-one/heyarr-core/internal/domain/replication"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
)

// Peer enrolment (§26, ADR-0012, M4-04).
//
// Enrolment is operator-mediated and explicit. There is no discovery endpoint,
// no join token and no "register me" a peer can call on its own behalf — an
// operator reads the other node's public key out of `heyarr peers` at that
// site and posts it here, and the operator at the other site does the same in
// the other direction. Two nodes, two commands.
//
// These are the only two routes that change who this deployment trusts, which
// is why they are admin rather than write: a `write` token that could enrol a
// peer could hand the whole library to a machine of its choosing, and one that
// could remove a peer could sever a site.

// peerFromMember renders a membership record as the wire shape. It goes
// through the same struct the list endpoint scans into, so an enrolment
// response and a subsequent list cannot disagree about the same peer.
func peerFromMember(m membership.Member) Peer {
	p := Peer{
		ID:         m.PeerID,
		Name:       m.Name,
		Site:       m.Site,
		Mode:       m.Mode,
		IsSelf:     m.IsSelf,
		CreatedAt:  m.CreatedAt,
		EnrolledAt: m.EnrolledAt,
		Health:     m.Health,
	}
	if !m.LastSeenAt.IsZero() {
		lastSeen := m.LastSeenAt
		p.LastSeenAt = &lastSeen
	}
	if m.Endpoint != "" {
		endpoint := m.Endpoint
		p.Endpoint = &endpoint
	}
	if len(m.PublicKey) > 0 {
		rendered := identity.FormatPublicKey(m.PublicKey)
		p.PublicKey = &rendered
	}
	return p
}

// createPeerRequest is the POST /peers body.
//
// PublicKey is required and there is no variant of this shape without it. A
// body carrying only a name and an endpoint would be a request to trust
// whatever answers at that address — trust on first use — and the way to keep
// that from being built is to make it unspellable rather than to validate it
// away later.
type createPeerRequest struct {
	Name string `json:"name"`
	Site string `json:"site"`
	Mode string `json:"mode"`
	// Endpoint is where to reach the peer. It is not identity: posting the
	// same public key with a different endpoint moves it, and the peer's id,
	// its enrolment time and everything referring to it are unaffected.
	//
	// It is validated and normalised on the way in (#169): a bare host:port
	// becomes https://host:port, because the inter-peer path is mutually
	// authenticated TLS (ADR-0012). http:// is refused rather than upgraded;
	// a unix:// socket is accepted for a peer on this host. Anything that
	// could not be dialled is refused here rather than by whatever first
	// tries to use it. Empty is legitimate and means "not known yet".
	Endpoint string `json:"endpoint"`
	// PublicKey is who the peer is, as "ed25519:<64 hex characters>" — the
	// exact string the other site's `heyarr peers` prints.
	PublicKey string `json:"public_key"`
}

func (a *API) createPeer(w http.ResponseWriter, r *http.Request) {
	var body createPeerRequest
	if !decodeOr400(w, r, &body) {
		return
	}
	if err := required("name", body.Name); err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}
	if err := required("public_key", body.PublicKey); err != nil {
		httpapi.Fail(w, r, problem.BadRequest(
			err.Error()+"; a peer is registered by its public key, not by its address (ADR-0012)"))
		return
	}
	pub, err := identity.ParsePublicKey(body.PublicKey)
	if err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}
	// The endpoint is checked HERE — at the boundary an operator writes
	// through — rather than in the store or by whatever first dials it (#169).
	// Registration is idempotent on the key, so a re-registration carrying a
	// typo replaces a WORKING endpoint, and nothing dials a peer until
	// replication does: the mistake would be met long after this request
	// answered 201.
	//
	// Absent stays absent. A peer may be enrolled by its key before anyone
	// knows where it will live, and `peers ping` says so plainly.
	if raw := strings.TrimSpace(body.Endpoint); raw != "" {
		normalised, epErr := endpoint.Normalise(raw)
		if epErr != nil {
			httpapi.Fail(w, r, problem.BadRequest(epErr.Error()))
			return
		}
		body.Endpoint = normalised
	}

	result, err := a.membership.Register(r.Context(), membership.Registration{
		Name:     body.Name,
		Site:     body.Site,
		Mode:     body.Mode,
		Endpoint: body.Endpoint,
		// Never true from the API. The self peer is created by this node's own
		// startup (ADR-0010) and there is no operation that promotes another
		// machine to being this one.
		IsSelf:    false,
		PublicKey: pub,
	})
	if err != nil {
		a.failMembership(w, r, err)
		return
	}

	// 201 only for an actual enrolment. A re-registration that moved an
	// endpoint created nothing, and a client that treated 201 as "a new peer
	// joined" would count the same peer twice.
	if result.Transition == membership.TransitionEnrolled {
		w.Header().Set("Location", httpapi.APIPrefix+"/peers/"+result.Member.PeerID)
		a.write(w, r, http.StatusCreated, peerFromMember(result.Member))
		return
	}
	a.write(w, r, http.StatusOK, peerFromMember(result.Member))
}

// getPeer resolves by id or by name.
//
// Both, because an operator holds whichever of the two they were shown, and a
// lookup that accepted only the id would send them to the list first — which
// is the step that gets skipped when the thing being looked up is about to be
// removed.
func (a *API) getPeer(w http.ResponseWriter, r *http.Request) {
	m, err := a.membership.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		a.failMembership(w, r, err)
		return
	}
	peer := peerFromMember(m)
	snapshot, err := a.peerSnapshot(r.Context(), m.PeerID)
	if err != nil {
		a.fail(w, r, "peer", err)
		return
	}
	peer.Snapshot = snapshot
	a.write(w, r, http.StatusOK, peer)
}

// peerSnapshot renders the peer's catalog snapshot state, or nil when it has
// none (§52, §53, M4-13).
//
// It is attached to the single-peer view rather than to the list for a reason
// that is about the question rather than about N+1: "how stale is this peer?"
// is asked about ONE peer, while the list is what an operator scans to find
// the peer to ask about. `heyarr peers show` is where the answer belongs.
//
// A nil return is "there is no snapshot", and it is deliberately not a
// PeerSnapshot with a zero version. See the field comment on Peer.Snapshot.
func (a *API) peerSnapshot(ctx context.Context, peerID string) (*PeerSnapshot, error) {
	if a.ledger == nil {
		// A deployment with no catalogue wired cannot answer the question, and
		// the honest answer to a question you cannot answer is not "no".
		// Nothing in the controller constructs the API this way; the fixtures
		// in this package's own tests do.
		return nil, nil
	}
	rec, err := a.ledger.PeerSnapshot(ctx, peerID)
	switch {
	case errors.Is(err, corestore.ErrNoPeerSnapshot):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return a.renderSnapshot(rec), nil
}

// renderSnapshot is the one place a SnapshotRecord becomes the wire shape, so
// the single-peer view and the collection cannot disagree about the same
// snapshot.
func (a *API) renderSnapshot(rec corestore.SnapshotRecord) *PeerSnapshot {
	return &PeerSnapshot{
		ControllerID:  rec.ControllerID,
		Version:       rec.Version,
		GeneratedAt:   rec.GeneratedAt,
		Kind:          rec.Kind,
		Rows:          rec.RowCount,
		ContentDigest: rec.ContentDigest,
		AgeSeconds:    rec.Age(a.now()).Seconds(),
	}
}

// attachSnapshots fills in the snapshot state for a page of peers.
//
// The collection carries it as well as the single-peer view because "which of
// my peers is stale?" is a question about all of them at once — and because a
// field that were present-but-always-null on the list would be worse than
// absent: a client would read "no snapshot" from a view that simply had not
// looked.
func (a *API) attachSnapshots(ctx context.Context, peers []Peer) ([]Peer, error) {
	if a.ledger == nil || len(peers) == 0 {
		return peers, nil
	}
	records, err := a.ledger.AllPeerSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	for i := range peers {
		if rec, ok := records[peers[i].ID]; ok {
			peers[i].Snapshot = a.renderSnapshot(rec)
		}
	}
	return peers, nil
}

// deletePeer revokes membership (ADR-0012).
//
// It returns the record it removed rather than 204, so that an operator — and
// the acceptance script — can see exactly which key stopped being trusted. A
// bare 204 makes "did I revoke the right peer?" a question answered by reading
// the list you just changed.
func (a *API) deletePeer(w http.ResponseWriter, r *http.Request) {
	m, err := a.membership.Remove(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		a.failMembership(w, r, err)
		return
	}
	// The peer is gone, so is every transfer queued to it (#658). Not in the
	// removal's transaction — membership and the queue are separate stores —
	// and not a reason to fail a removal that has already happened: a job this
	// misses is refused, before it moves a byte, by the handler.
	if n, err := a.cancelTransfersTo(r.Context(), m.PeerID); err != nil {
		a.log.Warn("could not cancel the transfers queued to a removed peer; each will fail "+
			"permanently when claimed", "peer_id", m.PeerID, "error", err)
	} else if n > 0 {
		a.log.Info("cancelled the transfers queued to a removed peer", "peer_id", m.PeerID, "jobs", n)
	}
	a.write(w, r, http.StatusOK, peerFromMember(m))
}

// cancelTransfersTo ends every pending replicate_blob whose destination is
// peerID. A payload that does not decode is left alone: it is not this
// function's to judge, and the handler will fail it on its own terms.
func (a *API) cancelTransfersTo(ctx context.Context, peerID string) (int, error) {
	return a.jobs.CancelPending(ctx, replication.ReplicateBlobJobType, func(j jobs.Job) bool {
		var p replication.ReplicateBlobPayload
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return false
		}
		return p.DestinationPeerID == peerID
	}, "cancelled: the destination peer "+peerID+" was removed")
}

// reconcilePeer is POST /api/v1/peers/{id}/reconcile (§19, §57, M4-08).
//
// Enqueues the cycle rather than running it, exactly as
// POST /desired/{id}/reconcile does and for the same reason: reconciling is a
// job (invariant 4, ADR-0002), and the worker that runs it may be another
// process. The endpoint says "please look at this peer" and answers 202 rather
// than pretending to be the worker.
//
// It exists because a beat every five minutes is the wrong latency for the
// moment an operator has just enrolled a peer, or restored one from backup and
// wants to know what it is missing. §57 asks for reconciliation on a beat AND
// on demand; this is the on-demand half.
//
// `write` rather than `admin`, unlike the two enrolment routes above. It
// changes nothing about who is trusted — it asks the fabric to notice now what
// it would notice five minutes later anyway.
func (a *API) reconcilePeer(w http.ResponseWriter, r *http.Request) {
	// Resolved through membership first, so an unknown peer is a 404 here
	// rather than a job that runs, finds no such Full Peer and succeeds having
	// done nothing. The scope goes into the payload as the RESOLVED id, never
	// as the path parameter: getPeer accepts a name too, and a job carrying a
	// name would diff against a peer set keyed by id and silently match
	// nothing.
	m, err := a.membership.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		a.failMembership(w, r, err)
		return
	}
	job, err := a.jobs.Enqueue(r.Context(), jobs.EnqueueOptions{
		Type:      replication.ReconcilePeerJobType,
		Payload:   replication.ReconcilePeerPayload{PeerID: m.PeerID},
		DedupeKey: replication.ScopedReconcilePeerDedupeKey(m.PeerID),
	})
	if err != nil {
		a.fail(w, r, "job", err)
		return
	}
	a.write(w, r, http.StatusAccepted, map[string]string{
		"peer_id": m.PeerID,
		"job_id":  job.ID,
		"status":  "queued",
	})
}

// failMembership maps each refusal to the status that tells a client what to do
// about it. They are enumerated rather than collapsed into "400 on anything
// from the membership package": a name collision is fixable by choosing another
// name, a key collision means the operator pasted the wrong site's key, and
// removing self is not fixable at all.
func (a *API) failMembership(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, membership.ErrMalformedKey):
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
	case errors.Is(err, membership.ErrUnknownPeer):
		httpapi.Fail(w, r, problem.NotFound(err.Error()))
	case errors.Is(err, membership.ErrKeyRegistered),
		errors.Is(err, membership.ErrNameTaken),
		errors.Is(err, membership.ErrSelfExists),
		errors.Is(err, membership.ErrSelfRemoval):
		httpapi.Fail(w, r, problem.Conflict(err.Error()))
	default:
		a.fail(w, r, "peer", err)
	}
}

// Peer is a node in the instance.
//
// PublicKey is the peer's Ed25519 identity, rendered as "ed25519:<hex>" — the
// same algorithm-prefixed shape as a blob digest, so the two are not mistaken
// for each other in a terminal. It is null for a peer that has not established
// an identity yet (M4-03).
//
// It is a PUBLIC key and is safe here by construction: the private half lives
// in a 0600 file in the data directory and is never read by the API layer at
// all. An operator enrolling this node at another site needs a value to copy,
// and "read it out of SQLite" is not an answer.
type Peer struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Site      string    `json:"site"`
	Mode      string    `json:"mode"`
	Endpoint  *string   `json:"endpoint"`
	PublicKey *string   `json:"public_key"`
	IsSelf    bool      `json:"is_self"`
	CreatedAt time.Time `json:"created_at"`
	// EnrolledAt is when this peer was admitted to the fabric (M4-04). For the
	// self peer it equals CreatedAt; for anything else it is the moment an
	// operator pinned its key. Revocation is deletion (ADR-0012), so a peer
	// removed and re-enrolled has a NEW id and a new enrolled_at — which is
	// what makes this field the answer to "has membership changed?" rather
	// than a duplicate of created_at.
	EnrolledAt time.Time `json:"enrolled_at"`
	// Health is reachability: unknown, reachable or unreachable (§31, §32,
	// M4-10). It is observed rather than declared — a peer is reachable
	// because it answered something recently, not because it said so — and
	// unreachable means silence past the window rather than a failed request.
	Health string `json:"health"`
	// LastSeenAt is when this peer last answered anything, or null if it never
	// has. It ships beside Health rather than instead of it because
	// "unreachable" alone is a status nobody can act on: it does not say
	// whether to go and reboot something or to wait twenty seconds. Same
	// argument as PlacementVerdict.Missing.
	LastSeenAt *time.Time `json:"last_seen_at"`
	// Snapshot is the peer's materialised catalog snapshot (§52, M4-13), or
	// null when this controller has never issued it one.
	//
	// Explicitly null rather than an omitted key, and explicitly null rather
	// than a zero object. "This peer holds a snapshot of an empty library" and
	// "this peer holds no snapshot" are different answers — in Milestone 7 one
	// means the library is empty and the other means the peer cannot help you
	// — and a client that had to distinguish them by inspecting a row count
	// would eventually get it wrong during an outage, which is the only time
	// it matters.
	Snapshot *PeerSnapshot `json:"snapshot"`
}

// PeerSnapshot is what a peer's catalog snapshot is a fact ABOUT: which
// controller, which version, and how old (§52, §53).
//
// Age ships computed rather than left to the client. A client subtracting
// generated_at from its own clock is a client reporting staleness against a
// clock that is not the controller's — and §53's "conservative rather than
// unavailable" turns on that number being right.
type PeerSnapshot struct {
	// ControllerID is the controller whose catalogue this snapshot is of.
	ControllerID string `json:"controller_id"`
	// Version increases monotonically for this peer.
	Version int64 `json:"version"`
	// GeneratedAt is when the controller read the catalogue.
	GeneratedAt time.Time `json:"generated_at"`
	// Kind is "full" or "incremental" — which path produced this one.
	Kind string `json:"kind"`
	// Rows is how many rows it carries, across every covered table.
	Rows int64 `json:"rows"`
	// ContentDigest fingerprints the contents, so two snapshots can be
	// compared without shipping either.
	ContentDigest string `json:"content_digest"`
	// AgeSeconds is how old the snapshot is, measured against the
	// controller's clock.
	AgeSeconds float64 `json:"age_seconds"`
}

const peerColumns = `id, name, site, mode, endpoint, public_key, is_self, created_at, enrolled_at, health, last_seen_at`

func scanPeer(row interface{ Scan(...any) error }) (Peer, error) {
	var p Peer
	var endpoint sql.NullString
	var publicKey []byte
	var isSelf int
	var created string
	var enrolled sql.NullString
	var lastSeen sql.NullString
	if err := row.Scan(&p.ID, &p.Name, &p.Site, &p.Mode, &endpoint, &publicKey, &isSelf,
		&created, &enrolled, &p.Health, &lastSeen); err != nil {
		return Peer{}, err
	}
	// Reachability comes from the stored column rather than being re-derived
	// here from last_seen_at: the API and a peer.health_changed event must not
	// be able to disagree about the same peer (M4-10).
	p.LastSeenAt = parseNullTime(lastSeen)
	p.Endpoint = nullString(endpoint)
	// Rendered, not raw. The column is a BLOB and JSON would base64 it into
	// something an operator cannot compare by eye with what the other site
	// shows them; the prefix says which algorithm produced it (ADR-0012).
	if len(publicKey) > 0 {
		rendered := identity.FormatPublicKey(publicKey)
		p.PublicKey = &rendered
	}
	p.IsSelf = isSelf == 1
	p.CreatedAt = parseTime(created)
	// A row written before 00020 has no enrolment time of its own. Falling
	// back to created_at is right rather than lenient: for a peer that predates
	// the column, the row appearing IS when it was admitted.
	p.EnrolledAt = p.CreatedAt
	if enrolled.Valid {
		p.EnrolledAt = parseTime(enrolled.String)
	}
	return p, nil
}

// listPeers pages by name, which is unique.
//
// There is exactly one peer in Milestone 1 and this is a paginated collection
// anyway (ADR-0010): a client written against a single-object response would
// have to be rewritten for Milestone 4, and every such rewrite is a client that
// silently keeps showing one peer instead.
func (a *API) listPeers(w http.ResponseWriter, r *http.Request) {
	q, err := paging.Parse(r, "peers", 1, paging.MaxLimit)
	if err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}

	where := []string{"1 = 1"}
	args := []any{}
	if v, err := paging.OneOf(r, "mode", "full", "partial", "cache", "archive", "compute"); err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	} else if v != "" {
		where = append(where, "mode = ?")
		args = append(args, v)
	}
	if q.Cursor != nil {
		where = append(where, "name > ?")
		args = append(args, q.Cursor[0])
	}
	args = append(args, q.Limit+1)

	//nolint:gosec // the query is assembled only from the literal fragments above; every value is bound
	stmt := `SELECT ` + peerColumns + ` FROM peers WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY name ASC LIMIT ?`

	rows, err := a.reader.QueryContext(r.Context(), stmt, args...)
	if err != nil {
		a.fail(w, r, "peer", err)
		return
	}
	defer func() { _ = rows.Close() }()

	var peers []Peer
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			a.fail(w, r, "peer", err)
			return
		}
		peers = append(peers, p)
	}
	if err := rows.Err(); err != nil {
		a.fail(w, r, "peer", err)
		return
	}
	// The snapshot state (§52, M4-13) is attached after the page is scanned,
	// in one query rather than one per row.
	if peers, err = a.attachSnapshots(r.Context(), peers); err != nil {
		a.fail(w, r, "peer", err)
		return
	}
	a.write(w, r, http.StatusOK, paging.NewPage(peers, q.Limit,
		func(x Peer) []string { return []string{x.Name} }, "peers"))
}

// maxRequestBody bounds what a client may send to a write endpoint, as the
// resource API bounds it: every body here is a handful of short fields, and an
// unbounded json.Decode on a request body is a memory exhaustion primitive.
const maxRequestBody = 1 << 20

// decodeOr400 decodes the request body into v with httpapi.DecodeJSON's
// strictness and the size bound above. When it cannot, it has already answered
// with a 400 naming what was wrong, and the handler returns.
func decodeOr400(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := httpapi.DecodeJSON(w, r, v, maxRequestBody); err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return false
	}
	return true
}

// required checks a mandatory string field.
func required(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", name)
	}
	return nil
}

// timeFormat is how every timestamp is stored (ADR-0017).
const timeFormat = time.RFC3339Nano

// parseTime reads a stored timestamp. A value that will not parse is a corrupt
// row rather than a client error, and the zero time makes that visible in the
// response instead of failing the whole request.
func parseTime(s string) time.Time {
	t, err := time.Parse(timeFormat, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func parseNullTime(ns sql.NullString) *time.Time {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	t := parseTime(ns.String)
	return &t
}

func nullString(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	s := ns.String
	return &s
}
