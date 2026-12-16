// Package quality computes the weekly quality report: how often the nightly
// tests fail or pass only on a retry, the share of merged pull requests that
// revert one, the review rounds a merged pull request takes, the bug issues a
// merged pull request closed, and the counts of what the checkout keeps
// baselined, each beside the week before's. It reads dt's history of the
// nightly runs, GitHub's pull requests and issues, and two checkouts of the
// repository, a week apart.
package quality

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Window is a week the report covers: from Start, and before End.
type Window struct{ Start, End time.Time }

// week is the length of a Window.
const week = 7 * 24 * time.Hour

// Weeks are the week that ends at end and the one before it.
func Weeks(end time.Time) (this, last Window) {
	end = end.UTC()
	return Window{end.Add(-week), end}, Window{end.Add(-2 * week), end.Add(-week)}
}

// Holds reports whether t is in w.
func (w Window) Holds(t time.Time) bool { return !t.Before(w.Start) && t.Before(w.End) }

// search is w as a search qualifier's range, which takes in both ends: the
// results are checked against w once read.
func (w Window) search() string {
	return w.Start.UTC().Format(time.RFC3339) + ".." + w.End.UTC().Format(time.RFC3339)
}

// Week is what the report holds of one week. A part that couldn't be read
// keeps its error, and the report says so in its place.
type Week struct {
	Window
	Flakes       Flakes
	FlakesErr    error
	PRs          []PR // merged in the week
	PRsErr       error
	Bugs         []Bug // labelled bug and closed in the week
	BugsErr      error
	Commit       string // the commit the baselines were counted at
	Baselines    Baselines
	BaselinesErr error
}

// Reverts are the numbers of the week's merged pull requests that revert one.
func (w Week) Reverts() []int {
	var n []int
	for _, p := range w.PRs {
		if p.Revert() {
			n = append(n, p.Number)
		}
	}
	return n
}

// Rounds are the mean and the median review rounds of the week's merged pull
// requests, 0 with none.
func (w Week) Rounds() (mean, median float64) {
	if len(w.PRs) == 0 {
		return 0, 0
	}
	rounds := make([]int, len(w.PRs))
	sum := 0
	for i, p := range w.PRs {
		rounds[i] = p.Rounds()
		sum += rounds[i]
	}
	slices.Sort(rounds)
	mid := len(rounds) / 2
	median = float64(rounds[mid])
	if len(rounds)%2 == 0 {
		median = float64(rounds[mid-1]+rounds[mid]) / 2
	}
	return float64(sum) / float64(len(rounds)), median
}

// Fixed counts the week's bugs a merged pull request closed, and how many of
// them are flaky tests.
func (w Week) Fixed() (fixed, flaky int) {
	for _, b := range w.Bugs {
		if b.FixedBy != 0 {
			fixed++
			if b.Flaky {
				flaky++
			}
		}
	}
	return fixed, flaky
}

// Summary is the report: this week, and last week to compare with.
type Summary struct{ This, Last Week }

// Formats are the formats Write writes.
var Formats = []string{"md", "slack"}

// Write writes s as format: md for a job summary, slack for the channel.
func (s Summary) Write(w io.Writer, format string) error {
	var rows []row
	rows = append(rows, s.flakyRow(), s.revertRow(), s.roundsRow(), s.bugsRow())
	rows = append(rows, s.baselineRows()...)
	var text string
	switch format {
	case "md":
		text = s.markdown(rows)
	case "slack":
		text = s.slack(rows)
	default:
		return fmt.Errorf("format %q is not one of %s", format, strings.Join(Formats, ", "))
	}
	_, err := io.WriteString(w, text)
	return err
}

// row is one figure of the report, this week's and last week's: its value,
// what it is made of, and how it changed, each "" where a week's part wasn't
// read, and nowErr or thenErr why not. A baseline's row is written without
// last week's value, which the change implies.
type row struct {
	name, what           string // the figure, and what it counts, for the Markdown table
	now, nowOf           string
	then, thenOf, change string
	nowErr, thenErr      error
	part                 string // what wasn't read when an error is set
	baseline             bool
}

func (s Summary) flakyRow() row {
	r := row{name: "Flaky tests", what: "the nightly runs' results that failed or passed only on a retry", nowErr: s.This.FlakesErr, thenErr: s.Last.FlakesErr, part: "The nightly runs"}
	of := func(f Flakes) string {
		text := fmt.Sprintf("%d failed and %d passed only on a retry, of %s results in %s", f.Failed, f.Flaky, comma(f.Results), plural(f.Runs, "nightly run"))
		if f.Skipped > 0 {
			text += ", " + plural(f.Skipped, "artifact") + " not read"
		}
		return text
	}
	if r.nowErr == nil {
		r.now, r.nowOf = percent(s.This.Flakes.Rate()), of(s.This.Flakes)
	}
	if r.thenErr == nil {
		r.then, r.thenOf = percent(s.Last.Flakes.Rate()), of(s.Last.Flakes)
	}
	if r.nowErr == nil && r.thenErr == nil {
		r.change = points(s.This.Flakes.Rate(), s.Last.Flakes.Rate())
	}
	return r
}

