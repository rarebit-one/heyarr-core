// Package personalstate is the DEVICE-facing side of the encrypted personal-state
// plane (§38, §40, §42, ADR-0049): the /api/v1 routes a device calls to push the
// opaque things it minted client-side — an EncryptedSpace, the wrapped copies of
// its key, and the encrypted CRDT changes — to the peer that stores them, and to
// fetch them back.
//
// Everything this API moves is opaque to the server. The space key is minted and
// wrapped on the device (client.Manager), never here; the peer stores wrapped
// keys it cannot unwrap and ciphertext changes it cannot read (Invariant 6). This
// package is a thin HTTP skin over internal/personalstate/store, which is exactly
// the boundary Invariant 4 wants: a device talks to its peer over HTTP, not an
// in-process pointer, so the same call works whether the device is this machine's
// CLI or a phone across the house (#330).
//
// It deliberately imports the store but NOT the client-side unwrap path or the
// CRDT model: the server has no way to turn a stored byte into plaintext, and
// this package adds none.
package personalstate

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/problem"
	"github.com/rarebit-one/heyarr-core/internal/auth"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaces"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/store"
)

// API serves the device-facing personal-state routes over an already-open peer
// store. A nil store is not constructible — New requires one — so unlike the peer
// surface's optional backends these routes are mounted only when the plane is
// wired, which it always is on a controller (the store is cheap and stateless).
type API struct {
	store      *store.Store
	replicator Replicator
	authorizer RecipientAuthorizer
	principals PrincipalResolver
	recipients PrincipalRecipients
	members    MemberResolver
	memberW    httpapi.MemberWrites
	log        *slog.Logger
}

// Replicator runs one on-demand reconcile of this node's encrypted personal state
// to its trusted Full Peers (§37, §45), returning how many (peer, space) pairs
// converged and how many were deferred. It is the caller behind POST
// /api/v1/state/replicate; *personalstate/replication.Reconciler satisfies it.
//
// nil is legitimate — a node with no peer surface replicates to nobody, and the
// route answers 503 rather than 500.
type Replicator interface {
	ReconcileAll(ctx context.Context) (replicated, deferred int, err error)
	// FullPeerIDs lists the trusted Full Peers this node replicates to, read
	// fresh, so compaction waits for exactly the peers whose acknowledgement
	// proves it safe (#681). A node with no replicator has none.
	FullPeerIDs(ctx context.Context) ([]string, error)
}

// RecipientAuthorizer reports the set of encryption keys a space key may be
// wrapped for — enrol-before-wrap (ADR-0049): a recipient must be an enrolled
// device's key or a recovery key. The API imports only this interface, not the
// device store, so the Invariant-6 boundary above holds — it learns which keys
// are pinned, never any ciphertext or plaintext. *deviceauth.Store satisfies it.
//
// nil is legitimate: with no authorizer wired the check is off (the pre-M9
// behaviour). A controller always wires one; the acceptance demo proves it is on.
type RecipientAuthorizer interface {
	AllowedWrapRecipients(ctx context.Context) (map[string]bool, error)
	// RecoveryWrapRecipients is the subset of those keys that are users'
	// recovery keys (ADR-0022). A rotation must re-wrap every one of them that
	// holds a copy of the current key (ADR-0103), because the key history seals
	// backwards only: a recovery key left on the old key never reaches the new
	// one, and offline recovery would be lost without anyone noticing.
	RecoveryWrapRecipients(ctx context.Context) (map[string]bool, error)
}

// PrincipalResolver resolves the principal a grant names (ADR-0104): a
// principal id or name, which must be an executor. *auth.Store satisfies it.
type PrincipalResolver interface {
	ExecutorPrincipal(ctx context.Context, ref string) (auth.Principal, error)
}

// PrincipalRecipients is the set of wrap recipients that belong to a principal
// — the wraps a restricted caller is shown of a space's key, its own service
// recipients' and no one else's (ADR-0104). *store.Store satisfies it. nil
// shows a restricted caller no wrap at all, which fails closed.
type PrincipalRecipients interface {
	RecipientsOf(ctx context.Context, principalID string) (map[string]bool, error)
}

