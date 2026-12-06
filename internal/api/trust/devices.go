package trust

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/problem"
	"github.com/rarebit-one/heyarr-core/internal/deviceauth"
)

// The device tombstone (§40, ADR-0048, #914). The rest of the device-identity
// admin surface — pinning users, enrolling and listing their devices — is
// heyarr's resource API's; it renders devices through IdentityDeviceFrom and
// maps store refusals through IdentityRefusal, so a device and a refusal read
// the same whichever route produced them.

// IdentityDevice is a device key a user has vouched for (§40, ADR-0048). The
// admitting op token is deliberately NOT on the wire: authentication evaluates
// the presented op live against the identity's op log rather than trusting a
// stored copy, so the stored token is an implementation detail, not a field a
// client reads — but WHO admitted the device is (ADR-0068): AdmittedBy is the
// signer of its admitting op (the genesis key, or a member device's key) and
// AdmittingOp is that op's hash, what the device cites as its own admission.
// EncryptionKey is the X25519 key the admission bound, the recipient a space
// key is wrapped for (ADR-0049) — what an operator revoking the device needs
// to re-key its spaces. RevokedAt is set once revoked (by the admin, or by a
// member's remove op); the row is kept so a re-presented op for a revoked key
// is refused rather than silently re-enrolled.
type IdentityDevice struct {
	ID            string     `json:"id"`
	UserID        string     `json:"user_id"`
	DeviceKey     string     `json:"device_key"`
	EncryptionKey string     `json:"encryption_key,omitempty"`
	Name          string     `json:"name"`
	AdmittedBy    string     `json:"admitted_by"`
	AdmittingOp   string     `json:"admitting_op"`
	EnrolledAt    time.Time  `json:"enrolled_at"`
	ExpiresAt     time.Time  `json:"expires_at"`
	RevokedAt     *time.Time `json:"revoked_at"`
}

// IdentityDeviceFrom renders an enrolled device as the wire shape, minus the
// admitting op token but with its provenance (see IdentityDevice). A row whose
// op no longer parses — which cannot authenticate either — renders with empty
// provenance rather than failing the listing that would show it.
func IdentityDeviceFrom(d deviceauth.Device) IdentityDevice {
	out := IdentityDevice{
		ID:            d.ID,
		UserID:        d.UserID,
		DeviceKey:     d.DeviceKey,
		EncryptionKey: d.EncryptionKey,
		Name:          d.Name,
		EnrolledAt:    d.EnrolledAt.UTC(),
		ExpiresAt:     d.ExpiresAt.UTC(),
		RevokedAt:     utcPtr(d.RevokedAt),
	}
	if op, err := d.Admission(); err == nil {
		out.AdmittedBy, out.AdmittingOp = op.By, op.Hash
	}
	return out
}

// revokeIdentityDevice tombstones a single device. Unlike a user revoke it
// leaves the row, so a re-presented cert for the key is refused rather than
// silently re-enrolled.
func (a *API) revokeIdentityDevice(w http.ResponseWriter, r *http.Request) {
	device, err := a.identities.RevokeDevice(r.Context(), chi.URLParam(r, "key"))
	if err != nil {
		if p := IdentityRefusal(err); p != nil {
			httpapi.Fail(w, r, p)
			return
		}
		a.fail(w, r, "identity", err)
		return
	}
	a.write(w, r, http.StatusOK, IdentityDeviceFrom(device))
}

// IdentityRefusal maps each identity-store refusal to the status that tells a
// client what to do about it, or returns nil for an error that is not one.
// Enumerated rather than collapsed into "400 on anything": a malformed key is a
// paste error, an already-enrolled key is a conflict, and an unknown one is a
// 404 — three different fixes.
func IdentityRefusal(err error) *problem.Problem {
	switch {
	case errors.Is(err, deviceauth.ErrMalformedKey), errors.Is(err, deviceauth.ErrCertMismatch):
		return problem.BadRequest(err.Error())
	case errors.Is(err, deviceauth.ErrUnknownUser), errors.Is(err, deviceauth.ErrUnknownDevice):
		return problem.NotFound(err.Error())
	case errors.Is(err, deviceauth.ErrUserExists), errors.Is(err, deviceauth.ErrDeviceExists),
		errors.Is(err, deviceauth.ErrKeyIsServiceRecipient):
		return problem.Conflict(err.Error())
	default:
		return nil
	}
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
