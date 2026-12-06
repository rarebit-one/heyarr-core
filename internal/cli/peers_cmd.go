package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/fabric/peer/endpoint"
	"github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/peer/reachability"
)

func newPeersCommand(opts Options, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "peers",
		Short: "Inspect and manage the peers of this instance",
		Long: `One logical library, multiple complete sovereign peers (§2).

Membership is the only trust root in the inter-peer path (ADR-0012): a peer's
public key is pinned by the record ` + "`peers add`" + ` creates, and revocation is
` + "`peers remove`" + ` deleting it. There is no CA, no join token and no discovery.

A peer is its public key, not its address. Enrol it with the key the other site
prints here; move its endpoint later by registering the same key again.`,
	}
	cmd.AddCommand(newPeersListCommand(opts, configPath))
	cmd.AddCommand(newPeersAddCommand(opts, configPath))
	cmd.AddCommand(newPeersRemoveCommand(opts, configPath))
	cmd.AddCommand(newPeersShowCommand(opts, configPath))
	cmd.AddCommand(newPeersPingCommand(opts, configPath))
	cmd.AddCommand(newPeersAttachCommand(opts, configPath))
	cmd.AddCommand(newPeersReportCommand(opts, configPath))
	return cmd
}

func newPeersListCommand(_ Options, configPath *string) *cobra.Command {
	var (
		flags clientFlags
		list  listFlags
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List peers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return flags.withClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				opts := list.options()
				peers, err := client.List[client.Peer](ctx, c, "/peers", opts)
				if err != nil {
					return err
				}
				if flags.asJSON {
					return emitJSON(cmd.OutOrStdout(), peers)
				}
				// The public key is a column rather than a detail view: an
				// operator enrolling this node at the other site needs a value
				// to copy, and telling them to read it out of SQLite is not an
				// answer (ADR-0012). It is the PUBLIC half — the private key is
				// a 0600 file the CLI never opens.
				//
				// HEALTH and LAST SEEN are two columns rather than one for the
				// reason PlacementVerdict.Missing gives (M4-10): "unreachable"
				// on its own is a status nobody can act on. Seeing that the
				// peer was last heard from forty seconds ago and seeing that it
				// was last heard from on Tuesday call for very different
				// afternoons.
				t := newTable("ID", "NAME", "SITE", "MODE", "SELF", "HEALTH", "LAST SEEN", "ENDPOINT", "PUBLIC KEY")
				for _, p := range peers {
					t.add(p.ID, p.Name, p.Site, p.Mode, strconv.FormatBool(p.IsSelf),
						p.Health, stampPtr(p.LastSeenAt), dash(p.Endpoint), dash(p.PublicKey))
				}
				return t.render(cmd.OutOrStdout(), "no peers")
			})
		},
	}
	flags.register(cmd)
	list.register(cmd)
	return cmd
}

// peerRow renders one peer the same way in `add`, `show` and `remove`, so that
// the value an operator copies out of one is the value they paste into the
// other.
func peerRow(out io.Writer, p client.Peer) {
	t := newTable("ID", "NAME", "SITE", "MODE", "SELF", "HEALTH", "LAST SEEN", "ENDPOINT", "PUBLIC KEY")
	t.add(p.ID, p.Name, p.Site, p.Mode, strconv.FormatBool(p.IsSelf),
		p.Health, stampPtr(p.LastSeenAt), dash(p.Endpoint), dash(p.PublicKey))
	_ = t.render(out, "no peer")
}