// Options configure the API.
type Options struct {
	// Store is the peer-side opaque store (spaces, wrapped keys, changes).
	// Required — the API is nothing without it.
	Store *store.Store
	// Replicator drives on-demand replication to Full Peers. Optional: nil leaves
	// POST /state/replicate answering 503 (a node with no peers).
	Replicator Replicator
	// Authorizer enforces enrol-before-wrap on the create/rewrap paths (ADR-0049).
	// Optional: nil leaves the check off (pre-M9 behaviour). A controller wires it.
	Authorizer RecipientAuthorizer
	// Principals resolves the executor a grant names (ADR-0104). Optional: nil
	// leaves the grant API answering 503.
	Principals PrincipalResolver
	// Recipients names a restricted caller's own wrap recipients — its service
	// recipients (ADR-0104). Optional: nil shows a restricted caller no wraps
	// (fail closed).
	Recipients PrincipalRecipients
	// Members resolves the users a shared-space membership change names and
	// the device keys they hold (ADR-0108). Optional: nil leaves the members
	// API answering 503 and membership out of the wrap gate.
	Members MemberResolver
	// MemberWrites lifts a read-floor Device credential to write a change on a
	// space it is a writing member of (ADR-0128). Optional: nil keeps every
	// push at the write scope, as before.
	MemberWrites httpapi.MemberWrites
	Logger       *slog.Logger
}

