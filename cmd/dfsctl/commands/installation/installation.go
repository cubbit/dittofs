// Package installation implements the installation commands for dfsctl:
// the actions on the installation as a whole that no other noun owns, the
// signing key's rotation among them.
package installation

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"

	"github.com/cubbit/dittofs/cmd/dfsctl/cmdutil"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/spf13/cobra"
)

// New returns the installation command.
func New(env cmdutil.Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "installation",
		Short: "Act on the installation as a whole",
	}
	rotate := &cobra.Command{
		Use:   "rotate-signing-key",
		Short: "Rotate the key access tokens are signed with",
		Long: `Rotate the installation's signing key, the key every node signs and verifies
access tokens with. The rotation is an operation: a new key signs from its
start, and the old one verifies the tokens it signed until they have expired,
about 15 minutes, when the operation ends. The command prints the operation's
ID, or, with --wait, follows it to its end.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			op, err := c.InstallationAction(cmd.Context(), "rotate-signing-key", nil)
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			return cmdutil.Follow(cmd, c, op)
		},
	}
	cmdutil.AddWait(rotate)
	cmd.AddCommand(rotate, remapIDs(env))
	return cmd
}

// remapIDs is the remap-ids command: a dry run with --check, which it
// follows to its end and prints the report of, or a run, sent with the
// ETag --etag names in If-Match.
func remapIDs(env cmdutil.Env) *cobra.Command {
	var check bool
	var after, etag string
	c := &cobra.Command{
		Use:   "remap-ids",
		Short: "Rewrite each principal's uid and gid to the number the ID source gives",
		Long: `Rewrite each directory principal's uid and gid, and each group with no name,
to the number identity.id_source gives it now, after a change of the source.
The principal keeps its ID and its files.

With --check the command runs a dry run, waits for its end and prints its
report, judged against the numbers as they stand: the rewrites, the numbers
another principal holds,
pairs that hold each other's number, entries gone from the directory, and
local numbers inside the sssd span that no SID names. It also prints the
ETag of the identity.id_source it judged. A report past 64 KiB is cut; it
names the last principal it lists, and --after with that name lists on.

Without --check the command starts the run, which takes the dry run's ETag
with --etag: the run is refused if identity.id_source changed since. The
command prints the operation's ID, or, with --wait, follows it to its end.
A check and a run refuse each other while one of them runs. The run judges
each principal against the numbers its earlier rewrites left, so it can
move one the check showed held, or hold one the check showed moved. A chain
of numbers moves at least one step per run: run again while the held list
shrinks.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if after != "" && !check {
				return fmt.Errorf("%s: --after lists on from a cut dry run; it needs --check", cmd.CommandPath())
			}
			if etag == "" && !check {
				return fmt.Errorf("%s: a run takes --etag, the ETag a dry run printed; run with --check first", cmd.CommandPath())
			}
			cl, _, err := cmdutil.NewClient(env)
			if err != nil {
				return err
			}
			q := url.Values{}
			var opts []client.CallOption
			if check {
				q.Set("check", "true")
				if after != "" {
					q.Set("after", after)
				}
			}
			if etag != "" {
				opts = append(opts, client.WithIfMatch(strconv.Quote(etag)))
			}
			opts = append(opts, client.WithQuery(q))
			op, err := cl.InstallationAction(cmd.Context(), "remap-ids", nil, opts...)
			if err != nil {
				return fmt.Errorf("%s: %w", cmd.CommandPath(), err)
			}
			if !check {
				return cmdutil.Follow(cmd, cl, op)
			}
			ended, err := cl.Wait(cmd.Context(), *op)
			if err != nil {
				return fmt.Errorf("%s: waiting for operation %s: %w", cmd.CommandPath(), op.ID, err)
			}
			if ended.State != apiv1.OpSucceeded {
				return cmdutil.PrintOutput(cmd, ended, false, "", cmdutil.Operations{ended})
			}
			var r apiv1.RemapIDsReport
			if err := json.Unmarshal(ended.Result, &r); err != nil {
				return fmt.Errorf("%s: the dry run's report: %w", cmd.CommandPath(), err)
			}
			if err := cmdutil.PrintOutput(cmd, r, false, "", reportTable(r)); err != nil {
				return err
			}
			if f, _ := cmd.Flags().GetString("output"); f == "" || f == "table" {
				reportFooter(cmd.OutOrStdout(), r)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&check, "check", false, "Run a dry run, wait for it and print its report")
	c.Flags().StringVar(&after, "after", "", "With --check, list after the principal a cut report names last (kind:id)")
	c.Flags().StringVar(&etag, "etag", "", "The ETag a dry run printed, which a run requires; it is refused if identity.id_source changed since")
	cmdutil.AddWait(c)
	return c
}

// reportFooter prints, under r's table, its counts, the --etag a run takes,
// and, for a cut report, the --after that lists on.
func reportFooter(w io.Writer, r apiv1.RemapIDsReport) {
	_, _ = fmt.Fprintf(w, "\n%d rewritten, %d held, %d swaps, %d skipped, %d naming no one\n",
		r.Counts.Rewritten, r.Counts.Held, r.Counts.Swaps, r.Counts.Skipped, r.Counts.NamesNoOne)
	etag, _ := strconv.Unquote(r.ETag) // a report's ETag is always quoted
	_, _ = fmt.Fprintf(w, "Run it with: dfsctl installation remap-ids --etag %s\n", etag)
	if r.Last != "" {
		_, _ = fmt.Fprintf(w, "The report is cut after %s: dfsctl installation remap-ids --check --after %s lists the rest.\n", r.Last, r.Last)
	}
}

// reportTable is r's entries as a table, one row each.
func reportTable(r apiv1.RemapIDsReport) cmdutil.Table {
	t := cmdutil.Table{{"ENTRY", "PRINCIPAL", "KIND", "SCHEME", "FROM", "TO", "NOTE"}}
	n := func(v uint32) string { return strconv.FormatUint(uint64(v), 10) }
	for _, w := range r.Rewrites {
		t = append(t, []string{"rewrite", w.Principal, w.Kind, w.Scheme, n(w.Old), n(w.New), ""})
	}
	for _, h := range r.Held {
		note := "held by " + h.Holder
		if h.Holder == "" {
			note = "reserved"
		}
		t = append(t, []string{"held", h.Principal, h.Kind, h.Scheme, "", n(h.Want), note})
	}
	for _, s := range r.Swaps {
		t = append(t, []string{"swap", s.A, "", s.Scheme, n(s.ANumber), n(s.BNumber), "with " + s.B})
	}
	for _, s := range r.Skipped {
		t = append(t, []string{"skipped", s.Principal, s.Kind, "", n(s.Number), "", s.Reason})
	}
	for _, x := range r.NamesNoOne {
		t = append(t, []string{"names-no-one", x.Principal, x.Kind, x.Scheme, n(x.Number), "", "no SID maps to it"})
	}
	return t
}
