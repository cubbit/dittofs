package quality

import (
	"context"
	"errors"
	"io"

	"github.com/cubbit/dittofs/test/harness/history"
	"github.com/cubbit/dittofs/test/harness/report"
)

// Flakes is how often the tests of a week's nightly runs failed or passed
// only on a retry. Results counts every result that ran and that no known
// entry expects to fail; Failed counts those that failed the retry too,
// Flaky those that failed and then passed on it.
type Flakes struct {
	Runs    int // the nightly runs read
	Skipped int // their artifacts that couldn't be read, so hold no results here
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

// Nightly counts the flakes of the nightly runs of branch that started in w,
// as history reads them: each job's results are counted as its artifact is
// read, and only the counts are kept. A week with no result is an error, as
// its rate would be 0 with nothing behind it.
func Nightly(ctx context.Context, branch string, w Window, warn io.Writer) (Flakes, error) {
	var f Flakes
	read, err := history.Between(ctx, branch, "schedule", w.Start, w.End, f.Add, warn)
	if err != nil {
		return Flakes{}, err
	}
	f.Runs, f.Skipped = read.Runs, read.Skipped
	if f.Results == 0 {
		why := "no test result in " + plural(f.Runs, "nightly run")
		if f.Skipped > 0 {
			why += ", " + plural(f.Skipped, "artifact") + " not read"
		}
		return f, errors.New(why)
	}
	return f, nil
}

// Add counts the results of one job's run. A cell skipped for needs its
// machine didn't meet didn't run, a skipped test didn't either, a known
// failure is expected, and a test whose output stopped before its result,
// unless dt graded it a crash or a hang, has none, so none of them is a
// result.
//
// decision: a quarantined test that failed counts as flaky. The quarantine
// list holds flaky tests that can't be fixed yet, its failure is never
// retried, and leaving it out would hide the flakes that are still there.
// A known entry marked intermittent stays a known failure: its suite's known
// file, which the baselines count, holds it.
func (f *Flakes) Add(r report.Run) {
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
