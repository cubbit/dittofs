package history

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/cubbit/dittofs/test/harness/report"
)

// ScoreFormats are the formats dt score writes.
var ScoreFormats = []string{"text", "md", "slack", "slack-thread", "json"}

// The conformance suites, by protocol, whose cells the score counts.
var protocols = []struct {
	name   string
	suites []string
}{
	{"NFS", []string{"pjdfstest", "pynfs", "cthon04", "nfstest"}},
	{"SMB", []string{"wpts", "smbtorture"}},
}

// suiteOptions are the option names a suite may put before its profile in a
// cell's name: every option the registry gives a scored suite, or the option
// is read as its cells' profile, and the profile as the version. An option
// that runs another server or changes the security environment is excluded
// from the score; pynfs/minor-2 and pynfs/reboot stay because they run the
// same server, minor-2 grading another protocol version and reboot the same
// versions across its restart.
var suiteOptions = map[string][]string{
	"pynfs":      {"knfsd", "minor-2", "kerberos", "reboot"},
	"smbtorture": {"kerberos"},
}

// excludedCells are the option cells that are not the protocol's score.
// decision: this list is deliberately narrower than the registry's options,
// because an option that runs another server or changes the security
// environment is not comparable with the suite's own cells. A new option needs
// a look here before it is scored.
var excludedCells = []string{"pynfs/knfsd", "pynfs/kerberos", "smbtorture/kerberos"}

// ConformanceSuites is every suite whose cells the score counts.
func ConformanceSuites() []string {
	var out []string
	for _, p := range protocols {
		out = append(out, p.suites...)
	}
	return out
}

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
	Added        []string `json:"added,omitempty"`   // counted cells that weren't before
	Gone         []string `json:"gone,omitempty"`    // counted cells that disappeared
	Lost         []string `json:"lost,omitempty"`    // cells present but no longer counted
	NotRun       []string `json:"not_run,omitempty"` // planned cells no run wrote
	Checks       []Check  `json:"checks,omitempty"`  // nightly non-conformance checks
	Lines        []Line   `json:"lines"`
	// Link is the URL of the full report the Slack formats end with. It is not
	// part of the JSON score.
	Link string `json:"-"`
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
	cells, _ := merge(runs, nil)
	_, counted, _ := buildLines(cells, nil)
	return len(counted) > 0
}

// ScorePlanned is Score, with the cells a run planned. A conformance cell that
// none of current's runs wrote is listed as not run, so a job that died before
// uploading doesn't shrink the denominator silently.
func ScorePlanned(current, previous []report.Run, planned []string) Report {
	cells, synthetic := merge(current, planned)
	lines, counted, all := buildLines(cells, synthetic)
	r := Report{Compared: previous != nil, Lines: lines, Checks: checksFromCells(cells)}
	if previous == nil {
		return r
	}
	if len(previous) > 0 {
		r.Previous = previous[len(previous)-1].Name
	}
	prevCells, _ := merge(previous, nil)
	prevLines, prevCounted, _ := buildLines(prevCells, nil)
	prev := make(map[string]Line, len(prevLines))
	for _, l := range prevLines {
		prev[l.Name] = l
	}
	for i, l := range r.Lines {
		p, ok := prev[l.Name]
		switch {
		case ok && p.Tests.Total() > 0 && l.Tests.Total() > 0:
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
			r.Added = append(r.Added, name)
		}
	}
	for name := range prevCounted {
		if counted[name] {
			continue
		}
		switch {
		case synthetic[name]:
			r.NotRun = append(r.NotRun, name)
		case all[name]:
			r.Lost = append(r.Lost, name)
		default:
			r.Gone = append(r.Gone, name)
		}
	}
	r.CellsRemoved = len(r.Gone) + len(r.Lost) + len(r.NotRun)
	slices.Sort(r.Added)
	slices.Sort(r.Gone)
	slices.Sort(r.Lost)
	slices.Sort(r.NotRun)
	return r
}

// merge is the cells of runs, a later run's cell replacing an earlier one of
// the same name, then any planned cell no run wrote as not run.
func merge(runs []report.Run, planned []string) ([]report.Cell, map[string]bool) {
	at := map[string]int{}
	synthetic := map[string]bool{}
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
			synthetic[name] = true
			cells = append(cells, report.Cell{Name: name, Result: report.NotRun, Note: "no run"})
		}
	}
	slices.SortFunc(cells, func(a, b report.Cell) int { return strings.Compare(a.Name, b.Name) })
	return cells, synthetic
}

