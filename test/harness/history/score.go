package history

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/cubbit/dittofs/test/harness/report"
)

// ScoreFormats are the formats dt score writes.
var ScoreFormats = []string{"text", "md", "slack", "json"}

// The conformance suites, by protocol, whose cells the score counts.
var protocols = []struct {
	name   string
	suites []string
}{
	{"NFS", []string{"pjdfstest", "pynfs", "cthon04", "nfstest"}},
	{"SMB", []string{"wpts", "smbtorture"}},
}

// suiteOptions are the option names a suite may put before its profile in a
// cell's name. An option that runs another server or changes the security
// environment is excluded from the score; pynfs/minor-2 stays because it runs
// the same server and grades another protocol version.
var suiteOptions = map[string][]string{
	"pynfs":      {"knfsd", "minor-2", "kerberos"},
	"smbtorture": {"kerberos"},
}

// excludedCells are the option cells that are not the protocol's score.
var excludedCells = []string{"pynfs/knfsd", "pynfs/kerberos", "smbtorture/kerberos"}

// The kinds of a score line.
const (
	ConformanceLine = "conformance"
	ProtocolLine    = "protocol"
	SuiteLine       = "suite"
	CellLine        = "cell"
)

// Tally is what the tests of a line did. A skipped test is not in Total: an
// expected skip is not applicable, so counting it would sink a suite for tests
// it never meant to run. Other is a result with no pass or fail, such as an
// unexpected skip or incomplete output, and counts as not passed.
type Tally struct {
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Other   int `json:"other"`
	Skipped int `json:"skipped"`
}

// Total is the tests the score divides by.
func (t Tally) Total() int { return t.Passed + t.Failed + t.Other }

// Percent is the share that passed, 0 when no test counts.
func (t Tally) Percent() float64 {
	if t.Total() == 0 {
		return 0
	}
	return float64(t.Passed) * 100 / float64(t.Total())
}

// Line is one score line: a headline, a suite's figure, or one cell's.
type Line struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Protocol string `json:"protocol,omitempty"`
	Result   string `json:"result,omitempty"` // the cell's result; empty for an aggregate
	Tests    Tally  `json:"tests"`
	// Previous is the same line in the previous run, nil when the line had no
	// counted tests there or there was no previous run.
	Previous *Tally `json:"previous,omitempty"`
	New      bool   `json:"new,omitempty"` // the line isn't in the previous run
}

// A Report is a run's conformance score: the overall headline, one per
// protocol, one per suite and version, then one per cell, and how they compare
// with a previous run.
type Report struct {
	Compared     bool     `json:"compared"`
	Previous     string   `json:"previous,omitempty"`
	CellsAdded   int      `json:"cells_added,omitempty"`
	CellsRemoved int      `json:"cells_removed,omitempty"`
	Gone         []string `json:"gone,omitempty"` // counted cells that disappeared
	Lost         []string `json:"lost,omitempty"` // cells present but no longer counted
	Lines        []Line   `json:"lines"`
}

// Score computes the conformance score of current, and its trend from
// previous. A cell that appears in more than one run takes the last one's
// result. nil previous means there is nothing to compare with.
func Score(current, previous []report.Run) Report {
	return ScorePlanned(current, previous, nil)
}

// HasConformance is whether runs hold a conformance cell with a counted
// test, so a previous run that wrote only other suites is no trend baseline.
func HasConformance(runs []report.Run) bool {
	_, counted, _ := buildLines(merge(runs, nil))
	return len(counted) > 0
}

