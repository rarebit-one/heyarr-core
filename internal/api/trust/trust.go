// Package trust serves the two trust-root routes both services carry: peer
// membership (§26, ADR-0012, M4-04) and the device tombstone (§40, ADR-0048,
// #914).
//
// heyarr mounts them inside its resource API's table (internal/api/resources
// calls MountPeers and MountDeviceRevocation from its own Mount), and Mnemosyne
// mounts them on their own beside the personal-state routes (ADR-0107). They
// live here rather than in the resource API so that Mnemosyne builds on the
// same handlers without linking the resource API and the render, playback and
// routing machinery it imports (#954).
//
// It is mounted onto the HTTP foundation through httpapi.MountFunc like every
// other client surface, so each route inherits the middleware chain and the
// `read` scope floor; a route that needs more says so at the route.
package trust

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/paging"
	"github.com/rarebit-one/heyarr-core/internal/api/problem"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/deviceauth"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
)

// Options configure the trust routes.
type Options struct {
	// DB is the controller database. The peer list reads from its reader pool.
	DB *sqlite.DB
	// Jobs enqueues reconcile on demand and cancels the transfers queued to a
	// removed peer.
	Jobs *jobs.Queue
	// Ledger reports each peer's catalog snapshot state (§52, M4-13), from
	// the shared ledger (#959). Optional: nil leaves `snapshot` null on every
	// peer.
	Ledger *corestore.Store
	// Membership is the peer fabric's trust root (ADR-0012, M4-04). It backs
	// enrolment and revocation.
	//
	// Optional: a nil store leaves the membership-changing routes unmounted
	// rather than mounted and broken. A deployment that cannot enrol a peer is
	// a deployment with one peer, which is the state ADR-0010 has shipped for
	// three milestones — and an endpoint that exists and 500s is worse than one
	// that is not there.
	Membership *membership.Store
	// Identities is the device-identity trust root (§40, ADR-0048). Optional
	// like Membership: a nil store leaves the device tombstone unmounted.
	Identities *deviceauth.Store
	Logger     *slog.Logger
	// Now is injected so a snapshot's age is a fixed value in a test.
	Now func() time.Time
}

// API holds the handlers.
type API struct {
	reader     *sql.DB
	jobs       *jobs.Queue
	ledger     *corestore.Store
	membership *membership.Store
	identities *deviceauth.Store
	log        *slog.Logger
	now        func() time.Time
}

// New constructs the trust routes.
func New(opts Options) (*API, error) {
	if opts.DB == nil {
		return nil, errors.New("trust: a database is required")
	}
	if opts.Jobs == nil {
		return nil, errors.New("trust: a job queue is required")
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &API{
		reader:     opts.DB.Reader(),
		jobs:       opts.Jobs,
		ledger:     opts.Ledger,
		membership: opts.Membership,
		identities: opts.Identities,
		log:        log.With("component", "api"),
		now:        now,
	}, nil
}

// MountPeers registers the peer-membership routes (§26, ADR-0012, M4-04) on
// their own, so a profile that carries no library can still enrol a sibling.
//
// The personal profile (ADR-0107) needs exactly this from heyarr's resource
// table: the peer fabric — the mTLS surface, the encrypted-state replication
// beat, reconcile_peer and replicate_blob — is built on both profiles, and
// membership is the only way a sibling becomes a destination for any of it. A
// node that serves the fabric but cannot be told who its sibling is has
// replication as dead code. The resource API's Mount calls this too, so the
// media profile's route table is exactly what it was.
//
// Peer membership is admin in both directions, and for a stronger reason than
// tokens are. Membership is the ONLY trust root in the inter-peer path: a
// credential that could enrol a peer could hand a complete replica of the
// library to a machine of its choosing, and one that could remove a peer could
// sever a site. Reading the list stays `read` (the router's floor) — it is what
// an operator copies a public key out of.
func (a *API) MountPeers(r chi.Router) {
	r.Get("/peers", a.listPeers)
	if a.membership != nil {
		r.Get("/peers/{id}", a.getPeer)
		r.With(httpapi.RequireScope(auth.ScopeAdmin)).Post("/peers", a.createPeer)
		r.With(httpapi.RequireScope(auth.ScopeAdmin)).Delete("/peers/{id}", a.deletePeer)
		// Convergence on demand (§19, §57, M4-08). `write`, not `admin`: it
		// changes nothing about who is trusted, it only asks the fabric to
		// notice now what the beat would notice within five minutes.
		r.With(httpapi.RequireScope(auth.ScopeWrite)).
			Post("/peers/{id}/reconcile", a.reconcilePeer)
	}
}

// MountDeviceRevocation registers the device tombstone (DELETE
// /identities/devices/{key}) on its own, so the personal profile (ADR-0107,
// #914) can revoke one of a user's devices without carrying the rest of the
// identity admin surface.
//
// Mnemosyne enrols devices (POST /enrol, ADR-0067) and pins users from the
// host (`admin user pin`), so it needs no remote pinning route; but an app
// that is uninstalled leaves an admission that stays valid until it expires,
// and the only way to end it early is this peer's tombstone. Without it,
// `mnemosyne device revoke` has nothing to call, and the re-key that follows
// it never runs. The resource API's Mount calls this too, so the media
// profile's route table is exactly what it was. Admin, like every identity
// route: ending a device's trust is as much a trust decision as granting it.
//
// The {key} is any reference the store resolves (deviceauth.ResolveDevice):
// the rendered key, its bare hex, or the device identity id.
func (a *API) MountDeviceRevocation(r chi.Router) {
	if a.identities != nil {
		r.With(httpapi.RequireScope(auth.ScopeAdmin)).Delete("/identities/devices/{key}", a.revokeIdentityDevice)
	}
}

// write renders a successful JSON response with the client API's encoder
// (HTML escaping off — see paging.Marshal).
func (a *API) write(w http.ResponseWriter, r *http.Request, status int, body any) {
	httpapi.WriteJSONWith(w, r, a.log, status, body, paging.Marshal)
}

// fail maps an internal error onto a problem document and writes it, as the
// resource API does: "no such row" is a 404, anything else is logged with the
// request id and answered 500.
func (a *API) fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	httpapi.Fail(w, r, a.problemFor(r.Context(), what, err))
}

func (a *API) problemFor(ctx context.Context, what string, err error) *problem.Problem {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, jobs.ErrNotFound) || errors.Is(err, auth.ErrNotFound) {
		return problem.NotFound("no " + what + " with that identifier")
	}
	a.log.Error("a request failed",
		"request_id", httpapi.RequestIDFrom(ctx), "resource", what, "error", err)
	return problem.Internal()
}
