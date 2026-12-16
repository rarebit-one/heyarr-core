// Package config loads layered configuration: file, then HEYARR_ environment,
// then flags.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/knadh/koanf/parsers/yaml"
	env "github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/structs"
	"github.com/knadh/koanf/v2"
	"golang.org/x/text/language"

	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
	"github.com/rarebit-one/heyarr-core/internal/domain/policy"
	"github.com/rarebit-one/heyarr-core/internal/providerconfig"
)

// EnvPrefix is the prefix for environment overrides. HEYARR_HTTP_ADDR maps to
// http.addr, HEYARR_LOG_LEVEL to log.level, and so on.
const EnvPrefix = "HEYARR_"

// MnemosyneEnvPrefix is the prefix for Mnemosyne environment overrides.
// MNEMOSYNE_HTTP_ADDR maps to http.addr, and so on.
const MnemosyneEnvPrefix = "MNEMOSYNE_"

// MnemosyneSystemConfigPath is the conventional location of the Mnemosyne
// configuration file on a host install.
const MnemosyneSystemConfigPath = "/etc/mnemosyne/config.yaml"

// MnemosyneConfigPathEnv names the environment variable that supplies the
// config file path for Mnemosyne when --config is not given.
const MnemosyneConfigPathEnv = "MNEMOSYNE_CONFIG"

// Profile selects which API surfaces a controller mounts (ADR-0107). The
// default, ProfileMedia, is heyarr's full stack. ProfilePersonal is the second
// service, Mnemosyne: it mounts only the personal-state plane, vault blob
// upload, placement pins, blob content serving, peer membership (/peers,
// #762), auth/device enrolment/recovery, peer surface and encrypted-state
// replication, GC, health, metrics, events and the backup beat.
type Profile string

const (
	// ProfileMedia is the default: the full heyarr media stack. Byte-identical to
	// today's behaviour; no existing deployment changes.
	ProfileMedia Profile = "media"

	// ProfilePersonal is the Mnemosyne personal-media service. It mounts only
	// the personal-state plane and the infrastructure it needs. Libraries,
	// scanner, ingest, search, acquisition, identification, render, relay,
	// transcode, compat adapters and MCP are all excluded. mDNS discovery stays
	// but announces `_mnemosyne._tcp`, never `_heyarr._tcp` (#758).
	ProfilePersonal Profile = "personal"
)

// Config is the whole of Heyarr's configuration. It is passed to every role;
// no package reads configuration from anywhere else.
type Config struct {
	// DataDir is the root beneath which Heyarr keeps everything it owns.
	// CASRoot and Database default to paths inside it.
	DataDir string `koanf:"data_dir"`

	// Profile selects which API surfaces the controller mounts (ADR-0107).
	// "media" is the default and gives full heyarr behaviour. "personal"
	// is the Mnemosyne service: only the personal-state plane and its
	// supporting infrastructure. The mnemosyne binary forces this to
	// "personal" and refuses any other value.
	Profile Profile `koanf:"profile"`

	CAS       CAS       `koanf:"cas"`
	Database  Database  `koanf:"database"`
	HTTP      HTTP      `koanf:"http"`
	Peer      Peer      `koanf:"peer"`
	Log       Log       `koanf:"log"`
	Media     Media     `koanf:"media"`
	Libraries []Library `koanf:"libraries"`

	// Language is the household's audio-language preference (§62, #558),
	// applied to the seeded VIDEO profiles as prefer rules at start so a
	// foreign dub is out-scored by the wanted language without being rejected
	// for its language (#129). It is disabled unless `language.prefer` names a
	// language; a profile that states its own language rule overrides it.
	Language Language `koanf:"language"`

	// Providers configures the external services Heyarr talks to — indexers,
	// download clients — through the centralised registry (§59, M3-07).
	//
	// It lives here, alongside `libraries:` and `peer:`, rather than in the
	// database: a node's whole identity is then one reviewable document, and
	// standing up a second machine is copying a file rather than replaying a
	// sequence of API calls. It is also where the operator's other secrets
	// already are.
	//
	// An empty list is a supported, tested configuration — a Heyarr with no
	// providers still scans, ingests, catalogues, verifies, serves ranges and
	// plays. Search and acquire jobs simply stay pending and visible
	// (ADR-0025).
	Providers []providerconfig.Entry `koanf:"providers"`

	// Backup configures the continuous backup of this peer's control plane
	// (§49, ADR-0044). The database is where it lives; the backups are copies of
	// it, so they live under the data directory too unless pointed elsewhere.
	Backup Backup `koanf:"backup"`

	// Retention configures how long the events table and finished job rows are
	// kept before the retention beat prunes them (#721). Old events and done
	// jobs are safe to delete: the only consumer of old events is SSE catch-up
	// (which already has heyarr.stream.gap for a client that falls behind), and
	// a finished job row is not re-run (jobs_dedupe covers only pending and
	// leased rows). Setting any field to "0" or leaving it empty disables that
	// dimension's pruning.
	Retention Retention `koanf:"retention"`

	// Notify points this node at the SHARED Void-Which-Binds notify plane (ADR-0102,
	// superseding ADR-0055's embedded registry): the one place a phone subscribes,
	// which this node asks to wake devices for a push login and for a
	// cruciform-offload unwrap. Push is additive to the QR web-login (ADR-0053) —
	// the QR stays the primary channel — so an empty configuration is fully
	// supported: the login broker still mounts and still shows a QR, it simply
	// wakes no device.
	Notify Notify `koanf:"notify"`

	// Vault selects this device's space-key custody backend (ADR-0098): which
	// Unwrapper opens the space keys sealed for it. It is a device-side choice
	// (the gateway and the vault CLI honour it); the default "software" needs no
	// configuration.
	Vault Vault `koanf:"vault"`

	// Placement configures two-site vault placement (ADR-0114): which siblings
	// this node asks for the blobs they want kept here, and offers its own
	// uploads to. Personal profile only.
	Placement Placement `koanf:"placement"`

	// Acquisition configures fan-out acquisition (ADR-0119): whether this
	// node acquires, with its own download client, the releases its siblings
	// publish on the catalog op-log. Media profile only.
	Acquisition Acquisition `koanf:"acquisition"`

	// Sites maps site names to their CIDR ranges (ADR-0111). Each site is a
	// named network; an address is in a site when it falls inside one of its
	// CIDRs. Empty or absent means single-site: every non-public address is
	// local, every public address is "away".
	Sites map[string][]string `koanf:"sites"`

	// Renderers holds renderer-discovery tuning (ADR-0111 phase 1a). All
	// fields are optional.
	Renderers Renderers `koanf:"renderers"`

	// SiteLinks declares the capacity of inter-site links (ADR-0111 §R2).
	// Each entry names the two sites it connects and its capacity in Mbit/s.
	// If a link between two sites is not listed, the planner allows traffic
	// on that link but skips the capacity check.
	SiteLinks []SiteLink `koanf:"site_links"`

	// Route tunes the route planner (ADR-0111).
	Route Route `koanf:"route"`
}

// Placement configures two-site vault placement (ADR-0114).
//
// A sibling is a peer this node treats as the other site of the same vault:
// every blob uploaded HERE is offered to it, and this node asks it for every
// blob uploaded THERE. Both operators list each other, so neither site can make
// the other hold anything by itself. Ids are this node's ids for its peers, as
// `peers list` shows them (ids are node-local, ADR-0012).
type Placement struct {
	// Siblings is the peer ids of this node's sibling sites. Empty means this
	// node keeps uploads at this site only, and asks nobody.
	Siblings []string `koanf:"siblings"`
	// Interval is how often this node asks its siblings, as a duration
	// ("5m"). Empty uses the default; "0" stops asking (this node still
	// answers siblings that ask it).
	Interval string `koanf:"interval"`
	// ProvisionalUploadPins makes a vault upload's pin to this node
	// provisional: kept for 24 hours unless the writer confirms it with
	// POST /vault/blobs/confirm once the drive change naming the blob is
	// accepted, then released to GC (ADR-0096 amendment, #714). It reclaims
	// the blobs of a vault write that failed after uploading.
	//
	// Off by default, and leave it off until every client that writes to
	// this node's vault sends confirm (heyarr's own CLI does from this
	// release): a client that never confirms would see every upload expire.
	// Pins recorded while it is off are permanent and stay so. Turning it off
	// again stops expiry too: pins already provisional are then kept, never
	// reclaimed, until it is turned back on — the safe side if a client that
	// does not confirm turns up after it was enabled.
	ProvisionalUploadPins bool `koanf:"provisional_upload_pins"`
}

// Acquisition configures fan-out acquisition (ADR-0119).
//
// A sibling that grabs a release publishes its infohash as an `acquire` op;
// with FanOut on, this node ensures the same work and want exist here and
// hands the same release to its own download client, so the two sites hold
// byte-identical copies without the bytes crossing the site-to-site link.
// Publishing is unconditional on a node that can sign; applying is this switch.
type Acquisition struct {
	// FanOut turns on applying siblings' acquire ops. Off, the ops are stored
	// and ignored, exactly as a site that lists no placement sibling ignores
	// placement.
	FanOut bool `koanf:"fan_out"`
	// Interval is how often this node applies the ops it has received, as a
	// duration ("5m"). Empty uses the default; "0" disables the beat. The
	// peer-pull pass runs on the same interval.
	Interval string `koanf:"interval"`
	// PeerPull opts libraries into peer-pull (ADR-0119 amendment, #833).
	PeerPull PeerPull `koanf:"peer_pull"`
}

