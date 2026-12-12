package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/providerconfig"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "heyarr.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaultsAreSafe(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// The defaults are the configuration a careless operator gets. They must be
	// safe, not convenient.
	if !cfg.HTTP.Auth.Enabled {
		t.Error("authentication is off by default")
	}
	if !strings.HasPrefix(cfg.HTTP.Addr, "127.0.0.1:") {
		t.Errorf("default http.addr = %q, want loopback", cfg.HTTP.Addr)
	}
}

func TestDerivedPathsFollowDataDir(t *testing.T) {
	cfg, err := Load(writeConfig(t, "data_dir: /srv/heyarr\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for name, got := range map[string]string{
		"cas.root":         cfg.CAS.Root,
		"database.path":    cfg.Database.Path,
		"http.unix_socket": cfg.HTTP.UnixSocket,
	} {
		if !strings.HasPrefix(got, "/srv/heyarr/") {
			t.Errorf("%s = %q, want it to follow data_dir", name, got)
		}
	}
}

func TestBackupIntervalAndDir(t *testing.T) {
	// Default: a 5-minute cadence, dir derived from data_dir.
	cfg, err := Load(writeConfig(t, "data_dir: /srv/heyarr\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	d, err := cfg.BackupInterval()
	if err != nil {
		t.Fatalf("BackupInterval: %v", err)
	}
	if d != 5*time.Minute {
		t.Errorf("default backup interval = %v, want 5m", d)
	}
	if !strings.HasPrefix(cfg.Backup.Dir, "/srv/heyarr/") {
		t.Errorf("backup dir = %q, want it to follow data_dir", cfg.Backup.Dir)
	}

	// Empty or "0" disables the cadence — the CLI verb still works, but no beat.
	disabled := []string{
		"data_dir: /srv/heyarr\nbackup:\n  interval: \"0\"\n",
		"data_dir: /srv/heyarr\nbackup:\n  interval: \"\"\n",
	}
	for _, off := range disabled {
		cfg, err := Load(writeConfig(t, off))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if d, err := cfg.BackupInterval(); err != nil || d != 0 {
			t.Errorf("disabled interval: got (%v, %v), want (0, nil)", d, err)
		}
	}

	// A malformed interval is a startup error, not a silently-ignored one.
	_, err = Load(writeConfig(t, "data_dir: /srv/heyarr\nbackup:\n  interval: \"every-tuesday\"\n"))
	if err == nil {
		t.Error("a malformed backup.interval loaded without error")
	}
}

// Local backup retention (#697) loads from the file, and a negative count is a
// startup error: zero is the default, so a negative one can only be a mistake.
func TestBackupRetainLoadsAndRefusesNegatives(t *testing.T) {
	cfg, err := Load(writeConfig(t, "data_dir: /srv/heyarr\nbackup:\n  retain:\n    last: 6\n    hourly: 12\n    daily: 3\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.Backup.Retain, (BackupRetain{Last: 6, Hourly: 12, Daily: 3}); got != want {
		t.Errorf("backup.retain = %+v, want %+v", got, want)
	}

	for _, bad := range []string{"last: -1", "hourly: -1", "daily: -2"} {
		if _, err := Load(writeConfig(t, "data_dir: /srv/heyarr\nbackup:\n  retain:\n    "+bad+"\n")); err == nil {
			t.Errorf("backup.retain %q loaded without error", bad)
		}
	}
}

func TestExplicitPathBeatsDerivedDefault(t *testing.T) {
	cfg, err := Load(writeConfig(t, "data_dir: /srv/heyarr\ncas:\n  root: /mnt/big/cas\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.CAS.Root != "/mnt/big/cas" {
		t.Errorf("cas.root = %q, want the explicit value to win", cfg.CAS.Root)
	}
	if cfg.Database.Path != "/srv/heyarr/heyarr.db" {
		t.Errorf("database.path = %q, want it still derived", cfg.Database.Path)
	}
}

func TestEnvironmentOverridesFile(t *testing.T) {
	t.Setenv("HEYARR_LOG_LEVEL", "debug")
	t.Setenv("HEYARR_PEER_NAME", "peer-b")
	cfg, err := Load(writeConfig(t, "data_dir: /srv/heyarr\nlog:\n  level: info\npeer:\n  name: peer-a\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("log.level = %q, want the environment to win over the file", cfg.Log.Level)
	}
	if cfg.Peer.Name != "peer-b" {
		t.Errorf("peer.name = %q, want the environment to win over the file", cfg.Peer.Name)
	}
}

func TestDiscoveryAdvertisesByDefaultAndTogglesOff(t *testing.T) {
	// Unmentioned: the zero value advertises, so a client can find a node out of
	// the box (ADR-0094 §Discovery). The guest trust boundary still gates WHERE.
	cfg, err := Load(writeConfig(t, "data_dir: /srv/heyarr\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.HTTP.Discovery.Advertises() {
		t.Error("discovery should advertise by default")
	}

	// The independent off-switch suppresses advertisement without touching the
	// guest boundary the gating reuses.
	off, err := Load(writeConfig(t, "http:\n  discovery:\n    disabled: true\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if off.HTTP.Discovery.Advertises() {
		t.Error("http.discovery.disabled=true should stop advertisement")
	}
}

// Mnemosyne runs no library reconcile (#961), so a `libraries:` block in its
// config is refused where the operator meets it — at load, naming the block —
// and the same block still loads for heyarr.
func TestMnemosyneRefusesALibrariesBlock(t *testing.T) {
	path := writeConfig(t, "peer:\n  name: peer-a\nlibraries:\n  - name: films\n    content_type: movie\n    roots: [/srv/media/films]\n")

	_, err := LoadMnemosyne(path)
	if err == nil {
		t.Fatal("LoadMnemosyne accepted a libraries block; Mnemosyne would queue scans nothing runs")
	}
	for _, want := range []string{"libraries", "media profile only", "Remove the libraries block"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("heyarr's Load refused the same libraries block: %v", err)
	}
	if len(cfg.Libraries) != 1 {
		t.Fatalf("heyarr loaded %d libraries, want 1", len(cfg.Libraries))
	}

	// And a Mnemosyne config that lists no library still loads, including an
	// explicitly empty block: bootstrap tooling and deployment roles render
	// `libraries: []`, and refusing it would stop a node at its next upgrade.
	for name, body := range map[string]string{
		"empty list": "peer:\n  name: peer-a\nlibraries: []\n",
		"null block": "peer:\n  name: peer-a\nlibraries:\n",
		"no block":   "peer:\n  name: peer-a\n",
	} {
		if _, err := LoadMnemosyne(writeConfig(t, body)); err != nil {
			t.Errorf("%s: LoadMnemosyne refused a config that lists no library: %v", name, err)
		}
	}
}

// Mnemosyne refuses a providers block that names a provider (#959; director's
// decision pending owner review): nothing on the personal service reads one.
// An explicitly empty block is accepted, because bootstrap tooling writes
// `providers: []`, and the same non-empty block still loads for heyarr, whose
// own loader validates it.
func TestMnemosyneRefusesProviderEntriesButAcceptsAnEmptyBlock(t *testing.T) {
	for name, body := range map[string]string{
		"empty list": "peer:\n  name: peer-a\nproviders: []\n",
		"null block": "peer:\n  name: peer-a\nproviders:\n",
		"no block":   "peer:\n  name: peer-a\n",
	} {
		if _, err := LoadMnemosyne(writeConfig(t, body)); err != nil {
			t.Errorf("%s: LoadMnemosyne refused it: %v", name, err)
		}
	}

	entries := writeConfig(t, "peer:\n  name: peer-a\nproviders:\n  - name: indexer\n    type: prowlarr\n    endpoint: http://localhost:9696\n    api_key: key\n")
	_, err := LoadMnemosyne(entries)
	if err == nil {
		t.Fatal("LoadMnemosyne accepted provider entries; nothing on Mnemosyne reads them")
	}
	for _, want := range []string{"providers is for the media profile only", "providers: []"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
	cfg, err := Load(entries)
	if err != nil {
		t.Fatalf("heyarr's config.Load refused the same block: %v", err)
	}
	if len(cfg.Providers) != 1 {
		t.Fatalf("heyarr loaded %d providers, want 1", len(cfg.Providers))
	}
}

func TestMissingConfigFileNamesThePath(t *testing.T) {
	_, err := Load("/nonexistent/heyarr.yaml")
	if err == nil {
		t.Fatal("Load succeeded for a missing config file")
	}
	// The usual cause is a typo or a relative path resolved from an unexpected
	// working directory, so the path has to appear in the message.
	if !strings.Contains(err.Error(), "/nonexistent/heyarr.yaml") {
		t.Errorf("error = %q, want it to name the path", err)
	}
}

// The rule from ADR-0011: this server range-serves the whole library, and
// Milestone 1 has no identity model, so an unauthenticated non-loopback
// listener is refused rather than warned about.
func TestRefusesUnauthenticatedNonLoopbackBind(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:7777", ":7777", "192.168.16.224:7777", "[::]:7777", "heyarr.example.com:7777"} {
		t.Run(addr, func(t *testing.T) {
			cfg := Defaults()
			cfg.HTTP.Addr = addr
			cfg.HTTP.Auth.Enabled = false
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate accepted unauthenticated bind on %q", addr)
			}
			if !strings.Contains(err.Error(), "refusing to start") {
				t.Errorf("error = %q, want it to say it is refusing", err)
			}
		})
	}
}

func TestAllowsUnauthenticatedLoopbackBind(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:7777", "localhost:7777", "[::1]:7777"} {
		t.Run(addr, func(t *testing.T) {
			cfg := Defaults()
			cfg.HTTP.Addr = addr
			cfg.HTTP.Auth.Enabled = false
			if err := cfg.Validate(); err != nil {
				t.Errorf("Validate rejected loopback %q: %v", addr, err)
			}
		})
	}
}

func TestAllowsAuthenticatedNonLoopbackBind(t *testing.T) {
	cfg := Defaults()
	cfg.HTTP.Addr = "0.0.0.0:7777"
	cfg.HTTP.Auth.Enabled = true
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate rejected an authenticated public bind: %v", err)
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"empty data_dir", func(c *Config) { c.DataDir = "" }, "data_dir must be set"},
		{"relative data_dir", func(c *Config) { c.DataDir = "heyarr" }, "absolute path"},
		{"bad log level", func(c *Config) { c.Log.Level = "verbose" }, "log.level"},
		{"bad log format", func(c *Config) { c.Log.Format = "xml" }, "log.format"},
		{"no peer name", func(c *Config) { c.Peer.Name = "" }, "peer.name"},
		{"vault on the media profile", func(c *Config) { c.Vault.Enabled = true }, "personal profile only"},
		{"placement siblings on media", func(c *Config) {
			c.Placement.Siblings = []string{"peer-b"}
		}, "personal profile only"},
		{"placement sibling with whitespace", func(c *Config) {
			c.Profile = ProfilePersonal
			c.Placement.Siblings = []string{" peer-b"}
		}, "surrounding whitespace"},
		{"placement sibling twice", func(c *Config) {
			c.Profile = ProfilePersonal
			c.Placement.Siblings = []string{"peer-b", "peer-b"}
		}, "twice"},
		{"bad placement interval", func(c *Config) { c.Placement.Interval = "soon" }, "placement.interval"},
		{"empty lease issuer", func(c *Config) { c.Peer.LeaseIssuers = []string{""} }, "peer.lease_issuers contains an empty"},
		{"lease issuer with whitespace", func(c *Config) {
			c.Peer.LeaseIssuers = []string{"peer-b "}
		}, "peer.lease_issuers entry \"peer-b \" has surrounding whitespace"},
		{"lease issuer twice", func(c *Config) {
			c.Peer.LeaseIssuers = []string{"peer-b", "peer-b"}
		}, "peer.lease_issuers lists peer \"peer-b\" twice"},
		{"fan-out on the personal profile", func(c *Config) {
			c.Profile = ProfilePersonal
			c.Acquisition.FanOut = true
		}, "media profile only"},
		{"bad fan-out interval", func(c *Config) { c.Acquisition.Interval = "soon" }, "acquisition.interval"},
		{"peer-pull on the personal profile", func(c *Config) {
			c.Profile = ProfilePersonal
			c.Acquisition.PeerPull.Libraries = []string{"roms"}
		}, "acquisition.peer_pull is for the media profile only"},
		{"peer-pull empty library name", func(c *Config) {
			c.Acquisition.PeerPull.Libraries = []string{""}
		}, "contains an empty name"},
		{"peer-pull library with whitespace", func(c *Config) {
			c.Acquisition.PeerPull.Libraries = []string{"roms "}
		}, "surrounding whitespace"},
		{"peer-pull library twice", func(c *Config) {
			c.Acquisition.PeerPull.Libraries = []string{"roms", "roms"}
		}, "lists \"roms\" twice"},
		{"peer-pull negative cap", func(c *Config) {
			c.Acquisition.PeerPull.MaxBlobBytes = -1
		}, "max_blob_bytes must not be negative"},
		{"providers on the personal profile", func(c *Config) {
			c.Profile = ProfilePersonal
			c.Providers = []providerconfig.Entry{{Name: "indexer", Type: "prowlarr", Endpoint: "http://localhost:9696"}}
		}, "providers is for the media profile only"},
		{"libraries on the personal profile", func(c *Config) {
			c.Profile = ProfilePersonal
			c.Libraries = []Library{{Name: "films", ContentType: "movie", Roots: []string{"/srv/media/films"}}}
		}, "libraries is for the media profile only"},
		{"library without name", func(c *Config) {
			c.Libraries = []Library{{Roots: []string{"/srv/media"}}}
		}, "has no name"},
		{"library without roots", func(c *Config) {
			c.Libraries = []Library{{Name: "films", ContentType: "movie"}}
		}, "has no roots"},
		{"library without content type", func(c *Config) {
			c.Libraries = []Library{{Name: "films", Roots: []string{"/srv/media"}}}
		}, "has no content_type"},
		// #896: the spelling #227 found in the wild. The message names the
		// library, the type and the vocabulary, as POST /libraries does.
		{"library with unknown content type", func(c *Config) {
			c.Libraries = []Library{{Name: "tv", ContentType: "show", Roots: []string{"/srv/media"}}}
		}, `library "tv" has content_type "show", which is not one Heyarr understands — use one of: movie, series, music, book, document, game, rom`},
		{"relative library root", func(c *Config) {
			c.Libraries = []Library{{Name: "films", ContentType: "movie", Roots: []string{"media"}}}
		}, "must be an absolute path"},
		{"tls cert without key", func(c *Config) {
			c.HTTP.TLS = TLS{CertFile: "/etc/heyarr/tls.crt"}
		}, "both cert_file and key_file or neither"},
		{"tls key without cert", func(c *Config) {
			c.HTTP.TLS = TLS{KeyFile: "/etc/heyarr/tls.key"}
		}, "both cert_file and key_file or neither"},
		{"public origin without scheme", func(c *Config) {
			c.HTTP.PublicOrigin = "heyarr.example.com"
		}, "absolute http(s) origin"},
		{"public origin with bad scheme", func(c *Config) {
			c.HTTP.PublicOrigin = "ftp://heyarr.example.com"
		}, "absolute http(s) origin"},
		{"unknown vault unwrapper", func(c *Config) {
			c.Vault.Unwrapper = "quantum"
		}, "vault.unwrapper"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			tt.mut(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatal("Validate accepted it")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to mention %q", err, tt.want)
			}
		})
	}
}

// TestVaultUnwrapperSelectable: the default is software, and every wired backend
// passes validation (ADR-0098). An unknown one is refused (covered above).
func TestVaultUnwrapperSelectable(t *testing.T) {
	if got := Defaults().Vault.Unwrapper; got != "software" {
		t.Fatalf("default vault.unwrapper = %q, want software", got)
	}
	for _, backend := range []string{"software", "yubikey", "tpm", "cruciform"} {
		cfg := Defaults()
		cfg.Vault.Unwrapper = backend
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate rejected vault.unwrapper %q: %v", backend, err)
		}
	}
}

// TLS is all-or-nothing (ADR-0072): both files set turns it on, neither leaves
// plain HTTP, and only the half-set states are refused (covered above).
func TestTLSBothOrNeitherIsAccepted(t *testing.T) {
	t.Run("neither is plain HTTP, the default", func(t *testing.T) {
		cfg := Defaults()
		if cfg.HTTP.TLS.Enabled() {
			t.Error("the default has TLS on")
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate rejected the plain default: %v", err)
		}
	})
	t.Run("both turns TLS on", func(t *testing.T) {
		cfg := Defaults()
		cfg.HTTP.TLS = TLS{CertFile: "/etc/heyarr/tls.crt", KeyFile: "/etc/heyarr/tls.key"}
		if !cfg.HTTP.TLS.Enabled() {
			t.Error("both files set but TLS is not enabled")
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate rejected a complete TLS pair: %v", err)
		}
	})
}

// A public origin, when a valid absolute http(s) URL, is accepted and drives
// the login/session origin (the override itself is proven in the controller's
// renderbase test).
func TestPublicOriginAcceptsAnAbsoluteOrigin(t *testing.T) {
	for _, o := range []string{"https://heyarr.example.com", "http://192.168.16.5:7777", "https://heyarr.example.com/"} {
		cfg := Defaults()
		cfg.HTTP.PublicOrigin = o
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate rejected public_origin %q: %v", o, err)
		}
	}
}

func TestEnsureDataDirCreatesAndProbes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "heyarr")
	cfg := Defaults()
	cfg.DataDir = dir
	if err := cfg.EnsureDataDir(); err != nil {
		t.Fatalf("EnsureDataDir: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("data_dir was not created: %v", err)
	}
	// The probe must not be left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("EnsureDataDir left %d entries behind, want a clean directory", len(entries))
	}
}

