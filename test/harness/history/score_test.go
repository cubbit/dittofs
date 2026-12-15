package history

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/registry"
	"github.com/cubbit/dittofs/test/harness/report"
)

func testResult(name, status, raw, grade string) report.Test {
	return report.Test{Name: name, Status: status, RawStatus: raw, Grade: grade}
}

// A conformance cell's score counts what its tests did: a known, quarantined
// or new failure is a failure; an unexpected pass and a flaky pass are passes;
// an expected skip is left out of the total but shown; an unexpected skip and
// an incomplete result are not passed, so they count in the total. A cell
// that didn't run is listed without a figure, and a suite option is not the
// protocol's score.
func TestScoreCounts(t *testing.T) {
	run := report.Run{Name: "r", Cells: []report.Cell{
		{Name: "pjdfstest/badger/3", Result: report.Failed, Tests: []report.Test{
			testResult("pass.t", report.Passed, "", ""),
			flakyPass(),
			testResult("known.t", report.Skipped, report.Failed, report.Known),
			testResult("quarantined.t", report.Failed, report.Failed, report.Quarantined),
			testResult("unexpected-pass.t", report.Failed, report.Passed, report.UnexpectedPass),
			testResult("skip.t", report.Skipped, report.Failed, report.ExpectedSkip),
			testResult("unexpected-skip.t", report.Other, report.Skipped, report.UnexpectedSkip),
			testResult("incomplete.t", report.Other, "", report.Incomplete),
		}},
		{Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
			testResult("p.t", report.Passed, "", ""),
		}},
		{Name: "pynfs/minor-2/badger/2", Result: report.Passed, Tests: []report.Test{
			testResult("v42.t", report.Passed, "", ""),
		}},
		{Name: "pynfs/kerberos/badger", Result: report.Passed, Tests: []report.Test{
			testResult("gss.t", report.Passed, "", ""),
		}},
		{Name: "pynfs/knfsd/0", Result: report.Passed, Tests: []report.Test{
			testResult("kernel.t", report.Passed, "", ""),
		}},
		{Name: "wpts/badger-s3/1", Result: report.Passed, Tests: []report.Test{
			testResult("w.t", report.Passed, "", ""),
			testResult("w2.t", report.Passed, "", ""),
		}},
		{Name: "smbtorture/badger-s3/shard-1", Result: report.Passed, Tests: []report.Test{
			testResult("s.t", report.Passed, "", ""),
		}},
		{Name: "smbtorture/badger-s3/shard-2", Result: report.Passed, Tests: []report.Test{
			testResult("s2.t", report.Passed, "", ""),
		}},
		{Name: "cthon04/badger/1", Result: report.NotRun},
		{Name: "lint-repo", Result: report.Passed, Tests: []report.Test{
			testResult("lint", report.Passed, "", ""),
		}},
	}}
	got := Score([]report.Run{run}, nil)
	if got.Compared {
		t.Error("no previous run, but the report says compared")
	}
	line := func(name string) Line {
		for _, l := range got.Lines {
			if l.Name == name {
				return l
			}
		}
		t.Fatalf("no line %q in %+v", name, got.Lines)
		return Line{}
	}
	if l := line("pjdfstest/badger/3"); l.Tests != (Tally{Passed: 3, Failed: 2, Other: 2, Skipped: 1}) {
		t.Errorf("pjdfstest: %+v, want 3 passed, 2 failed, 1 skipped, 2 other", l.Tests)
	}
	if l := line("NFS conformance"); l.Tests != (Tally{Passed: 5, Failed: 2, Other: 2, Skipped: 1}) {
		t.Errorf("NFS: %+v, want the two suites' counts, without knfsd", l.Tests)
	}
	if l := line("SMB conformance"); l.Tests != (Tally{Passed: 4}) {
		t.Errorf("SMB: %+v, want 4 passed", l.Tests)
	}
	if l := line("cthon04/badger/1"); l.Tests.Total() != 0 || l.Result != report.NotRun {
		t.Errorf("not run: %+v, want no figure and its result", l)
	}
	for _, l := range got.Lines {
		if strings.HasPrefix(l.Name, "pynfs/knfsd") || strings.HasPrefix(l.Name, "pynfs/kerberos") {
			t.Errorf("excluded option scored: %+v", l)
		}
	}
	if l := line("pynfs/minor-2/badger/2"); l.Tests.Total() == 0 {
		t.Errorf("minor-2 option not scored: %+v", l)
	}
	if l := line("pynfs/2"); l.Tests != (Tally{Passed: 1}) {
		t.Errorf("pynfs/2 suite line: %+v", l)
	}
	if l := line("smbtorture"); l.Tests != (Tally{Passed: 2}) {
		t.Errorf("smbtorture shards: %+v", l)
	}
	if l := line("Conformance"); l.Tests != (Tally{Passed: 9, Failed: 2, Other: 2, Skipped: 1}) {
		t.Errorf("overall: %+v", l.Tests)
	}
	var b bytes.Buffer
	if err := got.Write(&b, "text"); err != nil {
		t.Fatal(err)
	}
	if s := strings.SplitN(b.String(), "breakdown:", 2)[0]; !strings.Contains(s, "NFS conformance: 55.6% (5 / 9; 1 skipped) profiles: badger") || strings.Contains(s, "kerberos") || strings.Contains(s, "minor-2") {
		t.Errorf("headline profiles:\n%s", b.String())
	}
	if _, ok := func() (Line, bool) {
		for _, l := range got.Lines {
			if l.Name == "lint-repo" {
				return l, true
			}
		}
		return Line{}, false
	}(); ok {
		t.Error("a non-conformance suite scored")
	}
}