// New builds the API. It fails if no store is given rather than mounting routes
// that 500 on the first call.
func New(opts Options) (*API, error) {
	if opts.Store == nil {
		return nil, errors.New("api/personalstate: a store is required")
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &API{
		store: opts.Store, replicator: opts.Replicator, authorizer: opts.Authorizer,
		principals: opts.Principals, recipients: opts.Recipients, members: opts.Members,
		memberW: opts.MemberWrites,
		log:     log.With("component", "personalstate-api"),
	}, nil
}

// CodeBaseNotCovering is the problem code of a compaction naming a snapshot that
// does not provably cover the space's pinned base (#681).
const CodeBaseNotCovering = "base_not_covering"

// CodeWrapRecipientNotAllowed is the problem code of a wrap refused by
// enrol-before-wrap: its recipient is not an enrolled device, a recovery key,
// or a registered service recipient whose executor holds a grant on the space.
const CodeWrapRecipientNotAllowed = "wrap_recipient_not_allowed"

// recipientsAllowed enforces enrol-before-wrap (ADR-0049): every wrap recipient
// must be a pinned device or recovery key, or — on an existing space — a
// registered service recipient whose executor holds an active grant on it
// (ADR-0104). A new space (spaceID "") has no grants, so no service recipient.
//
// On an existing space with members (ADR-0108) it also applies the membership
// gate: a device key is admitted only when its user is a current member, or it
// already holds a copy of the current key; a removed member's device never is.
// Recovery keys and granted service recipients are not member devices and pass
// the gate as before. A family space, a space with no membership rows, and a
// node with no member resolver are gated by the pin alone.
//
// It writes the failure and returns false when a recipient is not allowed, or a
// lookup errors; true when the wrap may proceed (including when no authorizer
// is wired, which leaves the check off).
func (a *API) recipientsAllowed(w http.ResponseWriter, r *http.Request, spaceID string, keys []wrappedKeyInput) bool {
	if a.authorizer == nil {
		return true
	}
	allowed, err := a.authorizer.AllowedWrapRecipients(r.Context())
	if err != nil {
		a.log.Error("checking wrap recipients", "error", err)
		httpapi.Fail(w, r, problem.Internal())
		return false
	}
	var (
		services, recovery map[string]bool
		gate               *memberGate
	)
	if spaceID != "" {
		if services, err = a.store.GrantedServiceRecipients(r.Context(), spaceID); err != nil {
			a.log.Error("checking service wrap recipients", "error", err)
			httpapi.Fail(w, r, problem.Internal())
			return false
		}
		if gate, err = a.memberGateFor(r.Context(), spaceID); err != nil {
			if errors.Is(err, store.ErrUnknownSpace) {
				httpapi.Fail(w, r, problem.NotFound(err.Error()))
				return false
			}
			a.log.Error("checking space membership", "error", err)
			httpapi.Fail(w, r, problem.Internal())
			return false
		}
		if gate != nil {
			if recovery, err = a.authorizer.RecoveryWrapRecipients(r.Context()); err != nil {
				a.log.Error("listing recovery recipients", "error", err)
				httpapi.Fail(w, r, problem.Internal())
				return false
			}
		}
	}
	for _, k := range keys {
		if !allowed[k.Recipient] && !services[k.Recipient] {
			httpapi.Fail(w, r, problem.Forbidden(
				"recipient "+k.Recipient+" is not an enrolled device or recovery key, nor a registered service recipient "+
					"whose executor holds a grant on this space — a space key is wrapped only for pinned recipients "+
					"(enrol-before-wrap, ADR-0049, ADR-0104)").WithCode(CodeWrapRecipientNotAllowed))
			return false
		}
		if gate == nil || recovery[k.Recipient] || services[k.Recipient] {
			continue
		}
		if ok, why := gate.admits(k.Recipient); !ok {
			httpapi.Fail(w, r, problem.Forbidden(
				"recipient "+k.Recipient+" cannot be wrapped for: "+why+
					" — a shared space's key is wrapped only for its members' devices (ADR-0108)").
				WithCode(CodeWrapRecipientNotMember))
			return false
		}
	}
	return true
}

// Mount registers the routes on the authenticated /api/v1 router. The scope on
// each route is the authorisation contract, stated here so a reviewer reads it
// off in one place (as internal/api/resources does): reading opaque state needs
// the `read` floor the router already requires; pushing it needs `write`.
//
// Note the authorisation/confidentiality split of ADR-0049: `write` lets a caller
// STORE ciphertext, and a `read` token lets it FETCH ciphertext — neither lets it
// READ the plaintext, which needs a wrapped key no token conveys.
func (a *API) Mount(r chi.Router) {
	// The reads carry the `read` floor the router already requires, but they are
	// closed to a Guest (ADR-0074): a personal space is somebody's encrypted
	// state, and a Guest is nobody. RefuseGuest is what a scope check cannot do —
	// a Guest and an enrolled reader both hold `read`. (The confidentiality of
	// ADR-0049 still holds regardless: a read token fetches ciphertext, never
	// plaintext. RefuseGuest is the coarser "an anonymous browser has no business
	// here at all".)
	//
	// A restricted principal (ADR-0104) reaches the reads and the change and
	// snapshot pushes, filtered to the spaces it holds a grant for (spaceAccess);
	// every route that creates a space, wraps, deletes or rotates a key,
	// compacts, replicates or grants is refused to it outright (RefuseRestricted),
	// on top of the router's own confinement.
	r.With(httpapi.RefuseGuest).Get("/spaces", a.listSpaces)
	r.With(httpapi.RefuseGuest).Get("/spaces/{id}/keys", a.listWrappedKeys)
	r.With(httpapi.RefuseGuest).Get("/spaces/{id}/key-history", a.listKeyHistory)
	r.With(httpapi.RefuseGuest).Get("/spaces/{id}/changes", a.listChanges)
	r.With(httpapi.RefuseGuest).Get("/spaces/{id}/snapshot", a.getSnapshot)
	r.With(httpapi.RefuseGuest).Get("/spaces/{id}/snapshot/base", a.getSnapshotBase)

	write := r.With(httpapi.RequireScope(auth.ScopeWrite))
	admin := r.With(httpapi.RefuseRestricted, httpapi.RequireScope(auth.ScopeAdmin))
	write.With(httpapi.RefuseRestricted).Post("/spaces", a.createSpace)
	// A change is the one push a member's device may make with no write scope
	// (ADR-0128): on a space whose current key it holds and whose membership
	// admits its user, and only conditionally on the key epoch (putChange).
	r.With(httpapi.RequireWriteOrMember(a.memberW, "id")).Post("/spaces/{id}/changes", a.putChange)
	// Re-wrapping a space's key for the remaining recipients after a rotation
	// stores ciphertext copies, exactly as create does — a write. The revoked
	// device's copy is DELETED separately, an authority action that removes access,
	// so it needs `admin` (§41, ADR-0049, #361).
	write.With(httpapi.RefuseRestricted).Post("/spaces/{id}/keys", a.rewrapKeys)
	admin.Delete("/spaces/{id}/keys/{recipient}", a.revokeKey)
	// Rotating a space's key (ADR-0103) re-wraps it for the listed recipients
	// and drops every other copy — it removes access, like revokeKey, so it needs
	// `admin`.
	admin.Post("/spaces/{id}/rotate", a.rotateKey)
	// A snapshot is materialised and encrypted on the device (§44); pushing it is
	// a write, like a change.
	write.Post("/spaces/{id}/snapshots", a.putSnapshot)
	// Compaction — dropping the changes a snapshot subsumes and every replica
	// holds — and triggering replication are operator actions on this node's
	// authority, so they need `admin`.
	admin.Post("/spaces/{id}/compact", a.compact)
	admin.Post("/state/replicate", a.replicate)
	// Granting an executor access to a space's ciphertext (ADR-0104) is the
	// owner's consent act: `write`, and from a Device credential only (grants.go).
	write.With(httpapi.RefuseRestricted).Post("/spaces/{id}/grants", a.grantAccess)
	write.With(httpapi.RefuseRestricted).Delete("/spaces/{id}/grants/{principal}", a.revokeAccess)
	// Shared-space membership (ADR-0108): who a space is shared with. Changing
	// it is the owner's consent act, like a grant — `write`, from a Device
	// credential only, and the handler holds it to the owner (members.go).
	// Listing is a read, closed to a Guest and to an executor, which has no
	// business learning who shares a space it was granted.
	r.With(httpapi.RefuseGuest, httpapi.RefuseRestricted).Get("/spaces/{id}/members", a.listMembers)
	write.With(httpapi.RefuseRestricted).Post("/spaces/{id}/members", a.addMember)
	write.With(httpapi.RefuseRestricted).Delete("/spaces/{id}/members/{member}", a.removeMember)
	// Which of the caller's own devices hold the space's current key: a read,
	// for a Device credential only, so a device can wrap the key for its user's
	// newly enrolled devices (owndevices.go). Closed to a Guest and an executor,
	// which has no user and no devices.
	r.With(httpapi.RefuseGuest, httpapi.RefuseRestricted).Get("/spaces/{id}/own-devices", a.listOwnDevices)
	// Registering an executor's public key as a service recipient (ADR-0104)
	// pins it as a wrap target, so it is consent too: `write`, from a Device
	// credential only. Listing them is a read, closed to an executor (which
	// learns its own wraps from /spaces/{id}/keys) and to a Guest.
	r.With(httpapi.RefuseGuest, httpapi.RefuseRestricted).Get("/service-recipients", a.listRecipients)
	write.With(httpapi.RefuseRestricted).Post("/service-recipients", a.registerRecipient)
	write.With(httpapi.RefuseRestricted).Delete("/service-recipients/{ref}", a.removeRecipient)
}

// replicateResult is the ack of an on-demand reconcile: how many (peer, space)
// pairs converged and how many were deferred (an unreachable peer, ADR-0038).
type replicateResult struct {
	Replicated int `json:"replicated"`
	Deferred   int `json:"deferred"`
}

func (a *API) replicate(w http.ResponseWriter, r *http.Request) {
	if a.replicator == nil {
		httpapi.Fail(w, r, problem.New(http.StatusServiceUnavailable, problem.TypeInternal,
			"Service Unavailable", "this node replicates encrypted state to no peers (§37, §45)"))
		return
	}
	replicated, deferred, err := a.replicator.ReconcileAll(r.Context())
	if err != nil {
		a.log.Error("on-demand replication failed",
			"request_id", httpapi.RequestIDFrom(r.Context()), "error", err)
		httpapi.Fail(w, r, problem.Internal())
		return
	}
	a.log.Info("replicated encrypted personal state", "replicated", replicated, "deferred", deferred)
	a.write(w, r, http.StatusOK, replicateResult{Replicated: replicated, Deferred: deferred})
}

// --- wire types ---------------------------------------------------------------

// wrappedKeyInput is one recipient's sealed copy of a space key as a device
// pushes it. Wrapped is opaque bytes (encryption.Seal output), base64 on the wire
// via encoding/json's []byte handling — the peer stores it and cannot open it.
//
// Epoch is the key epoch the copy seals (ADR-0103); absent means 0, the space's
// original key. It must be the space's current epoch, or the push is a 409.
type wrappedKeyInput struct {
	Recipient string `json:"recipient"`
	Wrapped   []byte `json:"wrapped"`
	Epoch     int    `json:"epoch,omitempty"`
}

// createSpaceRequest is POST /spaces: a client-minted space and the wrapped
// copies of its key. The id and kind are the space (client-minted, §39); the
// keys are what makes it readable to the authorised devices and the recovery key.
type createSpaceRequest struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	WrappedKeys []wrappedKeyInput `json:"wrapped_keys"`
}