// The acceptance criterion for M1-02: a permission problem must surface at
// startup, naming the path, not on the first write halfway through a scan.
func TestEnsureDataDirFailsOnUnwritablePathNamingIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root, which can write anywhere")
	}
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o500); err != nil { // r-x: cannot create children
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	target := filepath.Join(parent, "heyarr")
	cfg := Defaults()
	cfg.DataDir = target
	err := cfg.EnsureDataDir()
	if err == nil {
		t.Fatal("EnsureDataDir succeeded on an unwritable parent")
	}
	if !strings.Contains(err.Error(), target) {
		t.Errorf("error = %q, want it to name %q", err, target)
	}
}

// Regression: `data_dir` and `log.level` use different separators, so any
// single separator rule gets one of them wrong. HEYARR_DATA__DIR mapped to
// `data.dir`, matched nothing, and silently left the default in place — the
// process started against /var/lib/heyarr while the operator believed they had
// pointed it elsewhere. Silent is the problem; a wrong value that errors is
// recoverable, one that is ignored is not.
func TestEnvironmentKeysResolveRegardlessOfSeparator(t *testing.T) {
	tests := []struct {
		env  string
		want string
	}{
		{"HEYARR_DATA_DIR", "/srv/one"},
		{"HEYARR_DATA__DIR", "/srv/two"},
	}
	for _, tt := range tests {
		t.Run(tt.env, func(t *testing.T) {
			t.Setenv(tt.env, tt.want)
			cfg, err := Load("")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.DataDir != tt.want {
				t.Errorf("%s did not take effect: data_dir = %q, want %q", tt.env, cfg.DataDir, tt.want)
			}
		})
	}
}

