package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rarebit-one/void-which-binds-go/device"
	"github.com/spf13/cobra"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/buildinfo"
	"github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/config"
)

// The client commands.
//
// Everything in this file and its neighbours talks to a running Heyarr over
// /api/v1 — by default over the unix socket in the data directory. That is
// different from `token`, `fsck`, `gc`, `backup`, `backup push` and
// `space recover`, which open the database directly because they are host
// administration and have to work before a credential exists or when the
// controller will not start. Nothing else may follow them:
// a command that reads the database because it is easier is a command that
// works on the host and nowhere else, and that stops agreeing with the API the
// first time the two are changed apart.

// TokenEnvVar is where a credential is read from when no flag gives one.
//
// An environment variable rather than an argument, and never an argument: a
// token on the command line is in the shell's history file, in `ps` output for
// every user on the machine, and in the CI log. The flag exists for scripts
// that build their own environment, and even it is documented as the last
// resort.
const TokenEnvVar = "HEYARR_TOKEN" // #nosec G101 -- the name of a variable, not a credential

// DefaultTokenFile is read, when it exists, relative to the data directory.
const DefaultTokenFile = "cli.token" // #nosec G101 -- a filename, not a credential

// clientFlags are the flags every client command shares.
type clientFlags struct {
	addr      string
	token     string
	tokenFile string
	timeout   time.Duration
	asJSON    bool
	// peer and deviceDir are set only on the browse commands that call
	// registerPeer (works/assets/blobs). An empty peer keeps the ordinary
	// bearer/socket path; a set one selects the device-auth transport.
	peer      string
	deviceDir string
}

// register adds the shared flags to a command.
func (f *clientFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.addr, "addr", "",
		"where the API is: a unix socket path, unix:///path, http://host:port or host:port "+
			"(default: the unix socket in the data directory)")
	cmd.Flags().StringVar(&f.token, "token", "",
		"bearer token (prefer "+TokenEnvVar+": a token in argv is visible in ps and shell history)")
	cmd.Flags().StringVar(&f.tokenFile, "token-file", "",
		"read the bearer token from this file (default: <data_dir>/"+DefaultTokenFile+" when it exists)")
	cmd.Flags().DurationVar(&f.timeout, "timeout", client.DefaultTimeout,
		"how long one request may take; streaming reads and the event stream are exempt")
	cmd.Flags().BoolVar(&f.asJSON, "json", false, "emit machine-readable JSON")
}

// registerPeer adds the --peer/--device-dir flags to a browse command, turning
// it into one that can read from a REMOTE peer as this machine's enrolled device
// (ADR-0048, ADR-0032, #329). It is only on the browse commands — works, assets,
// blobs — because browsing is one operation whether local or remote; the
// difference is the transport and the auth, which this one flag captures.
//
// --peer selects the device-auth transport and is mutually exclusive with
// --token: there is no bearer token in the device flow. cobra enforces the
// exclusivity, so it must run after register has added --token to the command.
func (f *clientFlags) registerPeer(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.peer, "peer", "",
		"read from a REMOTE peer as this machine's enrolled device (ADR-0048): a fresh possession "+
			"proof is minted per request, never a cached token. The value is the peer's http(s):// URL. "+
			"Mutually exclusive with --token")
	cmd.Flags().StringVar(&f.deviceDir, "device-dir", "",
		"where this machine's device key lives, used with --peer (default: your config directory; "+
			device.EnvDir+" overrides)")
	cmd.MarkFlagsMutuallyExclusive("peer", "token")
}

// listFlags are the flags a paginated listing adds.
type listFlags struct {
	limit    int
	pageSize int
}

func (f *listFlags) register(cmd *cobra.Command) {
	cmd.Flags().IntVar(&f.limit, "limit", 0,
		"stop after this many rows (default: every row, following pagination cursors)")
	cmd.Flags().IntVar(&f.pageSize, "page-size", client.DefaultPageSize,
		"how many rows one request asks for; the listing follows cursors regardless")
	// Not hidden, but not something a user needs: it exists so pagination can
	// be exercised against a handful of rows rather than by seeding 201.
	_ = cmd.Flags().MarkHidden("page-size")
}

func (f *listFlags) options() client.ListOptions {
	return client.ListOptions{Limit: f.limit, PageSize: f.pageSize}
}

// newClient builds the API client for a command.
//
// Token precedence, highest first, and it is documented here because a
// credential resolved from four places silently is a credential nobody can
// debug:
//
//  1. --token
//  2. $HEYARR_TOKEN
//  3. --token-file
//  4. <data_dir>/cli.token, when it exists
//
// The flag wins so that a script can override an inherited environment without
// unsetting it. The file is last because it is the ambient default, and an
// ambient default that overrode an explicit one would be a trap.
func (f *clientFlags) newClient(ctx context.Context, configPath string) (*client.Client, error) {
	cfg, err := config.LoadFromContext(ctx, configPath)
	if err != nil {
		return nil, err
	}
	// --peer routes to a remote peer and authenticates as this device: a
	// different transport and credential, and no bearer token or socket in the
	// flow, so it is its own path rather than a token resolved from four places.
	if f.peer != "" {
		return f.newDeviceClient()
	}
	token, err := f.resolveToken(cfg)
	if err != nil {
		return nil, err
	}
	addr, err := f.apiAddr(cfg)
	if err != nil {
		return nil, err
	}
	return client.New(client.Options{
		Addr:       addr,
		UnixSocket: cfg.HTTP.UnixSocket,
		Token:      token,
		Timeout:    f.timeout,
		UserAgent:  "heyarr-cli/" + buildinfo.Get().Version,
	})
}

