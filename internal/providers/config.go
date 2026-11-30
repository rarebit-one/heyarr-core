package providers

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/domain/policy"
	"github.com/rarebit-one/heyarr-core/internal/domain/secret"
)

// Kind is which PROTOCOL an entry speaks — not which product it is.
//
// Separate from Capability because they answer different questions. A KIND
// decides which client code runs. A CAPABILITY is what it does for us, and is
// what routing matches on. A service that both indexed and downloaded would be
// one kind with two capabilities, and merging the concepts would make that
// unrepresentable.
//
// # Protocols, not products (ADR-0028)
//
// `torznab`, not `prowlarr`. Heyarr binds to the documented interface, so
// Prowlarr is one implementation of it and Jackett is another — and a tracker
// exposing Torznab natively needs no integration at all.
//
// A product name here would look harmless and would be wrong in a way that
// compounds: it puts a vendor in the configuration an operator writes, in the
// fixture corpus directory, and in the client package name, and undoing it
// later means a migration plus every deployment's config. `transmission` is
// the honest exception — the RPC it speaks has no name of its own and no
// second implementation.
type Kind string

const (
	// KindTorznab is an indexer speaking Torznab (§59, ADR-0028). Prowlarr and
	// Jackett both serve it; so do some trackers directly.
	KindTorznab Kind = "torznab"
	// KindNewznab is an indexer speaking Newznab (§59, ADR-0028) — the usenet
	// counterpart of Torznab.
	//
	// Torznab IS Newznab plus a torrent extension, so the two are one wire
	// protocol and ONE client serves both (internal/indexers): ADR-0028's rule
	// is to implement the protocol, not the product, and a second client would
	// be that rule broken. The kind exists because an operator names a USENET
	// indexer, whose releases carry a usenet source — an .nzb URL, not a magnet —
	// and are therefore grabbed by a usenet download client (SABnzbd or NZBGet,
	// deferred to a daemon-in-the-loop harness, #379). The distinction that
	// matters at runtime is the release's source, which routes on its own; the
	// search is identical.
	KindNewznab Kind = "newznab"
	// KindProwlarr is an indexer AGGREGATOR — one Prowlarr instance standing in
	// for every indexer it manages (ADR-0090). Unlike KindTorznab, which points
	// at ONE indexer's Torznab feed (Prowlarr's per-indexer `/{id}/api`), a
	// KindProwlarr provider speaks Prowlarr's own `/api/v1` and fans a search
	// across all of them, so heyarr's searchable set tracks Prowlarr's live —
	// add or remove an indexer in Prowlarr and the next search reflects it, with
	// no per-indexer heyarr config. One endpoint (Prowlarr's base URL), one
	// api_key (its X-Api-Key). KindTorznab stays the single-feed door.
	KindProwlarr Kind = "prowlarr"
	// KindTransmission is the initial acquisition transport (§58).
	// Implemented in M3-10.
	KindTransmission Kind = "transmission"
	// KindQBittorrent is a torrent transport speaking the qBittorrent Web API
	// v2 (§58, M11). A second real download client beside Transmission: it takes
	// magnet/.torrent sources and refuses the rest, so it composes with the
	// other clients, and like every download client its live exercise is opt-in
	// against a real instance — never a daemon in CI (ADR-0026).
	KindQBittorrent Kind = "qbittorrent"
	// KindSABnzbd is a USENET download client speaking the SABnzbd HTTP API
	// (§58, M11). The first usenet client beside the torrent ones: it takes .nzb
	// sources and refuses the rest, so it composes with the torrent and http
	// clients, and like every download client its live exercise is opt-in against
	// a real instance — never a daemon in CI (ADR-0026). NZBGet, the other usenet
	// client, is a later kind behind the same Downloader contract (#379).
	KindSABnzbd Kind = "sabnzbd"
	// KindNZBGet is the other USENET download client, speaking the NZBGet
	// JSON-RPC API (§58, §59, M11, #379). Like SABnzbd it takes .nzb sources and
	// refuses the rest, so the two compose behind the same Downloader contract
	// and an operator picks whichever usenet daemon they run. What differs from
	// SABnzbd is only the wire (JSON-RPC over POST, HTTP basic auth); like every
	// download client its live exercise is opt-in against a real instance, never
	// a daemon in CI (ADR-0026).
	KindNZBGet Kind = "nzbget"
	// KindHTTP is a plain-HTTP download client (§58): the release's source is a
	// direct http(s) URL and HEYARR is the client that fetches it, so unlike
	// Transmission there is no daemon to reach and no per-instance endpoint —
	// the URL arrives per release. It refuses any source that is not an http(s)
	// URL (a magnet or an .nzb belongs to another client), so it composes with
	// them rather than competing for their transfers.
	KindHTTP Kind = "http"
	// KindTVDB is a metadata provider speaking TheTVDB v4 (§59, M12, ADR-0058):
	// it enumerates a TV series' episodes and air dates so a followed source can
	// project a want per episode. It is the first CapabilityMetadata kind — the
	// capability capability.go reserved in Milestone 3 with nothing implementing
	// it. TMDB is a pluggable later kind behind the same FeedProvider interface;
	// this names the service the way `transmission` does, because the v4 API has
	// no second implementation to abstract over (ADR-0028).
	KindTVDB Kind = "tvdb"
	// KindTMDB is a metadata provider speaking The Movie Database (TMDB) v3 (§59,
	// M12, ADR-0058/0077): it discovers TV series and enumerates a series'
	// episodes and air dates so a followed source can project a want per episode.
	// It is the pluggable second CapabilityMetadata kind ADR-0058 promised behind
	// the same FeedProvider interface as KindTVDB — a deployment discovers and
	// follows TV series through TMDB when TheTVDB is unavailable
	// (thetvdb/v4-api#382), with no change to the poll loop or the projection.
	//
	// Like KindTVDB it has one well-known v3 base URL the client defaults to, so
	// an operator supplies a token, not an address, and its credential is one
	// opaque secret (AuthToken): a TMDB v4 read access token this adapter sends as
	// an Authorization: Bearer header against the v3 endpoints — a header, not a
	// query api_key, so the secret never travels in a URL. It names the service
	// the way `tvdb` does, because the v3 API has no second implementation to
	// abstract over (ADR-0028).
	//
	// It is ALSO the enrich provider for held films and series (ADR-0122,
	// ADR-0087's named revisit): keyed on a held movie or series Work — its
	// title and year, or a tmdb/imdb/tvdb id already recorded — it returns the
	// canonical ids, the overview and genres, and the poster AND backdrop the
	// enrich job stores on the node, so every client is served the same
	// artwork rather than each fetching its own. Movies are still never
	// FOLLOWED — the follow model has no movie source type (ADR-0077) — but a
	// held one is enriched like a held book is.
	KindTMDB Kind = "tmdb"
	// KindPodcast is a metadata provider that parses a podcast RSS feed (§59,
	// M12 Phase 2): it enumerates a feed's <item> entries so a followed source
	// can project a want per episode, each carrying the entry's <enclosure> URL
	// as its direct release. Like KindHTTP its "endpoint" is not configured — the
	// feed URL is the source's own FeedRef, handed in per enumerate — and like a
	// public RSS feed it needs no credential. It is a second CapabilityMetadata
	// kind beside KindTVDB; the two differ only in the wire format they parse, and
	// the neutral followed.FeedItem is what the poll loop reads from either.
	KindPodcast Kind = "podcast"
	// KindYoutube is a metadata provider that parses a YouTube channel's RSS
	// feed (§59, M12 Phase 3): the public, key-less feed at
	// youtube.com/feeds/videos.xml?channel_id=… enumerates a channel's recent
	// videos so a followed source can project a want per video. Its "endpoint"
	// is not configured — the channel feed URL is the source's own FeedRef,
	// handed in per enumerate — and like a public feed it needs no credential.
	// It is a third CapabilityMetadata kind beside KindTVDB and KindPodcast; the
	// three differ only in the wire format they parse, and the neutral
	// followed.FeedItem is what the poll loop reads from any of them.
	//
	// A video has no directly-fetchable enclosure — the watch URL is an HTML
	// page, not the bytes — so unlike a podcast this adapter tags each item's
	// source for the KindYtDlp download client rather than the plain-HTTP one
	// (followed.YtDlpSourceScheme, ADR-0062).
	KindYoutube Kind = "youtube"
	// KindYtDlp is a download client that fetches a video by running the
	// external `yt-dlp` tool (§58, M12 Phase 3, ADR-0062). It is the first
	// transport that is a SUBPROCESS rather than a socket: it accepts only the
	// yt-dlp-tagged sources a KindYoutube feed produces (followed.YtDlpSourceScheme)
	// and refuses everything else, so it composes with the http and torrent
	// clients rather than competing for their transfers — and refusing a plain
	// http source is also just correct, since it would hand yt-dlp a page it has
	// no reason to want.
	//
	// yt-dlp is a SYSTEM DEPENDENCY expected on PATH, not vendored or
	// containerised (a deploy decision, plan §8): a host without it degrades
	// gracefully — the transfer fails with a named error rather than the process
	// refusing to start — and like every download client its byte-moving is
	// exercised only against the live tool, never in CI (ADR-0026).
	KindYtDlp Kind = "yt-dlp"
	// KindLgogdownloader is a download client that fetches a game the operator
	// owns on GOG by running `lgogdownloader` against their library, and verifies
	// every file against GOG's manifest before the transfer completes. It takes
	// only acquisition.GOGSourceScheme-tagged sources (ADR-0120). No endpoint and
	// no credential: the GOG login lives in lgogdownloader's own config.
	KindLgogdownloader Kind = "lgogdownloader"
	// KindWebFeed is a metadata provider that parses a web publication's RSS or
	// Atom feed (§59, M12 Phase 4): it enumerates a feed's article entries so a
	// followed source can project a want per article. Like KindPodcast and
	// KindYoutube its "endpoint" is not configured — the feed URL is the source's
	// own FeedRef, handed in per enumerate — and a public feed needs no
	// credential. It is a fourth CapabilityMetadata kind; the four differ only in
	// the wire format they parse, and the neutral followed.FeedItem is what the
	// poll loop reads from any of them.
	//
	// An article has no directly-fetchable file — its bytes are an HTML page — so
	// this adapter tags each item's source for the KindWebCapture client rather
	// than the plain-HTTP one (followed.WebCaptureSourceScheme, ADR-0063).
	KindWebFeed Kind = "webfeed"
	// KindWebCapture is a download client that archives a web article by
	// capturing its page into a single, self-contained HTML file — stylesheets
	// inlined, images embedded as data: URIs, external references dropped (§58,
	// M12 Phase 4, ADR-0063). Like the other download clients it accepts only the
	// tagged sources a KindWebFeed adapter produces (followed.WebCaptureSourceScheme)
	// and refuses everything else, so it composes with the http, torrent and
	// yt-dlp clients rather than competing for their transfers.
	KindWebCapture Kind = "web-capture"
	// KindOpenSubtitles is a subtitle provider (ADR-0085, M12 Phase 5): it
	// fetches a subtitle for content the library holds but has no caption for,
	// from opensubtitles.com's REST API. It is the first CapabilitySubtitle kind.
	//
	// It names the vendor for the reason the Kind doc gives: the .com REST API
	// has no second implementation to abstract over (ADR-0028), so `opensubtitles`
	// is the honest name of the thing an operator configures. Like KindTVDB and
	// KindTMDB it has one well-known base URL the client defaults to, so an
	// operator supplies credentials, not an address.
	//
	// Its auth is the reason AuthTokenBasic exists (credential.go): search
	// authenticates with an Api-Key header, but the /download endpoint that mints
	// a file's fetch URL — and spends the account's daily quota — needs a JWT the
	// client obtains from a username+password login. Two secrets, one provider,
	// declared as one scheme.
	KindOpenSubtitles Kind = "opensubtitles"
	// KindMusicBrainz is an enrich provider speaking the MusicBrainz WS/2 API
	// (ADR-0087, M12 Phase 6): given a held music Work — its artist and album — it
	// returns the release's MBID and, via the linked Cover Art Archive, its cover.
	// It is the first CapabilityEnrich kind for music.
	//
	// It is KEYLESS: MusicBrainz and the Cover Art Archive are public and need no
	// operator secret (AuthNone), so unlike the video and subtitle providers it
	// takes no credential and no sops secret — configuring it is at most an
	// endpoint (defaulted) and a User-Agent. MusicBrainz REQUIRES a descriptive
	// User-Agent and enforces ~1 req/s, which the client respects via the shared
	// proactive rate limiter (internal/providers/ratelimit, ADR-0085). Like
	// KindTVDB it has one well-known base URL the client defaults to.
	KindMusicBrainz Kind = "musicbrainz"
	// KindOpenLibrary is an enrich provider speaking the Open Library search API
	// (ADR-0087, M12 Phase 6): given a held book Work — its author and title — it
	// returns the OLID and the cover URL (covers.openlibrary.org), and the
	// canonical title+author a confident match corrects the Work's display
	// identity from (ADR-0088). It is the first CapabilityEnrich kind for books.
	//
	// It is KEYLESS (AuthNone) for KindMusicBrainz's reason — Open Library is
	// public — so it takes no credential and no sops secret. It respects the
	// shared rate limiter as a courtesy to a free public service. Like KindTVDB it
	// has one well-known base URL the client defaults to.
	KindOpenLibrary Kind = "openlibrary"
	// KindFake is an in-process provider that talks to nothing.
	//
	// It is a first-class kind rather than a test-only construct because the
	// acceptance demo needs it: ADR-0026 says a real indexer can never run in
	// CI, so proving "Heyarr decides what should exist and explains its choice"
	// end to end requires something that behaves exactly like a provider and
	// needs no service. Making it a real kind means the demo exercises the same
	// registration, routing and health paths as production rather than a
	// parallel set that could rot.
	//
	// It is inert: it holds no credential, reaches nothing, and reports itself
	// healthy because there is nothing that could be unwell.
	KindFake Kind = "fake"
)