func TestEnvironmentReachesNestedKeys(t *testing.T) {
	t.Setenv("HEYARR_HTTP_AUTH_ENABLED", "false")
	t.Setenv("HEYARR_HTTP_ADDR", "127.0.0.1:9999")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.Auth.Enabled {
		t.Error("HEYARR_HTTP_AUTH_ENABLED did not reach http.auth.enabled")
	}
	if cfg.HTTP.Addr != "127.0.0.1:9999" {
		t.Errorf("http.addr = %q, want the environment value", cfg.HTTP.Addr)
	}
}

// An unknown environment key must be dropped, not turned into a config entry.
func TestUnknownEnvironmentKeysAreIgnored(t *testing.T) {
	t.Setenv("HEYARR_NOT_A_REAL_KEY", "x")
	if _, err := Load(""); err != nil {
		t.Fatalf("an unknown HEYARR_ variable broke Load: %v", err)
	}
}

// The separator-free index only works if no two keys collide once separators
// are removed. If a future key breaks that, this test says so before the
// ambiguity ships.
func TestCanonicalKeysDoNotCollide(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg
	seen := map[string]string{}
	for _, key := range []string{
		"data_dir", "cas.root", "database.path", "http.addr", "http.unix_socket",
		"http.auth.enabled", "peer.name", "peer.site", "log.level", "log.format",
	} {
		sq := squashSeparators(key)
		if prev, dup := seen[sq]; dup {
			t.Errorf("keys %q and %q collide as %q — environment mapping would be ambiguous", prev, key, sq)
		}
		seen[sq] = key
	}
}

