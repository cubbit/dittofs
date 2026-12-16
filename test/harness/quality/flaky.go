package quality

import (
	"github.com/cubbit/dittofs/test/harness/history"
	"github.com/cubbit/dittofs/test/harness/report"
)

// Flakes is how often the tests of a week's nightly runs failed or passed
// only on a retry. Results counts every result that ran and that no known
// entry expects to fail; Failed counts those that failed the retry too,
// Flaky those that failed and then passed on it.
type Flakes struct {
	Runs    int // the nightly runs read
	Results int
	Failed  int
	Flaky   int
}

// Rate is the share of results that failed or were flaky, 0 with no result.
func (f Flakes) Rate() float64 {
	if f.Results == 0 {
		return 0
	}
	return float64(f.Failed+f.Flaky) / float64(f.Results)
}

// CountFlakes counts the results of runs, as history reads one nightly's jobs:
// several runs under one workflow run's name count as one nightly. A cell
// skipped for needs its machine didn't meet didn't run, a skipped test didn't
// either, a known failure is expected, and a test whose output stopped before
// its result, unless dt graded it a crash or a hang, has none, so none of them
// is a result.
//
// decision: a quarantined test that failed counts as flaky. The quarantine
// list holds flaky tests that can't be fixed yet, its failure is never
// retried, and leaving it out would hide the flakes that are still there.
// A known entry marked intermittent stays a known failure: its suite's known
// file, which the baselines count, holds it.
func CountFlakes(runs []report.Run) Flakes {
	var f Flakes
	seen := map[string]bool{}
	for _, r := range runs {
		if !seen[r.Name] {
			seen[r.Name] = true
			f.Runs++
		}
		for _, c := range r.Cells {
			if c.Result == report.Skipped {
				continue
			}
			for _, t := range c.Tests {
				outcome := history.Outcome(t)
				switch {
				case outcome == report.Skipped, t.Grade == report.Known:
					continue
				case outcome == report.Other && t.Grade != report.New:
					continue // its output stopped first: no result
				case t.Flaky, t.Grade == report.Quarantined && outcome == report.Failed:
					f.Flaky++
				case t.Grade == report.New:
					f.Failed++
				}
				f.Results++
			}
		}
	}
	return f
}