// rewrapRequest is POST /spaces/{id}/keys: the wrapped copies of a space's NEW key
// after a rotation, replacing the remaining recipients' copies (#361). Same shape
// as create's key list; the peer upserts each and opens none of them.
type rewrapRequest struct {
	WrappedKeys []wrappedKeyInput `json:"wrapped_keys"`
}

// rewrapResult acks a re-wrap: how many recipient copies were replaced.
type rewrapResult struct {
	Rewrapped int `json:"rewrapped"`
}

// spaceView is a space as the peer holds it — the opaque id, the structural kind,
// and when the peer recorded it. There is deliberately no name: a name is
// encrypted CRDT state, not metadata the peer stores (§38).
type spaceView struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at"`
}

func viewSpace(sp spaces.EncryptedSpace) spaceView {
	return spaceView{ID: sp.ID, Kind: string(sp.Kind), CreatedAt: sp.CreatedAt.UTC().Format(timeFormat)}
}

// spacesView is the list envelope.
type spacesView struct {
	Spaces []spaceView `json:"spaces"`
}

// wrappedKeyView is a stored wrapped key as a device fetches it to find the copy
// sealed for its own key. Wrapped is base64 opaque bytes.
type wrappedKeyView struct {
	Recipient string `json:"recipient"`
	Wrapped   []byte `json:"wrapped"`
	Epoch     int    `json:"epoch"`
	CreatedAt string `json:"created_at"`
}