// Regression: the write probe used a fixed filename, so the three roles
// starting as separate processes against one data_dir — the topology ADR-0002
// mandates — raced, and one process removed the probe another had just
// created. The loser failed to start with "cannot clean up in data_dir".
//
// It passed locally and failed on CI, because locally the starts were staggered
// enough to miss each other. That is the shape of bug this test exists to stop.
func TestEnsureDataDirIsSafeUnderConcurrentStart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	cfg := Defaults()
	cfg.DataDir = dir

	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // release them together, so they actually collide
			errs[i] = cfg.EnsureDataDir()
		}()
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent start %d failed: %v", i, err)
		}
	}
	// And no probe files may be left behind by any of them.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("concurrent starts left %d files behind: %v", len(entries), entries)
	}
}

// A render listener (ADR-0079) must be an address a television can dial: a
// concrete non-loopback host and a fixed port. Wildcards and loopback are refused
// because the URL minted from them would send a renderer nowhere useful.
func TestRenderAddrMustBeAConcreteReachableAddress(t *testing.T) {
	for _, ok := range []string{"192.168.16.5:7778", "[fd00::5]:7778", "render-host.example:7778"} {
		cfg := Defaults()
		cfg.HTTP.RenderAddr = ok
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate rejected render_addr %q: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:7778", ":7778", "127.0.0.1:7778", "[::1]:7778", "192.168.16.5", "192.168.16.5:0"} {
		cfg := Defaults()
		cfg.HTTP.RenderAddr = bad
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted render_addr %q", bad)
		}
	}
}

