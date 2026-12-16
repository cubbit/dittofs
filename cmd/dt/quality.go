package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/test/harness/quality"
)

func newQuality() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "quality",
		Short: "The weekly quality report: flaky tests, reverts, review rounds, bugs found after merge and the baselines, each beside the week before",
	}
	cmd.AddCommand(newQualitySummary())
	return cmd
}

func newQualitySummary() *cobra.Command {
	var format, mdFile, until, ref, branch string
	cmd := &cobra.Command{
		Use:   "summary",
		Short: "Print the past 7 days' quality figures beside the 7 days before's, as Markdown or Slack text: the nightly runs' flaky-test rate, the merged pull requests' revert rate and review rounds, the bug issues a merged pull request closed, and the checkout's baseline counts",
		Long: "Print the past 7 days' quality figures beside the 7 days before's, as Markdown or Slack text.\n\n" +
			"The flaky-test rate reads the nightly runs of tests.yml on --branch from their artifacts, and the pull requests and issues come from the GitHub API, both with the token in GITHUB_TOKEN. " +
			"The baselines are counted at the last commit on --ref's first-parent line before each week's end, from git, so the checkout needs that history. " +
			"A part that can't be read is reported in its place, and the rest is still written.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !slices.Contains(quality.Formats, format) {
				return fmt.Errorf("--format %q is not one of %s", format, strings.Join(quality.Formats, ", "))
			}
			if err := quality.CheckBranch(branch); err != nil {
				return fmt.Errorf("--branch: %w", err)
			}
			end := time.Now().UTC().Truncate(time.Minute)
			if until != "" {
				t, err := time.Parse(time.RFC3339, until)
				if err != nil {
					return fmt.Errorf("--until %q is not an RFC 3339 time, as 2026-12-19T04:37:00Z", until)
				}
				// The API's windows are to the second.
				end = t.Truncate(time.Second)
			}
			root, err := repoRoot()
			if err != nil {
				return err
			}
			ctx, warn := cmd.Context(), cmd.ErrOrStderr()
			this, last := quality.Weeks(end)
			s := quality.Summary{This: quality.Week{Window: this}, Last: quality.Week{Window: last}}
			weeks := []*quality.Week{&s.This, &s.Last}
			// decision: a part that can't be read, such as the API with no
			// token, leaves an error in its place and the command still
			// exits 0, so the weekly post goes out and says what is missing.
			for _, w := range weeks {
				w.Commit, w.Baselines, w.BaselinesErr = quality.At(ctx, root, ref, w.End)
			}
			client, err := quality.FromEnv()
			for _, w := range weeks {
				if err != nil {
					w.PRsErr, w.BugsErr = err, err
					continue
				}
				w.PRs, w.PRsErr = client.Merged(ctx, branch, w.Window)
				w.Bugs, w.BugsErr = client.Bugs(ctx, w.Window)
			}
			for _, w := range weeks {
				w.Flakes, w.FlakesErr = quality.Nightly(ctx, branch, w.Window, warn)
			}
			if mdFile != "" {
				f, err := os.Create(mdFile)
				if err != nil {
					return err
				}
				err = s.Write(f, "md")
				if cerr := f.Close(); err == nil {
					err = cerr
				}
				if err != nil {
					return err
				}
			}
			return s.Write(cmd.OutOrStdout(), format)
		},
	}
	cmd.Flags().StringVar(&format, "format", "md", "md for the job summary, slack for the channel's text")
	cmd.Flags().StringVar(&mdFile, "md", "", "also write the report as Markdown to this file, as the job summary needs it")
	cmd.Flags().StringVar(&until, "until", "", "the end of the week reported, an RFC 3339 time (default now)")
	cmd.Flags().StringVar(&ref, "ref", "HEAD", "the commit whose first-parent history the baselines are counted along")
	cmd.Flags().StringVar(&branch, "branch", "develop", "the branch whose nightly runs and merged pull requests are read")
	_ = cmd.RegisterFlagCompletionFunc("format", fixed(quality.Formats...))
	return cmd
}