// wrappedKeysView is the list envelope. KeyEpoch is the space's current key
// epoch (ADR-0103) — what a device wraps at when it adds a recipient.
type wrappedKeysView struct {
	SpaceID     string           `json:"space_id"`
	KeyEpoch    int              `json:"key_epoch"`
	WrappedKeys []wrappedKeyView `json:"wrapped_keys"`
}

// changesView is the list envelope for opaque changes a device pulls to merge.
// The element is protocol.EncryptedChange itself — its ciphertext is base64 and
// opaque; the peer never decrypted it.
type changesView struct {
	SpaceID string                     `json:"space_id"`
	Changes []protocol.EncryptedChange `json:"changes"`
	// Cursor is this peer's arrival position after the last element — what the
	// device passes as ?since next time. Opaque, per-peer, monotonic.
	Cursor int64 `json:"cursor"`
}

// changeStored is the ack for a pushed change: the content-addressed id the peer
// verified and now holds.
type changeStored struct {
	ChangeID string `json:"change_id"`
}

const timeFormat = "2006-01-02T15:04:05.999999999Z07:00" // time.RFC3339Nano

// --- handlers -----------------------------------------------------------------

func (a *API) createSpace(w http.ResponseWriter, r *http.Request) {
	var req createSpaceRequest
	if err := httpapi.DecodeJSON(w, r, &req, maxRequestBody); err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}
	// A new space has only its original key, epoch 0 (ADR-0103). Checked before
	// the space is recorded, so a refused create leaves no orphan space behind.
	for _, k := range req.WrappedKeys {
		if k.Epoch != 0 {
			httpapi.Fail(w, r, problem.BadRequest("a new space's wrapped keys seal its original key: epoch must be 0 or absent"))
			return
		}
	}
	if !a.recipientsAllowed(w, r, "", req.WrappedKeys) {
		return
	}
	owner, device := spaceOwner(r)
	sp, err := a.store.PutSpaceOwnedFrom(r.Context(), req.ID, spaces.Kind(req.Kind), owner, device)
	if err != nil {
		a.failStore(w, r, "recording a space", err)
		return
	}
	// Wrap copies land after the space exists. Each is opaque; a bad recipient or
	// empty blob is a 400, not a partial success left to confuse the device.
	for _, k := range req.WrappedKeys {
		if _, err := a.store.PutWrappedKey(r.Context(), sp.ID, k.Recipient, k.Wrapped, k.Epoch); err != nil {
			a.failStore(w, r, "recording a wrapped key", err)
			return
		}
	}
	a.write(w, r, http.StatusCreated, viewSpace(sp))
}

