package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/test/harness/history"
	"github.com/cubbit/dittofs/test/harness/report"
)

func newScore() *cobra.Command {
	var format, results string
	var ci bool
	var previous, planned []string
	cmd := &cobra.Command{
		Use:   "score [RUN...]",
		Short: "Score a run's conformance cells: the share of tests that passed, by protocol and cell, and the change since a previous run",
		Long: "Score a run's conformance cells: the share of tests that passed, by protocol and cell, and the change since a previous run.\n\n" +
			"Known failures count as failures; expected skips are left out of the total and shown beside it. RUN is a run's directory, as dt report takes one. Several runs, as each CI job uploads one, merge by cell, the last run's cell winning.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case !slices.Contains(history.ScoreFormats, format):
				return fmt.Errorf("--format %q is not one of %s", format, strings.Join(history.ScoreFormats, ", "))
			case ci && cmd.Flags().Changed("previous"):
				return errors.New("give --ci or --previous, not both")
			}
			root, err := repoRoot()
			if err != nil {
				return err
			}
			dir := resultsDir(root, results)
			if len(args) == 0 {
				run, err := runDir(dir, "")
				if errors.Is(err, errNoRun) {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
					return nil
				}
				if err != nil {
					return err
				}
				args = []string{run}
			}
			current, err := readRuns(dir, args)
			if err != nil {
				return err
			}
			var prev []report.Run
			switch {
			case len(previous) > 0:
				prev, err = readRuns(dir, previous)
				if err != nil {
					return err
				}
				if !history.HasConformance(prev) {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "no previous conformance result: the runs given have none")
					prev = nil
				}
			case ci:
				prev, err = history.CIEvent(cmd.Context(), "", 5, "develop", "schedule", cmd.ErrOrStderr())
				if err == nil {
					prev = newestConformance(prev)
				}
				if err == nil && prev == nil {
					err = errors.New("no completed scheduled run of tests.yml on develop has a readable conformance result")
				}
				if err != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "no previous run: %v\n", err)
					prev = nil
				}
			}
			return history.ScorePlanned(current, prev, planned).Write(cmd.OutOrStdout(), format)
		},
	}
	cmd.Flags().StringVar(&format, "format", "text", "text, md, slack or json")
	cmd.Flags().StringVar(&results, "results", "", "where the runs are, relative to the checkout's root (default test/harness/results)")
	cmd.Flags().BoolVar(&ci, "ci", false, "compare with the last completed scheduled run of tests.yml on develop, through the GitHub API with the token in GITHUB_TOKEN")
	cmd.Flags().StringSliceVar(&previous, "previous", nil, "compare with these runs, as RUN names or paths")
	cmd.Flags().StringSliceVar(&planned, "planned", nil, "the conformance cells the run planned; one no run wrote is listed as not run")
	cmd.ValidArgsFunction = completeRuns
	_ = cmd.RegisterFlagCompletionFunc("format", fixed(history.ScoreFormats...))
	return cmd
}

// newestConformance is the newest workflow run in runs, oldest first, that
// holds a counted conformance cell: a recent nightly that wrote no result is
// no baseline, and the night before it still is.
func newestConformance(runs []report.Run) []report.Run {
	var groups [][]report.Run
	for _, r := range runs {
		if len(groups) == 0 || groups[len(groups)-1][0].Name != r.Name {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], r)
	}
	for i := len(groups) - 1; i >= 0; i-- {
		if history.HasConformance(groups[i]) {
			return groups[i]
		}
	}
	return nil
}

// readRuns reads each run named, by its directory name in results or its path.
func readRuns(results string, names []string) ([]report.Run, error) {
	runs := make([]report.Run, 0, len(names))
	for _, name := range names {
		dir, err := runDir(results, name)
		if err != nil {
			return nil, err
		}
		r, err := report.Read(dir)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	// A run's name begins with the time it started, so this is oldest first;
	// Score merges a cell from the last run that has it.
	slices.SortFunc(runs, func(a, b report.Run) int { return strings.Compare(a.Name, b.Name) })
	return runs, nil
}