// pynfs's reboot option runs the same server across a restart of it, so its
// cells count under their minor version's line with their profile: the option
// is neither a profile nor a version.
func TestScoreRebootOption(t *testing.T) {
	run := report.Run{Name: "r", Cells: []report.Cell{
		{Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
			testResult("p.t", report.Passed, "", ""),
		}},
		{Name: "pynfs/reboot/badger/0", Result: report.Passed, Tests: []report.Test{
			testResult("REBT1", report.Passed, "", ""),
		}},
		{Name: "pynfs/reboot/badger/1", Result: report.Failed, Tests: []report.Test{
			testResult("REBT2", report.Failed, "", ""),
		}},
	}}
	got := Score([]report.Run{run}, nil)
	lines := map[string]Tally{}
	for _, l := range got.Lines {
		lines[l.Name] = l.Tests
	}
	if l := lines["pynfs/0"]; l != (Tally{Passed: 2}) {
		t.Errorf("pynfs/0: %+v, want the suite's pass and the reboot option's", l)
	}
	if l := lines["pynfs/1"]; l != (Tally{Failed: 1}) {
		t.Errorf("pynfs/1: %+v, want the reboot option's failure", l)
	}
	if _, ok := lines["pynfs/badger"]; ok {
		t.Errorf("the profile read as a version: %+v", got.Lines)
	}
	var b bytes.Buffer
	if err := got.Write(&b, "text"); err != nil {
		t.Fatal(err)
	}
	if s := strings.SplitN(b.String(), "breakdown:", 2)[0]; !regexp.MustCompile(`(?m)profiles: badger( \(|$)`).MatchString(s) {
		t.Errorf("headline profiles:\n%s", b.String())
	}
}

// The score finds a cell's profile after its option, so it must know every
// option the registry gives a scored suite: one it does not know is read as
// the profile, and the profile as the version.
func TestSuiteOptionsCoverTheRegistry(t *testing.T) {
	r, err := registry.Load("../../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range ConformanceSuites() {
		s := r.Suite(name)
		if s == nil {
			t.Errorf("%s: scored, but not in the registry", name)
			continue
		}
		for _, o := range s.Options {
			if !slices.Contains(suiteOptions[name], o.Name) {
				t.Errorf("%s/%s: an option of a scored suite that suiteOptions does not name", name, o.Name)
			}
		}
	}
}