// The guest tier is off by default — the safe stance — but its allow-list is
// pre-populated with the private + loopback ranges, so flipping the mode on
// against a single LAN needs no further configuration (ADR-0094). The concrete
// estate ranges are supplied by the homelab-ops infrastructure.
func TestGuestDefaultsOffWithPrivateAllowList(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.Guest.Enabled {
		t.Error("guest mode is on by default")
	}
	nets, err := cfg.HTTP.Guest.ParsedNets()
	if err != nil {
		t.Fatalf("default trusted nets do not parse: %v", err)
	}
	if len(nets) == 0 {
		t.Fatal("the default guest allow-list is empty")
	}
	// A private LAN address is trusted by default; a documentation range standing
	// in for raw internet is not.
	if !cfg.HTTP.Guest.TrustsSource("192.168.1.50") {
		t.Error("a private LAN address is not in the default allow-list")
	}
	if cfg.HTTP.Guest.TrustsSource("203.0.113.7") {
		t.Error("an off-estate address is trusted by default")
	}
}

// A malformed CIDR is a startup error, named, even with guest mode off: a range
// nobody can parse is a mistake worth catching before the mode is later enabled.
func TestGuestAllowListRejectsAMalformedCIDR(t *testing.T) {
	cfg := Defaults()
	cfg.HTTP.Guest.TrustedNets = []string{"not-a-cidr"}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("a malformed guest CIDR was accepted")
	}
	if !strings.Contains(err.Error(), "trusted_nets") {
		t.Errorf("the error does not name the setting: %v", err)
	}
}

