package mediacmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
)

func newLibraryCommand(opts cli.Options, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "library",
		Short: "Manage libraries and their roots",
		Long: `A library is a named collection of roots — directories Heyarr scans (§10).

Libraries can also be declared in the configuration file, which the controller
reconciles at start. These commands are the runtime equivalent and write
through the API, so they work against a controller on another host.`,
	}
	cmd.AddCommand(
		newLibraryAddCommand(opts, configPath),
		newLibraryListCommand(opts, configPath),
		newLibraryRenameCommand(opts, configPath),
		newLibraryRetypeCommand(opts, configPath),
		newLibraryRmCommand(opts, configPath),
		newLibraryRootCommand(opts, configPath),
	)
	return cmd
}

func newLibraryRenameCommand(_ cli.Options, configPath *string) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:   "rename <library> <new-name>",
		Short: "Rename a library, keeping its id, roots and content",
		Long: `Rename a library, named by id or name (ADR-0124).

The library's id is its identity and its name is a label, so a rename changes
nothing else: its roots, its assets and everything that references it stay as
they are. The new name must be unique, as it must be for ` + "`library add`" + `.

A library declared in the configuration file is reconciled by name at every
start, so rename it there too — otherwise the next start creates a new, empty
library under the old name.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				lib, err := resolveLibrary(ctx, c, args[0])
				if err != nil {
					return err
				}
				name := args[1]
				var updated client.Library
				if err := c.Patch(ctx, "/libraries/"+lib.ID,
					client.UpdateLibraryRequest{Name: &name}, &updated); err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), updated)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "renamed library %s to %s (%s)\n",
					lib.Name, updated.Name, updated.ID)
				return nil
			})
		},
	}
	flags.Register(cmd)
	return cmd
}

func newLibraryRetypeCommand(_ cli.Options, configPath *string) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:   "retype <library> <content-type>",
		Short: "Correct a library type Heyarr does not understand, keeping its content",
		Long: `Give a library, named by id or name, a content type Heyarr understands when
its stored one is not (#896, ADR-0127). The type is one of: ` + contentTypeList() + `.

A library created before Heyarr checked its type can carry one like ` + "`show`" + `,
which identification ignores and acquisition never targets; ` + "`library list`" + `
marks it (unknown). A retype changes only the type: the library's id, roots
and assets stay as they are. Works already identified under the old type are
not re-identified.

Only an unknown type can be retyped. Changing one known type to another would
re-identify every work in the library, so it is refused; create a new library
instead. Retyping a library to the type it already has does nothing and is
not an error.

A library declared in the configuration file must say the new type there too.
If the configuration already says it, the node refuses to start until the row
matches: remove the library from the configuration, start, retype it, then
restore it.`,
		Example: "  heyarr library retype tv series",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				lib, err := resolveLibrary(ctx, c, args[0])
				if err != nil {
					return err
				}
				var updated client.Library
				err = c.Post(ctx, "/libraries/"+lib.ID+"/retype",
					client.RetypeLibraryRequest{ContentType: args[1]}, &updated)
				if client.IsNotFound(err) {
					// The library resolved a moment ago, so a 404 here is most
					// likely a controller that predates the route.
					return fmt.Errorf("%w (if library %s still exists, the controller predates `library retype` — upgrade it)",
						err, lib.Name)
				}
				if err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), updated)
				}
				if updated.ContentType == lib.ContentType {
					fmt.Fprintf(cmd.OutOrStdout(), "library %s (%s) is already %s; nothing to do\n",
						updated.Name, updated.ID, updated.ContentType)
					return nil
				}
				fmt.Fprintf(cmd.OutOrStdout(), "retyped library %s (%s) from %s to %s\n",
					updated.Name, updated.ID, lib.ContentType, updated.ContentType)
				return nil
			})
		},
	}
	flags.Register(cmd)
	return cmd
}

func newLibraryRmCommand(_ cli.Options, configPath *string) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:     "rm <library>",
		Aliases: []string{"remove"},
		Short:   "Remove an empty library and its roots",
		Long: `Remove a library, named by id or name (#228).

The library must hold no content: remove its works first
(DELETE /api/v1/works/{id}) — the empty library then goes with its roots.
Logical in ADR-0018's sense: catalog rows go, the bytes stay for the GC sweep.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				lib, err := resolveLibrary(ctx, c, args[0])
				if err != nil {
					return err
				}
				if err := c.Delete(ctx, "/libraries/"+lib.ID); err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), map[string]string{
						"id": lib.ID, "name": lib.Name, "status": "removed",
					})
				}
				fmt.Fprintf(cmd.OutOrStdout(), "removed library %s (%s)\n", lib.Name, lib.ID)
				return nil
			})
		},
	}
	flags.Register(cmd)
	return cmd
}