func (s Summary) revertRow() row {
	r := row{name: "Reverts", what: "the merged pull requests that revert one", nowErr: s.This.PRsErr, thenErr: s.Last.PRsErr, part: "The merged pull requests"}
	rate := func(w Week) float64 {
		if len(w.PRs) == 0 {
			return 0
		}
		return float64(len(w.Reverts())) / float64(len(w.PRs))
	}
	of := func(w Week) string {
		text := fmt.Sprintf("%d of %s", len(w.Reverts()), plural(len(w.PRs), "merged pull request"))
		if n := w.Reverts(); len(n) > 0 {
			refs := make([]string, len(n))
			for i, v := range n {
				refs[i] = "#" + strconv.Itoa(v)
			}
			text += ": " + strings.Join(refs, ", ")
		}
		return text
	}
	if r.nowErr == nil {
		r.now, r.nowOf = percent(rate(s.This)), of(s.This)
	}
	if r.thenErr == nil {
		r.then, r.thenOf = percent(rate(s.Last)), of(s.Last)
	}
	if r.nowErr == nil && r.thenErr == nil {
		r.change = points(rate(s.This), rate(s.Last))
	}
	return r
}

func (s Summary) roundsRow() row {
	r := row{name: "Review rounds per merged pull request", what: "the commits someone other than its author, and not a bot, reviewed", nowErr: s.This.PRsErr, thenErr: s.Last.PRsErr, part: "The merged pull requests"}
	of := func(w Week) (string, string) {
		mean, median := w.Rounds()
		return strconv.FormatFloat(mean, 'f', 1, 64), "median " + strconv.FormatFloat(median, 'f', -1, 64) + ", over " + plural(len(w.PRs), "merged pull request")
	}
	if r.nowErr == nil {
		r.now, r.nowOf = of(s.This)
	}
	if r.thenErr == nil {
		r.then, r.thenOf = of(s.Last)
	}
	if r.nowErr == nil && r.thenErr == nil {
		now, _ := s.This.Rounds()
		then, _ := s.Last.Rounds()
		r.change = delta(now, then, 1, "")
	}
	return r
}

func (s Summary) bugsRow() row {
	r := row{name: "Bugs found after merge", what: "the bug issues a merged pull request closed", nowErr: s.This.BugsErr, thenErr: s.Last.BugsErr, part: "The bug issues"}
	of := func(w Week) (string, string) {
		fixed, flaky := w.Fixed()
		return strconv.Itoa(fixed), fmt.Sprintf("%d flaky", flaky)
	}
	if r.nowErr == nil {
		r.now, r.nowOf = of(s.This)
	}
	if r.thenErr == nil {
		r.then, r.thenOf = of(s.Last)
	}
	if r.nowErr == nil && r.thenErr == nil {
		now, _ := s.This.Fixed()
		then, _ := s.Last.Fixed()
		r.change = delta(float64(now), float64(then), 0, "")
	}
	return r
}

func (s Summary) baselineRows() []row {
	figures := []struct {
		name string
		get  func(Baselines) int
	}{
		{"`//nolint` directives", func(b Baselines) int { return b.Nolint }},
		{"Lint exclusion rules", func(b Baselines) int { return b.Exclusions }},
		{"`time.Sleep` calls in tests", func(b Baselines) int { return b.Sleeps }},
		{"Skip calls in tests", func(b Baselines) int { return b.Skips }},
		{"Known failures", func(b Baselines) int { return b.Known }},
		{"Expected skips", func(b Baselines) int { return b.ExpectedSkips }},
		{"Quarantined tests", func(b Baselines) int { return b.Quarantined }},
	}
	rows := make([]row, len(figures))
	for i, f := range figures {
		r := row{name: f.name, nowErr: s.This.BaselinesErr, thenErr: s.Last.BaselinesErr, part: "The baselines", baseline: true}
		if r.nowErr == nil {
			r.now = strconv.Itoa(f.get(s.This.Baselines))
		}
		if r.thenErr == nil {
			r.then = strconv.Itoa(f.get(s.Last.Baselines))
		}
		if r.nowErr == nil && r.thenErr == nil {
			r.change = delta(float64(f.get(s.This.Baselines)), float64(f.get(s.Last.Baselines)), 0, "")
		}
		rows[i] = r
	}
	return rows
}