// Kinds lists every kind, in a stable order.
func Kinds() []Kind {
	return []Kind{KindTorznab, KindNewznab, KindProwlarr, KindTransmission, KindQBittorrent, KindSABnzbd, KindNZBGet, KindHTTP, KindTVDB, KindTMDB, KindPodcast, KindYoutube, KindYtDlp, KindLgogdownloader, KindWebFeed, KindWebCapture, KindOpenSubtitles, KindMusicBrainz, KindOpenLibrary, KindFake}
}

// ParseKind validates a kind from configuration.
func ParseKind(s string) (Kind, error) {
	normalised := Kind(strings.ToLower(strings.TrimSpace(s)))
	for _, k := range Kinds() {
		if k == normalised {
			return k, nil
		}
	}
	names := make([]string, 0, len(Kinds()))
	for _, k := range Kinds() {
		names = append(names, string(k))
	}
	return "", fmt.Errorf("%q is not a provider type — it must be one of %s",
		s, strings.Join(names, ", "))
}

// DefaultCapabilities is what a kind can do when configuration does not say.
//
// Configuration MAY name capabilities explicitly, which is what lets a
// `metadata` provider be configured before any kind implements one. When it
// does not, the kind's defaults apply — because making every operator spell out
// that Prowlarr is an indexer is ceremony that teaches nothing.
func DefaultCapabilities(k Kind) []Capability {
	switch k {
	case KindTorznab, KindNewznab, KindProwlarr:
		return []Capability{CapabilityIndexer}
	case KindTransmission, KindQBittorrent, KindSABnzbd, KindNZBGet, KindHTTP, KindYtDlp, KindLgogdownloader, KindWebCapture:
		return []Capability{CapabilityDownload}
	case KindTVDB, KindPodcast, KindYoutube, KindWebFeed:
		return []Capability{CapabilityMetadata}
	case KindTMDB:
		// TMDB is the one kind that answers two questions: it enumerates a
		// followed series' episodes (metadata) AND, keyed on a held film or
		// series, says what it is and where its poster and backdrop are
		// (enrich). Two capabilities on one provider is the registry's ordinary
		// shape — each is routed on its own — not the two-routing-modes-on-one-
		// capability overload ADR-0085 and ADR-0087 refused.
		return []Capability{CapabilityMetadata, CapabilityEnrich}
	case KindOpenSubtitles:
		return []Capability{CapabilitySubtitle}
	case KindMusicBrainz, KindOpenLibrary:
		return []Capability{CapabilityEnrich}
	default:
		// A fake declares nothing by default: what it stands in for is the
		// whole of what a test or the demo is configuring, so it must say.
		return nil
	}
}