func newLibraryRootCommand(opts cli.Options, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "root",
		Short: "Add or remove a library's roots",
		Long: `A root is one directory a library is scanned from (§10). A library can
gain a root at any time, not only at creation, and lose one without losing the
content already ingested through it (#228).`,
	}
	cmd.AddCommand(
		newLibraryRootAddCommand(opts, configPath),
		newLibraryRootRmCommand(opts, configPath),
		newLibraryRootSetIngestModeCommand(opts, configPath),
	)
	return cmd
}

func newLibraryRootSetIngestModeCommand(_ cli.Options, configPath *string) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:   "set-ingest-mode <library> <root> <mode>",
		Short: "Change how an existing root materialises ingested bytes",
		Long: `Change a root's ingest mode after it was created, without tearing the root
down and rebuilding it.

The mode is one of reflink, hardlink, copy or link (ADR-0014, ADR-0020). It
governs how the NEXT ingest materialises; bytes already in the store keep the
inode they arrived with, so this is safe to run on a live root.

Why you would: a store created on the reflink default lands a full byte COPY on
a filesystem that cannot block-clone but could hardlink — a ZFS pool with block
cloning off is the case #222 pins. Switching such a root to hardlink stops the
copy for everything ingested from then on.`,
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				lib, err := resolveLibrary(ctx, c, args[0])
				if err != nil {
					return err
				}
				rootID, err := resolveRoot(lib, args[1])
				if err != nil {
					return err
				}
				mode := args[2]
				var updated client.LibraryRoot
				if err := c.Patch(ctx, "/libraries/"+lib.ID+"/roots/"+rootID,
					client.UpdateRootRequest{IngestMode: &mode}, &updated); err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), updated)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "root %s of %s now ingests as %s: %s\n",
					updated.ID, lib.Name, updated.IngestMode, updated.Path)
				return nil
			})
		},
	}
	flags.Register(cmd)
	return cmd
}

func newLibraryRootAddCommand(_ cli.Options, configPath *string) *cobra.Command {
	var (
		flags      cli.ClientFlags
		ingestMode string
		disabled   bool
	)
	cmd := &cobra.Command{
		Use:   "add <library> <path>",
		Short: "Add a root to an existing library",
		Long: `Add a directory for an existing library to scan.

The second root of a library, and every one after it, is added here rather than
by creating a second library over the same tree — two libraries over one tree
are a different statement about the content than one library with two roots
(#228).`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				lib, err := resolveLibrary(ctx, c, args[0])
				if err != nil {
					return err
				}
				enabled := !disabled
				var created client.LibraryRoot
				if err := c.Post(ctx, "/libraries/"+lib.ID+"/roots", client.CreateRootRequest{
					Path:       args[1],
					IngestMode: ingestMode,
					Enabled:    &enabled,
				}, &created); err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), created)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "added root to %s: %s  %s\n",
					lib.Name, created.IngestMode, created.Path)
				return nil
			})
		},
	}
	flags.Register(cmd)
	cmd.Flags().StringVar(&ingestMode, "ingest-mode", "reflink",
		"how bytes are materialised for this root: reflink, hardlink, copy or link (ADR-0014, ADR-0020)")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "add the root but do not scan it yet")
	return cmd
}

func newLibraryRootRmCommand(_ cli.Options, configPath *string) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:     "rm <library> <root>",
		Aliases: []string{"remove"},
		Short:   "Remove a root from a library",
		Long: `Stop scanning one of a library's roots, named by its id or its exact path.

Assets already ingested through the root are unaffected — an asset belongs to
its library, not to a root — so this stops future scans of the directory
without removing content (#228).`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				lib, err := resolveLibrary(ctx, c, args[0])
				if err != nil {
					return err
				}
				rootID, err := resolveRoot(lib, args[1])
				if err != nil {
					return err
				}
				if err := c.Delete(ctx, "/libraries/"+lib.ID+"/roots/"+rootID); err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), map[string]string{
						"library_id": lib.ID, "root_id": rootID, "status": "removed",
					})
				}
				fmt.Fprintf(cmd.OutOrStdout(), "removed root %s from %s\n", rootID, lib.Name)
				return nil
			})
		},
	}
	flags.Register(cmd)
	return cmd
}