// ScorePlanned is Score, with the cells a run planned. A conformance cell that
// none of current's runs wrote is listed as not run, so a job that died before
// uploading doesn't shrink the denominator silently.
func ScorePlanned(current, previous []report.Run, planned []string) Report {
	cells := merge(current, planned)
	lines, counted, all := buildLines(cells)
	r := Report{Compared: previous != nil, Lines: lines}
	if previous == nil {
		return r
	}
	if len(previous) > 0 {
		r.Previous = previous[len(previous)-1].Name
	}
	prevCells := merge(previous, nil)
	prevLines, prevCounted, _ := buildLines(prevCells)
	prev := make(map[string]Line, len(prevLines))
	for _, l := range prevLines {
		prev[l.Name] = l
	}
	for i, l := range r.Lines {
		p, ok := prev[l.Name]
		switch {
		case ok && p.Tests.Total() > 0:
			t := p.Tests
			r.Lines[i].Previous = &t
		case l.Kind == CellLine && l.Tests.Total() > 0 && !prevCounted[l.Name]:
			r.Lines[i].New = true
		case !ok:
			r.Lines[i].New = true
		}
	}
	for name := range counted {
		if !prevCounted[name] {
			r.CellsAdded++
		}
	}
	for name := range prevCounted {
		if counted[name] {
			continue
		}
		if all[name] {
			r.Lost = append(r.Lost, name)
		} else {
			r.Gone = append(r.Gone, name)
		}
	}
	r.CellsRemoved = len(r.Gone) + len(r.Lost)
	slices.Sort(r.Gone)
	slices.Sort(r.Lost)
	return r
}

// merge is the cells of runs, a later run's cell replacing an earlier one of
// the same name, then any planned cell no run wrote as not run.
func merge(runs []report.Run, planned []string) []report.Cell {
	at := map[string]int{}
	var cells []report.Cell
	for _, r := range runs {
		for _, c := range r.Cells {
			if i, ok := at[c.Name]; ok {
				cells[i] = c
				continue
			}
			at[c.Name] = len(cells)
			cells = append(cells, c)
		}
	}
	for _, name := range planned {
		if _, ok := at[name]; !ok {
			at[name] = len(cells)
			cells = append(cells, report.Cell{Name: name, Result: report.NotRun, Note: "no run"})
		}
	}
	slices.SortFunc(cells, func(a, b report.Cell) int { return strings.Compare(a.Name, b.Name) })
	return cells
}

// buildLines is the aggregate lines over the counted cells then a line for
// each conformance cell. It returns the counted and the seen cell names.
func buildLines(cells []report.Cell) ([]Line, map[string]bool, map[string]bool) {
	counted := map[string]bool{}
	seen := map[string]bool{}
	overall := Tally{}
	byProtocol := map[string]Tally{}
	byGroup := map[string]Tally{}
	groupProtocol := map[string]string{}
	var cellLines []Line
	for _, c := range cells {
		suite, option, _, version := cellParts(c.Name)
		if !conformanceSuite(suite) || slices.Contains(excludedCells, strings.Join([]string{suite, option}, "/")) {
			continue
		}
		seen[c.Name] = true
		l := Line{Name: c.Name, Kind: CellLine, Protocol: protocolOf(suite), Result: c.Result}
		if len(c.Tests) > 0 {
			l.Tests = tally(c)
			if l.Tests.Total() == 0 {
				cellLines = append(cellLines, l)
				continue
			}
			counted[c.Name] = true
			add(&overall, l.Tests)
			p := byProtocol[l.Protocol]
			add(&p, l.Tests)
			byProtocol[l.Protocol] = p
			group := suite
			if version != "" {
				group += "/" + version
			}
			g := byGroup[group]
			add(&g, l.Tests)
			byGroup[group] = g
			groupProtocol[group] = l.Protocol
		}
		cellLines = append(cellLines, l)
	}
	var lines []Line
	if overall.Total() > 0 {
		lines = append(lines, Line{Name: "Conformance", Kind: ConformanceLine, Tests: overall})
	}
	for _, p := range protocols {
		if t, ok := byProtocol[p.name]; ok {
			lines = append(lines, Line{Name: p.name + " conformance", Kind: ProtocolLine, Protocol: p.name, Tests: t})
		}
	}
	for _, group := range slices.Sorted(maps.Keys(byGroup)) {
		lines = append(lines, Line{Name: group, Kind: SuiteLine, Protocol: groupProtocol[group], Tests: byGroup[group]})
	}
	return append(lines, cellLines...), counted, seen
}

func add(to *Tally, from Tally) {
	to.Passed += from.Passed
	to.Failed += from.Failed
	to.Other += from.Other
	to.Skipped += from.Skipped
}

