// Package providerconfig is the shape of the `providers:` configuration block
// (§59): what an operator writes about each indexer, download client and
// metadata source. It is data and nothing else — no validation, no registry,
// no adapter.
//
// It sits apart from internal/providers so that internal/config, which both
// binaries link, can carry the block without linking the provider registry
// (#959, #757). Validating and resolving the entries is internal/providers'
// job, on heyarr's side: heyarr's loader runs providers.Validate after
// config.Load, and Mnemosyne refuses a non-empty block (config.Validate).
// internal/providers keeps its names for these types as aliases.
package providerconfig

import (
	"encoding/json"
	"log/slog"

	"github.com/rarebit-one/heyarr-core/internal/domain/secret"
)

// Entry is one configured provider.
//
// The `koanf` tags mirror internal/config's convention so the block reads
// alongside `libraries:` in the same document.
type Entry struct {
	// Name is the operator's name, unique within an instance.
	Name string `koanf:"name"`
	// Type is which service this is.
	Type string `koanf:"type"`
	// Endpoint is where the service is. Required for everything but the fake.
	Endpoint string `koanf:"endpoint"`
	// APIKey is the SHORTHAND spelling of the credential, for a provider whose
	// scheme has one field.
	//
	// It is a Secret, so it redacts in logs, errors and JSON. It arrives from
	// configuration as a plain string, which is why Secret has an
	// UnmarshalJSON — the redaction is on the way OUT, not the way in.
	//
	// For a token-scheme provider it IS the token, and it remains the right
	// thing to write. For a basic-scheme provider it is the password alone,
	// with the kind's default username — which is what every pre-#123
	// Transmission configuration already meant. It may no longer carry
	// "user:pass": see ADR-0031 and resolveCredential.
	APIKey secret.Value `koanf:"api_key"`
	// Credential is the TYPED spelling, shaped by the kind's declared auth
	// scheme (ADR-0031). Mutually exclusive with APIKey.
	//
	// A pointer so that "no credential block" and "an empty one" are tellable
	// apart — an operator who wrote `credential:` and nothing under it has
	// made a mistake worth naming, not expressed a default.
	Credential *CredentialEntry `koanf:"credential"`
	// Capabilities overrides the kind's defaults. Empty means the defaults.
	Capabilities []string `koanf:"capabilities"`
	// ParseTitles opts an indexer into reading release quality from the release
	// TITLE for attributes it does not assert structurally (ADR-0091). Off by
	// default and meaningful only for an indexer kind; ignored elsewhere.
	ParseTitles bool `koanf:"parse_titles"`
	// ComicOnlyIndexers restricts Prowlarr indexers to validated comic issues.
	ComicOnlyIndexers []ComicOnlyIndexer `koanf:"comic_only_indexers"`
	// StallAfter is a torrent client's no-progress window (#811), as a
	// duration ("6h"): an incomplete transfer that fetches nothing for longer
	// is reported stalled, so its release is blocked and a fresh search runs.
	// Empty is the default (6h); "0" turns the rule off. Ignored for every
	// other kind.
	StallAfter string `koanf:"stall_after"`
	// DownloadDir is where a Transmission client puts Heyarr's transfers, in
	// the CLIENT's filesystem namespace (#882), sent as torrent-add's
	// download-dir. Unset leaves the instance's session default, which is what
	// every grab got before this existed — and which Transmission's own UI
	// changes whenever somebody picks a folder by hand. Must be absolute, and
	// when Heyarr sees the client's disk under another prefix, path_map must
	// cover it: a completed transfer's path is resolved through the mapping
	// like any other. Refused for every other kind.
	DownloadDir string `koanf:"download_dir"`
	// PathMap translates the download client's filesystem namespace into
	// Heyarr's. Meaningful only for a download provider.
	//
	// It lives on the PROVIDER rather than in a global table keyed by host,
	// which is where the *arr stack puts it. Keying by host breaks the moment
	// a client is reachable by two names, and putting it on a different
	// settings page from the client it describes means the two drift. §59
	// centralises provider configuration precisely to stop that: the mapping
	// is part of how you reach this provider.
	PathMap []PathMapping `koanf:"path_map"`

	// Label tags this instance's transfers in a shared download client, so
	// Heyarr can tell its own from the operator's — and from a second Heyarr's.
	// Empty means the client's default.
	Label string `koanf:"label"`

	// Offers is what a FAKE indexer answers with, and is meaningless for
	// anything else.
	//
	// It exists because the milestone's central claim — Heyarr decides what
	// should exist and explains its choice, with no real indexer present — is
	// only demonstrable end to end if the fake can be given something to
	// offer. A fake that always answers nothing proves the empty-search edge
	// and nothing beyond it.
	//
	// It is configuration rather than a test fixture for the same reason Fake
	// itself is production code: the acceptance demo drives the real binary
	// over a real socket, so anything it needs has to be reachable from a
	// config file. Validation refuses it on a non-fake, so it cannot quietly
	// become a way to fabricate results from a real provider.
	Offers []Offer `koanf:"offers"`

	// Enabled allows an operator to keep a provider's configuration while
	// taking it out of routing. Defaults to true, so the common case needs no
	// key — and a disabled provider is still REPORTED, because "why is nothing
	// searching" should be answerable from GET /api/v1/providers rather than by
	// re-reading the config file.
	Enabled *bool `koanf:"enabled"`
}