// needsEndpoint reports whether a kind must be told where the service is.
//
// The fake reaches nothing, so requiring an endpoint would be requiring a
// fiction. The plain-HTTP client is the second exception for a different
// reason: its "endpoint" is the release's own source URL, handed to it per
// grab, so a single configured endpoint would be a value it never uses. TVDB is
// the third: it has one well-known v4 base URL that the client defaults to, so
// an operator supplies a key, not an address — an endpoint is accepted (tests
// point it at a fixture server) but not required. Podcast is the fourth, and
// for the plain-HTTP client's reason rather than TVDB's: a podcast feed has no
// well-known base URL — the feed URL is the source's own FeedRef, handed to the
// adapter per enumerate — so a single configured endpoint would be a value it
// never uses. Youtube is the fifth and yt-dlp the sixth, each for one of those
// same reasons: a channel feed has no well-known base URL (the feed URL is the
// source's own FeedRef, like podcast), and the yt-dlp client's "endpoint" is the
// watch URL handed to it per grab (like the plain-HTTP client). Webfeed and
// web-capture are the seventh and eighth, for those same two reasons: a web feed
// has no well-known base URL (its FeedRef is the feed URL), and the web-capture
// client's "endpoint" is the article URL handed to it per grab. TMDB is the
// ninth, for TVDB's reason: one well-known v3 base URL the client defaults to,
// so an operator supplies a token, not an address (an endpoint is accepted, so
// tests can point it at a fixture server, but not required). OpenSubtitles is
// the tenth, for TVDB's and TMDB's reason: one well-known .com base URL the
// client defaults to, so an operator supplies credentials, not an address (an
// endpoint is accepted, so tests can point it at a fixture server, but not
// required).
func needsEndpoint(k Kind) bool {
	return k != KindFake && k != KindHTTP && k != KindTVDB && k != KindTMDB && k != KindPodcast &&
		k != KindYoutube && k != KindYtDlp && k != KindLgogdownloader && k != KindWebFeed && k != KindWebCapture &&
		k != KindOpenSubtitles && k != KindMusicBrainz && k != KindOpenLibrary
}