// cellParts splits a conformance cell's name, suite[/option]/profile[/version].
// A profile is what follows the suite or its option; a shard suffix is not a
// version.
func cellParts(name string) (suite, option, profile, version string) {
	parts := strings.Split(name, "/")
	suite = parts[0]
	i := 1
	if i < len(parts) && slices.Contains(suiteOptions[suite], parts[i]) {
		option = parts[i]
		i++
	}
	if i < len(parts) {
		profile = parts[i]
		i++
	}
	if i < len(parts) && !strings.HasPrefix(parts[i], "shard-") {
		version = parts[i]
	}
	return suite, option, profile, version
}

func conformanceSuite(suite string) bool {
	for _, p := range protocols {
		if slices.Contains(p.suites, suite) {
			return true
		}
	}
	return false
}

func protocolOf(suite string) string {
	for _, p := range protocols {
		if slices.Contains(p.suites, suite) {
			return p.name
		}
	}
	return ""
}

// tally counts a counted cell's tests. A known failure is a failure: the
// known list excuses it for the verdict, not for the score. An expected skip
// is a skip even when its tool reported a failure; an unexpected skip or
// incomplete result is not passed, so it counts in Other.
func tally(c report.Cell) Tally {
	var t Tally
	for _, x := range c.Tests {
		switch scoreOutcome(x) {
		case report.Passed:
			t.Passed++
		case report.Failed:
			t.Failed++
		case report.Skipped:
			t.Skipped++
		default:
			t.Other++
		}
	}
	return t
}

func scoreOutcome(t report.Test) string {
	switch t.Grade {
	case report.ExpectedSkip:
		return report.Skipped
	case report.UnexpectedSkip, report.Incomplete:
		return report.Other
	}
	return Outcome(t)
}

