//nolint:bodyclose // harness closes responses in t.Cleanup
package resources_test

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/api/render"
	"github.com/rarebit-one/heyarr-core/internal/auth"
)

const guestScreen = "/api/v1/renderers/uuid%3Atest-renderer-0001/"

func approveScreen(hc *harnessConfig) {
	hc.cfg.HTTP.Guest.RendererUDNs = []string{"uuid:test-renderer-0001"}
	// A non-local documentation address keeps SSDP off real interfaces.
	hc.cfg.Renderers.SsdpSearchAddr = "192.0.2.8:0"
}

func TestGuestRendererGate(t *testing.T) {
	t.Parallel()
	disabled := newHarness(t, withAuth, withGuest)
	h := newHarness(t, withAuth, withGuest, approveScreen).seed()
	seedVaultAsset(h)
	reader := h.mint("reader", auth.ScopeRead)
	for _, verb := range []string{"play", "pause", "resume", "stop", "seek"} {
		for _, tc := range []struct {
			h           *harness
			path, token string
		}{
			{disabled, guestScreen, ""}, {h, guestScreen, reader.Secret}, {h, "/api/v1/renderers/other/", ""},
		} {
			if resp := tc.h.do(http.MethodPost, tc.path+verb, tc.token, nil); resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s got %d", tc.path, verb, resp.StatusCode)
			}
		}
	}
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/api/v1/renderers/reported", "{}", 403},
		{guestScreen + "play", `{"asset_id":"` + vaultAssetID + `"}`, 404},
		{guestScreen + "play", `{"asset_id":"missing"}`, 404},
		{guestScreen + "play", `{"asset_id":"` + asset1ID + `","force_direct":true}`, 403},
	} {
		if resp := h.do(http.MethodPost, tc.path, "", strings.NewReader(tc.body)); resp.StatusCode != tc.want {
			t.Fatalf("%s got %d want %d: %s", tc.path, resp.StatusCode, tc.want, h.body(resp))
		}
	}
}

type guestTV struct {
	mu         sync.Mutex
	state, uri string
	nextState  string
}

func (tv *guestTV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	w.Header().Set("Content-Type", "text/xml")
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(minimalUPnPDescription))
		return
	}
	_, action, _ := strings.Cut(strings.Trim(r.Header.Get("Soapaction"), "\""), "#")
	var result string
	switch action {
	case "GetTransportInfo":
		if tv.state == "fault" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, `<Envelope><Body><Fault><detail><UPnPError><errorCode>714</errorCode><errorDescription>%s</errorDescription></UPnPError></detail></Fault></Body></Envelope>`, tv.uri)
			return
		}
		result = "<CurrentTransportState>" + tv.state + "</CurrentTransportState>"
		if tv.nextState != "" {
			tv.state, tv.nextState = tv.nextState, ""
		}
	case "GetPositionInfo":
		result = "<TrackURI>" + tv.uri + "</TrackURI>"
	case "SetAVTransportURI":
		var data struct {
			URI string `xml:"Body>SetAVTransportURI>CurrentURI"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&data); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		tv.uri = data.URI
	case "Play":
		tv.state = "PLAYING"
	case "Pause":
		tv.state = "PAUSED_PLAYBACK"
	case "Stop":
		tv.state = "STOPPED"
	}
	_, _ = fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:%sResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">%s</u:%sResponse></s:Body></s:Envelope>`, action, result, action)
}

func TestGuestRendererSession(t *testing.T) {
	t.Parallel()
	tv := &guestTV{state: "PAUSED_PLAYBACK"}
	srv := httptest.NewServer(tv)
	t.Cleanup(srv.Close)
	h := newHarness(t, withAuth, withGuest, approveScreen, withSites(loopbackSiteMap(t)), withRender(testRenderSecret, rendererOrigin, publicOrigin)).seed()
	seedVaultAsset(h)
	h.exec(`UPDATE assets SET role='subtitle', filename='Arrival.en.srt', mime='application/x-subrip' WHERE id=?`, vaultAssetID)
	writer := h.mint("operator", auth.ScopeRead, auth.ScopeWrite)
	if resp := h.do(http.MethodPost, "/api/v1/renderers/reported", writer.Secret, reportBody(srv.URL+"/desc")); resp.StatusCode != 200 {
		t.Fatalf("report: %s", h.body(resp))
	}
	play := `{"asset_id":"` + asset1ID + `"}`
	check := func(action, body string, want int) {
		t.Helper()
		resp := h.do(http.MethodPost, guestScreen+action, "", strings.NewReader(body))
		if resp.StatusCode != want {
			t.Fatalf("%s got %d want %d: %s", action, resp.StatusCode, want, h.body(resp))
		}
	}
	check("play", play, 409)
	check("stop", "{}", 403)
	// Another controller starts playing between admission and the post-plan check.
	sessions := h.count(t, "SELECT count(*) FROM consumption_sessions")
	tokens := h.count(t, "SELECT count(*) FROM api_tokens WHERE name LIKE 'playback %'")
	tv.mu.Lock()
	tv.state, tv.nextState = "STOPPED", "PLAYING"
	tv.mu.Unlock()
	check("play", play, 409)
	if h.count(t, "SELECT count(*) FROM consumption_sessions") != sessions ||
		h.count(t, "SELECT count(*) FROM api_tokens WHERE name LIKE 'playback %'") != tokens {
		t.Fatal("refused guest playback opened a session or minted a token")
	}
	tv.mu.Lock()
	tv.state = "NO_MEDIA_PRESENT"
	tv.mu.Unlock()
	check("play", play, 200)
	tv.mu.Lock()
	track := tv.uri
	tv.mu.Unlock()
	token, _, _ := strings.Cut(strings.TrimPrefix(track, rendererOrigin+"/render/"), "/")
	capMedia, err := render.Verify(testRenderSecret, token, fixedTime)
	if err != nil || capMedia.CaptionBlob != "" {
		t.Fatalf("expected valid video capability without a private sidecar, err=%v", err)
	}
	check("play", play, 409)
	for _, tc := range []struct {
		remote, origin string
		want           int
	}{
		{"127.0.0.2:9000", "", 403},
		{"127.0.0.1:9000", "https://example.invalid", 403},
		{"192.0.2.100:9000", "", 401},
	} {
		req := httptest.NewRequest(http.MethodPost, guestScreen+"stop", nil)
		req.RemoteAddr = tc.remote
		req.Header.Set("X-Forwarded-For", "127.0.0.1")
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		h.http.Config.Handler.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("stop from %s %s: got %d, want %d", tc.remote, tc.origin, w.Code, tc.want)
		}
	}
	check("pause", "{}", 200)
	check("resume", "{}", 200)
	check("seek", `{"seconds":1}`, 200)
	check("stop", "{}", 200)
	check("resume", "{}", 403)
	check("play", play, 200)
	tv.mu.Lock()
	tv.uri = "http://example.invalid/someone-else"
	tv.mu.Unlock()
	check("stop", "{}", 403)
	tv.mu.Lock()
	tv.state = "fault"
	tv.mu.Unlock()
	for _, tc := range []struct {
		token   string
		wantURL bool
	}{{"", false}, {writer.Secret, true}} {
		resp := h.do(http.MethodGet, guestScreen+"status", tc.token, nil)
		if resp.StatusCode != 502 || strings.Contains(string(h.body(resp)), "someone-else") != tc.wantURL {
			t.Fatalf("device fault detail visibility, want URL=%t with 502, status=%d", tc.wantURL, resp.StatusCode)
		}
	}
}