// newDeviceClient builds a client that authenticates to --peer as this machine's
// enrolled device (ADR-0048). It holds the device store, which mints a fresh
// possession proof per request; the store never yields the device key.
//
// It checks the device is enrolled up front, so an un-enrolled machine gets the
// enrolment hint here rather than a mint failure on the first request. The check
// mints and discards one throwaway proof — a possession proof is cheap to sign
// and carries no state, so signing one to fail fast costs nothing.
func (f *clientFlags) newDeviceClient() (*client.Client, error) {
	store, err := openDeviceStore(f.deviceDir)
	if err != nil {
		return nil, err
	}
	if _, err := store.Credential(time.Now().UTC(), 0); err != nil {
		return nil, fmt.Errorf("this device cannot authenticate to a peer: %w", err)
	}
	return client.New(client.Options{
		Addr:      f.peer,
		Device:    store,
		Timeout:   f.timeout,
		UserAgent: "heyarr-cli/" + buildinfo.Get().Version,
	})
}

// apiAddr resolves where to talk to the API, and is the client half of #170.
//
// The server declines a unix socket whose path is longer than this platform's
// sockaddr_un can hold, warns, and serves over TCP instead — which is the right
// call, because refusing to start over a path length would be worse. The client
// reads the same configuration, so it can reach the same conclusion rather than
// dialling a socket that was never bound and then blaming the operator's data
// directory.
//
// An empty result means "the unix socket", which stays the default transport:
// this falls back only when the socket cannot be there and the configuration
// declares somewhere else to go.
func (f *clientFlags) apiAddr(cfg config.Config) (string, error) {
	if f.addr != "" {
		return f.addr, nil
	}
	if usableSocket(cfg.HTTP.UnixSocket) {
		return "", nil
	}
	if cfg.HTTP.Addr != "" {
		return dialable(cfg.HTTP.Addr), nil
	}
	// Nothing to fall back to. Say what is actually wrong rather than letting
	// the dial fail with "invalid argument" and a message about whether heyarr
	// is running — the failure this whole path exists to stop being silent.
	if socketTooLong(cfg.HTTP.UnixSocket) {
		return "", fmt.Errorf(
			"the unix socket %s is %d bytes and the limit on this platform is %d, so the server "+
				"cannot have bound it, and http.addr is not set either — "+
				"set http.unix_socket to a shorter path, set http.addr, or pass --addr",
			cfg.HTTP.UnixSocket, len(cfg.HTTP.UnixSocket), httpapi.MaxUnixSocketPath())
	}
	return "", nil
}

// dialable turns a listen address into one a client can connect to. A server
// bound to a wildcard is reachable at loopback, and dialling 0.0.0.0 is a trick
// that works on some platforms and not others.
func dialable(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		return net.JoinHostPort("127.0.0.1", port)
	}
	return addr
}