// A line's trend compares it with the previous run's same line: the points of
// the change, the cells that appeared or went, and no trend without a
// previous run.
func TestScoreTrend(t *testing.T) {
	cell := func(name string, passed, failed int, result string) report.Cell {
		c := report.Cell{Name: name, Result: result}
		for i := 0; i < passed; i++ {
			c.Tests = append(c.Tests, testResult("p", report.Passed, "", ""))
		}
		for i := 0; i < failed; i++ {
			c.Tests = append(c.Tests, testResult("f", report.Failed, "", ""))
		}
		return c
	}
	current := report.Run{Name: "new", Cells: []report.Cell{
		cell("pjdfstest/badger/3", 6, 4, report.Failed),
		cell("pynfs/badger/0", 2, 0, report.Passed),
		cell("nfstest/badger/1", 1, 0, report.Passed),
		{Name: "cthon04/badger/v3", Result: report.NotRun},
	}}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		cell("pjdfstest/badger/3", 5, 5, report.Failed),
		cell("pynfs/badger/1", 1, 1, report.Failed),
		cell("cthon04/badger/v3", 1, 0, report.Passed),
	}}
	got := Score([]report.Run{current}, []report.Run{previous})
	if !got.Compared || got.Previous != "old" {
		t.Fatalf("compared %v, previous %q", got.Compared, got.Previous)
	}
	if got.CellsAdded != 2 || got.CellsRemoved != 2 {
		t.Errorf("cells added %d, removed %d; want 2 and 2", got.CellsAdded, got.CellsRemoved)
	}
	line := func(name string) Line {
		for _, l := range got.Lines {
			if l.Name == name {
				return l
			}
		}
		t.Fatalf("no line %q", name)
		return Line{}
	}
	if l := line("pjdfstest/badger/3"); l.Previous == nil || *l.Previous != (Tally{Passed: 5, Failed: 5}) {
		t.Errorf("pjdfstest previous: %+v", l.Previous)
	}
	if l := line("pynfs/badger/0"); !l.New || l.Previous != nil {
		t.Errorf("pynfs/badger/0: %+v, want new", l)
	}
	if l := line("nfstest/badger/1"); !l.New {
		t.Errorf("nfstest/badger/1: %+v, want new", l)
	}
	if !slices.Contains(got.Gone, "pynfs/badger/1") {
		t.Errorf("gone: %v, want pynfs/badger/1", got.Gone)
	}
	if !slices.Contains(got.Lost, "cthon04/badger/v3") {
		t.Errorf("lost: %v, want cthon04/badger/v3", got.Lost)
	}
	text := func(format string) string {
		var b bytes.Buffer
		if err := got.Write(&b, format); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if s := text("text"); !strings.Contains(s, "+10.0 pp") || !strings.Contains(s, "cells changed: +2 -2") || !strings.Contains(s, "gone: pynfs/badger/1") || !strings.Contains(s, "no longer counted: cthon04/badger/v3") {
		t.Errorf("text trend:\n%s", s)
	}
	if s := text("slack"); !strings.Contains(s, "NFS conformance: 69.2%") {
		t.Errorf("slack headline:\n%s", s)
	}
	var doc Report
	if err := json.Unmarshal([]byte(text("json")), &doc); err != nil {
		t.Fatalf("json: %v", err)
	}
	if !doc.Compared || len(doc.Lines) == 0 {
		t.Errorf("json: %+v", doc)
	}
}

func flakyPass() report.Test {
	t := testResult("flaky.t", report.Passed, "", "")
	t.Flaky, t.Retries = true, 1
	return t
}