// PeerPull configures peer-pull of non-swarm assets (ADR-0119 amendment,
// #833).
//
// An asset with no swarm behind it (a library scan, an HTTP, usenet or direct
// fetch) never reaches a sibling through fan-out. For a library named here,
// this node publishes a `hold` op for each such asset, and pulls the assets a
// sibling's holds name into it over the peer surface, verifying every byte.
// Both sites list the library: the origin's list decides what is published,
// the sibling's what is pulled and where it lands.
//
//	acquisition:
//	  peer_pull:
//	    libraries: [roms]
//	    max_blob_bytes: 4294967296
//
// Empty, the default, publishes nothing and applies nothing. It is
// independent of fan_out. List a library only once both sites run a build
// that reads `hold` ops: an older build refuses a sync batch carrying one,
// which stops catalog sync for the pair.
type PeerPull struct {
	// Libraries names this node's libraries that take part, by name.
	Libraries []string `koanf:"libraries"`
	// MaxBlobBytes caps one blob's size: a larger asset is not published and a
	// larger hold is not pulled. 0 uses the default, 4 GiB.
	MaxBlobBytes int64 `koanf:"max_blob_bytes"`
}

// DefaultPeerPullMaxBlobBytes is the per-blob cap when max_blob_bytes is unset.
const DefaultPeerPullMaxBlobBytes int64 = 4 << 30

// Enabled reports whether any library is opted in.
func (p PeerPull) Enabled() bool { return len(p.Libraries) > 0 }

// MaxBlob is the per-blob cap, the default when unset.
func (p PeerPull) MaxBlob() int64 {
	if p.MaxBlobBytes <= 0 {
		return DefaultPeerPullMaxBlobBytes
	}
	return p.MaxBlobBytes
}

// defaultFanOutInterval is how often received acquire ops are applied.
const defaultFanOutInterval = 5 * time.Minute

// FanOutInterval parses acquisition.interval.
func (c Config) FanOutInterval() (time.Duration, error) {
	s := strings.TrimSpace(c.Acquisition.Interval)
	if s == "" {
		return defaultFanOutInterval, nil
	}
	if s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("config: acquisition.interval %q is not a duration (e.g. \"5m\"): %w", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("config: acquisition.interval must not be negative, got %q", s)
	}
	return d, nil
}

// validateAcquisition refuses fan-out outside the media profile: the personal
// profile acquires nothing (ADR-0107).
func (c Config) validateAcquisition() error {
	if _, err := c.FanOutInterval(); err != nil {
		return err
	}
	if c.Acquisition.FanOut && c.Profile != ProfileMedia {
		return fmt.Errorf("config: acquisition.fan_out is for the media profile only (ADR-0107, ADR-0119); "+
			"profile is %q", c.Profile)
	}
	pp := c.Acquisition.PeerPull
	if pp.Enabled() && c.Profile != ProfileMedia {
		return fmt.Errorf("config: acquisition.peer_pull is for the media profile only (ADR-0107, ADR-0119); "+
			"profile is %q", c.Profile)
	}
	if pp.MaxBlobBytes < 0 {
		return fmt.Errorf("config: acquisition.peer_pull.max_blob_bytes must not be negative, got %d", pp.MaxBlobBytes)
	}
	seen := make(map[string]bool, len(pp.Libraries))
	for _, name := range pp.Libraries {
		switch {
		case name == "":
			return errors.New("config: acquisition.peer_pull.libraries contains an empty name")
		case strings.TrimSpace(name) != name:
			return fmt.Errorf("config: acquisition.peer_pull.libraries entry %q has surrounding whitespace", name)
		case seen[name]:
			return fmt.Errorf("config: acquisition.peer_pull.libraries lists %q twice", name)
		}
		seen[name] = true
	}
	return nil
}

// Vault configures device-side space-key custody (ADR-0098). The device
// encryption key is reached only through an Unwrapper, whose custody is a
// pluggable per-platform backend; this selects it.
type Vault struct {
	// Enabled is the server-side switch for the vault API surface (ADR-0107):
	// the vault blob upload route and the placement-pin route. It is the
	// personal profile's alone, and always true there (Mnemosyne): the vault IS
	// the service. The media profile (heyarr) refuses it since the gen1 vault
	// was retired (#754): heyarr serves media, and a person's files live in
	// Mnemosyne. False, or unset, on heyarr.
	Enabled bool `koanf:"enabled"`

	// Unwrapper selects the custody backend: "software" (default, in-process
	// ECDH), "yubikey" (the X25519 agreement runs on an OpenPGP card), "tpm"
	// (the key is sealed to a TPM under a PCR+PIN policy), "cruciform" (the
	// desktop holds no key and offloads each unwrap to the paired phone, ADR-0098),
	// or "sealedfile" (an executor's passphrase-sealed recipient key, ADR-0104).
	Unwrapper string `koanf:"unwrapper"`
	// YubiKey configures the on-card backend; used only when unwrapper=yubikey.
	YubiKey VaultYubiKey `koanf:"yubikey"`
	// TPM configures the TPM-gated backend; used only when unwrapper=tpm.
	TPM VaultTPM `koanf:"tpm"`
	// Cruciform configures the offload backend; used only when unwrapper=cruciform.
	Cruciform VaultCruciform `koanf:"cruciform"`
	// SealedFile configures an executor's sealed service-recipient key; used
	// only when unwrapper=sealedfile (ADR-0104).
	SealedFile VaultSealedFile `koanf:"sealedfile"`
}

// VaultSealedFile configures the sealed-file custody backend an executor uses
// for its service-recipient key (ADR-0104, `heyarr recipient init`).
type VaultSealedFile struct {
	// KeyFile is the sealed recipient key. Required when unwrapper=sealedfile.
	KeyFile string `koanf:"key_file"`
	// PINFile reads the sealed file's PIN from an owner-only file. Empty reads
	// the systemd credential named by PINCredential instead. Never an
	// environment variable.
	PINFile string `koanf:"pin_file"`
	// PINCredential is the systemd credential name the PIN is delivered under
	// ($CREDENTIALS_DIRECTORY/<name>). Empty is heyarr-recipient-pin.
	PINCredential string `koanf:"pin_credential"`
}

// VaultYubiKey configures the YubiKey-on-card custody backend.
type VaultYubiKey struct {
	// Socket is the gpg-agent Assuan socket the backend dials. Empty discovers it
	// via gpgconf — the usual case.
	Socket string `koanf:"socket"`
	// PINFile reads the card User PIN from a file (trimmed). Empty falls back to
	// the HEYARR_VAULT_YUBIKEY_PIN environment variable. The PIN gates the card;
	// it is never written back anywhere.
	PINFile string `koanf:"pin_file"`
}

// VaultTPM configures the TPM-gated custody backend.
type VaultTPM struct {
	// SealedKeyFile is the path to the sealed-key blob the backend unseals
	// (provisioned by the tpm seal step). Required when unwrapper=tpm.
	SealedKeyFile string `koanf:"sealed_key_file"`
	// Device is the TPM resource-manager device to open. Empty uses /dev/tpmrm0.
	Device string `koanf:"device"`
	// PINFile reads the policy PIN from a file (trimmed). Empty falls back to the
	// HEYARR_VAULT_TPM_PIN environment variable. The PIN gates the unseal; it is
	// never written back anywhere.
	PINFile string `koanf:"pin_file"`
}

// VaultCruciform configures the cruciform-offload custody backend.
type VaultCruciform struct {
	// PairFile is the path to the offload pairing config (written by
	// `heyarr device pair-offload`). Empty resolves to cruciform-pairing.json in
	// the device directory — the default location the pairing writes.
	PairFile string `koanf:"pair_file"`
}

// Renderers holds renderer-discovery tuning (ADR-0111 phase 1a).
type Renderers struct {
	// SsdpSearchAddr, when set, binds the M-SEARCH socket to this host:port so
	// discovery goes out on a specific NIC. It must be a concrete (non-wildcard)
	// address with a fixed non-zero port. Useful on a multi-homed host where
	// only one interface faces the LAN the televisions are on.
	SsdpSearchAddr string `koanf:"ssdp_search_addr"`
}

// SiteLink declares the capacity of an inter-site link (ADR-0111 §R2).
type SiteLink struct {
	// Sites names the two ends of the link. Order does not matter; the planner
	// normalises the pair before looking it up.
	Sites [2]string `koanf:"sites"`
	// Mbit is the link capacity in Mbit/s. Must be > 0.
	Mbit float64 `koanf:"mbit"`
}

// Route holds planner tuning for the route decision (ADR-0111).
type Route struct {
	// Headroom is the multiplier applied to the asset bitrate before comparing
	// it to the link capacity. Values > 1 reserve headroom (e.g. 1.5 means the
	// link must have 50% more capacity than the stream needs). 0 is treated as
	// the planner's built-in default (1.5). Must be ≥ 1 when set explicitly.
	Headroom float64 `koanf:"headroom"`
}