// buildLines is the aggregate lines over the counted cells then a line for
// each conformance cell. A cell with tests, or a planned cell no run wrote
// (synthetic), gives its protocol and suite a headline even with no count. It
// returns the counted and the seen cell names.
func buildLines(cells []report.Cell, synthetic map[string]bool) ([]Line, map[string]bool, map[string]bool) {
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
		group := suite
		if version != "" {
			group += "/" + version
		}
		p := byProtocol[l.Protocol]
		g := byGroup[group]
		groupProtocol[group] = l.Protocol
		if len(c.Tests) > 0 {
			l.Tests = tally(c)
			if l.Tests.Total() == 0 {
				// A cell of only expected skips contributes its skip count,
				// but no denominator.
				overall.Skipped += l.Tests.Skipped
				p.Skipped += l.Tests.Skipped
				g.Skipped += l.Tests.Skipped
				byProtocol[l.Protocol] = p
				byGroup[group] = g
				cellLines = append(cellLines, l)
				continue
			}
			counted[c.Name] = true
			add(&overall, l.Tests)
			add(&p, l.Tests)
			add(&g, l.Tests)
			byProtocol[l.Protocol] = p
			byGroup[group] = g
		} else if synthetic[c.Name] {
			byProtocol[l.Protocol] = p
			byGroup[group] = g
		}
		cellLines = append(cellLines, l)
	}
	var lines []Line
	if overall.Total() > 0 || overall.Skipped > 0 {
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
	case report.ExpectedSkip, report.Ungraded:
		return report.Skipped
	case report.UnexpectedSkip, report.Incomplete:
		return report.Other
	}
	if t.Status == report.Skipped && t.Grade == "" {
		return report.Skipped
	}
	raw := t.RawStatus
	if raw == "" {
		raw = t.Status
	}
	switch raw {
	case report.Passed, report.Failed, report.Other, report.Skipped:
		return Outcome(t)
	}
	return report.Other
}

// percentText prints the share, never rounding a shortfall up to 100%.
func percentText(t Tally) string {
	if t.Total() > 0 && t.Passed == t.Total() {
		return "100%"
	}
	if t.Total() > 0 && t.Percent() >= 99.95 {
		return "99.9%"
	}
	return fmt.Sprintf("%.1f%%", t.Percent())
}