// A planned cell no run wrote is listed as not run, so a job that died before
// uploading doesn't shrink the denominator.
func TestScorePlanned(t *testing.T) {
	got := ScorePlanned([]report.Run{{Name: "r", Cells: []report.Cell{
		{Name: "pjdfstest/badger/3", Result: report.Passed, Tests: []report.Test{testResult("p", report.Passed, "", "")}},
	}}}, nil, []string{"pjdfstest/badger/3", "pynfs/badger/0", "lint-repo"})
	var planned Line
	for _, l := range got.Lines {
		if l.Name == "pynfs/badger/0" {
			planned = l
		}
	}
	if planned.Result != report.NotRun || planned.Tests.Total() != 0 {
		t.Errorf("planned cell: %+v, want not run", planned)
	}
	if l := func() Line {
		for _, l := range got.Lines {
			if l.Name == "Conformance" {
				return l
			}
		}
		return Line{}
	}(); l.Tests != (Tally{Passed: 1}) {
		t.Errorf("planned cell counted: %+v", l.Tests)
	}
}

// A run with no counted conformance test says so instead of printing a
// meaningless 0%.
func TestScoreNothing(t *testing.T) {
	got := Score([]report.Run{{Name: "r", Cells: []report.Cell{{Name: "unit", Result: report.Passed}}}}, nil)
	for _, format := range []string{"text", "md", "slack"} {
		var b bytes.Buffer
		if err := got.Write(&b, format); err != nil || !strings.Contains(strings.ToLower(b.String()), "no conformance") {
			t.Errorf("%s: %q, %v", format, b.String(), err)
		}
	}
	var b bytes.Buffer
	if err := got.Write(&b, "html"); err == nil || !strings.Contains(err.Error(), "not one of") {
		t.Errorf("unknown format: %v", err)
	}
	if comma(1234567) != "1,234,567" || comma(999) != "999" || comma(-1234) != "-1,234" {
		t.Errorf("comma: %q", []string{comma(1234567), comma(999), comma(-1234)})
	}
	if !slices.Equal(ScoreFormats, []string{"text", "md", "slack", "slack-thread", "json"}) {
		t.Errorf("formats: %v", ScoreFormats)
	}
}

// A drop with no change in the counted cells is marked; a drop that comes with
// a cell appearing, disappearing, ceasing to count or planned but not run is
// not, since the set changed too.
func TestScoreDropMarker(t *testing.T) {
	cell := func(name string, passed, failed int) report.Cell {
		c := report.Cell{Name: name, Result: report.Passed}
		for i := 0; i < passed; i++ {
			c.Tests = append(c.Tests, testResult("p", report.Passed, "", ""))
		}
		for i := 0; i < failed; i++ {
			c.Tests = append(c.Tests, testResult("f", report.Failed, "", ""))
		}
		return c
	}
	render := func(current, previous []report.Run) string {
		var b bytes.Buffer
		if err := Score(current, previous).Write(&b, "slack"); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if s := render([]report.Run{{Name: "n", Cells: []report.Cell{cell("pjdfstest/badger/3", 8, 2)}}},
		[]report.Run{{Name: "o", Cells: []report.Cell{cell("pjdfstest/badger/3", 10, 0)}}}); !strings.Contains(s, ":x: NFS conformance") {
		t.Errorf("drop not marked:\n%s", s)
	}
	if s := render([]report.Run{{Name: "n", Cells: []report.Cell{cell("pjdfstest/badger/3", 8, 2), cell("pynfs/badger/0", 1, 0)}}},
		[]report.Run{{Name: "o", Cells: []report.Cell{cell("pjdfstest/badger/3", 10, 0)}}}); strings.Contains(s, ":x:") {
		t.Errorf("drop with a new cell marked:\n%s", s)
	}
	// A dead job is planned but not run: the drop is a cell-set change too.
	dead := ScorePlanned([]report.Run{{Name: "n", Cells: []report.Cell{cell("pynfs/badger/0", 5, 5)}}},
		[]report.Run{{Name: "o", Cells: []report.Cell{cell("pjdfstest/badger/3", 10, 0), cell("pynfs/badger/0", 5, 5)}}},
		[]string{"pjdfstest/badger/3"})
	var b bytes.Buffer
	if err := dead.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), ":x:") {
		t.Errorf("drop with a dead job marked:\n%s", b.String())
	}
}

