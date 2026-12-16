package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/scanner"
)

const dashboardDir = "../../scripts/monitoring/grafana/dashboards"

var journalSeriesName = regexp.MustCompile(`dittofs_journal_[a-zA-Z0-9_:]+`)

type grafanaDashboard struct {
	Title      string         `json:"title"`
	UID        string         `json:"uid"`
	Panels     []grafanaPanel `json:"panels"`
	Templating struct {
		List []struct {
			Name     string          `json:"name"`
			Query    json.RawMessage `json:"query"`
			Regex    string          `json:"regex"`
			AllValue string          `json:"allValue"`
		} `json:"list"`
	} `json:"templating"`
}

type grafanaTarget struct {
	Expr         string `json:"expr"`
	LegendFormat string `json:"legendFormat"`
	Query        string `json:"query"`
	QueryType    string `json:"queryType"`
	RefID        string `json:"refId"`
}

type grafanaOverride struct {
	Matcher struct {
		ID      string `json:"id"`
		Options string `json:"options"`
	} `json:"matcher"`
}

type grafanaTransformation struct {
	ID      string          `json:"id"`
	Options json.RawMessage `json:"options"`
}

type grafanaPanel struct {
	Type            string                  `json:"type"`
	Title           string                  `json:"title"`
	Description     string                  `json:"description"`
	Panels          []grafanaPanel          `json:"panels"`
	Targets         []grafanaTarget         `json:"targets"`
	Transformations []grafanaTransformation `json:"transformations"`
	FieldConfig     struct {
		Overrides []grafanaOverride `json:"overrides"`
	} `json:"fieldConfig"`
}

func readDashboard(t *testing.T, name string) grafanaDashboard {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dashboardDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var d grafanaDashboard
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return d
}

// walkPanels calls fn on every panel, rows' nested panels included.
func walkPanels(panels []grafanaPanel, fn func(grafanaPanel)) {
	for _, p := range panels {
		fn(p)
		walkPanels(p.Panels, fn)
	}
}