// CredentialEntry is the typed credential block as configuration writes it.
//
//	credential:
//	  username: heyarr        # basic only
//	  password: "p:ssw0rd"    # basic only — colons are just characters here
//
//	credential:
//	  token: "sk-live-..."    # token only
//
// Which keys are permitted is decided by the kind's declared scheme, and a key
// belonging to another scheme is refused by name. That refusal is the feature:
// the alternative is `token` on a Transmission entry being silently ignored,
// which is the same class of quiet failure this whole change is about.
type CredentialEntry struct {
	Username string       `koanf:"username"`
	Password secret.Value `koanf:"password"`
	Token    secret.Value `koanf:"token"`
}

// IsZero reports whether the block names no username and holds no secret: a
// `credential:` key written with nothing under it.
func (c CredentialEntry) IsZero() bool {
	return c.Username == "" && c.Password.IsZero() && c.Token.IsZero()
}

// The configuration block redacts as a WHOLE, username included.
//
// Secret already covers the password and the token, and that was not enough: a
// log of the raw Entry printed `"username":"heyarr"` beside two redactions,
// which is half of an RFC 7617 pair handed over for free. This was caught by
// the log-scanning test rather than by review, which is the argument for
// scanning output instead of reading code.
//
// Nothing here is dropped rather than redacted, for Secret's reason: "there is
// a credential and you are not being shown it" and "there is no credential"
// must stay tellable apart by an operator debugging a 401.
//
// String redacts, covering %v and %+v on an Entry that holds one.
func (c CredentialEntry) String() string { return secret.Redacted }

// LogValue redacts for slog, including slog.Any over a whole Entry.
func (c CredentialEntry) LogValue() slog.Value { return slog.StringValue(secret.Redacted) }

// MarshalJSON redacts, so the block cannot reach an API response or a
// JSON-handler log line.
func (c CredentialEntry) MarshalJSON() ([]byte, error) { return json.Marshal(secret.Redacted) }

// ComicOnlyIndexer binds a Prowlarr instance's indexer ID to its definition.
type ComicOnlyIndexer struct {
	ID         int    `koanf:"id"`
	Definition string `koanf:"definition"`
}

// PathMapping is one prefix substitution, as configuration writes it.
//
// Declared here rather than imported from internal/downloads because
// internal/downloads imports THIS package for the Provider contract, and the
// other direction would be a cycle. The download client converts it into its
// own ordered form.
type PathMapping struct {
	Remote string `koanf:"remote"`
	Local  string `koanf:"local"`
}

// Offer is a canned answer a fake indexer gives to one search title.
type Offer struct {
	// Title is the work title this answers for, matched case-insensitively.
	Title string `koanf:"title"`
	// Candidates is what to return.
	Candidates []OfferedCandidate `koanf:"candidates"`
}

// OfferedCandidate is one release a fake offers.
type OfferedCandidate struct {
	// ID is the provider's identity for the release. Required: it is the
	// evaluator's tie-break, and a candidate without one cannot be ranked
	// deterministically.
	ID    string `koanf:"id"`
	Title string `koanf:"title"`
	// Attributes is what is known about it, keyed by §62's attribute names.
	//
	// A key that is ABSENT means "could not be determined", exactly as it does
	// for a real provider — so a fake can exercise §63's `undetermined` path,
	// which is most of how a degraded node behaves and is otherwise
	// unreachable without a real indexer that omits a field.
	Attributes map[string]any `koanf:"attributes"`
	// Fetch is what a download client would be handed to fetch this release —
	// a magnet URI, or the URL of a .torrent or .nzb.
	//
	// # Why it is not called `source`
	//
	// Because `source` is already taken, one nesting level down and meaning
	// something entirely different: §62's `attributes.source` is the release's
	// provenance — `web-dl`, `remux`, `webrip` — and it is what a quality
	// profile gates on. Two keys spelled the same, adjacent in the same block,
	// carrying unrelated meanings is a configuration file that reads correctly
	// and is understood wrongly.
	//
	// The Go field on ReleaseCandidate stays `Source` because there it sits
	// beside an Attributes MAP rather than beside a sibling key, so the two
	// cannot be confused by eye.
	//
	// Optional, and the omission is meaningful rather than lazy: a candidate
	// with no fetchable link is one an indexer listed and offered no way to
	// get — a real shape, which the grab refuses rather than retrying.
	//
	// It is NOT a secret.Value here even though it becomes one. A fake's link
	// is written in a config file by the person reading it, so redacting it in
	// that file's own error messages would hide the value they just typed —
	// and there is no credential to protect, because a fake talks to nothing.
	Fetch string `koanf:"fetch"`
}

// UnmarshalJSON accepts the object form, so configuration and fixtures read
// naturally despite MarshalJSON being asymmetric. The redaction is on the way
// OUT, not the way in.
func (c *CredentialEntry) UnmarshalJSON(b []byte) error {
	var raw struct {
		Username string       `json:"username"`
		Password secret.Value `json:"password"`
		Token    secret.Value `json:"token"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	c.Username, c.Password, c.Token = raw.Username, raw.Password, raw.Token
	return nil
}