// SiteMap resolves an IP address to the site name it belongs to (ADR-0111).
//
// The zero value is a valid single-site map: every non-public address is
// in the controller's own site ("" → peer.site), every public address is "away".
type SiteMap struct {
	entries  []siteEntry
	peerSite string
}

type siteEntry struct {
	name string
	nets []netip.Prefix
}

// SiteOf returns the site name for addr, or "away" if it matches no site.
//
// On a single-site map (no entries), non-public addresses map to the
// controller's own site and public addresses map to "away".
func (m SiteMap) SiteOf(addr netip.Addr) string {
	a := addr.Unmap() // normalise IPv4-in-IPv6
	if len(m.entries) == 0 {
		// Single-site: any non-public address is "here".
		if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() {
			return m.peerSite
		}
		return "away"
	}
	for _, e := range m.entries {
		for _, p := range e.nets {
			if p.Contains(a) {
				return e.name
			}
		}
	}
	return "away"
}

// Self is the site this controller sits in (peer.site).
func (m SiteMap) Self() string { return m.peerSite }

// HasSite reports whether name is a site known to this map.
//
// In single-site mode (no CIDR entries), the only known site is the peer's
// own site. In multi-site mode, every named entry is known.
func (m SiteMap) HasSite(name string) bool {
	if len(m.entries) == 0 {
		return name == m.peerSite
	}
	for _, e := range m.entries {
		if e.name == name {
			return true
		}
	}
	return false
}

// ParseSites parses a sites map from config and returns a SiteMap.
//
// Each site name must be non-empty. Every CIDR must parse. No CIDR may appear
// under two sites (overlap is an error — ambiguous routing). peerSite is the
// name this controller returns for non-public addresses in single-site mode.
func ParseSites(sites map[string][]string, peerSite string) (SiteMap, error) {
	if len(sites) == 0 {
		return SiteMap{peerSite: peerSite}, nil
	}
	var allPrefixes []netip.Prefix // for overlap detection
	var entries []siteEntry
	for name, cidrs := range sites {
		if name == "" {
			return SiteMap{}, errors.New("config: sites entry has an empty name")
		}
		var prefixes []netip.Prefix
		for _, cidr := range cidrs {
			p, err := netip.ParsePrefix(cidr)
			if err != nil {
				return SiteMap{}, fmt.Errorf("config: sites[%q]: %q is not a valid CIDR: %w", name, cidr, err)
			}
			p = p.Masked() // canonical form
			// Overlap check against all earlier prefixes.
			for _, prior := range allPrefixes {
				if prior.Overlaps(p) {
					return SiteMap{}, fmt.Errorf("config: sites CIDR %q overlaps with %q — a CIDR may belong to exactly one site", cidr, prior)
				}
			}
			allPrefixes = append(allPrefixes, p)
			prefixes = append(prefixes, p)
		}
		entries = append(entries, siteEntry{name: name, nets: prefixes})
	}
	return SiteMap{entries: entries, peerSite: peerSite}, nil
}

// Notify configures the wake plane this node calls (ADR-0102). The subscription
// registry and the fan-out both live in the shared plane
// (void-which-binds-notify); this node only asks it to enqueue a wake, over the
// plane's bearer-gated POST /v1/enqueue and /v1/enqueue-unwrap.
//
// The enqueue bearer is a secret, so it is deliberately NOT a configuration key
// (`config print` holds no secrets): it is read from EnqueueTokenFile, else from
// the HEYARR_NOTIFY_ENQUEUE_TOKEN environment variable — see EnqueueToken.
type Notify struct {
	// URL is the shared notify plane's base URL, e.g. https://notify.example:2587.
	// Empty turns push login and the unwrap wake off. It must be https; plain http
	// is accepted only for a loopback host, because the bearer would otherwise
	// cross the network in clear.
	URL string `koanf:"url"`
	// EnqueueTokenFile is a file holding the plane's enqueue bearer (trimmed).
	// Empty falls back to HEYARR_NOTIFY_ENQUEUE_TOKEN.
	EnqueueTokenFile string `koanf:"enqueue_token_file"`
}

// NotifyEnqueueTokenEnv is the environment variable the enqueue bearer is read
// from when notify.enqueue_token_file is not set. It is read directly, never
// through the layered loader, so the bearer never becomes a configuration value.
const NotifyEnqueueTokenEnv = "HEYARR_NOTIFY_ENQUEUE_TOKEN" // #nosec G101 -- the name of a variable, not a credential

// Enabled reports whether a notify plane is configured.
func (n Notify) Enabled() bool { return strings.TrimSpace(n.URL) != "" }

// EnqueueToken resolves the plane's enqueue bearer: the trimmed contents of
// EnqueueTokenFile when it is set, else HEYARR_NOTIFY_ENQUEUE_TOKEN. A configured
// plane with no bearer is an error — every enqueue would be refused, and a push
// that silently never fires reads as the phone being broken. The returned error
// never contains the token.
func (n Notify) EnqueueToken() (string, error) {
	if f := strings.TrimSpace(n.EnqueueTokenFile); f != "" {
		raw, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			return "", fmt.Errorf("config: reading notify.enqueue_token_file %s: %w", f, err)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", fmt.Errorf("config: notify.enqueue_token_file %s is empty", f)
		}
		return tok, nil
	}
	if tok := strings.TrimSpace(os.Getenv(NotifyEnqueueTokenEnv)); tok != "" {
		return tok, nil
	}
	return "", fmt.Errorf("config: notify.url is set but there is no enqueue bearer — set notify.enqueue_token_file or %s", NotifyEnqueueTokenEnv)
}

// validate checks the plane URL's shape: an absolute https URL with a host and
// no userinfo, query or fragment, or plain http to a loopback host.
func (n Notify) validate() error {
	raw := strings.TrimSpace(n.URL)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("config: notify.url %q is not a base URL (e.g. https://notify.example:2587)", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); strings.EqualFold(u.Hostname(), "localhost") || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("config: notify.url %q must be https (plain http only for a loopback host) — the enqueue bearer travels with every request", raw)
}

// Backup configures the control-plane backup cadence (§49, ADR-0044).
type Backup struct {
	// Interval is the backup cadence as a duration string ("5m"). It is also the
	// RPO: at most this much control-plane work is lost if the disk dies between
	// backups (ADR-0044 question 1). Empty or "0" disables the background
	// cadence; `heyarr backup` still takes one on demand.
	Interval string `koanf:"interval"`
	// Dir is where backups are written. Empty derives <data_dir>/backups, so a
	// single data_dir move takes the backups with it.
	Dir string `koanf:"dir"`
	// PeerRetain is how many generations of EACH peer's control-plane backup
	// this node keeps when peers push to it (§50, M7-03). Zero uses a sensible
	// default. Keeping only the newest leaves nothing when the newest is the
	// copy written during the incident, so the default is more than one.
	PeerRetain int `koanf:"peer_retain"`
	// Retain bounds this node's OWN backups under Dir (#697). Without it the
	// cadence writes a whole-database copy every interval for ever.
	Retain BackupRetain `koanf:"retain"`
}

// BackupRetain is grandfather-father-son retention for local backups: the
// newest Last generations, plus the newest of each of the last Hourly hours and
// Daily days. Zero uses the default (12, 24 and 7: an hour of generations at
// the default cadence, a day of hourly ones, a week of daily ones); a negative
// value is refused at startup. More than the newest few, for PeerRetain's
// reason: the newest may be the copy written during the incident.
type BackupRetain struct {
	Last   int `koanf:"last"`
	Hourly int `koanf:"hourly"`
	Daily  int `koanf:"daily"`
}

// Retention configures how long the events table and finished job rows survive
// before the retention beat prunes them (#721).
//
// Durations accept standard Go suffixes (s, m, h) plus "d" for days (24h).
// Empty or "0" disables pruning for that dimension; a negative value is
// refused at startup.
//
// Defaults: events=14d, jobs.succeeded=7d, jobs.dead=30d. These are
// deliberately conservative: they preserve a fortnight of the event log
// (enough for SSE clients on a laptop that sleeps over weekends) while
// recovering the ~5.7 GB the two tables occupy on a production node.
type Retention struct {
	// Events is how long the events table is kept. "14d" means events older
	// than 14 days are pruned. "0" or empty disables pruning.
	Events string `koanf:"events"`
	// Jobs holds per-terminal-state retention windows.
	Jobs RetentionJobs `koanf:"jobs"`
}

// RetentionJobs configures per-terminal-state job retention.
type RetentionJobs struct {
	// Succeeded is how long succeeded job rows survive. "7d" keeps one week.
	// "0" or empty disables pruning of succeeded jobs.
	Succeeded string `koanf:"succeeded"`
	// Dead is how long dead (exhausted-retries) job rows survive. "30d" keeps
	// a month for post-mortem review. "0" or empty disables pruning.
	Dead string `koanf:"dead"`
}

// CAS configures the content-addressed store. Its on-disk layout is private to
// the storage fabric; only the root is configurable (ADR-0006).
type CAS struct {
	Root string `koanf:"root"`
}

// Database configures the controller's SQLite database (ADR-0003).
type Database struct {
	Path string `koanf:"path"`
}

