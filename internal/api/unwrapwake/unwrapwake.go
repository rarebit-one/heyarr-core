// Package unwrapwake is the wire contract of the cruciform-offload wake
// (ADR-0098, ADR-0102): where POST /v1/unwrap-wake mounts and the body it takes.
//
// The server half is web login's (internal/api/weblogin, heyarr's alone); the
// client half is the shared space and vault custody path (internal/cli), which
// both binaries carry. The contract sits here, between them, so the client
// builds on it without linking the web-login surface and the two halves cannot
// disagree about a path or a field name (#956).
package unwrapwake

// Path is where the wake endpoint mounts — POST /v1/unwrap-wake. Like /login it
// sits OUTSIDE /api/v1 and its bearer guard: the request is self-authenticating
// by the device's enrolment cert against the pinned trust set (ADR-0098).
const Path = "/v1/unwrap-wake" // #nosec G101 -- a URL path, not a credential

// Request is the wire request: the device's enrolment cert and the membership
// ops it presents (ADR-0007), plus the relay session the phone should open for
// this unwrap. relay_base and session are the SAME opaque pointer the desktop
// posted its signed request into — public, unguessable, no secret.
type Request struct {
	Cert string `json:"cert"`
	// Possession is the device's possession proof for Cert
	// (enrolment.SignPossession), unless Cert already carries it as
	// `<cert>~<proof>`. The server refuses a bare cert with neither.
	Possession string   `json:"possession,omitempty"`
	Ops        []string `json:"ops,omitempty"`
	RelayBase  string   `json:"relay_base"`
	Session    string   `json:"session"`
}