// resolveRoot finds a root of the library by its id or its exact path, so a
// caller can name the root the way `heyarr library list` shows it.
func resolveRoot(lib client.Library, ref string) (string, error) {
	for _, rt := range lib.Roots {
		if rt.ID == ref || rt.Path == ref {
			return rt.ID, nil
		}
	}
	return "", fmt.Errorf("no root %q in library %s — `heyarr library list` shows its roots", ref, lib.Name)
}

func newLibraryAddCommand(_ cli.Options, configPath *string) *cobra.Command {
	var (
		flags       cli.ClientFlags
		contentType string
		roots       []string
		ingestMode  string
		disabled    bool
	)
	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Create a library, optionally with roots",
		Long: `Create a library and add its roots.

The roots are added after the library exists, so a run that fails part way
leaves a library with fewer roots rather than nothing — re-running with the
same name reports the conflict rather than silently making a second library.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				enabled := !disabled
				var lib client.Library
				err := c.Post(ctx, "/libraries", client.CreateLibraryRequest{
					Name:        args[0],
					ContentType: contentType,
					Enabled:     &enabled,
				}, &lib)
				if err != nil {
					return err
				}
				for _, root := range roots {
					var created client.LibraryRoot
					if err := c.Post(ctx, "/libraries/"+lib.ID+"/roots", client.CreateRootRequest{
						Path:       root,
						IngestMode: ingestMode,
					}, &created); err != nil {
						return fmt.Errorf("the library %s was created but the root %s was not added: %w",
							lib.Name, root, err)
					}
					lib.Roots = append(lib.Roots, created)
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), lib)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "created library %s (%s, %s) with %d root(s)\n",
					lib.Name, lib.ID, lib.ContentType, len(lib.Roots))
				for _, r := range lib.Roots {
					fmt.Fprintf(cmd.OutOrStdout(), "  %s  %s\n", r.IngestMode, r.Path)
				}
				return nil
			})
		},
	}
	flags.Register(cmd)
	cmd.Flags().StringVar(&contentType, "content-type", "",
		"what the library holds: "+contentTypeList()+" (required)")
	cmd.Flags().StringArrayVar(&roots, "root", nil, "a directory to scan; repeat for several")
	cmd.Flags().StringVar(&ingestMode, "ingest-mode", "reflink",
		"how bytes are materialised for these roots: reflink, hardlink, copy or link (ADR-0014, ADR-0020)")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "create the library but do not scan it yet")
	_ = cmd.MarkFlagRequired("content-type")
	return cmd
}

func newLibraryListCommand(_ cli.Options, configPath *string) *cobra.Command {
	var (
		flags       cli.ClientFlags
		list        cli.ListFlags
		contentType string
		search      string
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List libraries and their roots",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				q := url.Values{}
				if contentType != "" {
					q.Set("content_type", contentType)
				}
				if search != "" {
					q.Set("q", search)
				}
				opts := list.Options()
				opts.Query = q
				libs, err := client.List[client.Library](ctx, c, "/libraries", opts)
				if err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), libs)
				}
				t := cli.NewTable("ID", "NAME", "TYPE", "ENABLED", "ROOTS")
				var unknown []client.Library
				for _, l := range libs {
					ct := l.ContentType
					if !identification.IsContentType(ct) {
						ct += " (unknown)"
						unknown = append(unknown, l)
					}
					t.Add(l.ID, l.Name, ct, strconv.FormatBool(l.Enabled), rootSummary(l))
				}
				if err := t.Render(cmd.OutOrStdout(), "no libraries — create one with `heyarr library add <name> --content-type movie`"); err != nil {
					return err
				}
				warnUnknownContentTypes(cmd.ErrOrStderr(), unknown)
				return nil
			})
		},
	}
	flags.Register(cmd)
	list.Register(cmd)
	cmd.Flags().StringVar(&contentType, "content-type", "", "only libraries of this content type")
	cmd.Flags().StringVar(&search, "q", "", "only libraries whose name contains this")
	return cmd
}

// warnUnknownContentTypes names each listed library whose content_type is not
// one Heyarr understands (#896). Such a row predates the gates that now refuse
// one, and its type is not cosmetic: identification ignores it and acquisition
// never chooses the library as a target. On stderr, so the table stays the
// table.
func warnUnknownContentTypes(w io.Writer, libs []client.Library) {
	for _, l := range libs {
		_, _ = fmt.Fprintf(w, "warning: library %q has content type %q, which Heyarr does not understand (one of: %s) — "+
			"identification ignores it and acquisition never targets this library; correct it with `heyarr library retype %s <type>`\n",
			l.Name, l.ContentType, contentTypeList(), l.Name)
	}
}

func rootSummary(l client.Library) string {
	switch len(l.Roots) {
	case 0:
		return "-"
	case 1:
		return l.Roots[0].Path
	default:
		return fmt.Sprintf("%s (+%d more)", l.Roots[0].Path, len(l.Roots)-1)
	}
}

// scanOutput is the --json shape of `heyarr scan`.
//
// The same fields are emitted whether or not --wait was given, because a script
// that has to branch on which keys exist is a script that will get it wrong.
// `outcome` is "queued" without --wait and "succeeded" or "dead" with it.
type scanOutput struct {
	LibraryID string        `json:"library_id"`
	Jobs      []client.Job  `json:"jobs"`
	Waited    bool          `json:"waited"`
	Succeeded int           `json:"succeeded"`
	Dead      int           `json:"dead"`
	Outcome   string        `json:"outcome"`
	Gaps      []*client.Gap `json:"gaps,omitempty"`
}

func newScanCommand(_ cli.Options, configPath *string) *cobra.Command {
	var (
		flags   cli.ClientFlags
		wait    bool
		timeout time.Duration
		poll    time.Duration
	)
	cmd := &cobra.Command{
		Use:   "scan <library>",
		Short: "Scan a library's roots, optionally waiting for the scan to finish",
		Long: `Enqueue a scan of every enabled root of a library.

The library may be named by id or by name. One job is enqueued per root, so a
library with three roots produces three jobs — and --wait waits for all of
them, because exiting 0 once the first finished would report success for a scan
that is a third done.

--wait exits 0 only when every job succeeded. If any job reaches dead it exits
non-zero and prints the last error, because a CLI that exits 0 when the work
failed is worse than no CLI: it will be put in a script, its output will stop
being read, and its silence will be trusted.

It waits by subscribing to the event stream before reading the jobs' state,
never the other way round: a job that finishes in between would otherwise be
waited on forever. A job that is already finished when the wait starts returns
immediately.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				lib, err := resolveLibrary(ctx, c, args[0])
				if err != nil {
					return err
				}
				var queued client.ScanResponse
				if err := c.Post(ctx, "/libraries/"+lib.ID+"/scan", nil, &queued); err != nil {
					return err
				}

				out := scanOutput{
					LibraryID: queued.LibraryID,
					Jobs:      queued.Jobs,
					Outcome:   "queued",
				}
				if !wait {
					return finishScan(cmd, flags.JSON(), out, false)
				}

				ids := make([]string, 0, len(queued.Jobs))
				for _, j := range queued.Jobs {
					ids = append(ids, j.ID)
				}

				waitCtx := ctx
				if timeout > 0 {
					var cancel context.CancelFunc
					waitCtx, cancel = context.WithTimeout(ctx, timeout)
					defer cancel()
				}

				result, err := c.WaitForJobs(waitCtx, ids, client.WaitOptions{
					PollInterval: poll,
					Progress:     scanProgressPrinter(cmd, flags.JSON(), &out),
				})
				out.Jobs = result.Jobs
				out.Waited = true
				out.Succeeded = result.Succeeded
				out.Dead = result.Dead
				out.Outcome = "succeeded"
				if result.Failed() {
					out.Outcome = "dead"
				}
				if err != nil {
					// The wait itself failed — a timeout, a broken stream. The
					// jobs may still be running, so say what is known rather
					// than claiming an outcome.
					out.Outcome = "unknown"
					_ = finishScan(cmd, flags.JSON(), out, true)
					return err
				}
				return finishScan(cmd, flags.JSON(), out, true)
			})
		},
	}
	flags.Register(cmd)
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for every enqueued scan job to finish")
	cmd.Flags().DurationVar(&timeout, "wait-timeout", 0,
		"give up waiting after this long (default: wait indefinitely)")
	cmd.Flags().DurationVar(&poll, "poll-interval", client.DefaultPollInterval,
		"how often --wait re-reads job state as a backstop to the event stream; 0 waits on events alone")
	return cmd
}

