package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/test/harness/history"
	"github.com/cubbit/dittofs/test/harness/report"
)

func newScore() *cobra.Command {
	var format, results, mdFile, link string
	var ci bool
	var previous, planned []string
	cmd := &cobra.Command{
		Use:   "score [RUN...]",
		Short: "Score a run's conformance cells: the share of tests that passed, by protocol and cell, and the change since a previous run",
		Long: "Score a run's conformance cells: the share of tests that passed, by protocol and cell, and the change since a previous run.\n\n" +
			"Known failures count as failures; expected skips are left out of the total and shown beside it. RUN is a run's directory, as dt report takes one. Several runs, as each CI job uploads one, merge by cell, the last run's cell winning. Nightly checks such as deadcode and lint-extra are reported alongside the conformance score.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case !slices.Contains(history.ScoreFormats, format):
				return fmt.Errorf("--format %q is not one of %s", format, strings.Join(history.ScoreFormats, ", "))
			case ci && cmd.Flags().Changed("previous"):
				return errors.New("give --ci or --previous, not both")
			case link != "" && format != "slack" && format != "slack-thread":
				return errors.New("--link is only for --format slack or slack-thread")
			case link != "" && !validLink(link):
				return fmt.Errorf("--link %q is not an http(s) URL without <, >, | or whitespace", link)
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
			current, err := readRuns(dir, args, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			var prev []report.Run
			switch {
			case len(previous) > 0:
				prevOnDisk, err := readRuns(dir, previous, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				prev = runValues(prevOnDisk)
				if !history.HasConformance(prev) {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "no previous conformance result: the runs given have none")
					prev = nil
				}
			case ci:
				prev, err = history.NewestConformance(cmd.Context(), scoreBaselineRuns, "develop", "schedule", cmd.ErrOrStderr())
				if err == nil && prev == nil {
					err = errors.New("no completed scheduled run of tests.yml on develop has a readable conformance result")
				}
				if err != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "no previous run: %v\n", err)
					prev = nil
				}
			}
			rep := history.ScorePlanned(runValues(current), prev, planned)
			applyCheckDetails(current, &rep)
			rep.Link = link
			if mdFile != "" {
				f, err := os.Create(mdFile)
				if err != nil {
					return err
				}
				err = rep.Write(f, "md")
				if cerr := f.Close(); err == nil {
					err = cerr
				}
				if err != nil {
					return err
				}
			}
			return rep.Write(cmd.OutOrStdout(), format)
		},
	}
	cmd.Flags().StringVar(&format, "format", "text", "one of "+strings.Join(history.ScoreFormats, ", "))
	cmd.Flags().StringVar(&results, "results", "", "where the runs are, relative to the checkout's root (default test/harness/results)")
	cmd.Flags().StringVar(&mdFile, "md", "", "also write the report as Markdown to this file, as the job summary needs it")
	cmd.Flags().StringVar(&link, "link", "", "a URL the slack formats end with, to the full report (CI passes the run summary's URL)")
	cmd.Flags().BoolVar(&ci, "ci", false, "compare with the newest recent scheduled run of tests.yml on develop that has a readable conformance result, through the GitHub API with the token in GITHUB_TOKEN")
	cmd.Flags().StringSliceVar(&previous, "previous", nil, "compare with these runs, as RUN names or paths")
	cmd.Flags().StringSliceVar(&planned, "planned", nil, "the conformance and nightly-check cells the run planned; one no run wrote is listed as not run")
	cmd.ValidArgsFunction = completeRuns
	_ = cmd.RegisterFlagCompletionFunc("format", fixed(history.ScoreFormats...))
	return cmd
}

// scoreBaselineRuns is how many scheduled runs --ci looks back through for
// the newest one with a readable conformance result.
const scoreBaselineRuns = 5

// maxLinkBytes keeps a link well inside Slack's markup budget.
const maxLinkBytes = 2000

// validLink is an http(s) URL the Slack markup can carry: no <, >, | or
// whitespace can break out of it.
func validLink(s string) bool {
	if len(s) > maxLinkBytes || strings.ContainsAny(s, "<>| \t\r\n") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// readRuns reads each run named, by its directory name in results or its path.
// A run that can't be read is skipped with a warning, as the baseline is: one
// lost artifact must not stop the score.
// runOnDisk is a run read from a results directory.
type runOnDisk struct {
	Run report.Run
	Dir string
}

func runValues(runs []runOnDisk) []report.Run {
	out := make([]report.Run, len(runs))
	for i := range runs {
		out[i] = runs[i].Run
	}
	return out
}

func readRuns(results string, names []string, warn io.Writer) ([]runOnDisk, error) {
	runs := make([]runOnDisk, 0, len(names))
	for _, name := range names {
		dir, err := runDir(results, name)
		if err == nil {
			var r report.Run
			r, err = report.Read(dir)
			if err == nil {
				runs = append(runs, runOnDisk{Run: r, Dir: dir})
				continue
			}
		}
		_, _ = fmt.Fprintf(warn, "skipped the run %s: %v\n", name, err)
	}
	// A run's name begins with the time it started, so this is oldest first;
	// Score merges a cell from the last run that has it.
	if len(runs) == 0 && len(names) > 0 {
		return nil, fmt.Errorf("no run could be read from %s", strings.Join(names, ", "))
	}
	slices.SortFunc(runs, func(a, b runOnDisk) int { return strings.Compare(a.Run.Name, b.Run.Name) })
	return runs, nil
}

// applyCheckDetails names why a failed nightly check failed, from the latest
// run's cell log, falling back to the cell's note. A missing or unreadable log
// never stops the score.
func applyCheckDetails(runs []runOnDisk, rep *history.Report) {
	for _, check := range rep.Checks {
		if check.Result != report.Failed {
			continue
		}
		var cell report.Cell
		var dir string
		found := false
		for _, r := range runs {
			for _, c := range r.Run.Cells {
				if c.Name == check.Name {
					cell = c
					dir = r.Dir
					found = true
				}
			}
		}
		if !found {
			continue
		}
		detail := ""
		if cell.Log != "" && dir != "" {
			detail = history.ClassifyCheck(check.Name, readLogTail(filepath.Join(dir, cell.Log)))
		}
		if detail == "" {
			detail = cell.Note
		}
		rep.SetCheckDetail(check.Name, detail)
	}
}

// maxCheckLogBytes bounds how much of a failed check's log is read for its
// failure detail; the marker and counts are at the end. The last portion is
// kept when the log is larger.
const maxCheckLogBytes = 4 << 20

func readLogTail(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err == nil && info.Size() > maxCheckLogBytes {
		if _, err := f.Seek(-maxCheckLogBytes, io.SeekEnd); err != nil {
			return nil
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	return data
}