// A cell that was not counted and is now counted is an addition and a new
// line, so a drop alongside it is not marked; a cell with no test left after a
// setup failure is lost, not silently dropped from the denominator.
func TestScoreLostAndRecovered(t *testing.T) {
	cell := func(name string, passed, failed int, result string) report.Cell {
		c := report.Cell{Name: name, Result: result}
		for i := 0; i < passed; i++ {
			c.Tests = append(c.Tests, testResult("p", report.Passed, "", ""))
		}
		for i := 0; i < failed; i++ {
			c.Tests = append(c.Tests, testResult("f", report.Failed, "", ""))
		}
		return c
	}
	previous := report.Run{Name: "old", Cells: []report.Cell{
		cell("pjdfstest/badger/3", 10, 0, report.Passed),
		{Name: "pynfs/badger/0", Result: report.NotRun},
		cell("cthon04/badger/v3", 1, 0, report.Passed),
	}}
	current := report.Run{Name: "new", Cells: []report.Cell{
		cell("pjdfstest/badger/3", 5, 5, report.Failed),
		cell("pynfs/badger/0", 1, 0, report.Passed),
		{Name: "cthon04/badger/v3", Result: report.Failed},
	}}
	got := Score([]report.Run{current}, []report.Run{previous})
	if got.CellsAdded != 1 || got.CellsRemoved != 1 {
		t.Errorf("cells added %d, removed %d; want 1 and 1", got.CellsAdded, got.CellsRemoved)
	}
	if !slices.Contains(got.Lost, "cthon04/badger/v3") {
		t.Errorf("lost: %v, want the zero-test failure", got.Lost)
	}
	var pynfs Line
	for _, l := range got.Lines {
		if l.Name == "pynfs/badger/0" {
			pynfs = l
		}
	}
	if !pynfs.New || pynfs.Previous != nil {
		t.Errorf("recovered cell: %+v, want new", pynfs)
	}
	var b bytes.Buffer
	if err := got.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), ":x:") {
		t.Errorf("drop with a recovered cell marked:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "no longer counted: cthon04/badger/v3") {
		t.Errorf("lost cell not named:\n%s", b.String())
	}
	if HasConformance([]report.Run{{Name: "u", Cells: []report.Cell{cell("unit", 1, 0, report.Passed)}}}) {
		t.Error("a unit-only run is a conformance baseline")
	}
}

// A cell the harness marks not run because one result was an unexpected skip or
// incomplete still has its other results, so its passes and its Other count.
func TestScoreNotRunWithTests(t *testing.T) {
	got := Score([]report.Run{{Name: "r", Cells: []report.Cell{
		{Name: "nfstest/badger/v3", Result: report.NotRun, Tests: []report.Test{
			testResult("p", report.Passed, "", ""),
			testResult("i", report.Other, "", report.Incomplete),
		}},
	}}}, nil)
	var line Line
	for _, l := range got.Lines {
		if l.Name == "Conformance" {
			line = l
		}
	}
	if line.Tests != (Tally{Passed: 1, Other: 1}) {
		t.Errorf("not-run cell with tests: %+v, want its pass and Other", line.Tests)
	}
	var cell Line
	for _, l := range got.Lines {
		if l.Name == "nfstest/badger/v3" {
			cell = l
		}
	}
	if cell.Tests.Total() != 2 || cell.Result != report.NotRun {
		t.Errorf("cell: %+v", cell)
	}
	var b bytes.Buffer
	if err := got.Write(&b, "text"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "nfstest/badger/v3: 50.0%") || !strings.Contains(b.String(), "(not run)") {
		t.Errorf("not-run result not shown:\n%s", b.String())
	}
}