// ErrScanFailed is returned when a scan job reached dead. It exists so the
// process exits non-zero, which is the entire contract of --wait.
var ErrScanFailed = errors.New("scan: a scan job died")

// finishScan renders the outcome and decides the exit status.
func finishScan(cmd *cobra.Command, asJSON bool, out scanOutput, waited bool) error {
	w := cmd.OutOrStdout()
	if asJSON {
		if err := cli.EmitJSON(w, out); err != nil {
			return err
		}
	} else {
		switch {
		case !waited:
			fmt.Fprintf(w, "queued %d scan job(s) for library %s\n", len(out.Jobs), out.LibraryID)
			for _, j := range out.Jobs {
				fmt.Fprintf(w, "  %s  %s  %s\n", j.ID, j.Type, j.State)
			}
			fmt.Fprintf(w, "\nWatch them with `heyarr jobs list --type scan_library`.\n")
		default:
			fmt.Fprintf(w, "scan of library %s finished: %d succeeded, %d dead\n",
				out.LibraryID, out.Succeeded, out.Dead)
			for _, j := range out.Jobs {
				line := fmt.Sprintf("  %s  %s  attempt %d/%d", j.ID, j.State, j.Attempts, j.MaxAttempts)
				if j.LastError != nil && *j.LastError != "" {
					line += "  " + *j.LastError
				}
				fmt.Fprintln(w, line)
			}
		}
	}
	if out.Dead > 0 {
		return fmt.Errorf("%w: %d of %d scan job(s) for library %s reached dead — see `heyarr jobs show <id>`",
			ErrScanFailed, out.Dead, len(out.Jobs), out.LibraryID)
	}
	return nil
}