// needsCredential reports whether a kind must be given one.
//
// Prowlarr authenticates every request with an API key, so a Prowlarr with no
// credential is a provider that will 401 on its first search — an hour later,
// looking like an indexer problem rather than a configuration one.
//
// Transmission does NOT: an operator running it on a trusted network with
// authentication off is an ordinary, supported deployment, and refusing to
// start would be Heyarr insisting on a policy the operator already declined.
func needsCredential(k Kind) bool {
	return k == KindTorznab || k == KindNewznab || k == KindProwlarr || k == KindTVDB || k == KindTMDB ||
		k == KindOpenSubtitles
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
	APIKey Secret `koanf:"api_key"`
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

// Resolved is an Entry that has been validated.
//
// A separate type so that "this came from configuration" and "this has been
// checked" are not the same value with a flag on it. Everything downstream
// takes a Resolved, so there is no path that skips validation.
type Resolved struct {
	Name     string
	Kind     Kind
	Endpoint *url.URL
	// Credential is typed by the kind's declared auth scheme (ADR-0031).
	//
	// It replaces a bare Secret so that a caller cannot read a token out of a
	// basic credential, or a password out of a token one, and so that the
	// shape a provider needs is declared rather than conventionally encoded.
	Credential   Credential
	Capabilities []Capability
	PathMap      []PathMapping
	Label        string
	Enabled      bool
	// ParseTitles is the resolved parse_titles flag (ADR-0091), carried to the
	// indexer constructor. False for every non-indexer provider.
	ParseTitles       bool
	ComicOnlyIndexers []ComicOnlyIndexer
	// StallAfter is the resolved stall_after: zero for the default, negative
	// for off (#811).
	StallAfter time.Duration
	// DownloadDir is the resolved download_dir: empty for the session default
	// (#882). Set only on a Transmission provider.
	DownloadDir string
	// Offers is a fake indexer's canned answers, already converted into domain
	// candidates so nothing downstream has to parse configuration.
	Offers map[string][]acquisition.ReleaseCandidate
}

// Validate checks a configured provider block and returns what it resolved to.
//
// # This is the startup half of ADR-0025's asymmetry
//
// ADR-0023 made a configured-but-unresolvable BINARY a startup error, because
// somebody named that binary and silently using none is worse than not
// starting. The same reasoning applies to a provider whose configuration cannot
// possibly work: a malformed endpoint or a missing required credential is a
// typo, and a typo found at startup costs seconds where the same typo found at
// the first search costs an afternoon of looking at the wrong system.
//
// What is deliberately NOT checked here is whether anything answers. That
// inverts ADR-0023's asymmetry and it is the whole of ADR-0025: a download
// client that is down at 03:00 must not stop Heyarr from serving the library at
// 03:01. Reachability is checked continuously, by a job, and reported.
//
// Every message names the provider and the field, because an instance with six
// providers produces an error somebody has to act on without reading the source.
func Validate(entries []Entry) ([]Resolved, error) {
	out := make([]Resolved, 0, len(entries))
	seen := map[string]bool{}

	for i, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			return nil, fmt.Errorf("providers[%d] has no name", i)
		}
		if seen[name] {
			// Two providers sharing a name make health, routing and a
			// candidate's Provider field ambiguous.
			return nil, fmt.Errorf("provider %q is configured twice", name)
		}
		seen[name] = true

		kind, err := ParseKind(e.Type)
		if err != nil {
			return nil, fmt.Errorf("provider %q: type: %w", name, err)
		}

		caps, err := resolveCapabilities(name, kind, e.Capabilities)
		if err != nil {
			return nil, err
		}

		endpoint, err := resolveEndpoint(name, kind, e.Endpoint)
		if err != nil {
			return nil, err
		}

		credential, err := resolveCredential(name, kind, e)
		if err != nil {
			return nil, err
		}
		if needsCredential(kind) && credential.IsZero() {
			return nil, fmt.Errorf(
				"provider %q: a credential is required for a %s provider — "+
					"write api_key, or credential.token — without it every request is "+
					"refused, which looks like an indexer fault hours later rather than "+
					"a configuration one now",
				name, kind)
		}

		enabled := true
		if e.Enabled != nil {
			enabled = *e.Enabled
		}

		if err := validatePathMap(name, e.PathMap); err != nil {
			return nil, err
		}
		if len(e.ComicOnlyIndexers) > 0 && kind != KindProwlarr {
			return nil, fmt.Errorf("provider %q: comic_only_indexers requires Prowlarr", name)
		}
		seenComicIDs := make(map[int]bool)
		for _, indexer := range e.ComicOnlyIndexers {
			if indexer.ID <= 0 || strings.TrimSpace(indexer.Definition) == "" || seenComicIDs[indexer.ID] {
				return nil, fmt.Errorf("provider %q: invalid comic_only_indexers entry", name)
			}
			seenComicIDs[indexer.ID] = true
		}

		stallAfter, err := resolveStallAfter(name, e.StallAfter)
		if err != nil {
			return nil, err
		}
		downloadDir, err := resolveDownloadDir(name, kind, e.DownloadDir)
		if err != nil {
			return nil, err
		}
		offers, err := resolveOffers(name, kind, e.Offers)
		if err != nil {
			return nil, err
		}

		out = append(out, Resolved{
			Name:              name,
			Kind:              kind,
			Endpoint:          endpoint,
			Credential:        credential,
			Capabilities:      caps,
			PathMap:           e.PathMap,
			Label:             strings.TrimSpace(e.Label),
			Enabled:           enabled,
			ParseTitles:       e.ParseTitles,
			ComicOnlyIndexers: e.ComicOnlyIndexers,
			StallAfter:        stallAfter,
			DownloadDir:       downloadDir,
			Offers:            offers,
		})
	}
	// An unscoped second adapter to the same instance would bypass a restriction.
	// Reject all equivalent duplicate endpoints when either declares restrictions,
	// even if their configurations currently match, so they cannot drift apart.
	for i := range out {
		if out[i].Kind != KindProwlarr || !out[i].Enabled {
			continue
		}
		for j := 0; j < i; j++ {
			if out[j].Kind == KindProwlarr && out[j].Enabled &&
				(len(out[i].ComicOnlyIndexers) > 0 || len(out[j].ComicOnlyIndexers) > 0) &&
				canonicalProwlarrEndpoint(out[i].Endpoint) == canonicalProwlarrEndpoint(out[j].Endpoint) {
				return nil, fmt.Errorf("providers %q and %q: duplicate Prowlarr endpoint with comic-only restrictions", out[j].Name, out[i].Name)
			}
		}
	}
	return out, nil
}