// A cell of only expected skips contributes its skip count but no percentage
// or trend; its headline says so instead of 0.0%.
func TestScoreZeroTotal(t *testing.T) {
	skip := report.Cell{Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
		testResult("a", report.Skipped, report.Skipped, report.ExpectedSkip),
		testResult("b", report.Skipped, report.Skipped, report.ExpectedSkip),
	}}
	prev := report.Run{Name: "old", Cells: []report.Cell{{Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
		testResult("p", report.Passed, "", ""),
	}}}}
	got := Score([]report.Run{{Name: "new", Cells: []report.Cell{skip}}}, []report.Run{prev})
	var line Line
	for _, l := range got.Lines {
		if l.Name == "Conformance" {
			line = l
		}
	}
	if line.Tests.Total() != 0 || line.Tests.Skipped != 2 || line.Previous != nil {
		t.Errorf("zero-total headline: %+v", line)
	}
	var b bytes.Buffer
	if err := got.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "NFS conformance: — (2 skipped)") || strings.Contains(b.String(), "0.0%") {
		t.Errorf("zero-total text:\n%s", b.String())
	}
}

// A cell change in one protocol does not hide another protocol's drop marker.
func TestScoreChangedPerProtocol(t *testing.T) {
	cell := func(name string, passed, failed int) report.Cell {
		c := report.Cell{Name: name, Result: report.Passed}
		for i := 0; i < passed; i++ {
			c.Tests = append(c.Tests, testResult("p", report.Passed, "", ""))
		}
		for i := 0; i < failed; i++ {
			c.Tests = append(c.Tests, testResult("f", report.Failed, "", ""))
		}
		return c
	}
	got := Score([]report.Run{{Name: "new", Cells: []report.Cell{
		cell("smbtorture/badger-s3/shard-1", 8, 2),
		cell("pynfs/badger/0", 1, 0),
	}}}, []report.Run{{Name: "old", Cells: []report.Cell{
		cell("smbtorture/badger-s3/shard-1", 10, 0),
	}}})
	var b bytes.Buffer
	if err := got.Write(&b, "slack"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), ":x: SMB conformance") {
		t.Errorf("SMB drop hidden by an NFS cell:\n%s", b.String())
	}
}

// A planned cell with no run is not run, not merely no longer counted, and
// counts as a cell-set change.
func TestScorePlannedDead(t *testing.T) {
	prev := report.Run{Name: "old", Cells: []report.Cell{{Name: "pynfs/badger/0", Result: report.Passed, Tests: []report.Test{
		testResult("p", report.Passed, "", ""),
	}}}}
	got := ScorePlanned(nil, []report.Run{prev}, []string{"pynfs/badger/0"})
	if !slices.Contains(got.NotRun, "pynfs/badger/0") || len(got.Gone) != 0 || len(got.Lost) != 0 {
		t.Errorf("not run %v, gone %v, lost %v; want the planned cell not run", got.NotRun, got.Gone, got.Lost)
	}
	if got.CellsRemoved != 1 {
		t.Errorf("cells removed %d, want 1", got.CellsRemoved)
	}
}