// HTTP configures the API listeners.
type HTTP struct {
	// Addr is the TCP listen address. It defaults to loopback, and binding a
	// non-loopback address with Auth.Enabled false is refused (ADR-0011).
	Addr string `koanf:"addr"`
	// UnixSocket is the preferred local transport; empty disables it.
	UnixSocket string `koanf:"unix_socket"`
	Auth       Auth   `koanf:"auth"`
	// Guest optionally admits a credential-less caller as an anonymous,
	// read-only Guest over the shared library (ADR-0074). It defaults off: with
	// it disabled a request that presents no credential is refused exactly as
	// before. Enabling it on a non-loopback listener is a deliberate decision to
	// let anyone who can reach the listener read the shared library.
	Guest Guest `koanf:"guest"`
	// TLS optionally serves the TCP client API over HTTPS (ADR-0072). Both files
	// set → the TCP listener is served with ServeTLS; neither → plain HTTP as
	// before (the default); exactly one → a startup error. The unix socket is
	// never wrapped: it is the local IPC transport the CLI and workers dial.
	TLS TLS `koanf:"tls"`
	// RenderAddr optionally binds a SECOND TCP listener, always plain HTTP,
	// that serves only the capability mount (/render, ADR-0040) and nothing
	// else — no API, no login, no relay. It exists for the televisions: a DLNA
	// renderer fetches the URL it is handed without TLS (a Samsung QN85B opens
	// a plaintext connection to an https:// URL and gives up), so a node whose
	// client API is served over HTTPS needs a plain origin to hand renderers.
	// When set, renderers are handed http://<render_addr>/render/…; browsers
	// and phones keep PublicOrigin. It must name a concrete, non-loopback
	// address — the URL minted from it has to be one a device on the LAN can
	// dial — and it is refused otherwise (ADR-0079).
	RenderAddr string `koanf:"render_addr"`
	// PublicOrigin is the external origin clients reach this node at — the
	// scheme, host and any port a browser or television types, e.g.
	// "https://heyarr.example.com". It is what the login/session rp origin and
	// the rendered base URL use when set, because a listener derives an IP:port
	// (renderBaseURL) and a Void-Which-Binds login needs the https HOSTNAME behind the
	// reverse proxy or TLS listener, not the address the socket bound. Empty
	// keeps today's derived behaviour (ADR-0072).
	PublicOrigin string `koanf:"public_origin"`
	// Discovery advertises this node over mDNS / DNS-SD so a client on a trusted
	// network can FIND it without being told an address (ADR-0094 §Discovery,
	// Phase 2). It is the client-facing sibling of the SSDP the renderer package
	// speaks to find televisions: there the node is the searcher, here it is the
	// one announcing itself. See Discovery.
	Discovery Discovery `koanf:"discovery"`
}

// TLS points at the certificate and key that serve the client API over HTTPS.
//
// The two are all-or-nothing: both set turns TLS on, neither leaves the plain
// HTTP behaviour untouched, and exactly one is refused at startup rather than
// falling silently back to plaintext on a listener the operator believed was
// encrypted (ADR-0072). The process only READS these files; issuing and
// renewing the certificate is an out-of-process concern (a systemd + lego
// DNS-01 timer), and a renewal is picked up on the next restart or SIGHUP.
type TLS struct {
	CertFile string `koanf:"cert_file"`
	KeyFile  string `koanf:"key_file"`
}

// Enabled reports whether both halves are set, which is the one state that
// turns TLS on. A method rather than a resolved field so the zero HTTP means
// "plain", the same as an unmentioned key.
func (t TLS) Enabled() bool { return t.CertFile != "" && t.KeyFile != "" }

// Auth configures API authentication.
type Auth struct {
	Enabled bool `koanf:"enabled"`
}

// Guest configures anonymous read-only browse (ADR-0074, ADR-0094). Disabled by
// default: the zero value is off, so an unmentioned key leaves the safe stance —
// a credential-less request is refused — untouched. Enabled admits such a
// request as a first-class Guest, backed by a short-lived M7 access lease
// (principal="guest"), but ONLY when its source address falls inside
// TrustedNets.
type Guest struct {
	// RendererUDNs opts specific renderers into trusted guest playback (ADR-0132).
	RendererUDNs []string `koanf:"renderer_udns"`
	Enabled      bool     `koanf:"enabled"`
	// TrustedNets is the source-address allow-list (ADR-0094): the CIDRs a
	// credential-less caller may be admitted as a Guest from. It is the trust
	// boundary — the site LANs and the WireGuard estate client nets, the same
	// ranges the deployment's systemd IPAddressAllow admits — and raw internet is
	// deliberately NOT on it: an off-estate caller must enrol, not browse
	// anonymously.
	//
	// An EMPTY list turns the tier OFF regardless of Enabled: a guest mode that
	// admits nobody is safer than one that admits everybody by omission, so the
	// allow-list is required rather than defaulted-open. The defaults below are
	// the RFC 1918 private ranges plus loopback and IPv6 unique-local as
	// stand-ins; the CONCRETE estate ranges are supplied by the homelab-ops
	// infrastructure (the systemd IPAddressAllow list), not hardcoded here.
	TrustedNets []string `koanf:"trusted_nets"`
}