// canonicalProwlarrEndpoint compares network-equivalent URL spellings, without
// DNS resolution (which cannot establish that two hostnames are the same app).
func canonicalProwlarrEndpoint(u *url.URL) string {
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return strings.ToLower(u.Scheme) + "://" + net.JoinHostPort(host, port) + path.Clean("/"+u.Path)
}

// resolveOffers turns a fake's canned answers into domain candidates.
//
// It refuses `offers` on anything that is not a fake, which is the point of
// validating it at all: without that, `offers` on a real Prowlarr entry would
// be silently ignored, and an operator would be looking at a config file that
// says something Heyarr does not do. Worse, it would read as a way to
// fabricate results from a real provider.
func resolveOffers(
	name string, kind Kind, offers []Offer,
) (map[string][]acquisition.ReleaseCandidate, error) {
	if len(offers) == 0 {
		return nil, nil
	}
	if kind != KindFake {
		return nil, fmt.Errorf(
			"provider %q: offers is only meaningful for a fake provider, not a %s — "+
				"a real provider answers with what its service returned", name, kind)
	}

	out := make(map[string][]acquisition.ReleaseCandidate, len(offers))
	for i, o := range offers {
		title := strings.TrimSpace(o.Title)
		if title == "" {
			return nil, fmt.Errorf("provider %q: offers[%d] has no title to answer for", name, i)
		}
		key := strings.ToLower(title)
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("provider %q: offers %q twice", name, title)
		}
		candidates := make([]acquisition.ReleaseCandidate, 0, len(o.Candidates))
		for j, c := range o.Candidates {
			id := strings.TrimSpace(c.ID)
			if id == "" {
				// The evaluator's tie-break. A candidate without one cannot be
				// ranked deterministically, and a fake that produced one would
				// be teaching the demo a shape a real provider is refused for.
				return nil, fmt.Errorf(
					"provider %q: offers[%d].candidates[%d] has no id, which is the "+
						"ranking's tie-break", name, i, j)
			}
			attrs, err := parseOfferedAttributes(c.Attributes)
			if err != nil {
				return nil, fmt.Errorf("provider %q: offers[%d].candidates[%d]: %w",
					name, i, j, err)
			}
			candidates = append(candidates, acquisition.ReleaseCandidate{
				ID: id, Title: strings.TrimSpace(c.Title), Provider: name, Attributes: attrs,
				Source: secret.Value(strings.TrimSpace(c.Fetch)),
			})
		}
		out[key] = candidates
	}
	return out, nil
}