func newPeersAddCommand(_ Options, configPath *string) *cobra.Command {
	var (
		flags        clientFlags
		name         string
		site         string
		mode         string
		peerEndpoint string
		publicKey    string
	)
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Enrol another peer by its public key",
		Long: `Register another node as a member of this fabric (§26, ADR-0012).

Enrolment is operator-mediated and explicit. There is no discovery, no join
token and no trust on first use: you read the other node's public key out of
` + "`heyarr peers list`" + ` at that site, and register it here. The operator at
the other site does the same in the other direction. Two nodes, two commands.

A peer is registered BY ITS PUBLIC KEY. --endpoint is where to reach it and may
change freely: run this again with the same --name and --public-key and a new
--endpoint, and the peer keeps its identity, its id and its enrolment date.
--public-key is required, and there is no form of this command without it —
registering a hostname and learning the key afterwards is trust on first use.

The endpoint is checked HERE rather than when something first dials it. Give it
as ` + "`https://host:port`" + `, or as a bare ` + "`host:port`" + `, which is read as https:
the inter-peer path is mutually authenticated TLS (ADR-0012), so there is one
scheme to guess and http is refused rather than upgraded. A ` + "`unix:///path`" + `
socket is accepted for a peer on this host. Anything else is refused before a
record exists, because registration is idempotent on the key: a typo would
otherwise replace a working endpoint and leave the peer looking healthy in
` + "`peers list`" + ` while being unreachable.

Membership is the only trust root in the inter-peer path, and revocation is
` + "`heyarr peers remove`" + `. It is consulted on every request, so a removed
peer loses access on the connection it is already holding open.

REACHABILITY MUST BE MUTUAL, and it is checked here (#186, ADR-0037). Heyarr
does not support a one-way pairing, because the two flows replication needs run
in opposite directions: a peer PUSHES its inventory to the controller, and a
destination PULLS bytes from the source. A link that carries only one direction
deadlocks whichever node is the destination, and it deadlocks SILENTLY — the
controller is never told the far node holds a blob, so reconciliation correctly
emits no work and nothing is reported as wrong.

So when --endpoint is given, this command dials the peer and then asks that
peer whether it can reach back, and REPORTS what it found. Nothing is refused.
Each peer is authoritative for its own site (ADR-0038): a peer that can be
reached but cannot reach back fetches what it lacks from the peer it can reach,
and both sites keep serving everything already on their own disks either way.
A one-way pairing is an ordinary participant, and a peer that cannot be reached
at all is usually a machine that is not up yet.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Checked here, before anything is sent, so the refusal names the
			// flag that carried the value (#169). The API checks it too — it
			// has to, since it is reachable without this CLI — but an operator
			// who typed --endpoint should be told about --endpoint.
			//
			// Only when the flag was given: a peer may be enrolled by its key
			// before anyone knows where it will live, and an omitted flag is
			// not an empty value.
			if cmd.Flags().Changed("endpoint") {
				normalised, err := endpoint.Normalise(peerEndpoint)
				if err != nil {
					return fmt.Errorf("--endpoint: %w", err)
				}
				peerEndpoint = normalised
			}
			return flags.withClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				// Both directions, before anything is enrolled (#186,
				// ADR-0037). Only when an endpoint was given: a peer enrolled
				// by key alone has no address to check, and a pairing with
				// nowhere to dial is not one this can say anything about.
				// Both directions, reported and never refused (#186,
				// ADR-0037, ADR-0038). Only when an endpoint was given: a peer
				// enrolled by key alone has no address to check, and a pairing
				// with nowhere to dial is not one this can say anything about.
				//
				// Checked BEFORE the enrolment and printed AFTER it, so the
				// operator is told about a network as it was at the moment they
				// ran the command, but reads it as the fact it is rather than
				// as a condition on whether the peer was added. It was.
				var pairing reachability.Pairing
				checked := cmd.Flags().Changed("endpoint")
				if checked {
					pairing = checkPairing(ctx, c, *configPath, name, peerEndpoint, publicKey)
				}
				var p client.Peer
				body := map[string]string{
					"name": name, "site": site, "mode": mode,
					"endpoint": peerEndpoint, "public_key": publicKey,
				}
				if err := c.Post(ctx, "/peers", body, &p); err != nil {
					return err
				}
				if checked {
					reportPairing(cmd.ErrOrStderr(), pairing)
				}
				if flags.asJSON {
					return emitJSON(cmd.OutOrStdout(), p)
				}
				peerRow(cmd.OutOrStdout(), p)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "the peer's name, unique within this instance")
	cmd.Flags().StringVar(&site, "site", "", "the peer's failure domain (§35)")
	cmd.Flags().StringVar(&mode, "mode", "full", "full, partial, cache, archive or compute (§9)")
	cmd.Flags().StringVar(&peerEndpoint, "endpoint", "",
		"where to reach the peer, as "+endpoint.Example+", a bare host:port or unix:///path; not its identity")
	cmd.Flags().StringVar(&publicKey, "public-key", "",
		"the peer's Ed25519 public key as ed25519:<64 hex characters> — who it is (required)")
	_ = cmd.MarkFlagRequired("name")
	_ = cmd.MarkFlagRequired("public-key")
	flags.register(cmd)
	return cmd
}

func newPeersRemoveCommand(_ Options, configPath *string) *cobra.Command {
	var flags clientFlags
	cmd := &cobra.Command{
		Use:   "remove <name-or-id>",
		Short: "Revoke a peer's membership",
		Long: `Remove a peer's membership record, which is what revocation is (ADR-0012).

There is no revocation list and no certificate to expire: the record IS the
trust, so deleting it withdraws the trust. Membership is checked on every
request, so the removed peer stops being able to read bytes immediately — on
the connection it already has open, not at its next reconnect.

The peer's replica rows go with it. A peer this instance will not talk to is
not a peer whose copy counts towards placement.

This node cannot remove itself.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.withClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				var p client.Peer
				if err := c.DeleteInto(ctx, "/peers/"+url.PathEscape(args[0]), &p); err != nil {
					return err
				}
				if flags.asJSON {
					return emitJSON(cmd.OutOrStdout(), p)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "revoked the membership of %s (%s)\n", p.Name, p.ID)
				peerRow(cmd.OutOrStdout(), p)
				return nil
			})
		},
	}
	flags.register(cmd)
	return cmd
}