func (a *API) listSpaces(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.ListSpaces(r.Context())
	if err != nil {
		a.failStore(w, r, "listing spaces", err)
		return
	}
	granted, restricted, err := a.grantedSpaces(r)
	if err != nil {
		a.failStore(w, r, "listing grants", err)
		return
	}
	out := spacesView{Spaces: make([]spaceView, 0, len(list))}
	for _, sp := range list {
		if restricted && !granted[sp.ID] {
			continue
		}
		out.Spaces = append(out.Spaces, viewSpace(sp))
	}
	a.write(w, r, http.StatusOK, out)
}

func (a *API) listWrappedKeys(w http.ResponseWriter, r *http.Request) {
	spaceID := chi.URLParam(r, "id")
	if !a.spaceAccess(w, r, spaceID, false) {
		return
	}
	own, restricted, err := a.ownRecipients(r)
	if err != nil {
		a.failStore(w, r, "resolving the caller's recipients", err)
		return
	}
	// One read: the epoch and the wraps must describe the same moment, or a
	// rotation landing in between pairs a new epoch with old copies.
	epoch, keys, err := a.store.KeyState(r.Context(), spaceID)
	if err != nil {
		a.failStore(w, r, "listing wrapped keys", err)
		return
	}
	out := wrappedKeysView{SpaceID: spaceID, KeyEpoch: epoch, WrappedKeys: make([]wrappedKeyView, 0, len(keys))}
	for _, k := range keys {
		if restricted && !own[k.Recipient] {
			continue
		}
		out.WrappedKeys = append(out.WrappedKeys, wrappedKeyView{
			Recipient: k.Recipient,
			Wrapped:   k.Wrapped,
			Epoch:     k.Epoch,
			CreatedAt: k.CreatedAt.UTC().Format(timeFormat),
		})
	}
	a.write(w, r, http.StatusOK, out)
}

// rewrapKeys stores wrapped copies of a space's CURRENT key — how a recipient is
// added (and how the pre-ADR-0103 playlist rotation re-wraps, #361). Each is
// opaque; the peer upserts it and opens none. Idempotent per (space, recipient),
// like create. Each copy names the key epoch it seals (absent = 0); a superseded
// or unreached epoch is a 409, so a device holding an old key cannot hand it out.
func (a *API) rewrapKeys(w http.ResponseWriter, r *http.Request) {
	spaceID := chi.URLParam(r, "id")
	var req rewrapRequest
	if err := httpapi.DecodeJSON(w, r, &req, maxRequestBody); err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}
	if len(req.WrappedKeys) == 0 {
		httpapi.Fail(w, r, problem.BadRequest("a re-wrap needs at least one wrapped key"))
		return
	}
	if !a.recipientsAllowed(w, r, spaceID, req.WrappedKeys) {
		return
	}
	for _, k := range req.WrappedKeys {
		if _, err := a.store.PutWrappedKey(r.Context(), spaceID, k.Recipient, k.Wrapped, k.Epoch); err != nil {
			a.failStore(w, r, "re-wrapping a space key", err)
			return
		}
	}
	a.log.Info("re-wrapped a space key", "space", spaceID, "recipients", len(req.WrappedKeys))
	a.write(w, r, http.StatusOK, rewrapResult{Rewrapped: len(req.WrappedKeys)})
}