// pp prints a percentage-point change, never as -0.0.
func pp(d float64) string {
	if d > -0.05 && d < 0.05 {
		return "0.0 pp"
	}
	return fmt.Sprintf("%+.1f pp", d)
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
		_, err := io.WriteString(w, r.text())
		return err
	case "slack":
		text := escapeSlack(r.slackText())
		_, err := io.WriteString(w, fitSlack(text, r.slackLinkLine(), slackLimit))
		return err
	case "slack-thread":
		data, err := json.Marshal(r.thread())
		if err != nil {
			return err
		}
		_, err = w.Write(append(data, '\n'))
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

func (r Report) text() string {
	changed := r.cellSetChanged()
	if len(r.Lines) == 0 && !changed {
		if len(r.Checks) == 0 {
			return "no conformance cell ran\n"
		}
		var b strings.Builder
		b.WriteString("no conformance cell ran\n")
		b.WriteString(r.checksSection() + "\n")
		if !r.Compared {
			b.WriteString("no previous run\n")
		}
		return b.String()
	}
	var b strings.Builder
	headline := false
	for _, l := range r.Lines {
		if l.Kind != ConformanceLine && l.Kind != ProtocolLine {
			continue
		}
		headline = true
		b.WriteString(r.lineWith(l))
		b.WriteByte('\n')
	}
	if !headline {
		b.WriteString("no conformance test counted\n")
	}
	if s := r.checksSection(); s != "" {
		b.WriteString(s + "\n")
	}
	if r.Compared && r.Previous != "" {
		b.WriteString("compared with " + r.Previous + "\n")
	}
	b.WriteString("breakdown:\n")
	for _, l := range r.Lines {
		if l.Kind != SuiteLine {
			continue
		}
		b.WriteString(r.lineWith(l))
		b.WriteByte('\n')
	}
	b.WriteString("cells:\n")
	for _, l := range r.Lines {
		if l.Kind != CellLine {
			continue
		}
		b.WriteString(r.lineWith(l))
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
	if len(r.NotRun) > 0 {
		b.WriteString("not run: " + strings.Join(r.NotRun, ", ") + "\n")
	}
	if !r.Compared {
		b.WriteString("no previous run\n")
	}
	return b.String()
}

// lineWith renders a line.
func (r Report) lineWith(l Line) string {
	if l.Tests.Total() == 0 {
		if l.Kind == CellLine && l.Result != "" {
			if l.Tests.Skipped > 0 {
				return fmt.Sprintf("%s: %s (%d skipped)", l.Name, l.Result, l.Tests.Skipped)
			}
			return fmt.Sprintf("%s: %s", l.Name, l.Result)
		}
		if l.Tests.Skipped > 0 {
			return fmt.Sprintf("%s: — (%d skipped)", l.Name, l.Tests.Skipped)
		}
		return l.Name + ": —"
	}
	s := fmt.Sprintf("%s: %s (%s / %s; %s skipped)", l.Name, percentText(l.Tests),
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
			s += fmt.Sprintf(" (%s, %+d passed, %+d total)", pp(l.Tests.Percent()-l.Previous.Percent()), dp, dt)
		}
	}
	return s
}

// slackPercent is a tally's share, or — when it has no counted test.
func slackPercent(t Tally) string {
	if t.Total() == 0 {
		return "—"
	}
	return percentText(t)
}

// unchanged is whether a line's counted tests are the same as before.
func (l Line) unchanged() bool {
	return l.Previous != nil && l.Tests.Passed == l.Previous.Passed && l.Tests.Total() == l.Previous.Total()
}

// notable is whether a cell line must always be shown: one that didn't run, a
// failed cell with no counted test, or whose result is neither a pass nor a
// failure.
func (l Line) notable() bool {
	if l.Kind != CellLine {
		return false
	}
	if l.Tests.Total() == 0 {
		return l.Result != "" && l.Result != report.Passed
	}
	return l.Result != "" && l.Result != report.Passed && l.Result != report.Failed
}

// groupName is the suite and version a cell belongs to, as buildLines groups it.
func groupName(name string) string {
	suite, _, _, version := cellParts(name)
	if version != "" {
		return suite + "/" + version
	}
	return suite
}

func (r Report) headlineLines() []Line {
	var out []Line
	for _, l := range r.Lines {
		if l.Kind == ConformanceLine || l.Kind == ProtocolLine {
			out = append(out, l)
		}
	}
	return out
}

// summaryLines is the headline to print: the overall line alone when every
// protocol has the same figure, otherwise the overall line and one per protocol.
func (r Report) summaryLines() []Line {
	all := r.headlineLines()
	if len(all) == 0 {
		return nil
	}
	var overall *Line
	var protos []Line
	for i := range all {
		if all[i].Kind == ConformanceLine {
			overall = &all[i]
			continue
		}
		protos = append(protos, all[i])
	}
	if overall == nil {
		return protos
	}
	if len(protos) == 0 {
		return []Line{*overall}
	}
	if len(protos) == 1 {
		return []Line{protos[0]}
	}
	same := true
	for _, p := range protos {
		// Folding never hides a protocol's own drop marker.
		if !sameLine(*overall, p) || r.regressed(p) != r.regressed(*overall) {
			same = false
			break
		}
	}
	if same {
		return []Line{*overall}
	}
	return append([]Line{*overall}, protos...)
}

func sameLine(a, b Line) bool {
	if a.Tests.Percent() != b.Tests.Percent() || (a.Tests.Total() == 0) != (b.Tests.Total() == 0) {
		return false
	}
	switch {
	case a.Previous == nil && b.Previous == nil:
		return true
	case a.Previous == nil || b.Previous == nil:
		return false
	default:
		return a.Previous.Percent() == b.Previous.Percent() &&
			(a.Previous.Total() == 0) == (b.Previous.Total() == 0)
	}
}

// trend is a line's change since the previous run, in the Slack format.
func (r Report) trend(l Line) string {
	switch {
	case !r.Compared:
		return "first run"
	case l.Tests.Total() == 0:
		return "no counted test"
	case l.New:
		return "first run"
	case l.Previous == nil:
		return "none counted before"
	case l.unchanged():
		return "no change"
	}
	return pp(l.Tests.Percent() - l.Previous.Percent())
}

// slackHeadline labels a headline for a table or the title.
func slackHeadline(l Line) string {
	if l.Kind == ConformanceLine {
		return "Overall"
	}
	return strings.TrimSuffix(l.Name, " conformance")
}

// slackTitle is the parent message's one-line recap.
func (r Report) slackTitle() string {
	if len(r.Lines) == 0 && !r.cellSetChanged() {
		return escapeSlack("Conformance score: no conformance cell ran" + r.checkTitleSuffix())
	}
	hs := r.headlineLines()
	if len(hs) == 0 {
		return escapeSlack("Conformance score: no conformance test counted" + r.checkTitleSuffix())
	}
	var parts []string
	regressed := false
	for _, l := range hs {
		if r.regressed(l) {
			regressed = true
		}
		if l.Kind == ConformanceLine {
			parts = append(parts, slackPercent(l.Tests)+" overall ("+r.trend(l)+")")
			continue
		}
		parts = append(parts, slackHeadline(l)+" "+slackPercent(l.Tests)+" ("+r.trend(l)+")")
	}
	title := "Conformance score: " + strings.Join(parts, " · ")
	if regressed {
		title = ":x: " + title
	}
	title += r.checkTitleSuffix()
	return escapeSlack(title)
}

// regressed is today's drop marker: a headline fell without its cell set
// changing.
func (r Report) regressed(l Line) bool {
	return !r.changedFor(l.Protocol) && l.Previous != nil && l.Tests.Percent() < l.Previous.Percent()
}

func (r Report) suiteLines() []Line {
	var out []Line
	for _, l := range r.Lines {
		if l.Kind == SuiteLine {
			out = append(out, l)
		}
	}
	return out
}

// cellLines is the cell lines still counted, without the cells lost.
func (r Report) cellLines() []Line {
	lost := map[string]bool{}
	for _, name := range r.Lost {
		lost[name] = true
	}
	var out []Line
	for _, l := range r.Lines {
		if l.Kind == CellLine && !lost[l.Name] {
			out = append(out, l)
		}
	}
	return out
}

// suiteChanged is whether any line under a suite changed: the suite's own
// figure, or a cell whose change cancels another's so the suite's total stays.
func (r Report) suiteChanged(l Line) bool {
	if l.New || (l.Previous != nil && !l.unchanged()) {
		return true
	}
	for _, names := range [][]string{r.Added, r.Gone, r.Lost, r.NotRun} {
		for _, name := range names {
			if groupName(name) == l.Name {
				return true
			}
		}
	}
	for _, c := range r.cellLines() {
		if groupName(c.Name) == l.Name && r.cellChanged(c) {
			return true
		}
	}
	return false
}

func (r Report) cellChanged(l Line) bool {
	if l.Tests.Total() == 0 {
		return false
	}
	if l.Result != "" && l.Result != report.Passed && l.Result != report.Failed {
		return false
	}
	return l.New || (l.Previous != nil && !l.unchanged())
}

// changedCellLines are the cells a changed night names, grouped by suite.
func (r Report) changedCellLines() []Line {
	var out []Line
	for _, l := range r.cellLines() {
		if r.cellChanged(l) {
			out = append(out, l)
		}
	}
	slices.SortStableFunc(out, func(a, b Line) int {
		if g := strings.Compare(groupName(a.Name), groupName(b.Name)); g != 0 {
			return g
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// notableLines are the cells that must always be shown, even unchanged.
func (r Report) notableLines() []Line {
	gone := map[string]bool{}
	for _, name := range r.Gone {
		gone[name] = true
	}
	var out []Line
	for _, l := range r.cellLines() {
		if l.notable() && !gone[l.Name] {
			out = append(out, l)
		}
	}
	return out
}

func (r Report) cellsSummary() string {
	cells := r.cellLines()
	counted, added, moved, unchanged := 0, 0, 0, 0
	for _, l := range cells {
		if l.Tests.Total() == 0 {
			continue
		}
		counted++
		switch {
		case l.New || l.Previous == nil:
			added++
		case l.unchanged():
			unchanged++
		default:
			moved++
		}
	}
	if !r.Compared {
		return fmt.Sprintf("cells: %d counted, figures in the full report", counted)
	}
	return fmt.Sprintf("cells: %d new, %d moved, %d unchanged", added, moved, unchanged)
}

func (r Report) breakdownSummary() string {
	suites := r.suiteLines()
	if len(suites) == 0 {
		return ""
	}
	if !r.Compared {
		return fmt.Sprintf("breakdown: %d suites", len(suites))
	}
	changed := 0
	for _, l := range suites {
		if r.suiteChanged(l) {
			changed++
		}
	}
	return fmt.Sprintf("breakdown: %d changed, %d unchanged", changed, len(suites)-changed)
}

// slackText is the compact message: the headline, the changed suites and cells,
// a count of the rest and the link. It leaves the link line to fitSlack.
func (r Report) slackText() string {
	changed := r.cellSetChanged()
	if len(r.Lines) == 0 && !changed {
		if len(r.Checks) == 0 {
			return "no conformance cell ran"
		}
		var b strings.Builder
		b.WriteString("no conformance cell ran\n")
		b.WriteString(r.checksSection() + "\n")
		if !r.Compared {
			b.WriteString("no previous run\n")
		}
		return b.String()
	}
	var b strings.Builder
	hs := r.summaryLines()
	if len(hs) == 0 {
		b.WriteString("no conformance test counted\n")
	}
	for _, l := range hs {
		if r.regressed(l) {
			b.WriteString(":x: ")
		}
		b.WriteString(r.lineWith(l))
		b.WriteByte('\n')
	}
	if s := r.checksSection(); s != "" {
		b.WriteString(s + "\n")
	}
	if r.Compared && r.Previous != "" {
		b.WriteString("compared with " + r.Previous + "\n")
	}
	if s := r.breakdownSummary(); s != "" {
		b.WriteString(s + "\n")
	}
	for _, s := range r.suiteLines() {
		if r.Compared && !r.suiteChanged(s) {
			continue
		}
		b.WriteString(r.lineWith(s))
		b.WriteByte('\n')
		for _, c := range r.cellLines() {
			if groupName(c.Name) == s.Name && r.cellChanged(c) {
				b.WriteString("    ◦ " + r.lineWith(c) + "\n")
			}
		}
	}
	b.WriteString(r.cellsSummary() + "\n")
	for _, l := range r.notableLines() {
		b.WriteString(r.lineWith(l) + "\n")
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

// slackLinkLine is the Markdown link to the full report, or "" without one.
func (r Report) slackLinkLine() string {
	if r.Link == "" {
		return ""
	}
	url := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(r.Link)
	return "full report: <" + url + "|Actions run summary>"
}

// fitSlack appends the link and, when the message is over Slack's limit, keeps
// whole lines from the top and replaces the rest with a note. The link is never
// cut; it can exceed the limit when the link alone does.
func fitSlack(body, tail string, limit int) string {
	body = strings.TrimRight(body, "\n")
	full := body
	if tail != "" {
		full = body + "\n" + tail
	}
	if len(full)+1 <= limit {
		return full + "\n"
	}
	if tail != "" && limit-len(tail)-slackFitMargin < 1 {
		return tail + "\n"
	}
	lines := strings.Split(body, "\n")
	budget := limit - len(tail) - slackFitMargin
	if budget < 1 {
		budget = 1
	}
	var kept []string
	size := 0
	for _, line := range lines {
		add := len(line) + 1
		if size+add > budget {
			if len(kept) > 0 {
				break
			}
			line = truncateRunes(line, budget-1)
			add = len(line) + 1
		}
		kept = append(kept, line)
		size += add
	}
	dropped := len(lines) - len(kept)
	note := fmt.Sprintf("… %d more lines: dt score --format md", dropped)
	if tail != "" {
		note = fmt.Sprintf("… %d more lines in the full report", dropped)
	}
	out := strings.Join(kept, "\n") + "\n" + note
	if tail != "" {
		out += "\n" + tail
	}
	return out + "\n"
}

// truncateRunes is s cut to at most n bytes, at a rune boundary.
func truncateRunes(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n < 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Slack Block Kit: only what the score's thread uses.
type slackThread struct {
	Title  string       `json:"title"`
	Text   string       `json:"text"`
	Link   string       `json:"link,omitempty"`
	Blocks []slackBlock `json:"blocks"`
}

type slackBlock struct {
	Type           string        `json:"type"`
	Text           *slackText    `json:"text,omitempty"`
	Elements       []slackText   `json:"elements,omitempty"`
	Rows           [][]slackCell `json:"rows,omitempty"`
	ColumnSettings []slackColumn `json:"column_settings,omitempty"`
}

type slackText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type slackCell struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type slackColumn struct {
	Align string `json:"align,omitempty"`
}

func sectionBlock(text string) slackBlock {
	return slackBlock{Type: "section", Text: &slackText{Type: "mrkdwn", Text: text}}
}

func contextBlock(text string) slackBlock {
	return slackBlock{Type: "context", Elements: []slackText{{Type: "mrkdwn", Text: text}}}
}

func tableBlock(rows [][]slackCell, right ...int) slackBlock {
	cols := make([]slackColumn, len(rows[0]))
	for _, i := range right {
		if i >= 0 && i < len(cols) {
			cols[i].Align = "right"
		}
	}
	return slackBlock{Type: "table", Rows: rows, ColumnSettings: cols}
}

func rawCells(values ...string) []slackCell {
	out := make([]slackCell, len(values))
	for i, v := range values {
		out[i] = slackCell{Type: "raw_text", Text: v}
	}
	return out
}

// thread is what the workflow posts: a one-line title for the channel and the
// report as a Block Kit thread reply, with a plain-text fallback. Slack allows
// one table block per message, so the headline and the changed cells share one.
func (r Report) thread() slackThread {
	th := slackThread{Title: r.slackTitle(), Link: r.Link}
	th.Text = fitSlack(escapeSlack(r.slackText()), r.slackLinkLine(), slackLimit)

	hs := r.summaryLines()
	cells := r.changedCellLines()
	if len(hs) == 0 && len(cells) == 0 {
		th.Blocks = append(th.Blocks, sectionBlock("no conformance test counted"))
	} else {
		rows := [][]slackCell{rawCells("Item", "Before", "After", "Change")}
		for _, l := range hs {
			before := "—"
			if l.Previous != nil {
				before = percentText(*l.Previous)
			}
			rows = append(rows, rawCells(slackHeadline(l), before, slackPercent(l.Tests), r.trend(l)))
		}
		for _, l := range cells {
			before := "—"
			if l.Previous != nil {
				before = percentText(*l.Previous)
			}
			change := "new"
			if !l.New && l.Previous != nil {
				change = pp(l.Tests.Percent() - l.Previous.Percent())
				dp, dt := l.Tests.Passed-l.Previous.Passed, l.Tests.Total()-l.Previous.Total()
				if dp != 0 || dt != 0 {
					change += fmt.Sprintf(" (%+d passed, %+d total)", dp, dt)
				}
			}
			rows = append(rows, rawCells(l.Name, before, slackPercent(l.Tests), change))
		}
		th.Blocks = append(th.Blocks, tableBlock(capSlackRows(rows), 1, 2, 3))
	}
	if s := r.checksSection(); s != "" {
		th.Blocks = append(th.Blocks, sectionBlock(capSection(escapeSlack(s))))
	}
	if r.Compared && r.Previous != "" {
		th.Blocks = append(th.Blocks, contextBlock("compared with "+escapeSlack(r.Previous)))
	}
	if s := r.breakdownSummary(); s != "" {
		th.Blocks = append(th.Blocks, contextBlock(escapeSlack(s)))
	}
	var notes []string
	for _, l := range r.notableLines() {
		notes = append(notes, escapeSlack(r.lineWith(l)))
	}
	if len(r.Gone) > 0 {
		notes = append(notes, "gone: "+escapeSlack(strings.Join(r.Gone, ", ")))
	}
	if len(r.Lost) > 0 {
		notes = append(notes, "no longer counted: "+escapeSlack(strings.Join(r.Lost, ", ")))
	}
	if !r.Compared {
		notes = append(notes, "no previous run")
	}
	if len(notes) > 0 {
		th.Blocks = append(th.Blocks, sectionBlock(capSection(strings.Join(notes, "\n"))))
	}
	footer := escapeSlack(r.cellsSummary())
	if r.Link != "" {
		footer += " · " + r.slackLinkLine()
	}
	th.Blocks = append(th.Blocks, contextBlock(footer))
	return th
}

// Slack's table limits: 100 rows, 10,000 characters in all cells. Keep a
// margin and say how many rows the full report has.
func capSlackRows(rows [][]slackCell) [][]slackCell {
	const maxRows, maxCells = 99, 9500 // one row reserved for the note
	var out [][]slackCell
	chars := 0
	for i, row := range rows {
		n := 0
		for _, c := range row {
			n += len(c.Text)
		}
		if len(out) >= maxRows || chars+n > maxCells {
			left := len(rows) - i
			out = append(out, rawCells(fmt.Sprintf("… %d more in the full report", left), "—", "—", "—"))
			return out
		}
		out = append(out, row)
		chars += n
	}
	return out
}

// capSection keeps a section under Slack's 3,000-character text limit.
func capSection(s string) string {
	const limit = 2900
	if len(s) <= limit {
		return s
	}
	return truncateRunes(s, limit) + "\n… more in the full report"
}

func (r Report) markdown() string {
	if len(r.Lines) == 0 && !r.cellSetChanged() {
		if len(r.Checks) == 0 {
			return "No conformance cell ran.\n"
		}
		var b strings.Builder
		b.WriteString("No conformance cell ran.\n\n")
		b.WriteString(r.checksMarkdown())
		if !r.Compared {
			b.WriteString("\nNo previous run.\n")
		}
		return b.String()
	}
	var b strings.Builder
	b.WriteString("| Line | Kind | Score | Passed | Total | Skipped | Trend |\n|---|---|---|---|---|---|---|\n")
	for _, l := range r.Lines {
		if l.Tests.Total() == 0 {
			skipped := "—"
			if l.Tests.Skipped > 0 {
				skipped = fmt.Sprint(l.Tests.Skipped)
			}
			score := "—"
			if l.Kind == CellLine && l.Result != "" {
				score = l.Result
			}
			_, _ = fmt.Fprintf(&b, "| %s | %s | %s | — | — | %s | — |\n", mdCell(l.Name), l.Kind, score, skipped)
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
				trend = fmt.Sprintf("%s (%+d passed, %+d total)", pp(l.Tests.Percent()-l.Previous.Percent()),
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
		_, _ = fmt.Fprintf(&b, "| %s | %s | %s | %d | %d | %d | %s |\n", mdCell(name), l.Kind, percentText(l.Tests), l.Tests.Passed, l.Tests.Total(), l.Tests.Skipped, trend)
	}
	if r.Compared && r.cellSetChanged() {
		_, _ = fmt.Fprintf(&b, "\nCells changed: +%d -%d.\n", r.CellsAdded, r.CellsRemoved)
	}
	if len(r.Gone) > 0 {
		b.WriteString("\nGone: " + strings.Join(r.Gone, ", ") + ".\n")
	}
	if len(r.Lost) > 0 {
		b.WriteString("\nNo longer counted: " + strings.Join(r.Lost, ", ") + ".\n")
	}
	if len(r.NotRun) > 0 {
		b.WriteString("\nNot run: " + strings.Join(r.NotRun, ", ") + ".\n")
	}
	if s := r.checksMarkdown(); s != "" {
		b.WriteString("\n" + s)
	}
	if r.Compared && r.Previous != "" {
		b.WriteString("\nCompared with " + r.Previous + ".\n")
	}
	if !r.Compared {
		b.WriteString("\nNo previous run.\n")
	}
	return b.String()
}

// cellSetChanged is whether a counted cell appeared, disappeared, stopped
// counting or was planned but not run.
func (r Report) cellSetChanged() bool {
	return r.CellsAdded > 0 || len(r.Gone) > 0 || len(r.Lost) > 0 || len(r.NotRun) > 0
}

// changedFor is whether a headline's own cell set changed: a cell appeared,
// disappeared, stopped counting or was planned but not run. A report-wide
// change in another protocol does not hide its regression marker.
func (r Report) changedFor(protocol string) bool {
	for _, names := range [][]string{r.Added, r.Gone, r.Lost, r.NotRun} {
		for _, name := range names {
			if protocol == "" || protocolOfCell(name) == protocol {
				return true
			}
		}
	}
	return false
}

func protocolOfCell(name string) string {
	suite, _, _, _ := cellParts(name)
	return protocolOf(suite)
}

// mdCell is a string in a Markdown table's cell: one line, and a | can't end
// it.
func mdCell(s string) string {
	return strings.ReplaceAll(strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(s), "|", `\|`)
}

// slackLimit is below Slack's 40,000-character message limit.
const slackLimit = 39000

// slackFitMargin reserves the truncation note when a message is cut; the note
// is shorter than this, and the link is reserved separately.
const slackFitMargin = 100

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
