package mediacmd

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/client"
)

func newJobsCommand(opts cli.Options, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "Inspect and retry durable work",
		Long: `Every unit of work Heyarr does is a durable, leased, idempotent job (§75,
ADR-0008).

The state worth understanding is the difference between failed and dead:
"failed" is a spent attempt that the queue will retry with backoff, and "dead"
is terminal — attempts are exhausted and nothing further will happen until an
operator retries it.`,
	}
	cmd.AddCommand(
		newJobsListCommand(opts, configPath),
		newJobsShowCommand(opts, configPath),
		newJobsRetryCommand(opts, configPath),
	)
	return cmd
}

func newJobsListCommand(_ cli.Options, configPath *string) *cobra.Command {
	var (
		flags   cli.ClientFlags
		list    cli.ListFlags
		state   string
		jobType string
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List jobs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				q := url.Values{}
				if state != "" {
					q.Set("state", state)
				}
				if jobType != "" {
					q.Set("type", jobType)
				}
				opts := list.Options()
				opts.Query = q
				jobs, err := client.List[client.Job](ctx, c, "/jobs", opts)
				if err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), jobs)
				}
				t := cli.NewTable("ID", "TYPE", "STATE", "ATTEMPTS", "UPDATED", "LAST ERROR")
				for _, j := range jobs {
					t.Add(j.ID, j.Type, string(j.State),
						strconv.Itoa(j.Attempts)+"/"+strconv.Itoa(j.MaxAttempts),
						cli.Stamp(j.UpdatedAt), cli.Dash(j.LastError))
				}
				return t.Render(cmd.OutOrStdout(), "no jobs")
			})
		},
	}
	flags.Register(cmd)
	list.Register(cmd)
	cmd.Flags().StringVar(&state, "state", "", "pending, leased, succeeded, failed or dead")
	cmd.Flags().StringVar(&jobType, "type", "", "only jobs of this type, e.g. scan_library")
	return cmd
}

func newJobsShowCommand(_ cli.Options, configPath *string) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Show one job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				var j client.Job
				if err := c.Get(ctx, "/jobs/"+url.PathEscape(args[0]), nil, &j); err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), j)
				}
				printJob(cmd, j)
				return nil
			})
		},
	}
	flags.Register(cmd)
	return cmd
}

func printJob(cmd *cobra.Command, j client.Job) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "  id           %s\n", j.ID)
	fmt.Fprintf(out, "  type         %s\n", j.Type)
	fmt.Fprintf(out, "  state        %s\n", j.State)
	fmt.Fprintf(out, "  attempts     %d of %d\n", j.Attempts, j.MaxAttempts)
	fmt.Fprintf(out, "  run after    %s\n", cli.Stamp(j.RunAfter))
	fmt.Fprintf(out, "  lease owner  %s\n", cli.Dash(j.LeaseOwner))
	fmt.Fprintf(out, "  created      %s\n", cli.Stamp(j.CreatedAt))
	fmt.Fprintf(out, "  updated      %s\n", cli.Stamp(j.UpdatedAt))
	fmt.Fprintf(out, "  finished     %s\n", cli.StampPtr(j.FinishedAt))
	fmt.Fprintf(out, "  payload      %s\n", string(j.Payload))
	if j.LastError != nil && *j.LastError != "" {
		fmt.Fprintf(out, "  last error   %s\n", *j.LastError)
	}
	if j.State == client.JobDead {
		fmt.Fprintf(out, "\nThis job is dead: its attempts are exhausted and nothing will run it again.\n"+
			"Fix the cause, then `heyarr jobs retry %s`.\n", j.ID)
	}
}

func newJobsRetryCommand(_ cli.Options, configPath *string) *cobra.Command {
	var flags cli.ClientFlags
	cmd := &cobra.Command{
		Use:   "retry <id>",
		Short: "Put a finished job back on the queue",
		Long: `Retry a succeeded, failed or dead job.

This is an operator action: it says that whatever was wrong has been fixed. A
job that is still pending or leased cannot be retried, because it has not
stopped.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return flags.WithClient(cmd, configPath, func(ctx context.Context, c *client.Client) error {
				var j client.Job
				if err := c.Post(ctx, "/jobs/"+url.PathEscape(args[0])+"/retry", nil, &j); err != nil {
					return err
				}
				if flags.JSON() {
					return cli.EmitJSON(cmd.OutOrStdout(), j)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "requeued %s (%s), now %s\n", j.ID, j.Type, j.State)
				return nil
			})
		},
	}
	flags.Register(cmd)
	return cmd
}