// A dead job counts as a cell-set change: no false regression marker, the
// text and md reports list it, and an all-dead protocol keeps its headline.
func TestScorePlannedDeadIsAChange(t *testing.T) {
	cell := func(name string, passed, failed int) report.Cell {
		c := report.Cell{Name: name, Result: report.Passed}
		if failed > 0 {
			c.Result = report.Failed
		}
		for i := 0; i < passed; i++ {
			c.Tests = append(c.Tests, testResult("p", report.Passed, "", ""))
		}
		for i := 0; i < failed; i++ {
			c.Tests = append(c.Tests, testResult("f", report.Failed, "", ""))
		}
		return c
	}
	render := func(r Report, format string) string {
		t.Helper()
		var b bytes.Buffer
		if err := r.Write(&b, format); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	prev := report.Run{Name: "old", Cells: []report.Cell{
		cell("pjdfstest/badger/3", 10, 0),
		cell("pynfs/badger/0", 5, 5),
		cell("wpts/badger-s3/1", 5, 5),
	}}
	now := report.Run{Name: "new", Cells: []report.Cell{
		cell("pynfs/badger/0", 5, 5),
		cell("wpts/badger-s3/1", 5, 5),
	}}
	r := ScorePlanned([]report.Run{now}, []report.Run{prev}, []string{"pjdfstest/badger/3"})
	if r.CellsRemoved != 1 {
		t.Errorf("cells removed %d, want 1", r.CellsRemoved)
	}
	if s := render(r, "slack-thread"); !strings.Contains(s, `"title":"Conformance score:`) || strings.Contains(s, ":x:") {
		t.Errorf("dead job marked or wrong title: %s", s)
	}
	slack := render(r, "slack")
	if strings.Contains(slack, ":x:") || !strings.Contains(slack, "breakdown: 1 changed, 2 unchanged") {
		t.Errorf("dead job slack:\n%s", slack)
	}
	text := render(r, "text")
	if !strings.Contains(text, "cells changed: +0 -1") || !strings.Contains(text, "not run: pjdfstest/badger/3") {
		t.Errorf("dead job text:\n%s", text)
	}
	md := render(r, "md")
	if !strings.Contains(md, "Cells changed: +0 -1.") || !strings.Contains(md, "Not run: pjdfstest/badger/3.") {
		t.Errorf("dead job md:\n%s", md)
	}

	// Every NFS job dies: the NFS headline stays, without a regression mark.
	prev = report.Run{Name: "old", Cells: []report.Cell{
		cell("pjdfstest/badger/3", 10, 0),
		cell("wpts/badger-s3/1", 5, 5),
	}}
	now = report.Run{Name: "new", Cells: []report.Cell{cell("wpts/badger-s3/1", 5, 5)}}
	r = ScorePlanned([]report.Run{now}, []report.Run{prev}, []string{"pjdfstest/badger/3"})
	if title := r.slackTitle(); !strings.Contains(title, "NFS — (no counted test)") || strings.Contains(title, ":x:") {
		t.Errorf("all-NFS-dead title: %q", title)
	}
}

func TestScoreFormatHelpers(t *testing.T) {
	if percentText(Tally{Passed: 2999, Failed: 1}) != "99.9%" || percentText(Tally{Passed: 3, Failed: 0}) != "100%" || pp(-0.01) != "0.0 pp" {
		t.Errorf("formatting: %q %q %q", percentText(Tally{Passed: 2999, Failed: 1}), percentText(Tally{Passed: 3}), pp(-0.01))
	}
	if mdCell("a|b\nc") != `a\|b c` {
		t.Errorf("mdCell: %q", mdCell("a|b\nc"))
	}
}

// An ungraded skip (a suite with no known file, e.g. TRX NotExecuted) is a
// skip, not Other, whatever raw status its tool gave it.
func TestScoreUngradedSkip(t *testing.T) {
	got := Score([]report.Run{{Name: "r", Cells: []report.Cell{
		{Name: "wpts/badger-s3", Result: report.Passed, Tests: []report.Test{
			testResult("p", report.Passed, "", ""),
			testResult("n", report.Skipped, "NotExecuted", report.Ungraded),
		}},
	}}}, nil)
	for _, l := range got.Lines {
		if l.Name == "Conformance" && l.Tests != (Tally{Passed: 1, Skipped: 1}) {
			t.Errorf("ungraded skip: %+v, want 1 passed, 1 skipped", l.Tests)
		}
	}
}