// scanProgressPrinter reports progress to stderr while waiting.
//
// stderr rather than stdout, so that `heyarr scan lib --wait --json | jq` is
// still a single JSON document. A gap notice is printed loudly: it means this
// connection missed events, and the wait went back to the job rows to find out
// what it missed rather than assuming all was well.
func scanProgressPrinter(cmd *cobra.Command, asJSON bool, out *scanOutput) func(client.Progress) {
	return func(p client.Progress) {
		if p.Gap != nil {
			out.Gaps = append(out.Gaps, p.Gap)
			fmt.Fprintf(cmd.ErrOrStderr(),
				"the event stream dropped %d event(s) — re-reading job state from the API (resume after %d)\n",
				p.Gap.Dropped, p.Gap.ResumeAfter)
		}
		if asJSON {
			return
		}
		if progress, ok := client.DecodeScanProgress(p.Event); ok {
			fmt.Fprintf(cmd.ErrOrStderr(), "scan %s: %d seen, %d enqueued, %d skipped, %d missing\n",
				progress.State, progress.FilesSeen, progress.FilesEnqueued,
				progress.FilesSkipped, progress.FilesMissing)
			return
		}
		if p.Event != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", p.Event.Type)
		}
	}
}

// resolveLibrary accepts an id or a name.
//
// Names are what a person types and ids are what a script has, and refusing
// either would make one of them do a lookup by hand. An ambiguous name is an
// error rather than a guess: scanning the wrong library is hours of disk IO.
func resolveLibrary(ctx context.Context, c *client.Client, ref string) (client.Library, error) {
	var lib client.Library
	err := c.Get(ctx, "/libraries/"+url.PathEscape(ref), nil, &lib)
	if err == nil {
		return lib, nil
	}
	if !client.IsNotFound(err) {
		return client.Library{}, err
	}

	q := url.Values{}
	q.Set("q", ref)
	matches, listErr := client.List[client.Library](ctx, c, "/libraries", client.ListOptions{Query: q})
	if listErr != nil {
		return client.Library{}, listErr
	}
	var exact []client.Library
	for _, l := range matches {
		if l.Name == ref {
			exact = append(exact, l)
		}
	}
	switch len(exact) {
	case 1:
		return exact[0], nil
	case 0:
		return client.Library{}, fmt.Errorf("no library called %q — `heyarr library list` shows what there is", ref)
	default:
		return client.Library{}, fmt.Errorf("%q matches %d libraries; name it by id", ref, len(exact))
	}
}

// contentTypeList is the content-type vocabulary as flag help prints it: the
// validator's own list (identification.ContentTypes), so the help can never
// name a type the server refuses (#814: it said "show" for years).
func contentTypeList() string {
	return strings.Join(identification.ContentTypes(), ", ")
}
