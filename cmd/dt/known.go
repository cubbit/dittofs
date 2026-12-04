package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/test/harness/known"
	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
	"github.com/cubbit/dittofs/test/harness/run"
)

func newKnown() *cobra.Command {
	cmd := &cobra.Command{Use: "known", Short: "Work on the suites' known files"}
	cmd.AddCommand(newKnownImport(), newKnownBaseline(), newKnownPrune(), newKnownGrade())
	return cmd
}

// newKnownGrade grades one failure as dt run grades it, for a script that
// reports a suite's runs without dt, as the scenarios' setup.sh does on its
// own runs, so that it needn't read the known file itself.
func newKnownGrade() *cobra.Command {
	var tier string
	cmd := &cobra.Command{
		Use:   "grade SUITE TEST MESSAGE",
		Short: "Grade a failure of TEST whose message is MESSAGE as dt run SUITE would: print its grade and issue, as \"known #1234\", and exit 0, or print \"new\" and exit 1",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			root, r, err := load()
			if err != nil {
				return err
			}
			cells, err := run.Select(root, r, args[0], "", tier, nil, nil, args[1:2])
			if err != nil {
				return err
			}
			switch {
			case len(cells) != 1: // each grades where it runs, so each could grade it otherwise
				return fmt.Errorf("%s has %d cells with %s: name one, as dt run does", args[0], len(cells), args[1])
			case len(cells[0].Tests) != 1:
				return fmt.Errorf("%s names %d tests of %s: name one by its path", args[1], len(cells[0].Tests), cells[0].Name)
			}
			c := cells[0]
			tests := []report.Test{{Name: c.Tests[0], Status: report.Failed, Message: args[2]}}
			c.Grade(tests)
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(tests[0].Grade+" "+tests[0].Issue))
			if tests[0].Grade == report.New {
				return exitStatus(1)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&tier, "tier", "pr", "grade at tier T, or at the suite's own tier when wider, as dt run does")
	_ = cmd.RegisterFlagCompletionFunc("tier", fixed(registry.Tiers...))
	return cmd
}

func newKnownImport() *cobra.Command {
	var where string
	cmd := &cobra.Command{
		Use:   "import FILE.md KNOWN.yaml",
		Short: "Convert a Markdown known-failure list into a known file, once",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var w map[string][]string
			if where != "" {
				axis, list, ok := strings.Cut(where, "=")
				values := strings.Split(list, ",")
				for i := range values {
					values[i] = strings.TrimSpace(values[i])
				}
				if !ok || axis == "" || slices.Contains(values, "") {
					return fmt.Errorf("--where %q: expected AXIS=V or AXIS=V1,V2", where)
				}
				w = map[string][]string{axis: values}
			}
			left, err := known.Import(args[0], args[1], w)
			for _, name := range left {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "left out %q: not in a table of tests\n", name)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&where, "where", "", "AXIS=V,...: where the list's entries apply")
	return cmd
}

// baselineFile is smbtorture's baseline file, the only suite's.
const baselineFile = "test/smb-conformance/smbtorture/baseline-results.md"

func newKnownBaseline() *cobra.Command {
	return &cobra.Command{
		Use:   "baseline SUITE/CELL [RUN]",
		Short: "Write a cell's results, the latest run's by default, as its baseline file (smbtorture's)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			if !strings.HasPrefix(args[0], "smbtorture/") {
				return fmt.Errorf("%s: only smbtorture has a baseline file", args[0])
			}
			root, err := repoRoot()
			if err != nil {
				return err
			}
			dir, err := runDir(resultsDir(root, ""), first(args[1:]))
			if err != nil {
				return err
			}
			data, err := report.Baseline(dir, args[0])
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(root, baselineFile), data, 0o644)
		},
		ValidArgsFunction: completeBaseline,
	}
}