func newPeersShowCommand(_ Options, configPath *string) *cobra.Command {
	var flags clientFlags
	cmd := &cobra.Command{
		Use:   "show <name-or-id>",
		Short: "Show one peer, by name or id, and how stale its catalog snapshot is",
		Long: `Show one peer, including its materialised catalog snapshot (§52, M4-13).

The snapshot is the read-only copy of the controller's catalogue a Full Peer
keeps so that it has something to serve from when the controller is not
reachable (§53). This is where its VERSION and its AGE are reported, because
those are the two facts that decide whether it is worth anything: a snapshot
whose version has not moved in a week is one whose refresh has been failing in
silence.

A peer that has never built one reports "none", not version 0. Those are
different answers — "the library is empty" and "this peer cannot help you" —
and Milestone 7's degraded read path depends on nobody having collapsed them.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.withClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				var p client.Peer
				if err := c.Get(ctx, "/peers/"+url.PathEscape(args[0]), nil, &p); err != nil {
					return err
				}
				if flags.asJSON {
					return emitJSON(cmd.OutOrStdout(), p)
				}
				peerRow(cmd.OutOrStdout(), p)
				peerSnapshotRow(cmd.OutOrStdout(), p.Snapshot)
				return nil
			})
		},
	}
	flags.register(cmd)
	return cmd
}

// peerSnapshotRow prints the peer's catalog snapshot, or says there is none.
//
// It is a second table rather than more columns on the first, because the
// first is the value an operator COPIES — the public key they paste at the
// other site — and widening it past a terminal is how that stops being
// copyable.
func peerSnapshotRow(out io.Writer, s *client.PeerSnapshot) {
	t := newTable("SNAPSHOT", "VERSION", "AGE", "KIND", "ROWS", "CONTROLLER")
	if s == nil {
		// "none", never "0". A peer that has never built a snapshot has not
		// built an empty one, and an operator reading version 0 would conclude
		// the library is empty rather than that the refresh has never run.
		t.add("none", "-", "-", "-", "-", "-")
		_ = t.render(out, "no snapshot")
		return
	}
	t.add("present", strconv.FormatInt(s.Version, 10),
		formatSnapshotAge(s.AgeSeconds), s.Kind, strconv.FormatInt(s.Rows, 10), s.ControllerID)
	_ = t.render(out, "no snapshot")
}

// formatSnapshotAge renders staleness for a human.
//
// A negative age is printed as measured rather than clamped: it means the
// controller's clock is ahead of this one, which is a real thing an operator
// should see rather than a zero that hides it.
func formatSnapshotAge(seconds float64) string {
	return time.Duration(seconds * float64(time.Second)).Round(time.Second).String()
}