// An empty allow-list is legal — it simply turns the tier off — and TrustsSource
// then matches nobody, loopback included.
func TestGuestEmptyAllowListValidatesAndTrustsNobody(t *testing.T) {
	cfg := Defaults()
	cfg.HTTP.Guest.TrustedNets = nil
	if err := cfg.Validate(); err != nil {
		t.Fatalf("an empty guest allow-list was refused: %v", err)
	}
	for _, host := range []string{"127.0.0.1", "192.168.1.1", "203.0.113.7", "", "unix"} {
		if cfg.HTTP.Guest.TrustsSource(host) {
			t.Errorf("an empty allow-list trusts %q", host)
		}
	}
}

// TestResolvePath covers the config discovery that #556 adds: an explicit flag
// wins, else $HEYARR_CONFIG, else a present system config, else "" (defaults).
func TestResolvePath(t *testing.T) {
	t.Run("flag wins over everything", func(t *testing.T) {
		t.Setenv(ConfigPathEnv, "/env/config.yaml")
		if got := ResolvePath("/flag/config.yaml"); got != "/flag/config.yaml" {
			t.Errorf("flag should win, got %q", got)
		}
	})

	// HEYARR_CONFIG is an explicit choice and is returned even when the file is
	// missing — Load then reports that loudly, which is the intended behaviour.
	t.Run("env used when no flag", func(t *testing.T) {
		t.Setenv(ConfigPathEnv, "/env/config.yaml")
		if got := ResolvePath(""); got != "/env/config.yaml" {
			t.Errorf("env should be used, got %q", got)
		}
	})

	t.Run("system path discovered when present", func(t *testing.T) {
		t.Setenv(ConfigPathEnv, "")
		p := writeConfig(t, "peer:\n  name: test\n")
		old := systemConfigPath
		systemConfigPath = p
		t.Cleanup(func() { systemConfigPath = old })
		if got := ResolvePath(""); got != p {
			t.Errorf("system path should be discovered, got %q", got)
		}
	})

	// Nothing to discover means the built-in defaults, which are correct for a
	// host that has configured nothing yet.
	t.Run("empty when nothing to discover", func(t *testing.T) {
		t.Setenv(ConfigPathEnv, "")
		old := systemConfigPath
		systemConfigPath = filepath.Join(t.TempDir(), "absent.yaml")
		t.Cleanup(func() { systemConfigPath = old })
		if got := ResolvePath(""); got != "" {
			t.Errorf("expected empty (defaults), got %q", got)
		}
	})
}

