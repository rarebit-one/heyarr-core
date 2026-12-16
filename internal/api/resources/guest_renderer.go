package resources

import (
	"crypto/sha256"
	"net/http"
	"net/netip"
	"sync"
	"time"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/problem"
	"github.com/rarebit-one/heyarr-core/internal/guest"
	"github.com/rarebit-one/heyarr-core/internal/renderer"
)

// One slot per operator-selected UDN. Serialize all local drivers (REST and
// MCP) across the ownership check and the SOAP command. No durable rights:
// a restart forgets the owner, and a TrackURI change revokes control.
type guestRenderer struct {
	mu      sync.Mutex
	owner   netip.Addr
	expires time.Time
	track   [sha256.Size]byte
}

func guestRenderers(udns []string) map[string]*guestRenderer {
	slots := make(map[string]*guestRenderer)
	for _, udn := range udns {
		if udn != "" {
			slots[udn] = &guestRenderer{}
		}
	}
	return slots
}

func (slot *guestRenderer) lock() func() {
	if slot == nil {
		return func() {}
	}
	slot.mu.Lock()
	return slot.mu.Unlock
}

func guestSource(r *http.Request) netip.Addr {
	addr, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Addr().Unmap()
}

// Session admission remains the standard trusted-network lease check.
// Reject browser-originated cross-site commands, including form submissions.
func (a *API) rendererMutation(next http.Handler) http.Handler {
	return httpapi.RequireWriteOrGuestPlay(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slot := a.guestSlots[httpapi.PathParam(r, "udn")]
		id, _ := httpapi.IdentityFrom(r.Context())
		if id.Guest && (slot == nil || !guestSource(r).IsValid() || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "") {
			httpapi.Fail(w, r, problem.Forbidden("guest playback is not enabled for this request").WithCode(guest.ReasonCapabilityDenied))
			return
		}
		defer slot.lock()()
		next.ServeHTTP(w, r)
	}))
}

func (a *API) guestMayPlay(w http.ResponseWriter, r *http.Request, body playOnRendererRequest) bool {
	id, _ := httpapi.IdentityFrom(r.Context())
	if !id.Guest {
		return true
	}
	if body.ForceDirect {
		httpapi.Fail(w, r, problem.Forbidden("a guest cannot override the playback plan"))
		return false
	}
	asset, err := a.loadAsset(r.Context(), body.AssetID)
	if err != nil || !guest.Visible(asset.SourceClass) {
		httpapi.Fail(w, r, problem.NotFound("asset not found"))
		return false
	}
	return true
}

// A source alone cannot demonstrate ownership: a remote control, another
// controller, or a TV returning to a previous application can change the track.
func (a *API) guestMayControl(w http.ResponseWriter, r *http.Request, ctrl *renderer.Controller) bool {
	id, _ := httpapi.IdentityFrom(r.Context())
	if !id.Guest {
		return true
	}
	slot := a.guestSlots[httpapi.PathParam(r, "udn")]
	if slot != nil && slot.owner.IsValid() && slot.owner == guestSource(r) && a.now().Before(slot.expires) {
		state, err := ctrl.State(r.Context())
		if err == nil && (state == renderer.StatePlaying || state == renderer.StatePausedPlayback) {
			pos, err := ctrl.Position(r.Context())
			if err == nil && pos.URI != "" && sha256.Sum256([]byte(pos.URI)) == slot.track {
				return true
			}
			if err == nil {
				slot.owner = netip.Addr{}
			}
		}
	}
	httpapi.Fail(w, r, problem.Forbidden("no matching guest playback on this renderer"))
	return false
}

// A remote or another controller can intervene during planning. Recheck
// immediately before SetAVTransportURI as well as before opening a session.
func idleForGuest(w http.ResponseWriter, r *http.Request, ctrl *renderer.Controller) bool {
	state, err := ctrl.State(r.Context())
	if err == nil && (state == renderer.StateStopped || state == renderer.StateNoMediaPresent) {
		return true
	}
	httpapi.Fail(w, r, problem.New(http.StatusConflict, problem.TypeConflict, "Renderer busy", "guest playback requires an idle renderer"))
	return false
}

// Device-provided SOAP faults may echo capability URLs.
func rendererErrorDetail(r *http.Request, err error) string {
	if id, ok := httpapi.IdentityFrom(r.Context()); ok && id.Guest {
		return "The device could not complete the request."
	}
	return err.Error()
}