// profiles returns the distinct profiles of the counted cells under a line,
// sorted. A protocol or headline line only sees its own protocol's cells.
func (r Report) profiles(protocol string) []string {
	seen := map[string]bool{}
	for _, l := range r.Lines {
		if l.Kind != CellLine || l.Tests.Total() == 0 {
			continue
		}
		if protocol != "" && l.Protocol != protocol {
			continue
		}
		_, _, profile, _ := cellParts(l.Name)
		if profile != "" {
			seen[profile] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// Write writes the report in one of ScoreFormats.
func (r Report) Write(w io.Writer, format string) error {
	switch format {
	case "text":
		_, err := io.WriteString(w, r.text(false))
		return err
	case "slack":
		_, err := io.WriteString(w, escapeSlack(r.text(true)))
		return err
	case "md":
		_, err := io.WriteString(w, r.markdown())
		return err
	case "json":
		data, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			return err
		}
		_, err = w.Write(append(data, '\n'))
		return err
	}
	return fmt.Errorf("format %q is not one of %s", format, strings.Join(ScoreFormats, ", "))
}

func (r Report) text(slack bool) string {
	changed := r.CellsAdded > 0 || len(r.Gone) > 0 || len(r.Lost) > 0
	if len(r.Lines) == 0 && !changed {
		return "no conformance cell ran\n"
	}
	var b strings.Builder
	for _, l := range r.Lines {
		if l.Kind != ConformanceLine && l.Kind != ProtocolLine {
			continue
		}
		if slack && !changed && l.Previous != nil && l.Tests.Percent() < l.Previous.Percent() {
			b.WriteString(":x: ")
		}
		b.WriteString(r.line(l))
		b.WriteByte('\n')
	}
	if r.Compared && r.Previous != "" {
		b.WriteString("compared with " + r.Previous + "\n")
	}
	b.WriteString("breakdown:\n")
	for _, l := range r.Lines {
		if l.Kind != SuiteLine {
			continue
		}
		b.WriteString(r.line(l))
		b.WriteByte('\n')
	}
	b.WriteString("cells:\n")
	for _, l := range r.Lines {
		if l.Kind != CellLine {
			continue
		}
		b.WriteString(r.line(l))
		b.WriteByte('\n')
	}
	if changed {
		_, _ = fmt.Fprintf(&b, "cells changed: +%d -%d\n", r.CellsAdded, r.CellsRemoved)
	}
	if len(r.Gone) > 0 {
		b.WriteString("gone: " + strings.Join(r.Gone, ", ") + "\n")
	}
	if len(r.Lost) > 0 {
		b.WriteString("no longer counted: " + strings.Join(r.Lost, ", ") + "\n")
	}
	if !r.Compared {
		b.WriteString("no previous run\n")
	}
	return b.String()
}

func (r Report) line(l Line) string {
	if l.Kind == CellLine && l.Result != "" && l.Tests.Total() == 0 {
		if l.Tests.Skipped > 0 {
			return fmt.Sprintf("%s: %s (%d skipped)", l.Name, l.Result, l.Tests.Skipped)
		}
		return fmt.Sprintf("%s: %s", l.Name, l.Result)
	}
	s := fmt.Sprintf("%s: %.1f%% (%s / %s; %s skipped)", l.Name, l.Tests.Percent(),
		comma(l.Tests.Passed), comma(l.Tests.Total()), comma(l.Tests.Skipped))
	if l.Kind == ConformanceLine || l.Kind == ProtocolLine {
		if p := r.profiles(l.Protocol); len(p) > 0 {
			s += " profiles: " + strings.Join(p, ", ")
		}
	}
	if l.Kind == CellLine && l.Result != "" && l.Result != report.Passed && l.Result != report.Failed {
		s += " (" + l.Result + ")"
	}
	switch {
	case l.New:
		s += " (new)"
	case l.Previous != nil:
		dt, dp := l.Tests.Total()-l.Previous.Total(), l.Tests.Passed-l.Previous.Passed
		if dt == 0 && dp == 0 {
			s += " (no change)"
		} else {
			s += fmt.Sprintf(" (%+.1f pp, %+d passed, %+d total)", l.Tests.Percent()-l.Previous.Percent(), dp, dt)
		}
	}
	return s
}

func (r Report) markdown() string {
	if len(r.Lines) == 0 && r.CellsAdded == 0 && len(r.Gone) == 0 && len(r.Lost) == 0 {
		return "No conformance cell ran.\n"
	}
	var b strings.Builder
	b.WriteString("| Line | Kind | Score | Passed | Total | Skipped | Trend |\n|---|---|---|---|---|---|---|\n")
	for _, l := range r.Lines {
		if l.Kind == CellLine && l.Result != "" && l.Tests.Total() == 0 {
			_, _ = fmt.Fprintf(&b, "| %s | %s | %s | — | — | — | — |\n", l.Name, l.Kind, l.Result)
			continue
		}
		trend := "—"
		switch {
		case l.New:
			trend = "new"
		case l.Previous != nil:
			if l.Tests.Total()-l.Previous.Total() == 0 && l.Tests.Passed-l.Previous.Passed == 0 {
				trend = "no change"
			} else {
				trend = fmt.Sprintf("%+.1f pp (%+d passed, %+d total)", l.Tests.Percent()-l.Previous.Percent(),
					l.Tests.Passed-l.Previous.Passed, l.Tests.Total()-l.Previous.Total())
			}
		}
		name := l.Name
		if l.Kind == ConformanceLine || l.Kind == ProtocolLine {
			if p := r.profiles(l.Protocol); len(p) > 0 {
				name += " (profiles: " + strings.Join(p, ", ") + ")"
			}
		}
		if l.Kind == CellLine && l.Result != "" && l.Result != report.Passed && l.Result != report.Failed {
			name += " (" + l.Result + ")"
		}
		_, _ = fmt.Fprintf(&b, "| %s | %s | %.1f%% | %d | %d | %d | %s |\n", name, l.Kind, l.Tests.Percent(), l.Tests.Passed, l.Tests.Total(), l.Tests.Skipped, trend)
	}
	if r.Compared && (r.CellsAdded > 0 || len(r.Gone) > 0 || len(r.Lost) > 0) {
		_, _ = fmt.Fprintf(&b, "\nCells changed: +%d -%d.\n", r.CellsAdded, r.CellsRemoved)
	}
	if len(r.Gone) > 0 {
		b.WriteString("\nGone: " + strings.Join(r.Gone, ", ") + ".\n")
	}
	if len(r.Lost) > 0 {
		b.WriteString("\nNo longer counted: " + strings.Join(r.Lost, ", ") + ".\n")
	}
	if r.Compared && r.Previous != "" {
		b.WriteString("\nCompared with " + r.Previous + ".\n")
	}
	if !r.Compared {
		b.WriteString("\nNo previous run.\n")
	}
	return b.String()
}

// escapeSlack escapes what Slack markup reads.
func escapeSlack(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// comma writes n with thousands separators, as the post's example does.
func comma(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + comma(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