// The notify plane's URL is checked for shape at startup (ADR-0102): https, or
// plain http only to loopback, since the enqueue bearer rides every request.
func TestNotifyURLShape(t *testing.T) {
	for _, tt := range []struct {
		url string
		ok  bool
	}{
		{"", true},
		{"https://notify.example:2587", true},
		{"https://notify.example/prefix", true},
		{"http://127.0.0.1:2587", true},
		{"http://localhost:2587", true},
		{"http://notify.example:2587", false},
		{"https://user:pw@notify.example", false},
		{"https://notify.example/?q=1", false},
		{"notify.example:2587", false},
		{"ftp://notify.example", false},
	} {
		cfg := Defaults()
		cfg.Notify.URL = tt.url
		if err := cfg.Validate(); (err == nil) != tt.ok {
			t.Errorf("notify.url %q: Validate() = %v, want ok=%v", tt.url, err, tt.ok)
		}
	}
}

// The notify URL and token file are ordinary keys, reachable from HEYARR_ env.
func TestNotifyKeysFromEnvironment(t *testing.T) {
	t.Setenv("HEYARR_NOTIFY_URL", "https://notify.example:2587")
	t.Setenv("HEYARR_NOTIFY_ENQUEUE_TOKEN_FILE", "/etc/heyarr/notify-enqueue-token")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Notify.Enabled() || cfg.Notify.URL != "https://notify.example:2587" {
		t.Fatalf("notify.url = %q, want it set from the environment", cfg.Notify.URL)
	}
	if cfg.Notify.EnqueueTokenFile != "/etc/heyarr/notify-enqueue-token" {
		t.Fatalf("notify.enqueue_token_file = %q", cfg.Notify.EnqueueTokenFile)
	}
	if Defaults().Notify.Enabled() {
		t.Fatal("a default configuration must not name a notify plane")
	}
}

// The enqueue bearer is never a configuration value: it comes from the token
// file, else HEYARR_NOTIFY_ENQUEUE_TOKEN, and a configured plane without one is
// an error that does not echo any token.
func TestNotifyEnqueueToken(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "token")
	if err := os.WriteFile(file, []byte("  from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(NotifyEnqueueTokenEnv, "from-env")
	if got, err := (Notify{URL: "https://n.example", EnqueueTokenFile: file}).EnqueueToken(); err != nil || got != "from-file" {
		t.Fatalf("file token = %q, %v; want from-file (the file wins over the env)", got, err)
	}
	if got, err := (Notify{URL: "https://n.example"}).EnqueueToken(); err != nil || got != "from-env" {
		t.Fatalf("env token = %q, %v; want from-env", got, err)
	}
	if _, err := (Notify{URL: "https://n.example", EnqueueTokenFile: empty}).EnqueueToken(); err == nil {
		t.Fatal("an empty token file must be an error")
	}
	if _, err := (Notify{URL: "https://n.example", EnqueueTokenFile: filepath.Join(dir, "missing")}).EnqueueToken(); err == nil {
		t.Fatal("a missing token file must be an error")
	}

	t.Setenv(NotifyEnqueueTokenEnv, "")
	_, err := (Notify{URL: "https://n.example"}).EnqueueToken()
	if err == nil || !strings.Contains(err.Error(), NotifyEnqueueTokenEnv) {
		t.Fatalf("no bearer: err = %v, want one naming %s", err, NotifyEnqueueTokenEnv)
	}

	// The bearer is not a key: setting the env var does not put it in the
	// configuration `config print` shows.
	t.Setenv(NotifyEnqueueTokenEnv, "secret-bearer")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v", cfg), "secret-bearer") {
		t.Fatal("the enqueue bearer leaked into the loaded configuration")
	}
}