// revokeKey deletes one recipient's wrapped copy of a space's key — the storage
// half of revocation (#361). After it, that recipient holds no copy of the key and
// openSpace refuses it; combined with a rotation (which re-keys for everyone else),
// the revoked device can read nothing encrypted from here on. Idempotent: deleting
// a copy that is already gone is a 204, not a 404.
func (a *API) revokeKey(w http.ResponseWriter, r *http.Request) {
	spaceID := chi.URLParam(r, "id")
	recipient := chi.URLParam(r, "recipient")
	if err := a.store.DeleteWrappedKey(r.Context(), spaceID, recipient); err != nil {
		a.failStore(w, r, "revoking a space key", err)
		return
	}
	a.log.Info("revoked a space key", "space", spaceID, "recipient", recipient)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) putChange(w http.ResponseWriter, r *http.Request) {
	spaceID := chi.URLParam(r, "id")
	if !a.spaceAccess(w, r, spaceID, true) {
		return
	}
	var ch protocol.EncryptedChange
	if err := httpapi.DecodeJSON(w, r, &ch, protocol.MaxChangeBody); err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}
	// The path names the space; the body must agree. A change re-pointed at
	// another space than the route it arrived on is a client bug or a relay
	// trick, and the store would refuse the id mismatch anyway — refuse it here
	// with a clearer message than "id does not match its content".
	if ch.SpaceID != spaceID {
		httpapi.Fail(w, r, problem.BadRequest("the change's space_id must match the route's space id"))
		return
	}
	// ?key_epoch=N makes the push conditional on the space's key epoch (#712):
	// the peer stores the change only while N is still the current epoch, so a
	// writer cannot publish something sealed under a key a rotation replaced.
	// It is a query parameter, not a body field, so a peer that predates it
	// ignores it instead of refusing the body as an unknown field. Without it the
	// push is unconditional, as it always was.
	// A parameter that is present but empty or repeated is refused, never read
	// as absent: a caller that meant to send an epoch must not silently get the
	// unconditional push.
	// A query string that does not parse is refused too: URL.Query drops a
	// malformed pair (an unescaped ';', a bad escape) without a word, which
	// would read an intended epoch as absent.
	query, qerr := url.ParseQuery(r.URL.RawQuery)
	if qerr != nil {
		httpapi.Fail(w, r, problem.BadRequest("the query string is malformed"))
		return
	}
	var err error
	if raw, present := query["key_epoch"]; present {
		epoch, perr := strconv.Atoi(raw[0])
		if len(raw) != 1 || perr != nil || epoch < 0 {
			httpapi.Fail(w, r, problem.BadRequest("key_epoch must be one non-negative integer"))
			return
		}
		err = a.store.PutChangeAtEpoch(r.Context(), ch, epoch)
	} else if httpapi.MemberLifted(r.Context()) {
		// A member's device writes only under the space's current key
		// (ADR-0128), so its push must say which key sealed it.
		httpapi.Fail(w, r, problem.New(http.StatusPreconditionRequired, problem.TypeBadRequest,
			"Precondition Required",
			"a device writing as a space member must name the key epoch its change was sealed at (?key_epoch=N, ADR-0128)").
			WithCode(CodeKeyEpochRequired))
		return
	} else {
		err = a.store.PutChange(r.Context(), ch)
	}
	if err != nil {
		a.failStore(w, r, "recording a change", err)
		return
	}
	a.write(w, r, http.StatusCreated, changeStored{ChangeID: ch.ChangeID})
}

// listChanges answers GET /spaces/{id}/changes. Without ?since it returns the
// whole log, as it always has. With ?since=<cursor> it returns only what arrived
// after that cursor — the incremental pull a syncing device wants, so a steady
// state costs an empty list instead of the entire history (§44).
//
// The response always carries `cursor`, so a device stores it unconditionally
// and passes it back next time. It is this peer's opaque arrival position: not a
// timestamp, not a causal frontier, and not meaningful against another peer.
func (a *API) listChanges(w http.ResponseWriter, r *http.Request) {
	spaceID := chi.URLParam(r, "id")
	if !a.spaceAccess(w, r, spaceID, false) {
		return
	}

	raw := r.URL.Query().Get("since")
	var since int64
	if raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			httpapi.Fail(w, r, problem.BadRequest("since must be a non-negative integer cursor"))
			return
		}
		since = v
	}

	changes, cursor, err := a.store.ChangesSince(r.Context(), spaceID, since)
	if err != nil {
		a.failStore(w, r, "listing changes", err)
		return
	}
	a.write(w, r, http.StatusOK, changesView{SpaceID: spaceID, Changes: changes, Cursor: cursor})
}