// usableSocket reports whether this socket path could be the one the server is
// serving on: short enough for the platform to bind, and present.
//
// Absence is enough on its own — a socket the server has not created is a
// socket nothing can be reached through — but the length is checked separately
// so the message above can name the reason rather than guessing at it.
func usableSocket(path string) bool {
	if path == "" || socketTooLong(path) {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// socketTooLong asks the server package rather than knowing the answer. The
// limit differs by platform, and a second copy of it here is a copy that goes
// out of date on whichever platform nobody runs the tests on.
func socketTooLong(path string) bool {
	return path != "" && len(path) >= httpapi.MaxUnixSocketPath()
}

func (f *clientFlags) resolveToken(cfg config.Config) (string, error) {
	if f.token != "" {
		return f.token, nil
	}
	if v := os.Getenv(TokenEnvVar); v != "" {
		return v, nil
	}
	path := f.tokenFile
	explicit := path != ""
	if path == "" && cfg.DataDir != "" {
		path = filepath.Join(cfg.DataDir, DefaultTokenFile)
	}
	if path == "" {
		return "", nil
	}
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		if explicit {
			// Asked for by name and not readable is always a mistake worth
			// stopping for; the ambient default not existing is not.
			return "", fmt.Errorf("reading the token file %s: %w", path, err)
		}
		return "", nil
	}
	return strings.TrimSpace(string(raw)), nil
}

// emitJSON writes the --json contract.
//
// Indented, HTML escaping off, one trailing newline: the shape is a contract
// with scripts and with the golden files, so it is produced in exactly one
// place rather than by each command reaching for an encoder with its own
// settings.
func emitJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// table renders aligned columns for human output.
//
// Columns are sized from the data rather than fixed, because a fixed width
// truncates exactly the thing being looked for — a path, a title — and a
// truncated identifier that looks complete is worse than a ragged column.
type table struct {
	header []string
	rows   [][]string
}

func newTable(header ...string) *table { return &table{header: header} }

func (t *table) add(cells ...string) { t.rows = append(t.rows, cells) }

func (t *table) render(w io.Writer, empty string) error {
	if len(t.rows) == 0 {
		_, err := fmt.Fprintln(w, empty)
		return err
	}
	widths := make([]int, len(t.header))
	for i, h := range t.header {
		widths[i] = len(h)
	}
	for _, row := range t.rows {
		for i, cell := range row {
			if i < len(widths) && len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}
	write := func(cells []string) error {
		var b strings.Builder
		for i, cell := range cells {
			if i > 0 {
				b.WriteString("  ")
			}
			if i == len(cells)-1 {
				b.WriteString(cell) // never pad the last column
				continue
			}
			b.WriteString(cell)
			b.WriteString(strings.Repeat(" ", widths[i]-len(cell)))
		}
		_, err := fmt.Fprintln(w, b.String())
		return err
	}
	if err := write(t.header); err != nil {
		return err
	}
	for _, row := range t.rows {
		if err := write(row); err != nil {
			return err
		}
	}
	return nil
}

// dash renders an absent optional value. An empty cell in a table is
// indistinguishable from a value that is the empty string.
func dash(s *string) string {
	if s == nil || *s == "" {
		return "-"
	}
	return *s
}

// stamp renders a timestamp for human output, in UTC and to the second.
// Nanoseconds belong in --json, where something is parsing them.
func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func stampPtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return stamp(*t)
}

// withClient runs fn with a client built from the command's flags.
func (f *clientFlags) withClient(cmd *cobra.Command, configPath *string,
	fn func(context.Context, *client.Client) error,
) error {
	c, err := f.newClient(cmd.Context(), *configPath)
	if err != nil {
		return err
	}
	return fn(cmd.Context(), c)
}

// ClientFlags are the controller-client flags (--addr, --token, --token-file,
// --timeout, --json) for a command defined outside this package (heyarr's
// `device gateway` and `device mcp`, #757). They resolve exactly as every
// client command here does.
type ClientFlags struct{ f clientFlags }

// Register adds the flags to cmd.
func (c *ClientFlags) Register(cmd *cobra.Command) { c.f.register(cmd) }

// NewClient builds the API client the flags and the configuration at
// configPath name.
func (c *ClientFlags) NewClient(ctx context.Context, configPath string) (*client.Client, error) {
	return c.f.newClient(ctx, configPath)
}

// ResolveToken resolves the bearer token the flags, the environment or the
// data directory name, in that order; "" when none does.
func (c *ClientFlags) ResolveToken(cfg config.Config) (string, error) { return c.f.resolveToken(cfg) }

// WithClient runs fn with the client the flags name, as every client command
// here does.
func (c *ClientFlags) WithClient(cmd *cobra.Command, configPath *string,
	fn func(context.Context, *client.Client) error,
) error {
	return c.f.withClient(cmd, configPath, fn)
}

// RegisterPeer adds the --peer/--device-dir flags that turn a browse command
// into a device-authenticated read of a remote peer (ADR-0048).
func (c *ClientFlags) RegisterPeer(cmd *cobra.Command) { c.f.registerPeer(cmd) }

// JSON reports whether --json was given.
func (c *ClientFlags) JSON() bool { return c.f.asJSON }

// ListFlags are the flags a paginated listing adds (--limit, --page-size), for
// a command defined outside this package.
type ListFlags struct{ f listFlags }

// Register adds the flags to cmd.
func (l *ListFlags) Register(cmd *cobra.Command) { l.f.register(cmd) }

// Options are the client's list options the flags name.
func (l *ListFlags) Options() client.ListOptions { return l.f.options() }

// EmitJSON is emitJSON for a command defined outside this package: the one
// --json encoding every command shares.
func EmitJSON(w io.Writer, v any) error { return emitJSON(w, v) }

// Table is the aligned human-output table for a command defined outside this
// package.
type Table struct{ t *table }

// NewTable starts a table with the given header.
func NewTable(header ...string) Table { return Table{t: newTable(header...)} }

// Add appends a row.
func (t Table) Add(cells ...string) { t.t.add(cells...) }

// Render writes the table, or empty when it has no rows.
func (t Table) Render(w io.Writer, empty string) error { return t.t.render(w, empty) }

// Dash is dash for a command defined outside this package: an absent optional
// value, rendered so an empty cell is not mistaken for an empty string.
func Dash(s *string) string { return dash(s) }

// Stamp is stamp for a command defined outside this package: a timestamp for
// human output, in UTC and to the second.
func Stamp(t time.Time) string { return stamp(t) }

// StampPtr is Stamp for a timestamp that may be absent.
func StampPtr(t *time.Time) string { return stampPtr(t) }