func TestRetentionWindows(t *testing.T) {
	// Defaults: a fortnight of events, a week of succeeded jobs, a month of dead ones.
	cfg, err := Load(writeConfig(t, "data_dir: /srv/heyarr\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	events, succeeded, dead, err := cfg.RetentionDurations()
	if err != nil {
		t.Fatalf("RetentionDurations: %v", err)
	}
	if events != 14*24*time.Hour || succeeded != 7*24*time.Hour || dead != 30*24*time.Hour {
		t.Errorf("defaults = (%v, %v, %v), want (336h, 168h, 720h)", events, succeeded, dead)
	}

	// "d" is days; ordinary Go durations work too; "0" and empty disable one dimension.
	cfg, err = Load(writeConfig(t, "data_dir: /srv/heyarr\nretention:\n  events: 2d\n"+
		"  jobs:\n    succeeded: 36h\n    dead: \"0\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	events, succeeded, dead, err = cfg.RetentionDurations()
	if err != nil {
		t.Fatalf("RetentionDurations: %v", err)
	}
	if events != 48*time.Hour || succeeded != 36*time.Hour || dead != 0 {
		t.Errorf("got (%v, %v, %v), want (48h, 36h, 0)", events, succeeded, dead)
	}

	// A malformed or negative window is a startup error, not a silently-ignored one.
	for _, bad := range []string{"events: fortnight", "events: -1d", "jobs:\n    dead: -5h"} {
		if _, err := Load(writeConfig(t, "data_dir: /srv/heyarr\nretention:\n  "+bad+"\n")); err == nil {
			t.Errorf("retention %q loaded without error", bad)
		}
	}
}

// peer.lease_issuers is off unless an operator names siblings (ADR-0048
// amendment, #285): a node upgraded without touching its config honours no
// sibling's write lease. Named, the ids load exactly as written.
func TestLeaseIssuersDefaultOffAndLoadFromFile(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Peer.LeaseIssuers) != 0 {
		t.Errorf("default peer.lease_issuers = %q, want none", cfg.Peer.LeaseIssuers)
	}

	cfg, err = Load(writeConfig(t, "data_dir: /srv/heyarr\npeer:\n  name: peer-a\n  lease_issuers: [peer-b, peer-c]\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Peer.LeaseIssuers, ","); got != "peer-b,peer-c" {
		t.Errorf("peer.lease_issuers = %q, want peer-b,peer-c", got)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("a well-formed opt-in should validate: %v", err)
	}
}

// placement.provisional_upload_pins (ADR-0096 amendment, #714) is off unless an
// operator turns it on: a client that predates confirm would otherwise see
// every vault upload expire. On, it loads as written.
func TestProvisionalUploadPinsDefaultOffAndLoadFromFile(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Placement.ProvisionalUploadPins {
		t.Error("placement.provisional_upload_pins is on by default, want off until every client confirms")
	}
	cfg, err = Load(writeConfig(t, "data_dir: /srv/heyarr\nplacement:\n  provisional_upload_pins: true\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Placement.ProvisionalUploadPins {
		t.Error("placement.provisional_upload_pins: true did not load")
	}
}

// Peer-pull is off unless a library is named (ADR-0119 amendment, #833), and
// its cap falls back to 4 GiB.
func TestPeerPullDefaultsOff(t *testing.T) {
	cfg := Defaults()
	if cfg.Acquisition.PeerPull.Enabled() {
		t.Fatal("peer-pull is on by default")
	}
	if got := cfg.Acquisition.PeerPull.MaxBlob(); got != 4<<30 {
		t.Fatalf("default cap = %d, want 4 GiB", got)
	}
	cfg.Acquisition.PeerPull = PeerPull{Libraries: []string{"roms"}, MaxBlobBytes: 1 << 20}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a valid opt-in was refused: %v", err)
	}
	if !cfg.Acquisition.PeerPull.Enabled() || cfg.Acquisition.PeerPull.MaxBlob() != 1<<20 {
		t.Fatalf("opt-in = %+v", cfg.Acquisition.PeerPull)
	}
}

func TestLoadProwlarrComicOnlyIndexers(t *testing.T) {
	cfg, err := Load(writeConfig(t, `providers:
  - name: aggregator
    type: prowlarr
    endpoint: http://localhost:9696
    api_key: key
    comic_only_indexers:
      - id: 7
        definition: example-comics
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].ComicOnlyIndexers) != 1 {
		t.Fatalf("missing configured indexer: %+v", cfg.Providers)
	}
	got := cfg.Providers[0].ComicOnlyIndexers[0]
	if got.ID != 7 || got.Definition != "example-comics" {
		t.Fatalf("indexer = %+v", got)
	}
}