// parseOfferedAttributes converts YAML scalars into policy values.
//
// It routes through JSON deliberately: policy.Value already infers its kind
// from a JSON scalar, and that inference is what makes `"1080"` a caught typo
// rather than a working rule. A second, YAML-shaped conversion here would be a
// second place for the two to disagree.
func parseOfferedAttributes(in map[string]any) (acquisition.Attributes, error) {
	if len(in) == 0 {
		return acquisition.Attributes{}, nil
	}
	out := make(acquisition.Attributes, len(in))
	for rawName, rawValue := range in {
		attr := policy.Attribute(strings.ToLower(strings.TrimSpace(rawName)))
		kind, known := policy.KindOf(attr)
		if !known {
			return nil, fmt.Errorf("there is no attribute called %q", rawName)
		}
		encoded, err := json.Marshal(rawValue)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rawName, err)
		}
		var v policy.Value
		if err := json.Unmarshal(encoded, &v); err != nil {
			return nil, fmt.Errorf("%s: %w", rawName, err)
		}
		if v.Kind != kind {
			return nil, fmt.Errorf("%s is a %s attribute and was given %s",
				rawName, kind, v.String())
		}
		out[attr] = v
	}
	return out, nil
}

func resolveCapabilities(name string, kind Kind, declared []string) ([]Capability, error) {
	if len(declared) == 0 {
		caps := DefaultCapabilities(kind)
		if len(caps) == 0 {
			return nil, fmt.Errorf(
				"provider %q: capabilities is required for a %s provider, "+
					"which has no default", name, kind)
		}
		return sortCapabilities(caps), nil
	}

	caps := make([]Capability, 0, len(declared))
	seen := map[Capability]bool{}
	for _, raw := range declared {
		c, err := ParseCapability(raw)
		if err != nil {
			return nil, fmt.Errorf("provider %q: capabilities: %w", name, err)
		}
		if seen[c] {
			continue
		}
		seen[c] = true
		caps = append(caps, c)
	}
	return sortCapabilities(caps), nil
}