// title is the report's first line, without its markup.
func (s Summary) title() string {
	const layout = "2 Jan 2006 15:04"
	return fmt.Sprintf("Weekly quality: %s to %s UTC, beside the week before", s.This.Start.UTC().Format(layout), s.This.End.UTC().Format(layout))
}

// commits says which commits the baselines were counted at, each written
// with code.
func (s Summary) commits(code func(string) string) string {
	at := func(w Week) string {
		if w.BaselinesErr != nil || w.Commit == "" {
			return "not counted"
		}
		return "at " + code(w.Commit[:min(len(w.Commit), shortSHA)])
	}
	return fmt.Sprintf("Baselines %s, last week %s", at(s.This), at(s.Last))
}

// shortSHA is how many hex digits of a commit the report shows.
const shortSHA = 10

func (s Summary) markdown(rows []row) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**\n\n", s.title())
	b.WriteString("| Figure | This week | Last week | Change |\n| --- | ---: | ---: | --- |\n")
	cell := func(value, of string, err error) string {
		switch {
		case err != nil:
			return "not read"
		case of == "":
			return value
		}
		return value + " (" + mdEscape(of) + ")"
	}
	for _, r := range rows {
		name := r.name
		if r.what != "" {
			name += ": " + r.what
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", name, cell(r.now, r.nowOf, r.nowErr), cell(r.then, r.thenOf, r.thenErr), cmp.Or(r.change, "-"))
	}
	fmt.Fprintf(&b, "\n%s.\n", s.commits(func(c string) string { return "`" + c + "`" }))
	if errs := s.errors(rows); len(errs) > 0 {
		b.WriteString("\n")
		for _, e := range errs {
			fmt.Fprintf(&b, "- %s\n", mdEscape(e))
		}
	}
	return b.String()
}

func (s Summary) slack(rows []row) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%s*\n", s.title())
	baselines := false
	for _, r := range rows {
		if r.baseline && !baselines {
			baselines = true
			fmt.Fprintf(&b, "%s:\n", s.commits(func(c string) string { return c }))
		}
		name := strings.ReplaceAll(r.name, "`", "")
		value := r.now
		if r.nowErr != nil {
			value = "not read"
		} else if r.nowOf != "" {
			value += ", " + r.nowOf
		}
		var last string
		switch {
		case r.baseline && r.change != "":
			last = r.change
		case r.thenErr != nil:
			last = "last week not read"
		case r.change != "":
			last = "last week " + r.then + ", " + r.change
		default:
			last = "last week " + r.then
		}
		fmt.Fprintf(&b, "%s: %s (%s)\n", name, slackEscape(value), slackEscape(last))
	}
	for _, e := range s.errors(rows) {
		fmt.Fprintf(&b, "%s\n", slackEscape(e))
	}
	return b.String()
}

// errors says, once per part and week, why a part wasn't read.
func (s Summary) errors(rows []row) []string {
	var out []string
	seen := map[string]bool{}
	add := func(part, when string, err error) {
		if err == nil || seen[part+when] {
			return
		}
		seen[part+when] = true
		out = append(out, fmt.Sprintf("%s of %s were not read: %s", part, when, firstLine(err.Error())))
	}
	for _, r := range rows {
		add(r.part, "this week", r.nowErr)
		add(r.part, "last week", r.thenErr)
	}
	return out
}

// maxError is the most characters of an error the report shows.
const maxError = 300

// firstLine is the first line of an error, cut to maxError characters.
func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if r := []rune(s); len(r) > maxError {
		s = string(r[:maxError]) + "..."
	}
	return s
}

// percent is a share as a percentage, to two decimals.
func percent(f float64) string { return strconv.FormatFloat(100*f, 'f', 2, 64) + "%" }

// points is how a share moved, in percentage points, to two decimals.
func points(now, then float64) string { return delta(100*now, 100*then, 2, " points") }

// delta says how now moved from then, to digits decimals: up or down by how
// much, with unit, or same when the shown values match. Each is rounded as it
// is shown before the two are compared, so the change is the shown values'.
func delta(now, then float64, digits int, unit string) string {
	shown := func(f float64) float64 {
		v, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'f', digits, 64), 64)
		return v
	}
	now, then = shown(now), shown(then)
	d := strconv.FormatFloat(now-then, 'f', digits, 64)
	switch {
	case strings.Trim(d, "-0.") == "":
		return "same"
	case now > then:
		return "up " + d + unit
	}
	return "down " + strings.TrimPrefix(d, "-") + unit
}

// plural is n things, with thing in the plural unless n is 1.
func plural(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return comma(n) + " " + thing + "s"
}

// comma writes n with a comma between each three digits.
func comma(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + comma(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func mdEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "|", "\\|").Replace(s)
}

func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
