package quality

import (
	"testing"

	"github.com/cubbit/dittofs/test/harness/report"
)

// Results as dt grades them: a pass, a failure that failed its retry too, a
// pass on the retry, a known failure, a quarantined test failing and passing,
// an expected skip, an unexpected pass, a crash dt graded new, and a test
// whose output stopped before its result.
var (
	pass        = report.Test{Name: "TestPass", Status: report.Passed}
	failed      = report.Test{Name: "TestFail", Status: report.Failed, Grade: report.New, Retries: 1}
	flaky       = report.Test{Name: "TestFlaky", Status: report.Passed, Retries: 1, Flaky: true}
	known       = report.Test{Name: "TestKnown", Status: report.Skipped, RawStatus: report.Failed, Grade: report.Known}
	quarantined = report.Test{Name: "TestQ", Status: report.Skipped, RawStatus: report.Failed, Grade: report.Quarantined}
	qPassed     = report.Test{Name: "TestQ", Status: report.Passed, Grade: report.Quarantined}
	skipped     = report.Test{Name: "TestSkip", Status: report.Skipped, Grade: report.ExpectedSkip}
	unexpected  = report.Test{Name: "TestFixed", Status: report.Failed, RawStatus: report.Passed, Grade: report.UnexpectedPass}
	crashed     = report.Test{Name: "TestCrash", Status: report.Other, Grade: report.New}
	incomplete  = report.Test{Name: "TestCut", Status: report.Other, Grade: report.Incomplete}
)

// A result is a test that ran and that no known entry expects to fail; of
// those, a new failure failed, and a pass on the retry or a quarantined
// test's failure was flaky. A nightly's jobs, several runs under one name,
// are one nightly run, and a cell skipped for needs didn't run.
func TestCountFlakes(t *testing.T) {
	cell := func(name, result string, tests ...report.Test) report.Cell {
		return report.Cell{Name: name, Result: result, Tests: tests}
	}
	for _, c := range []struct {
		name string
		runs []report.Run
		want Flakes
	}{
		{"no run", nil, Flakes{}},
		{"every grade", []report.Run{{Name: "20261212T221300Z-aaaaaaaa", Cells: []report.Cell{
			cell("unit", report.Failed, pass, failed, flaky, known, quarantined, qPassed, skipped, unexpected, crashed, incomplete),
		}}}, Flakes{Runs: 1, Results: 7, Failed: 2, Flaky: 2}},
		{"one nightly's jobs, a cell skipped for needs", []report.Run{
			{Name: "20261212T221300Z-aaaaaaaa", Cells: []report.Cell{cell("unit", report.Passed, pass, flaky)}},
			{Name: "20261212T221300Z-aaaaaaaa", Cells: []report.Cell{cell("integration", report.Passed, pass, pass)}},
			{Name: "20261212T221300Z-aaaaaaaa", Cells: []report.Cell{cell("e2e", report.Skipped, failed, flaky)}},
		}, Flakes{Runs: 1, Results: 4, Flaky: 1}},
		{"two nightlies", []report.Run{
			{Name: "20261212T221300Z-aaaaaaaa", Cells: []report.Cell{cell("unit", report.Failed, pass, failed)}},
			{Name: "20261213T221300Z-bbbbbbbb", Cells: []report.Cell{cell("unit", report.Passed, pass, quarantined)}},
		}, Flakes{Runs: 2, Results: 4, Failed: 1, Flaky: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := CountFlakes(c.runs); got != c.want {
				t.Errorf("CountFlakes = %+v, want %+v", got, c.want)
			}
		})
	}
	if got := (Flakes{Results: 400, Failed: 1, Flaky: 3}).Rate(); got != 0.01 {
		t.Errorf("Rate of 4 in 400 = %v, want 0.01", got)
	}
	if got := (Flakes{}).Rate(); got != 0 {
		t.Errorf("Rate with no result = %v, want 0", got)
	}
}