// resolveEndpoint parses and sanity-checks the address of a service.
//
// Every failure here is a typo somebody can fix in ten seconds, and every one
// of them would otherwise surface as a runtime error in a background job.
func resolveEndpoint(name string, kind Kind, raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if needsEndpoint(kind) {
			return nil, fmt.Errorf("provider %q: endpoint is required for a %s provider", name, kind)
		}
		return nil, nil //nolint:nilnil // a fake has no endpoint, and that is not an error
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("provider %q: endpoint %q is not a URL: %w", name, trimmed, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		// A bare "localhost:9091" parses without error and yields scheme
		// "localhost" — which is the single most common way to write this
		// wrong, and it produces a dial to nowhere rather than a parse failure.
		return nil, fmt.Errorf(
			"provider %q: endpoint %q must start with http:// or https:// — "+
				"a bare host:port parses as a URL scheme and dials nothing",
			name, trimmed)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("provider %q: endpoint %q names no host", name, trimmed)
	}
	if u.User != nil {
		// Credentials in a URL end up in logs, in error messages and in
		// process listings, and this package's whole redaction story assumes
		// they live in APIKey. Refuse rather than silently strip: an operator
		// whose credential vanished would have a provider that 401s for no
		// visible reason.
		return nil, fmt.Errorf(
			"provider %q: endpoint must not contain credentials — "+
				"put them in api_key, where they are kept out of logs and responses", name)
	}
	return u, nil
}