// TrustsSource reports whether host — a bare IP, as internal/api/http.remoteHost
// yields — falls inside any of the configured trusted networks. A blank or
// unparseable host, and the empty allow-list, are never trusted: the tier is off
// by construction rather than open by accident.
//
// It parses on each call; callers on a hot path pre-resolve TrustedNets once
// (see internal/api/http.Server). It is here so config owns the meaning of its
// own field, and so a test can assert the boundary without standing up a server.
func (g Guest) TrustsSource(host string) bool {
	nets, err := g.ParsedNets()
	if err != nil || len(nets) == 0 {
		return false
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ParsedNets parses TrustedNets into CIDR networks, reporting the first that is
// not a valid CIDR. It is the one parser both Validate (at load) and the server
// (at startup) use, so a value that loads is a value the server can resolve.
func (g Guest) ParsedNets() ([]*net.IPNet, error) {
	out := make([]*net.IPNet, 0, len(g.TrustedNets))
	for _, c := range g.TrustedNets {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("%q is not a CIDR (e.g. 192.168.0.0/16): %w", c, err)
		}
		out = append(out, n)
	}
	return out, nil
}

// Discovery configures mDNS / DNS-SD advertisement of this node (ADR-0094
// §Discovery, Phase 2). The node advertises the `_heyarr._tcp` service so a
// client discovers it, else falls back to the split-horizon DNS name, else to
// manual entry.
//
// It deliberately carries no allow-list of its own: the interfaces it may
// announce on ARE the guest trust boundary (HTTP.Guest.TrustedNets). Discovery
// only ever tells a client "there is a heyarr here" on a network heyarr already
// treats as trusted, and never on the raw internet — the same boundary, stated
// once. An empty guest trusted-net set therefore turns advertisement off too:
// a node that trusts no network announces itself to none.
type Discovery struct {
	// Disabled turns advertisement OFF even where a trusted interface exists. It
	// is the independent off-switch (ADR-0094): the default — unmentioned — is to
	// advertise on every trusted, multicast-capable, non-loopback interface, and
	// setting this true suppresses that without touching the guest boundary the
	// gating reuses. It is phrased as "disabled" rather than "enabled" so the
	// zero value is the useful one: a client can find a node out of the box.
	Disabled bool `koanf:"disabled"`
}

// Advertises reports whether the node should announce itself, given whether any
// trusted interface exists. The trusted-set emptiness is decided by the caller
// (the advertiser resolves interfaces against HTTP.Guest.TrustedNets); this is
// only the operator's explicit off-switch.
func (d Discovery) Advertises() bool { return !d.Disabled }

// Peer identifies this node within the Heyarr instance. A peer row exists from
// Milestone 1 even though there is only one (ADR-0010).
type Peer struct {
	// Endpoint is how OTHER roles reach this node's HTTP API — the worker
	// probing a blob over ranges (§29), and in Milestone 4 another peer.
	//
	// Empty means "derive it", which covers every single-host deployment:
	// a configured unix socket becomes unix://<path>, and a concrete TCP bind
	// becomes http://<addr>. It has to be settable because derivation cannot
	// work across hosts — 127.0.0.1 is not an address another machine can use,
	// and a wildcard bind names no host at all.
	Endpoint string `koanf:"endpoint"`

	// Listen is the address the mTLS peer surface binds (§26, ADR-0012).
	//
	// Empty — the default — means this node serves no peer surface at all, and
	// that is the correct state for a deployment with one peer: there is
	// nothing to be a member of, and `heyarr all` on a laptop must not need a
	// certificate to talk to itself. Nothing about this listener is
	// configurable beyond the address, because there is nothing else to
	// configure: the certificate is derived from this node's Ed25519 identity
	// in memory, is regenerated before it expires, and is never written down.
	//
	// It is safe on a routable address, which http.addr is not (ADR-0011).
	// That is the point of the split: this listener refuses every connection
	// that does not present a client certificate whose public key a membership
	// record pins, and it refuses it during the handshake.
	Listen string `koanf:"listen"`

	// Name is this peer's stable name within the instance.
	Name string `koanf:"name"`
	// Site is the physical failure domain (spec §35). Two peers sharing a site
	// provide much weaker resilience than two at different sites, so this is
	// recorded rather than inferred.
	Site string `koanf:"site"`

	// ServePieces is whether this node answers piece exchange on its peer
	// surface (§26, §27, ADR-0042). Default true; a pointer so that "not
	// mentioned" and "set to false" are different things.
	//
	// # What turning it off makes this node
	//
	// A WEB SEED, in §27's sense: a member that serves byte ranges of blobs it
	// holds WHOLE, over the ordinary content route, and takes no part in
	// swarms. Its content route is unchanged, its inventory and manifests are
	// unchanged, and a peer fetching a whole blob from it sees no difference
	// at all.
	//
	// # Why anyone would
	//
	// Serving pieces means answering an availability question per blob and a
	// request per piece, which is many small reads and many small responses
	// where a whole-blob pull is one large sequential one. On a low-power NAS
	// holding an archive tier that is read rarely and never acquired to, that
	// is CPU and IOPS spent on a role the node is not there to play. §19's
	// peer modes already say a fabric is not uniform; this says the same thing
	// about the transport rather than about storage.
	//
	// # Why it is not inferred
	//
	// Before this existed, `Blobs` and `Pieces` were built from the same store
	// in the same call, so a peer served both or neither and §27's web seed
	// had NO COUNTERPARTY — nothing in the tree could produce a node one was
	// correct for (#266). A transport that chose a source kind was therefore
	// choosing between one real case and one that could not occur. This is the
	// counterparty, stated by an operator rather than discovered by probing:
	// ADR-0042 is right that a peer whose piece route is BROKEN must not look
	// like one that never served pieces, and only a declaration tells them
	// apart.
	ServePieces *bool `koanf:"serve_pieces"`

	// LeaseIssuers is the siblings whose device write leases this node honours
	// (ADR-0048 amendment, #285): the peer ids of other members, as `heyarr
	// peers list` shows them here. A device whose `Device` credential verifies
	// at this node, and which has no management grant here, is lifted from the
	// read floor to write while this node holds an unexpired lease for it from
	// one of these siblings. The sibling issues that lease only for a device it
	// has granted write itself (`heyarr admin management grant` there).
	//
	// Empty, the default, honours none: behaviour is exactly what it was
	// before leases existed. The opt-in is this site's decision (ADR-0038), so
	// a sibling cannot grant write here by issuing leases alone.
	//
	// # Why peer ids and not names or keys
	//
	// A peer id is the stable handle membership gives the record that pins a
	// key: it survives an endpoint, site or mode change, and a peer removed and
	// enrolled again gets a NEW id, so the opt-in lapses with the record and
	// must be made again. A name does not have that property: once a peer is
	// removed, its name may be enrolled for a different key, and a name-based
	// opt-in would hand that key write here without anyone deciding to. Ids are
	// node-local (ADR-0012), like placement.siblings.
	//
	// Each entry is checked against membership on every request, so a sibling
	// removed from membership stops counting at once. An entry naming no
	// current member, or this node, honours nothing.
	LeaseIssuers []string `koanf:"lease_issuers"`
}

// ServesPieces reports whether this node answers piece exchange, defaulting to
// true when configuration does not say.
//
// A method rather than a resolved field, so that the zero Peer — which several
// tests and `heyarr all` on a laptop construct — means the same thing as an
// unmentioned key rather than meaning "off".
func (p Peer) ServesPieces() bool { return p.ServePieces == nil || *p.ServePieces }

// Log configures diagnostic output.
type Log struct {
	// Level is one of debug, info, warn, error.
	Level string `koanf:"level"`
	// Format is json, text, or auto (text when stderr is a terminal).
	Format string `koanf:"format"`
}

// Media locates the external audiovisual toolchain (§10, ADR-0023).
//
// Both paths are empty by default, which means "look on PATH, and degrade if
// it is not there" — a node with no FFmpeg is a supported configuration, not a
// broken one. Setting one is a statement that THIS binary is to be used, and a
// value that does not work is a startup failure rather than a silent fall back
// to PATH. See internal/media for why those two cases are not symmetrical.
type Media struct {
	FFprobePath string `koanf:"ffprobe_path"`
	FFmpegPath  string `koanf:"ffmpeg_path"`
	// PdftoppmPath names poppler's pdftoppm, which renders a PDF book's first
	// page as its cover (ADR-0105). Same rules as the two above.
	PdftoppmPath string `koanf:"pdftoppm_path"`
	// StreamConcurrency caps the on-the-fly repackages a node runs at once
	// (ADR-0069). Each is one ffmpeg, and one that re-encodes video is a
	// core. Zero means the default of two; a client past the cap is told to
	// retry rather than queued.
	StreamConcurrency int `koanf:"stream_concurrency"`
	// HLSCacheDir holds the segments of the seekable HLS presentation
	// (ADR-0126) between ffmpeg making them and a player fetching them: a
	// few per playing client, deleted as the playhead passes and cleared at
	// start. Defaults to <data_dir>/hls. The live stream needs none.
	HLSCacheDir string `koanf:"hls_cache_dir"`
	// AudioLanguages is the node preference for clients that do not supply one.
	AudioLanguages []string `koanf:"audio_languages"`
}

// PeerEndpoint is how another role reaches this node's API.
//
// The unix socket is preferred over TCP when both exist, for the same reason
// the CLI prefers it: it is always present, always local, and needs no port to
// be guessed. A wildcard or ephemeral TCP bind ("", ":0", "0.0.0.0:8080")
// yields nothing, because none of those name an address anything can dial —
// and returning a plausible-looking one would produce a probe that fails at
// runtime instead of a configuration that is visibly incomplete.
func (c Config) PeerEndpoint() string {
	if c.Peer.Endpoint != "" {
		return c.Peer.Endpoint
	}
	if c.HTTP.UnixSocket != "" {
		return "unix://" + c.HTTP.UnixSocket
	}
	addr := c.HTTP.Addr
	if addr == "" {
		return ""
	}
	host, port, found := strings.Cut(addr, ":")
	if !found || port == "" || port == "0" {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "[::]" {
		// A wildcard bind is reachable at many addresses and names none of
		// them. Guessing 127.0.0.1 would be right on one host and wrong the
		// moment the worker moves, which is a supported deployment.
		return ""
	}
	return "http://" + addr
}

// Library is a managed collection of content rooted at one or more paths.
type Library struct {
	Name        string   `koanf:"name"`
	ContentType string   `koanf:"content_type"`
	Roots       []string `koanf:"roots"`
}

// Language is the config surface for the household audio-language preference
// (§62, #558). It maps 1:1 to policy.LanguageDefault; the split exists so the
// domain type stays free of koanf tags. The zero value is disabled.
//
// A single-language household enables it with one block, replacing the bespoke
// `everyday-en` profile that previously had to be authored and repointed:
//
//	language:
//	  prefer: en          # ISO-639-1 code of the wanted audio language
//	  weight: 50          # bonus a confirmed-en release scores
//	  penalty: 100        # how far a confirmed-foreign dub is pushed down
//	  foreign: [it, es, fr, de, ja, ko, zh, pt, ru, pl, tr, hi, nl, ar]
//
// It is a preference, never a gate: an untagged release (the common case from a
// torrent title) is neither rewarded nor penalised and stays fully acquirable
// (#129). A profile that states its own language rule opts out entirely.
type Language struct {
	Prefer  string   `koanf:"prefer"`
	Weight  int      `koanf:"weight"`
	Foreign []string `koanf:"foreign"`
	Penalty int      `koanf:"penalty"`
}

// Policy maps the config surface to the domain default.
func (l Language) Policy() policy.LanguageDefault {
	return policy.LanguageDefault{
		Prefer:  l.Prefer,
		Weight:  l.Weight,
		Foreign: l.Foreign,
		Penalty: l.Penalty,
	}
}

// Defaults returns the configuration Heyarr uses when nothing is specified.
// The defaults are deliberately safe rather than convenient: loopback only,
// authentication on.
func Defaults() Config {
	return Config{
		DataDir: "/var/lib/heyarr",
		Profile: ProfileMedia,
		HTTP: HTTP{
			Addr: "127.0.0.1:7777",
			Auth: Auth{Enabled: true},
			// The guest trust boundary defaults to the private + loopback ranges
			// (ADR-0094). It is inert until http.guest.enabled is set; the concrete
			// estate ranges are supplied by homelab-ops infra (IPAddressAllow), and
			// these documentation-safe defaults are what a single-LAN deployment
			// flips guest on against without further configuration.
			Guest: Guest{TrustedNets: []string{
				"127.0.0.0/8",    // loopback (the node itself)
				"::1/128",        // loopback (IPv6)
				"10.0.0.0/8",     // RFC 1918
				"172.16.0.0/12",  // RFC 1918
				"192.168.0.0/16", // RFC 1918
				"fd00::/8",       // RFC 4193 unique-local (the WireGuard estate net)
			}},
		},
		Peer:     Peer{Name: "local"},
		Log:      Log{Level: "info", Format: "auto"},
		CAS:      CAS{},
		Database: Database{},
		Media:    Media{StreamConcurrency: 2},
		Backup:   Backup{Interval: "5m"},
		Retention: Retention{
			Events: "14d",
			Jobs: RetentionJobs{
				Succeeded: "7d",
				Dead:      "30d",
			},
		},
		// Enabled is false: the vault is Mnemosyne's (ADR-0107, #754), and the
		// media profile refuses it. MnemosyneDefaults turns it on.
		Vault: Vault{Unwrapper: "software"},
	}
}

// MnemosyneDefaults returns the configuration Mnemosyne uses when nothing is
// specified. It is Defaults with a different data directory, listen port, Unix
// socket name and a forced personal profile (ADR-0107).
func MnemosyneDefaults() Config {
	d := Defaults()
	d.DataDir = "/var/lib/mnemosyne"
	// 7779, not 7778: heyarr's optional plain-HTTP render listener
	// (http.render_addr, ADR-0079) conventionally sits on 7778 next to the
	// 7777 API, so a node running both services would collide there.
	d.HTTP.Addr = "127.0.0.1:7779"
	d.Profile = ProfilePersonal
	// Vault is always enabled on the personal service.
	d.Vault.Enabled = true
	return d
}

// Load resolves configuration from defaults, then the file at path if it is
// non-empty, then HEYARR_ environment variables. The result is validated.
func Load(path string) (Config, error) {
	return loadWith(path, Defaults(), EnvPrefix, "heyarr")
}

// LoadMnemosyne resolves configuration from Mnemosyne defaults, then the file
// at path if non-empty, then MNEMOSYNE_ environment variables. It forces the
// personal profile (ADR-0107) and refuses any other value. The result is
// validated.
func LoadMnemosyne(path string) (Config, error) {
	cfg, err := loadWith(path, MnemosyneDefaults(), MnemosyneEnvPrefix, "mnemosyne")
	if err != nil {
		return Config{}, err
	}
	// Mnemosyne is always personal. Refuse an operator who accidentally sets
	// profile=media in /etc/mnemosyne/config.yaml or MNEMOSYNE_PROFILE=media.
	if cfg.Profile != ProfilePersonal {
		return Config{}, fmt.Errorf("config: mnemosyne only accepts profile=%q; got %q — "+
			"use heyarr for the media profile", ProfilePersonal, cfg.Profile)
	}
	return cfg, nil
}

// loadWith is the shared loading kernel used by Load and LoadMnemosyne.
// defaults seeds the koanf tree, envPrefix is the UPPER_ env prefix, and
// serviceName drives the derived file/socket names in applyDerivedDefaultsFor.
func loadWith(path string, defaults Config, envPrefix, serviceName string) (Config, error) {
	k := koanf.New(".")

	if err := k.Load(structs.Provider(defaults, "koanf"), nil); err != nil {
		return Config{}, fmt.Errorf("loading defaults: %w", err)
	}

	if path != "" {
		if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
			// A config path given explicitly and then not readable is always a
			// mistake worth stopping for; say which path, since the usual cause
			// is a typo or a relative path resolved from an unexpected cwd.
			return Config{}, fmt.Errorf("reading config %s: %w", path, err)
		}
	}

	// Environment keys are resolved against the canonical key set rather than
	// by a separator rule. `data_dir` and `log.level` use different separators,
	// so any single rule gets one of them wrong — HEYARR_DATA__DIR would become
	// `data.dir`, which silently matches nothing and leaves the default in
	// place. Matching on separators-removed makes HEYARR_DATA_DIR and
	// HEYARR_LOG_LEVEL both work, and an unrecognised key is dropped rather
	// than invented.
	canonical := canonicalKeys(k.Keys())
	if err := k.Load(env.Provider(".", env.Opt{
		Prefix: envPrefix,
		TransformFunc: func(key, value string) (string, any) {
			bare := strings.ToLower(strings.TrimPrefix(key, envPrefix))
			if resolved, ok := canonical[squashSeparators(bare)]; ok {
				return resolved, value
			}
			// Not a key we know. Returning it unchanged would create a
			// meaningless entry; returning empty drops it.
			return "", nil
		},
	}), nil); err != nil {
		return Config{}, fmt.Errorf("loading environment: %w", err)
	}

	var cfg Config
	if err := k.Unmarshal("", &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing configuration: %w", err)
	}

	cfg.applyDerivedDefaultsFor(serviceName)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// SystemConfigPath is the conventional location of the configuration file on a
// host install, and the path the packaged systemd unit passes to --config. A
// CLI command run on the same host as the service resolves it (see ResolvePath)
// so it targets the SAME data directory — the socket, the database and the
// token store the service actually uses — rather than the built-in defaults,
// which describe a directory the service is very likely not using.
const SystemConfigPath = "/etc/heyarr/config.yaml"

// systemConfigPath is the path ResolvePath actually probes. It is a var, not a
// direct use of the const, so a test can point discovery at a file it created
// rather than needing one to exist at the real system path.
var systemConfigPath = SystemConfigPath

// mnemosyneSystemConfigPath is the path ResolveMnemosynePath actually probes.
var mnemosyneSystemConfigPath = MnemosyneSystemConfigPath

// ConfigPathEnv names the environment variable that supplies the config file
// path when --config is not given. It is the path analogue of the HEYARR_
// value overrides: a service manager, or an operator's shell, can point every
// heyarr invocation at one config without repeating --config.
const ConfigPathEnv = "HEYARR_CONFIG"

// ResolvePath decides which configuration file to load when the caller did not
// name one with --config. It is the client half of #556.
//
// The built-in defaults (data_dir /var/lib/heyarr, addr 127.0.0.1:7777)
// describe no running instance. A CLI command that silently falls back to them
// dials a socket the server never bound; worse, a local-DB command like
// `token create` opens a database the controller does not read, and a token
// minted there is later rejected as an invalid credential — a symptom that
// gives no hint of its cause. So when --config is empty, discover the instance
// the way the host is set up to describe it, in order:
//
//  1. $HEYARR_CONFIG, if set — an explicit choice; a missing file behind it
//     becomes a loud error from Load, not a silent fallback.
//  2. SystemConfigPath, if it exists.
//
// An empty result means "no file": the built-in defaults, which are still the
// right answer for a fresh install that has configured nothing yet.
func ResolvePath(flagPath string) string {
	if strings.TrimSpace(flagPath) != "" {
		return flagPath
	}
	if env := strings.TrimSpace(os.Getenv(ConfigPathEnv)); env != "" {
		return env
	}
	if _, err := os.Stat(systemConfigPath); err == nil {
		return systemConfigPath
	}
	return ""
}

// ResolveMnemosynePath is ResolvePath's counterpart for the Mnemosyne service.
// It checks MNEMOSYNE_CONFIG then MnemosyneSystemConfigPath.
func ResolveMnemosynePath(flagPath string) string {
	if strings.TrimSpace(flagPath) != "" {
		return flagPath
	}
	if env := strings.TrimSpace(os.Getenv(MnemosyneConfigPathEnv)); env != "" {
		return env
	}
	if _, err := os.Stat(mnemosyneSystemConfigPath); err == nil {
		return mnemosyneSystemConfigPath
	}
	return ""
}

// applyDerivedDefaultsFor fills in the paths that hang off DataDir. It runs
// after loading so that setting data_dir alone moves everything, while setting
// a path explicitly still wins. serviceName is used as the stem for the
// database and unix-socket filenames ("heyarr" → heyarr.db / heyarr.sock,
// "mnemosyne" → mnemosyne.db / mnemosyne.sock).
func (c *Config) applyDerivedDefaultsFor(serviceName string) {
	if c.CAS.Root == "" && c.DataDir != "" {
		c.CAS.Root = filepath.Join(c.DataDir, "cas")
	}
	if c.Database.Path == "" && c.DataDir != "" {
		c.Database.Path = filepath.Join(c.DataDir, serviceName+".db")
	}
	if c.HTTP.UnixSocket == "" && c.DataDir != "" {
		c.HTTP.UnixSocket = filepath.Join(c.DataDir, serviceName+".sock")
	}
	if c.Backup.Dir == "" && c.DataDir != "" {
		c.Backup.Dir = filepath.Join(c.DataDir, "backups")
	}
	if c.Media.HLSCacheDir == "" && c.DataDir != "" {
		c.Media.HLSCacheDir = filepath.Join(c.DataDir, "hls")
	}
}

// defaultPlacementInterval is how often a node asks its siblings. Five minutes
// matches the reconcile beat that plans the pulls it leads to: asking faster
// would learn placements the planner could not act on yet.
const defaultPlacementInterval = 5 * time.Minute

// PlacementInterval parses placement.interval: the default when empty, 0 when
// "0" (asking disabled).
func (c Config) PlacementInterval() (time.Duration, error) {
	s := strings.TrimSpace(c.Placement.Interval)
	if s == "" {
		return defaultPlacementInterval, nil
	}
	if s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("config: placement.interval %q is not a duration (e.g. \"5m\"): %w", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("config: placement.interval must not be negative, got %q", s)
	}
	return d, nil
}

// validatePlacement refuses siblings outside the personal profile and names
// that cannot be peer ids.
func (c Config) validatePlacement() error {
	if _, err := c.PlacementInterval(); err != nil {
		return err
	}
	if len(c.Placement.Siblings) == 0 {
		return nil
	}
	if c.Profile != ProfilePersonal {
		return fmt.Errorf("config: placement.siblings is for the personal profile only (ADR-0107, ADR-0114); "+
			"profile is %q", c.Profile)
	}
	seen := map[string]bool{}
	for _, id := range c.Placement.Siblings {
		if id == "" {
			return errors.New("config: placement.siblings contains an empty peer id")
		}
		if strings.TrimSpace(id) != id {
			// Refused rather than trimmed: ids are compared exactly against
			// membership, and a silently-normalised config would be one whose
			// value on disk is not the value in force.
			return fmt.Errorf("config: placement.siblings entry %q has surrounding whitespace", id)
		}
		if seen[id] {
			return fmt.Errorf("config: placement.siblings lists peer %q twice", id)
		}
		seen[id] = true
	}
	return nil
}

// validatePlacement's sibling for peer.lease_issuers: entries that cannot be
// peer ids are refused here, at startup. Whether each names a current member is
// asked on every use, not here, because membership changes while the node runs.
func (c Config) validateLeaseIssuers() error {
	seen := map[string]bool{}
	for _, id := range c.Peer.LeaseIssuers {
		if id == "" {
			return errors.New("config: peer.lease_issuers contains an empty peer id")
		}
		if strings.TrimSpace(id) != id {
			// Refused rather than trimmed, as placement.siblings is: ids are
			// compared exactly against membership.
			return fmt.Errorf("config: peer.lease_issuers entry %q has surrounding whitespace", id)
		}
		if seen[id] {
			return fmt.Errorf("config: peer.lease_issuers lists peer %q twice", id)
		}
		seen[id] = true
	}
	return nil
}

// BackupInterval parses the configured cadence, or 0 when the background
// cadence is disabled. A malformed value is a startup error rather than a
// silently-ignored one — a backup nobody takes is the failure this exists to
// prevent.
func (c Config) BackupInterval() (time.Duration, error) {
	s := strings.TrimSpace(c.Backup.Interval)
	if s == "" || s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("config: backup.interval %q is not a duration (e.g. \"5m\"): %w", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("config: backup.interval must not be negative, got %q", s)
	}
	return d, nil
}

// parseRetentionDuration parses a retention window string. It supports
// standard Go suffixes (s, m, h) and "d" for days (treated as 24h). Returns
// 0 with no error when s is empty or "0" — the caller interprets 0 as
// "disabled". Returns an error for a negative value or an unrecognised suffix.
func parseRetentionDuration(field, s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	// Handle the "d" (days) suffix before handing off to time.ParseDuration.
	if strings.HasSuffix(s, "d") {
		n, err := time.ParseDuration(s[:len(s)-1] + "h")
		if err != nil {
			return 0, fmt.Errorf("config: %s %q is not a duration (e.g. \"14d\", \"24h\"): %w", field, s, err)
		}
		n *= 24
		if n < 0 {
			return 0, fmt.Errorf("config: %s must not be negative, got %q", field, s)
		}
		return n, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("config: %s %q is not a duration (e.g. \"14d\", \"24h\"): %w", field, s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("config: %s must not be negative, got %q", field, s)
	}
	return d, nil
}

// RetentionDurations parses all three retention windows, reporting the first
// error. A zero value means that dimension is disabled.
func (c Config) RetentionDurations() (events, succeeded, dead time.Duration, err error) {
	if events, err = parseRetentionDuration("retention.events", c.Retention.Events); err != nil {
		return
	}
	if succeeded, err = parseRetentionDuration("retention.jobs.succeeded", c.Retention.Jobs.Succeeded); err != nil {
		return
	}
	dead, err = parseRetentionDuration("retention.jobs.dead", c.Retention.Jobs.Dead)
	return
}

var validLogLevels = []string{"debug", "info", "warn", "error"}

// validVaultUnwrappers is the set of currently SELECTABLE custody backends
// (ADR-0098). "cruciform" is named in the ADR and built (#582) but not yet wired
// to the callers, so configuring it is refused here rather than failing later at
// open time.
var validVaultUnwrappers = []string{"software", "yubikey", "tpm", "cruciform", "sealedfile"}

var validProfiles = []string{string(ProfileMedia), string(ProfilePersonal)}

// Validate reports the first configuration problem, phrased so the operator can
// act on it without reading the source. Configuration is checked before any
// role starts: failing at startup is far cheaper than failing on first write.
func (c Config) Validate() error {
	if c.DataDir == "" {
		return errors.New("config: data_dir must be set")
	}
	if !filepath.IsAbs(c.DataDir) {
		return fmt.Errorf("config: data_dir must be an absolute path, got %q", c.DataDir)
	}
	if !slicesContains(validProfiles, string(c.Profile)) {
		return fmt.Errorf("config: profile %q is not one of %s", c.Profile, strings.Join(validProfiles, ", "))
	}
	if !slicesContains(validLogLevels, c.Log.Level) {
		return fmt.Errorf("config: log.level %q is not one of %s", c.Log.Level, strings.Join(validLogLevels, ", "))
	}
	if f := c.Log.Format; f != "json" && f != "text" && f != "auto" {
		return fmt.Errorf("config: log.format %q is not one of json, text, auto", f)
	}
	if _, err := c.BackupInterval(); err != nil {
		return err
	}
	if r := c.Backup.Retain; r.Last < 0 || r.Hourly < 0 || r.Daily < 0 {
		return fmt.Errorf("config: backup.retain.last, .hourly and .daily must not be negative "+
			"(0 uses the default), got %d, %d, %d", r.Last, r.Hourly, r.Daily)
	}
	if _, _, _, err := c.RetentionDurations(); err != nil {
		return err
	}
	if err := c.validatePlacement(); err != nil {
		return err
	}
	if err := c.validateLeaseIssuers(); err != nil {
		return err
	}
	if err := c.validateAcquisition(); err != nil {
		return err
	}
	if c.Vault.Enabled && c.Profile != ProfilePersonal {
		return fmt.Errorf("config: vault.enabled is for the personal profile only: the vault moved to " +
			"Mnemosyne (ADR-0107, heyarr-core#754). Remove vault.enabled from this heyarr config")
	}
	// The libraries block is heyarr's media control plane: on Mnemosyne it would
	// become library rows and scan jobs that no Mnemosyne worker runs (owner
	// decision, #961). Refused rather than ignored, so an operator who copied a
	// heyarr config learns it at startup instead of wondering why nothing scans.
	if len(c.Libraries) > 0 && c.Profile == ProfilePersonal {
		return fmt.Errorf("config: libraries is for the media profile only: Mnemosyne scans no library " +
			"(heyarr-core#961). Remove the libraries block from this Mnemosyne config")
	}
	if err := c.Notify.validate(); err != nil {
		return err
	}
	if c.Peer.Name == "" {
		return errors.New("config: peer.name must be set")
	}
	for _, tag := range c.Media.AudioLanguages {
		if _, err := language.Parse(tag); err != nil {
			return fmt.Errorf("config: media.audio_languages contains invalid language tag %q", tag)
		}
	}
	if c.Media.StreamConcurrency < 0 {
		return fmt.Errorf("config: media.stream_concurrency must be zero or more, got %d", c.Media.StreamConcurrency)
	}
	if !slicesContains(validVaultUnwrappers, c.Vault.Unwrapper) {
		return fmt.Errorf("config: vault.unwrapper %q is not one of %s", c.Vault.Unwrapper, strings.Join(validVaultUnwrappers, ", "))
	}
	// The guest allow-list is checked for CIDR shape even when guest mode is off:
	// a malformed range is a mistake worth naming at startup, not on the first
	// credential-less request after the mode is later enabled (ADR-0094). An
	// empty list is legal — it simply turns the tier off.
	if _, err := c.HTTP.Guest.ParsedNets(); err != nil {
		return fmt.Errorf("config: http.guest.trusted_nets: %w", err)
	}
	// The peer surface's address is checked for shape only. There is
	// deliberately no loopback rule here and no equivalent of ADR-0011's
	// refusal: this listener is mutually authenticated and pinned to
	// membership (ADR-0012), so binding it publicly is what it is FOR, and a
	// rule that pushed operators towards a tunnel would contradict the ADR's
	// "must not treat an existing site-to-site VPN as its security boundary".
	if c.Peer.Listen != "" {
		if _, _, err := net.SplitHostPort(c.Peer.Listen); err != nil {
			return fmt.Errorf("config: peer.listen %q is not a valid listen address: %w", c.Peer.Listen, err)
		}
	}

	// TLS is all-or-nothing (ADR-0072). Exactly one half set is the dangerous
	// state — a listener the operator believed was encrypted, quietly serving
	// plaintext, or a key with no certificate — so it is refused here rather
	// than falling back. Both-set and neither-set are the two supported shapes.
	if (c.HTTP.TLS.CertFile == "") != (c.HTTP.TLS.KeyFile == "") {
		return fmt.Errorf(
			"config: http.tls needs both cert_file and key_file or neither — "+
				"got cert_file=%q key_file=%q; set both to serve HTTPS or clear both to serve plain HTTP",
			c.HTTP.TLS.CertFile, c.HTTP.TLS.KeyFile)
	}

	// A public origin, when set, must be an absolute http(s) URL with a host —
	// it becomes the login/session rp origin, and an origin that is merely
	// plausible produces a browser that cannot complete a login, which reads as
	// Heyarr being broken rather than as a misconfiguration.
	if o := strings.TrimSpace(c.HTTP.PublicOrigin); o != "" {
		u, err := url.Parse(o)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf(
				"config: http.public_origin %q is not an absolute http(s) origin (e.g. https://heyarr.example.com)", o)
		}
	}

	// A render listener must be an address a television can dial: a concrete
	// host and port, neither wildcard nor loopback (ADR-0079). A wildcard names
	// no address to mint a URL from, and loopback would hand every renderer a
	// link to itself.
	if a := strings.TrimSpace(c.HTTP.RenderAddr); a != "" {
		host, port, err := net.SplitHostPort(a)
		if err != nil || port == "" || port == "0" {
			return fmt.Errorf("config: http.render_addr %q is not a host:port with a fixed port (e.g. 192.168.16.5:7778)", a)
		}
		switch host {
		case "", "0.0.0.0", "::", "[::]":
			return fmt.Errorf("config: http.render_addr %q must name one address, not a wildcard — a renderer is handed a URL built from it", a)
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return fmt.Errorf("config: http.render_addr %q is loopback, which no renderer can reach", a)
		}
	}

	// ADR-0011. Milestone 1 has no identity model, and this server range-serves
	// every byte of the library. A warning in a log is not a control, so an
	// unauthenticated non-loopback listener is refused outright rather than
	// noted. Milestone 8 replaces the token scheme, not this rule.
	if !c.HTTP.Auth.Enabled && c.HTTP.Addr != "" {
		nonLoopback, err := bindsNonLoopback(c.HTTP.Addr)
		if err != nil {
			return fmt.Errorf("config: http.addr %q is not a valid listen address: %w", c.HTTP.Addr, err)
		}
		if nonLoopback {
			return fmt.Errorf(
				"config: refusing to start — http.addr %q is not loopback and http.auth.enabled is false, "+
					"which would serve the entire library unauthenticated; "+
					"either set http.auth.enabled true or bind 127.0.0.1", c.HTTP.Addr)
		}
	}

	// The providers block is heyarr's: the indexers, download clients and
	// metadata sources acquisition uses. heyarr's loader validates it
	// (providers.Validate, after Load); config does not import the registry, so
	// Mnemosyne does not link it (#959). On Mnemosyne a non-empty block would be
	// configuration nothing reads, so it is refused like libraries above. An
	// explicitly empty `providers: []` is accepted: bootstrap tooling writes one.
	// Director's decision pending owner review, continuing #961.
	if len(c.Providers) > 0 && c.Profile == ProfilePersonal {
		return fmt.Errorf("config: providers is for the media profile only: Mnemosyne runs no indexer, " +
			"download client or metadata provider (heyarr-core#959). Remove the providers entries from this " +
			"Mnemosyne config (an empty `providers: []` is fine)")
	}

	for i, lib := range c.Libraries {
		if lib.Name == "" {
			return fmt.Errorf("config: libraries[%d] has no name", i)
		}
		// A library's content type steers identification, so a library without
		// one would silently identify nothing (M1-11). It is checked here
		// rather than defaulted, because guessing wrong is worse than asking.
		if lib.ContentType == "" {
			return fmt.Errorf("config: library %q has no content_type", lib.Name)
		}
		// And it must be one Heyarr KNOWS, the same gate POST /libraries has
		// had since #227 (#896). A config library was the other way in: `show`
		// here was created and reconciled at every start, and a type no rule
		// declares identifies a television tree with the movie rules first and
		// is never a target for a wanted series. Refused rather than
		// normalised, for the reason the API gives — the vocabulary is named,
		// the guess is the operator's.
		if !identification.IsContentType(lib.ContentType) {
			return fmt.Errorf("config: library %q has content_type %q, which is not one Heyarr understands — use one of: %s",
				lib.Name, lib.ContentType, strings.Join(identification.ContentTypes(), ", "))
		}
		if len(lib.Roots) == 0 {
			return fmt.Errorf("config: library %q has no roots", lib.Name)
		}
		for _, r := range lib.Roots {
			if !filepath.IsAbs(r) {
				return fmt.Errorf("config: library %q root %q must be an absolute path", lib.Name, r)
			}
		}
	}

	// ADR-0111: sites are validated here so a broken config is caught at startup
	// (same pattern as render_addr and trusted_nets above). The parsed SiteMap
	// is kept for the site_links validation that follows.
	siteMap, err := ParseSites(c.Sites, c.Peer.Site)
	if err != nil {
		return err
	}

	// ADR-0111: ssdp_search_addr, when set, must be a concrete host:port the
	// M-SEARCH socket can bind to — no wildcard, no zero port. Same rules as
	// render_addr.
	if a := strings.TrimSpace(c.Renderers.SsdpSearchAddr); a != "" {
		host, port, err := net.SplitHostPort(a)
		if err != nil || port == "" || port == "0" {
			return fmt.Errorf("config: renderers.ssdp_search_addr %q is not a host:port with a fixed port (e.g. 192.168.2.5:1900)", a)
		}
		switch host {
		case "", "0.0.0.0", "::", "[::]":
			return fmt.Errorf("config: renderers.ssdp_search_addr %q must name one address, not a wildcard", a)
		}
	}

	// ADR-0111: validate site_links. Each link must name two distinct known
	// sites, have a positive capacity, and not duplicate a pair already listed.
	if err := validateSiteLinks(c.SiteLinks, siteMap); err != nil {
		return err
	}

	// ADR-0111: route.headroom, when set, must be ≥ 1.
	if c.Route.Headroom != 0 && c.Route.Headroom < 1 {
		return fmt.Errorf("config: route.headroom %.4g must be ≥ 1 (or 0 to use the planner default of 1.5)", c.Route.Headroom)
	}

	return nil
}

// validateSiteLinks checks every SiteLink entry for self-links, unknown sites,
// non-positive capacity, and duplicate pairs.
func validateSiteLinks(links []SiteLink, sm SiteMap) error {
	seen := map[[2]string]bool{}
	for i, l := range links {
		a, b := l.Sites[0], l.Sites[1]
		if a == b {
			return fmt.Errorf("config: site_links[%d]: both ends are %q — a link must connect two different sites", i, a)
		}
		if a == "" || b == "" {
			return fmt.Errorf("config: site_links[%d]: site names must not be empty", i)
		}
		if l.Mbit <= 0 {
			return fmt.Errorf("config: site_links[%d] (%s↔%s): mbit must be > 0, got %g", i, a, b, l.Mbit)
		}
		// Validate that both sites are known. A site is known if it appears in
		// the SiteMap (including the peer's own site) or in the declared Sites
		// map. We re-check via SiteMap.Self() for the peer site and iterate the
		// SiteMap entries for named ones.
		for _, end := range []string{a, b} {
			if !sm.HasSite(end) {
				return fmt.Errorf("config: site_links[%d]: site %q is not declared in sites", i, end)
			}
		}
		// Normalise the pair for duplicate detection.
		key := l.Sites
		if key[0] > key[1] {
			key[0], key[1] = key[1], key[0]
		}
		if seen[key] {
			return fmt.Errorf("config: site_links: duplicate link between %q and %q", a, b)
		}
		seen[key] = true
	}
	return nil
}

// bindsNonLoopback reports whether addr would listen on anything other than a
// loopback address. The wildcard forms — an empty host, 0.0.0.0, :: — all count
// as non-loopback, which is the case this exists to catch.
func bindsNonLoopback(addr string) (bool, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, err
	}
	if host == "" {
		return true, nil // ":7777" listens on every interface
	}
	if host == "localhost" {
		return false, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// A hostname we cannot resolve at config time. Refuse to guess: treat
		// it as non-loopback so the safe branch is the default.
		return true, nil
	}
	return !ip.IsLoopback(), nil
}

// EnsureDataDir creates the data directory and verifies it is writable. It is
// called at startup so that a permission problem surfaces immediately, naming
// the path, rather than on the first write halfway through a scan.
func (c Config) EnsureDataDir() error {
	if err := os.MkdirAll(c.DataDir, 0o750); err != nil {
		return fmt.Errorf("config: cannot create data_dir %s: %w", c.DataDir, err)
	}
	// The probe must be unique per caller. ADR-0002 has the controller, worker
	// and peer running as separate processes against one data_dir, so they call
	// this concurrently at startup — and with a fixed name one process deletes
	// the probe another just created, failing a start for no reason. CreateTemp
	// gives each caller its own file.
	f, err := os.CreateTemp(c.DataDir, ".heyarr-write-probe-*")
	if err != nil {
		return fmt.Errorf("config: data_dir %s is not writable: %w", c.DataDir, err)
	}
	probe := f.Name()
	if err := f.Close(); err != nil {
		return fmt.Errorf("config: data_dir %s is not writable: %w", c.DataDir, err)
	}
	if err := os.Remove(probe); err != nil {
		return fmt.Errorf("config: cannot clean up in data_dir %s: %w", c.DataDir, err)
	}
	return nil
}

// canonicalKeys indexes every configuration key by its separator-free form, so
// an environment variable can be matched without the caller having to know
// whether a given boundary is a dot or an underscore.
func canonicalKeys(keys []string) map[string]string {
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		out[squashSeparators(key)] = key
	}
	return out
}

func squashSeparators(s string) string {
	return strings.NewReplacer(".", "", "_", "").Replace(s)
}

func slicesContains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