// --- helpers ------------------------------------------------------------------

// failStore maps a store/domain error to a problem document. An unknown space is
// a 404; a wrap at a superseded or unreached key epoch, or a rotation that lost a
// race, is a 409 (ADR-0103); a bad kind, a malformed id, an empty wrapped key or a
// change that fails its content-address check are the caller's 400; anything
// else is a 500 the caller cannot act on and the log carries.
func (a *API) failStore(w http.ResponseWriter, r *http.Request, doing string, err error) {
	switch {
	case errors.Is(err, store.ErrUnknownSpace):
		httpapi.Fail(w, r, problem.NotFound(err.Error()))
	case errors.Is(err, store.ErrServiceRecipientUngranted):
		httpapi.Fail(w, r, problem.Forbidden(err.Error()+
			" — a space key is wrapped for an executor only while it holds an active grant on the space (ADR-0104)").
			WithCode(CodeWrapRecipientNotAllowed))
	case errors.Is(err, store.ErrStaleKeyEpoch):
		httpapi.Fail(w, r, problem.Conflict(
			"the space key has been rotated; re-open the space and wrap the current key ("+err.Error()+")").
			WithCode(CodeKeyEpochStale))
	case errors.Is(err, store.ErrFutureKeyEpoch):
		httpapi.Fail(w, r, problem.Conflict(
			"the space key has been rotated; re-open the space and wrap the current key ("+err.Error()+")").
			WithCode(CodeKeyEpochAhead))
	case errors.Is(err, store.ErrKeyEpochConflict):
		httpapi.Fail(w, r, problem.Conflict(
			"another rotation of this space landed first; re-open the space and rotate from its current key ("+err.Error()+")").
			WithCode(CodeKeyEpochConflict))
	case errors.Is(err, store.ErrChangeKeyEpoch):
		httpapi.Fail(w, r, problem.Conflict(
			"the space key has been rotated since this change was sealed; re-open the space and seal it under the current key ("+err.Error()+")").
			WithCode(CodeChangeKeyEpochMismatch))
	case errors.Is(err, store.ErrRotationDropsPreserved):
		httpapi.Fail(w, r, problem.Conflict(
			"a rotation must re-wrap the recovery key: it holds a copy of the current key, and leaving it out "+
				"would end offline recovery for this space ("+err.Error()+")").
			WithCode(CodeRotationDropsRecovery))
	case errors.Is(err, store.ErrRotationRecipientsChanged):
		httpapi.Fail(w, r, problem.Conflict(
			"the space's recipients changed since the rotation read them; re-open the space and rotate again ("+err.Error()+")").
			WithCode(CodeRotationRecipientsChanged))
	case errors.Is(err, spaces.ErrUnknownKind),
		errors.Is(err, store.ErrEmptyRecipient),
		errors.Is(err, store.ErrEmptyWrapped),
		errors.Is(err, store.ErrInvalidKeyEpoch),
		errors.Is(err, store.ErrEmptySealedPrev),
		errors.Is(err, store.ErrNoRotationWraps),
		errors.Is(err, store.ErrRotationRevokesRewrapped),
		errors.Is(err, protocol.ErrIncomplete),
		errors.Is(err, protocol.ErrIDMismatch),
		errors.Is(err, protocol.ErrSnapshotIncomplete),
		errors.Is(err, protocol.ErrSnapshotIDMismatch):
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
	case errors.Is(err, store.ErrUnknownSnapshot):
		httpapi.Fail(w, r, problem.NotFound(err.Error()))
	case errors.Is(err, store.ErrBaseNotCovering):
		httpapi.Fail(w, r, problem.Conflict(
			"the snapshot does not cover the space's pinned compaction base; compact against a newer snapshot ("+err.Error()+")").
			WithCode(CodeBaseNotCovering))
	default:
		a.log.Error(doing+" failed",
			"request_id", httpapi.RequestIDFrom(r.Context()), "error", err)
		httpapi.Fail(w, r, problem.Internal())
	}
}

// write renders a successful JSON response with nosniff.
func (a *API) write(w http.ResponseWriter, r *http.Request, status int, body any) {
	httpapi.WriteJSON(w, r, a.log, status, body)
}