// validatePathMap refuses a mapping that cannot work.
//
// Shape only — the ordering and the resolution live in internal/downloads,
// which owns what a mapping MEANS. What is checked here is what configuration
// can be wrong about: an empty side, or a relative path where an absolute one
// is required. Every one of those would otherwise surface as "ingest cannot
// find the file" hours later, looking like an ingest fault.
func validatePathMap(name string, maps []PathMapping) error {
	seen := map[string]bool{}
	for i, m := range maps {
		remote := strings.TrimSpace(m.Remote)
		local := strings.TrimSpace(m.Local)
		switch {
		case remote == "":
			return fmt.Errorf("provider %q: path_map[%d] has no remote prefix", name, i)
		case local == "":
			return fmt.Errorf("provider %q: path_map[%d] has no local prefix", name, i)
		case !strings.HasPrefix(remote, "/"):
			return fmt.Errorf(
				"provider %q: path_map[%d] remote %q must be absolute — it is a prefix "+
					"of what the download client reports, and that is absolute", name, i, remote)
		case !strings.HasPrefix(local, "/"):
			return fmt.Errorf(
				"provider %q: path_map[%d] local %q must be absolute", name, i, local)
		case seen[remote]:
			// One of them would never apply, and which is an accident of
			// ordering.
			return fmt.Errorf("provider %q: path_map maps %q twice", name, remote)
		}
		seen[remote] = true
	}
	return nil
}

// resolveDownloadDir reads a provider's download_dir (#882): empty is the
// client's session default; anything else must be an absolute path on a
// Transmission provider. Refused elsewhere rather than ignored, so a config
// file never says something Heyarr does not do.
func resolveDownloadDir(name string, kind Kind, raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	switch {
	case dir == "":
		return "", nil
	case kind != KindTransmission:
		return "", fmt.Errorf(
			"provider %q: download_dir is only meaningful for a transmission provider, not a %s", name, kind)
	case !strings.HasPrefix(dir, "/"):
		return "", fmt.Errorf(
			"provider %q: download_dir %q must be absolute — it is a path in the download client's filesystem", name, dir)
	}
	return dir, nil
}

// resolveStallAfter reads a provider's stall_after (#811): empty is the
// client's default (zero), "0" turns the rule off (negative), anything else
// must be a positive duration.
func resolveStallAfter(name, raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	switch raw {
	case "":
		return 0, nil
	case "0":
		return -1, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("provider %q: stall_after %q is not a positive duration (e.g. \"6h\"; \"0\" turns it off)", name, raw)
	}
	return d, nil
}