// templatingQuery returns a variable's query string; Grafana also allows an
// object with a "query" member.
func templatingQuery(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Query string `json:"query"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.Query
	}
	return ""
}

// dashboardSeries returns every dittofs_journal_* name the dashboard's panel
// and variable queries use.
func dashboardSeries(d grafanaDashboard) []string {
	var queries []string
	walkPanels(d.Panels, func(p grafanaPanel) {
		for _, target := range p.Targets {
			queries = append(queries, target.Expr)
		}
	})
	for _, v := range d.Templating.List {
		queries = append(queries, templatingQuery(v.Query))
	}
	var out []string
	for _, q := range queries {
		for _, loc := range journalSeriesName.FindAllStringIndex(q, -1) {
			// A name followed by '.' or '*' is a regex fragment in a label
			// matcher, such as a variable's __name__=~"dittofs_journal_share_.*",
			// not a series reference.
			if loc[1] < len(q) && (q[loc[1]] == '.' || q[loc[1]] == '*') {
				continue
			}
			out = append(out, q[loc[0]:loc[1]])
		}
	}
	return out
}

// histogramBases are the series journalDeps declares as histograms; only
// these are ingested under a _bucket, _sum or _count suffix. Keep in sync
// with the histograms journalDeps declares.
var histogramBases = map[string]bool{
	"dittofs_journal_sync_duration_seconds": true,
}

// seriesDeclared reports whether name is a series the collector declares. A
// histogram is declared under its bare name but ingested with a _bucket, _sum
// or _count suffix, so those suffixes are stripped only for a declared
// histogram; a gauge's name carrying one is drift.
func seriesDeclared(name string) bool {
	if _, ok := journalDescs[name]; ok {
		return true
	}
	for _, suffix := range []string{"_bucket", "_sum", "_count"} {
		if base, found := strings.CutSuffix(name, suffix); found {
			return histogramBases[base]
		}
	}
	return false
}

// journalDashboards are the provisioned dashboards that name journal series.
var journalDashboards = []string{"05-server-overview.json", "30-system-limits.json", "50-journal.json"}

// TestJournalDashboardsUseExportedSeries fails when a dashboard names a
// dittofs_journal_* series the node's collector does not declare.
func TestJournalDashboardsUseExportedSeries(t *testing.T) {
	t.Parallel()
	for _, name := range journalDashboards {
		series := dashboardSeries(readDashboard(t, name))
		if len(series) == 0 {
			t.Errorf("%s: no dittofs_journal_* series found; the dashboard's shape may have drifted", name)
		}
		for _, s := range series {
			if !seriesDeclared(s) {
				t.Errorf("%s: %s is not a series internal/node/stats.go declares", name, s)
			}
		}
	}
}

// TestJournalDashboardShowsOffloadBacklog fails when the journal dashboard
// stops charting the offload backlog series the node exports.
func TestJournalDashboardShowsOffloadBacklog(t *testing.T) {
	t.Parallel()
	dashboard := readDashboard(t, "50-journal.json")
	var have []string
	walkPanels(dashboard.Panels, func(p grafanaPanel) {
		for _, target := range p.Targets {
			for _, loc := range journalSeriesName.FindAllStringIndex(target.Expr, -1) {
				if loc[1] < len(target.Expr) && (target.Expr[loc[1]] == '.' || target.Expr[loc[1]] == '*') {
					continue
				}
				have = append(have, target.Expr[loc[0]:loc[1]])
			}
		}
	})
	for _, want := range []string{
		"dittofs_journal_oldest_dirty_seconds",
		"dittofs_journal_files",
		"dittofs_journal_share_dirty_bytes",
	} {
		if !slices.Contains(have, want) {
			t.Errorf("50-journal.json: no panel queries %s", want)
		}
	}
	walkPanels(dashboard.Panels, func(p grafanaPanel) {
		for _, target := range p.Targets {
			if !strings.Contains(target.Expr, "dittofs_journal_share_dirty_bytes") {
				continue
			}
			if !strings.Contains(target.Expr, `share!=""`) {
				t.Errorf("50-journal.json: panel %q must exclude the unlabelled share total", p.Title)
			}
			if !strings.Contains(target.Expr, `share=~"$share"`) {
				t.Errorf("50-journal.json: panel %q must honour the $share variable", p.Title)
			}
		}
	})
}

// renderedJournal is the journal label the dashboards show: "journal " and
// the first eight hex digits, as their label_replace rules render it.
var renderedJournal = "journal " + journalHex[:8]

// fillJournal renders a legendFormat the way Grafana does for one series.
func fillJournal(s string) string {
	return strings.ReplaceAll(s, "{{journal}}", renderedJournal)
}

func panelHasLegend(p grafanaPanel) bool {
	for _, target := range p.Targets {
		if target.LegendFormat != "" {
			return true
		}
	}
	return false
}

// panelUsesJournalSeries reports whether any of the panel's queries names a
// journal series. The shared system-limits dashboard also holds node,
// metadata and engine panels; their overrides are not this test's subject.
func panelUsesJournalSeries(p grafanaPanel) bool {
	for _, target := range p.Targets {
		if journalSeriesName.MatchString(target.Expr) {
			return true
		}
	}
	return false
}

// overrideProblems returns one line per name matcher of the panel that
// matches none of its rendered legends. A panel whose targets carry no
// legendFormat names its fields through transformations, so it has no
// legend to drift and returns none. Matcher ids other than byName/byRegexp
// do not match on a legend and are skipped.
func overrideProblems(p grafanaPanel) []string {
	var legends []string
	for _, target := range p.Targets {
		if target.LegendFormat != "" {
			legends = append(legends, fillJournal(target.LegendFormat))
		}
	}
	if len(legends) == 0 {
		return nil
	}
	var problems []string
	for _, o := range p.FieldConfig.Overrides {
		matched := false
		switch o.Matcher.ID {
		case "byName":
			for _, l := range legends {
				matched = matched || l == o.Matcher.Options
			}
		case "byRegexp":
			re, err := regexp.Compile(o.Matcher.Options)
			if err != nil {
				problems = append(problems, "override regexp "+strconv.Quote(o.Matcher.Options)+" does not compile: "+err.Error())
				continue
			}
			for _, l := range legends {
				matched = matched || re.MatchString(l)
			}
		default:
			continue
		}
		if !matched {
			problems = append(problems, "override "+o.Matcher.ID+" "+strconv.Quote(o.Matcher.Options)+" matches none of the panel's legends "+strconv.Quote(strings.Join(legends, ", ")))
		}
	}
	return problems
}

// TestJournalDashboardOverridesMatchLegends fails when a field override's
// name matcher no longer matches a legend in its own panel — the drift that
// silently dropped the overrides' units and thresholds.
func TestJournalDashboardOverridesMatchLegends(t *testing.T) {
	t.Parallel()
	for _, name := range journalDashboards {
		withLegends := 0
		walkPanels(readDashboard(t, name).Panels, func(p grafanaPanel) {
			if !panelUsesJournalSeries(p) {
				return
			}
			if panelHasLegend(p) {
				withLegends++
			}
			for _, problem := range overrideProblems(p) {
				t.Errorf("%s: panel %q: %s", name, p.Title, problem)
			}
		})
		if withLegends == 0 {
			t.Errorf("%s: no panel carries a legendFormat; the override check would be vacuous", name)
		}
	}
}

// traceQLStrings returns the string tokens of a TraceQL query. Tempo's lexer
// scans with text/scanner and validates each string token with
// strconv.Unquote; TestJournalTracesQueriesHaveValidStrings applies that
// same rule, so an invalid escape fails here as it does in Tempo.
func traceQLStrings(query string) []string {
	var s scanner.Scanner
	s.Init(strings.NewReader(query))
	s.Mode = scanner.ScanStrings | scanner.ScanRawStrings
	s.Error = func(*scanner.Scanner, string) {}
	var out []string
	for tok := s.Scan(); tok != scanner.EOF; tok = s.Scan() {
		if tok == scanner.String || tok == scanner.RawString {
			out = append(out, s.TokenText())
		}
	}
	return out
}

// TestJournalTracesQueriesHaveValidStrings fails when a TraceQL query holds a
// string literal Tempo's lexer would reject, such as an invalid escape.
func TestJournalTracesQueriesHaveValidStrings(t *testing.T) {
	t.Parallel()
	queries := 0
	walkPanels(readDashboard(t, "60-journal-traces.json").Panels, func(p grafanaPanel) {
		for _, target := range p.Targets {
			if target.QueryType != "traceql" {
				continue
			}
			queries++
			for _, lit := range traceQLStrings(target.Query) {
				if _, err := strconv.Unquote(lit); err != nil {
					t.Errorf("panel %q: TraceQL string %s is invalid: %v", p.Title, lit, err)
				}
			}
		}
	})
	if queries == 0 {
		t.Error("60-journal-traces.json holds no TraceQL query; the check would be vacuous")
	}
}

func TestSeriesDeclared(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"dittofs_journal_spares":                       true,
		"dittofs_journal_spares_bucket":                false,
		"dittofs_journal_sync_duration_seconds":        true,
		"dittofs_journal_sync_duration_seconds_bucket": true,
		"dittofs_journal_sync_duration_seconds_sum":    true,
		"dittofs_journal_sync_duration_seconds_count":  true,
		"dittofs_journal_nope":                         false,
		"dittofs_journal_nope_bucket":                  false,
	}
	for name, want := range cases {
		if got := seriesDeclared(name); got != want {
			t.Errorf("seriesDeclared(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestDashboardSeriesSkipsRegexFragments(t *testing.T) {
	t.Parallel()
	d := grafanaDashboard{Panels: []grafanaPanel{{Targets: []grafanaTarget{
		{Expr: `label_values({__name__=~"dittofs_journal_share_.*",share!=""}, share)`},
	}}}}
	if got := dashboardSeries(d); len(got) != 0 {
		t.Errorf("dashboardSeries = %v, want no series from a __name__ regex", got)
	}
}

func TestDashboardSeriesKeepsTheBucketSuffix(t *testing.T) {
	t.Parallel()
	d := grafanaDashboard{Panels: []grafanaPanel{{Targets: []grafanaTarget{
		{Expr: "rate(dittofs_journal_sync_duration_seconds_bucket[$__rate_interval])"},
	}}}}
	got := dashboardSeries(d)
	if len(got) != 1 || got[0] != "dittofs_journal_sync_duration_seconds_bucket" {
		t.Errorf("dashboardSeries = %v, want [dittofs_journal_sync_duration_seconds_bucket]", got)
	}
}

func TestOverrideProblems(t *testing.T) {
	t.Parallel()
	panel := func(legend string, matchers ...struct{ id, options string }) grafanaPanel {
		p := grafanaPanel{}
		if legend != "" {
			p.Targets = append(p.Targets, grafanaTarget{LegendFormat: legend})
		}
		for _, m := range matchers {
			o := grafanaOverride{}
			o.Matcher.ID, o.Matcher.Options = m.id, m.options
			p.FieldConfig.Overrides = append(p.FieldConfig.Overrides, o)
		}
		return p
	}
	cases := []struct {
		name string
		p    grafanaPanel
		want int
	}{
		{"byName matches the filled legend", panel("{{journal}} used", struct{ id, options string }{"byName", renderedJournal + " used"}), 0},
		{"byName with an unfilled variable is the drift", panel("{{journal}} used", struct{ id, options string }{"byName", "{{journal}} used"}), 1},
		{"byRegexp matches the filled legend", panel("{{journal}} loss generation", struct{ id, options string }{"byRegexp", ".* loss generation"}), 0},
		{"byType is not a name matcher", panel("{{journal}} used", struct{ id, options string }{"byType", "number"}), 0},
		{"a panel without legends is transformation-driven", panel("", struct{ id, options string }{"byName", "used / limit"}), 0},
		{"an invalid regexp is reported", panel("{{journal}} used", struct{ id, options string }{"byRegexp", "("}), 1},
	}
	for _, tc := range cases {
		if got := len(overrideProblems(tc.p)); got != tc.want {
			t.Errorf("%s: overrideProblems returned %d problems, want %d", tc.name, got, tc.want)
		}
	}
}

func TestTraceQLStrings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, query string
		want        []string
	}{
		{"a filter's string", `{ span:name =~ "journal[.](?:sync)$" }`, []string{`"journal[.](?:sync)$"`}},
		{"a raw string", " { name = `a\\.b` } ", []string{"`a\\.b`"}},
		{"no string", `{ span.journal.root = true }`, nil},
		{"a Grafana variable outside a string", `{ span.journal =~ ${journal:doublequote} }`, nil},
	}
	for _, tc := range cases {
		got := traceQLStrings(tc.query)
		if len(got) != len(tc.want) {
			t.Errorf("%s: traceQLStrings = %v, want %v", tc.name, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s: traceQLStrings = %v, want %v", tc.name, got, tc.want)
			}
		}
	}
	if _, err := strconv.Unquote(`"journal\.$op$"`); err == nil {
		t.Error("strconv.Unquote accepted an invalid escape; the TraceQL check would not catch the drift it guards")
	}
}
