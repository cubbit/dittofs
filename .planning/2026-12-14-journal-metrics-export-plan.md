# Journal Metrics Export Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Export the journal's spare-pool targets and version bound/current version, wire them into the journal dashboard, and add the Go test that ties the dashboards to the exported series and their own override matchers.

**Architecture:** The pool's immutable `segment.Targets` flow through `datapath.Stats` into `journal.Stats`; `internal/node/stats.go` turns the new fields into `dittofs_journal_*` gauges. The dashboard (already reworked by PR #8121) gains a versions-used ratio and spare-target rows/lines. A new `internal/node` test parses both dashboard JSON files and checks series names, override/legend agreement, and TraceQL string literals.

**Tech Stack:** Go 1.26, `prometheus/client_golang`, `encoding/json`, `text/scanner`, `strconv` (no new dependencies).

**Spec:** `.planning/2026-12-14-journal-metrics-export-design.md`

## Global Constraints

- One PR for #7813, #7814 and #7872; no follow-up issues for related work.
- Branch is stacked on `feat/journal-dashboard-multi-journal` (PR #8121); the PR targets that branch and retargets to `develop` when #8121 merges.
- No new module dependencies.
- New series names, exactly: `spares_target`, `headroom_spares_target`, `reconcile_spares_target`, `version_limit`, `next_version` (all under the `dittofs_journal_` prefix).
- `journalDescs` (built by `journalDeps()` in `internal/node/stats.go`) is the set of series the node registers; the dashboard test checks against it.
- Every new test must be shown to fail on its assertion (mutation checks in Task 5), then the mutation is reverted.
- Work in the existing worktree `/Users/didi/cubbit/dittofs/.worktrees/journal-metrics-export`.

## Review Focus

- A journal whose version limit is unset (`version_limit == 0`): the Versions panel shows 0 (writes are refused) and the Version counter's ratio is absent, never `+Inf`/`NaN`/`-100%`. Pinned in Task 3.
- A journal whose headroom or reconcile target is 0: the spare panels show a 0 target and never divide by it. Pinned in Task 3.
- Override matchers with ids other than `byName`/`byRegexp` (`byType`, `byFrameRefID`): skipped, never a false failure. Pinned in Task 4.
- TraceQL queries with raw string literals, `${...}` Grafana variables, or no string literal at all: no false failure. Pinned in Task 4.
- A dashboard series name ending `_bucket` (the sync-duration histogram): the suffix is stripped before the registry check; a genuinely unknown name still fails. Pinned in Task 4 and mutation-checked in Task 5.

---

### Task 1: Carry the pool's spare targets through the stats pipeline

**Files:**
- Modify: `pkg/journal/internal/segment/pool.go` (add `Targets()` after `Counters()` at line 1259)
- Modify: `pkg/journal/internal/datapath/stats.go:35-72` (new `Stats` fields), `pkg/journal/internal/datapath/stats.go:158` (`Core.Stats`)
- Modify: `pkg/journal/stats.go:197-267` (new `Stats` fields), `pkg/journal/stats.go:101` (`statsFrom`)
- Test: `pkg/journal/internal/datapath/stats_test.go`, `pkg/journal/stats_test.go`

**Interfaces:**
- Consumes: `segment.Targets{Content, Headroom, Reserve, Reconcile int}` (pool.go:72); `coreOptions.targets segment.Targets` (core.go:186) and `buildCore`'s `o.targets` override (helpers_test.go:84-87).
- Produces: `func (p *Pool) Targets() Targets`; `datapath.Stats.SparesTarget`, `.HeadroomSparesTarget`, `.ReconcileSparesTarget int`; `journal.Stats.SparesTarget`, `.HeadroomSparesTarget`, `.ReconcileSparesTarget int`. Task 2 reads the `journal.Stats` fields.

- [ ] **Step 1: Add the new fields (data only, no wiring)**

In `pkg/journal/internal/datapath/stats.go`, extend the `Stats` struct after the `DropRanges, Segments, Sealed, Spares, HeadroomSparesShort int` line:

```go
	// SparesTarget, HeadroomSparesTarget and ReconcileSparesTarget are the
	// pool's configured targets for the content, headroom and reconcile
	// classes; see the journal package's Stats.
	SparesTarget, HeadroomSparesTarget, ReconcileSparesTarget int
```

In `pkg/journal/stats.go`, add after `Spares int` (line 197):

```go
	// SparesTarget is the number of content spare segments the pool is
	// configured to keep ready. Kind: gauge.
	SparesTarget int
```

after `HeadroomSparesShort int` (line 221):

```go
	// HeadroomSparesTarget is the number of headroom spare segments the pool
	// is configured to keep ready. Kind: gauge.
	HeadroomSparesTarget int
```

and after `ReconcileSpares int` (line 267):

```go
	// ReconcileSparesTarget is the number of reconcile spare segments the
	// pool is configured to keep ready. Kind: gauge.
	ReconcileSparesTarget int
```

- [ ] **Step 2: Write the failing datapath test**

Add to `pkg/journal/internal/datapath/stats_test.go`:

```go
// TestStatsServesThePoolsTargets checks the core reports the targets its pool
// was built with, not the settings' defaults.
func TestStatsServesThePoolsTargets(t *testing.T) {
	c, _ := newTestCore(t, func(o *coreOptions) {
		o.targets = segment.Targets{Content: 3, Headroom: 4, Reserve: 5, Reconcile: 6}
	})
	st := c.Stats()
	if st.SparesTarget != 3 || st.HeadroomSparesTarget != 4 || st.ReconcileSparesTarget != 6 {
		t.Errorf("Stats targets = content %d, headroom %d, reconcile %d, want 3, 4, 6",
			st.SparesTarget, st.HeadroomSparesTarget, st.ReconcileSparesTarget)
	}
}
```

- [ ] **Step 3: Run it and watch it fail**

Run: `go test ./pkg/journal/internal/datapath -run TestStatsServesThePoolsTargets -count=1`
Expected: FAIL with `Stats targets = content 0, headroom 0, reconcile 0, want 3, 4, 6`

- [ ] **Step 4: Wire the pool's targets into `Core.Stats`**

In `pkg/journal/internal/segment/pool.go`, after `Counters()`:

```go
// Targets returns the spare targets the pool keeps each class at.
func (p *Pool) Targets() Targets { return p.t }
```

In `pkg/journal/internal/datapath/stats.go`, in `Core.Stats`, right after `pc := c.pool.Counters()` (line 158):

```go
	targets := c.pool.Targets()
	s.SparesTarget, s.HeadroomSparesTarget, s.ReconcileSparesTarget = targets.Content, targets.Headroom, targets.Reconcile
```

- [ ] **Step 5: Run the datapath test and the field-coverage test**

Run: `go test ./pkg/journal/internal/datapath -run 'TestStatsServesThePoolsTargets|TestStatsEveryFieldIsServedOrNamed' -count=1`
Expected: `TestStatsServesThePoolsTargets` PASS; `TestStatsEveryFieldIsServedOrNamed` FAIL naming `HeadroomSparesTarget` and `ReconcileSparesTarget` as zero in every scenario.

- [ ] **Step 6: Name the two zero-in-test-core fields**

Add to the `statsUnserved` map in `pkg/journal/internal/datapath/stats_test.go`:

```go
	"HeadroomSparesTarget":  "the test core's pool targets no headroom spares; the open's buildTargets sizes them, and TestStatsServesThePoolsTargets covers the mapping",
	"ReconcileSparesTarget": "the test core's pool targets no reconcile spare; the open's buildTargets sets one, and TestStatsServesThePoolsTargets covers the mapping",
```

- [ ] **Step 7: Run both datapath tests**

Run: `go test ./pkg/journal/internal/datapath -run 'TestStatsServesThePoolsTargets|TestStatsEveryFieldIsServedOrNamed' -count=1`
Expected: PASS

- [ ] **Step 8: Write the failing `statsFrom` test**

In `pkg/journal/stats_test.go`, in `TestStatsFromDistinct`, add to the `in` literal (after `Spares: 23,`):

```go
		SparesTarget: 25, HeadroomSparesTarget: 26, ReconcileSparesTarget: 27,
```

and the same three fields with the same values to the `want` literal.

- [ ] **Step 9: Run it and watch it fail**

Run: `go test ./pkg/journal -run TestStatsFromDistinct -count=1`
Expected: FAIL with `statsFrom = ...` showing the three fields zero.

- [ ] **Step 10: Map the fields in `statsFrom`**

In `pkg/journal/stats.go`, add to the `statsFrom` struct literal (after the `Spares:` line):

```go
		SparesTarget: c.SparesTarget, HeadroomSparesTarget: c.HeadroomSparesTarget, ReconcileSparesTarget: c.ReconcileSparesTarget,
```

- [ ] **Step 11: Run the journal stats tests**

Run: `go test ./pkg/journal -run 'TestStatsFromDistinct' -count=1`
Expected: PASS

- [ ] **Step 12: Commit**

```bash
git add pkg/journal/internal/segment/pool.go pkg/journal/internal/datapath/stats.go pkg/journal/internal/datapath/stats_test.go pkg/journal/stats.go pkg/journal/stats_test.go
git commit -m "feat(journal): carry the spare pool's targets in Stats"
```

---

### Task 2: Export the targets and the version bound/current version

**Files:**
- Modify: `internal/node/stats.go:376-430` (`journalGauges`), `internal/node/stats.go:499-504` (remove the two exclusions)
- Test: `internal/node/journalseries_test.go:236-270` (`statsSnapshot`)

**Interfaces:**
- Consumes: `journal.Stats.SparesTarget`, `.HeadroomSparesTarget`, `.ReconcileSparesTarget` (Task 1); `journal.Stats.VersionLimit`, `.NextVersion` (`journal.Version{Epoch, Counter uint64}`).
- Produces: series `dittofs_journal_spares_target`, `dittofs_journal_headroom_spares_target`, `dittofs_journal_reconcile_spares_target`, `dittofs_journal_version_limit`, `dittofs_journal_next_version`. Task 3's dashboard and Task 4's registry check use these names.

- [ ] **Step 1: Watch the field-coverage test fail**

Run: `go test ./internal/node -run TestJournalStatsEveryFieldHasASeries -count=1`
Expected: FAIL naming `SparesTarget`, `HeadroomSparesTarget`, `ReconcileSparesTarget` as having neither a series nor a written reason.

- [ ] **Step 2: Add the gauges and drop the version exclusions**

In `journalGauges` in `internal/node/stats.go`, add next to `Spares`:

```go
	{"SparesTarget", "spares_target", "Content spare segments the pool is configured to keep ready.", func(s *journal.Stats, _ time.Time) float64 { return float64(s.SparesTarget) }},
```

next to `HeadroomSparesShort`:

```go
	{"HeadroomSparesTarget", "headroom_spares_target", "Headroom spare segments the pool is configured to keep ready.", func(s *journal.Stats, _ time.Time) float64 { return float64(s.HeadroomSparesTarget) }},
```

next to `ReconcileSpares`:

```go
	{"ReconcileSparesTarget", "reconcile_spares_target", "Reconcile spare segments the pool is configured to keep ready.", func(s *journal.Stats, _ time.Time) float64 { return float64(s.ReconcileSparesTarget) }},
```

and next to `VersionsLeft`:

```go
	{"VersionLimit", "version_limit", "The version limit: no version is issued at or above it.", func(s *journal.Stats, _ time.Time) float64 { return float64(s.VersionLimit.Counter) }},
	{"NextVersion", "next_version", "The next version the counter issues.", func(s *journal.Stats, _ time.Time) float64 { return float64(s.NextVersion.Counter) }},
```

Delete the `VersionLimit` and `NextVersion` entries and their `decision:` comment from `journalExcluded` (lines 499-504).

- [ ] **Step 3: Give the new fields distinct sentinels**

In `statsSnapshot()` in `internal/node/journalseries_test.go`, add to the literal:

```go
		SparesTarget: 303, HeadroomSparesTarget: 304, ReconcileSparesTarget: 305,
		VersionLimit: journal.Version{Counter: 306}, NextVersion: journal.Version{Counter: 307},
```

- [ ] **Step 4: Run the journal series tests**

Run: `go test ./internal/node -run 'TestJournalStatsEveryFieldHasASeries|TestJournalSeriesReadTheirFields' -count=1`
Expected: PASS (the generic `journalGauges` loop checks each new series' value against its sentinel).

- [ ] **Step 5: Commit**

```bash
git add internal/node/stats.go internal/node/journalseries_test.go
git commit -m "feat(observability): export journal spare targets and version bound"
```

---

### Task 3: Wire the new series into the journal dashboard

**Files:**
- Modify: `scripts/monitoring/grafana/dashboards/journal.json` (panels id 5, 7, 15)

**Interfaces:**
- Consumes: the five series names from Task 2.
- Produces: a dashboard whose Limits row shows version consumption as a ratio and spare levels beside their targets. Task 4's test reads this file.

- [ ] **Step 1: Edit the dashboard with a formatting-preserving script**

Write a Python script in the scratchpad (not committed) that loads `scripts/monitoring/grafana/dashboards/journal.json`, modifies the panels below, and writes it back with `json.dumps(d, indent=2, ensure_ascii=False) + "\n"` (verified byte-identical round-trip on this file).

Panel id 5 — restore the #8121 "Versions left" stat (from `ad6fa669af`), changing only its description to: `Version numbers left below the journal's version limit. The engine keeps the limit a block ahead of use, so this level, not the counter's ratio to that moving mark, is the exhaustion signal.`

Insert a new panel id 26, "Version counter", immediately after panel id 8 in the panel list:
- `type: stat`, `gridPos: {h: 6, w: 24, x: 0, y: 36}`, `options`: `colorMode: none`, `graphMode: none`, `textMode: value_and_name`, `reduceOptions.calcs: ["lastNotNull"]`.
- `description`: `The version counter and the limit the engine keeps a block ahead of it. The limit is a moving mark, not a capacity: the engine re-raises it as versions are consumed, so next/limit tends to 1 on a healthy journal and is not a saturation signal. Versions left is the exhaustion signal. A limit of zero means no version may be issued, so writes are refused until the engine sets one; the ratio is then absent.`
- `fieldConfig.defaults`: `unit: locale`, `decimals: 0`, `color.mode: thresholds`, one green threshold step (neutral, since `colorMode` is `none`).
- one override: matcher `byRegexp` `.* next/limit` → `unit: percentunit`, `decimals: 3`.
- targets (all `instant: true`, `format: time_series`, journal relabel `"$1"` with `"(.{5}).*"`):

```promql
label_replace((dittofs_journal_next_version{instance="$instance",journal=~"$journal.*"}), "journal", "$1", "journal", "(.{5}).*")
label_replace((dittofs_journal_version_limit{instance="$instance",journal=~"$journal.*"}), "journal", "$1", "journal", "(.{5}).*")
label_replace((dittofs_journal_next_version{instance="$instance",journal=~"$journal.*"} / dittofs_journal_version_limit{instance="$instance",journal=~"$journal.*"} and dittofs_journal_version_limit{instance="$instance",journal=~"$journal.*"} > 0), "journal", "$1", "journal", "(.{5}).*")
```

legends `{{journal}} next`, `{{journal}} limit`, `{{journal}} next/limit`; refIds `A`, `B`, `C`.

Panel id 7 — inside the existing outer `label_replace((...) or (...), "journal", "j-$1", ...)`, add three more `or` clauses before the closing parenthesis, one per target series, each shaped like the existing clauses:

```promql
label_replace(label_replace(dittofs_journal_spares_target{instance="$instance",journal=~"$journal.*"}, "metric", "Spares target", "", ""), "__name__", "Value", "", "")
label_replace(label_replace(dittofs_journal_reconcile_spares_target{instance="$instance",journal=~"$journal.*"}, "metric", "Reconcile target", "", ""), "__name__", "Value", "", "")
label_replace(label_replace(dittofs_journal_headroom_spares_target{instance="$instance",journal=~"$journal.*"}, "metric", "Headroom target", "", ""), "__name__", "Value", "", "")
```

Panel id 15 — append three targets (refIds `G`, `H`, `I`), each `instant: false`, `range: true`, `format: time_series`, with:

```promql
label_replace((dittofs_journal_spares_target{instance="$instance",journal=~"$journal.*"}), "journal", "j-$1", "journal", "(.{8}).*")
```
legend `{{journal}} spares target`; and the same shape for `reconcile_spares_target` (legend `{{journal}} reconcile target`) and `headroom_spares_target` (legend `{{journal}} headroom target`).

- [ ] **Step 2: Verify the diff is only the intended panels**

Run: `git diff --stat -- scripts/monitoring/grafana/dashboards/journal.json && git diff -- scripts/monitoring/grafana/dashboards/journal.json | head -80`
Expected: one file changed; hunks touch only panels 5, 7 and 15.

- [ ] **Step 3: Verify the new names and the no-limit branch**

Run:

```bash
jq -e '.panels[] | select(.id==5) | (.title == "Versions left") and (.targets[0].expr | contains("dittofs_journal_versions_left"))' scripts/monitoring/grafana/dashboards/journal.json
jq -e '.panels[] | select(.id==26) | (.targets | length == 3) and ([.targets[].expr | contains("dittofs_journal_next_version") or contains("dittofs_journal_version_limit")] | all) and ([.targets[].expr | contains("no limit") or contains(" * 0 - 1")] | any | not)' scripts/monitoring/grafana/dashboards/journal.json
jq -e '[.panels[] | select(.id==7 or .id==15) | [.targets[].expr] | join(" ") | contains("dittofs_journal_spares_target") and contains("dittofs_journal_reconcile_spares_target") and contains("dittofs_journal_headroom_spares_target")] | all' scripts/monitoring/grafana/dashboards/journal.json
```

Expected: `true` from both. (The panels are nested under the first row; adjust the path if the row layout differs, but the ids are 5, 7 and 15.)

- [ ] **Step 4: Run the dashboard shell check**

Run: `test/grafana-dashboards.sh`
Expected: `ok: 7 dashboards`

- [ ] **Step 5: Commit**

```bash
git add scripts/monitoring/grafana/dashboards/journal.json
git commit -m "feat(observability): show version and spare targets in the journal dashboard"
```

---

### Task 4: The dashboard/exporter tie-in test (#7872)

**Files:**
- Create: `internal/node/journaldash_test.go`
- Test: itself

**Interfaces:**
- Consumes: `journalDescs` (stats.go:632), `journalHex` (journalseries_test.go:19), the dashboard files.
- Produces: `TestJournalDashboardsUseExportedSeries`, `TestJournalDashboardOverridesMatchLegends`, `TestJournalTracesQueriesHaveValidStrings`, plus the helpers `readDashboard`, `walkPanels`, `templatingQuery`, `fillJournal`, `overrideProblems`, `traceQLStrings` and their unit tests.

- [ ] **Step 1: Write the test file**

Create `internal/node/journaldash_test.go` (package `node`) with:

```go
package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"text/scanner"
)

const dashboardDir = "../../scripts/monitoring/grafana/dashboards"

var journalSeriesName = regexp.MustCompile(`dittofs_journal_[a-zA-Z0-9_:]+`)

type grafanaDashboard struct {
	Panels     []grafanaPanel `json:"panels"`
	Templating struct {
		List []struct {
			Query json.RawMessage `json:"query"`
		} `json:"list"`
	} `json:"templating"`
}

type grafanaTarget struct {
	Expr         string `json:"expr"`
	LegendFormat string `json:"legendFormat"`
	Query        string `json:"query"`
	QueryType    string `json:"queryType"`
}

type grafanaOverride struct {
	Matcher struct {
		ID      string `json:"id"`
		Options string `json:"options"`
	} `json:"matcher"`
}

type grafanaPanel struct {
	Title   string         `json:"title"`
	Panels  []grafanaPanel `json:"panels"`
	Targets []grafanaTarget `json:"targets"`
	FieldConfig struct {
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
// and variable queries use, with a histogram's _bucket suffix removed.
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
		for _, name := range journalSeriesName.FindAllString(q, -1) {
			out = append(out, strings.TrimSuffix(name, "_bucket"))
		}
	}
	return out
}

// TestJournalDashboardsUseExportedSeries fails when a dashboard names a
// dittofs_journal_* series the node's collector does not declare.
func TestJournalDashboardsUseExportedSeries(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"journal.json", "journal-traces.json"} {
		for _, series := range dashboardSeries(readDashboard(t, name)) {
			if _, ok := journalDescs[series]; !ok {
				t.Errorf("%s: %s is not a series internal/node/stats.go declares", name, series)
			}
		}
	}
}

// fillJournal renders a legendFormat the way Grafana does for one series.
func fillJournal(s string) string {
	return strings.ReplaceAll(s, "{{journal}}", journalHex)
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
	for _, name := range []string{"journal.json", "journal-traces.json"} {
		walkPanels(readDashboard(t, name).Panels, func(p grafanaPanel) {
			for _, problem := range overrideProblems(p) {
				t.Errorf("%s: panel %q: %s", name, p.Title, problem)
			}
		})
	}
}

// traceQLStrings returns the string tokens of a TraceQL query. Tempo's lexer
// scans with text/scanner and validates each string token with
// strconv.Unquote; TestJournalTracesQueriesHaveValidStrings applies that
// same rule, so an invalid escape fails here as it does in Tempo.
func traceQLStrings(query string) []string {
	var s scanner.Scanner
	s.Init(strings.NewReader(query))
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
	walkPanels(readDashboard(t, "journal-traces.json").Panels, func(p grafanaPanel) {
		for _, target := range p.Targets {
			if target.QueryType != "traceql" {
				continue
			}
			for _, lit := range traceQLStrings(target.Query) {
				if _, err := strconv.Unquote(lit); err != nil {
					t.Errorf("panel %q: TraceQL string %s is invalid: %v", p.Title, lit, err)
				}
			}
		}
	})
}
```

- [ ] **Step 2: Add the helper unit tests**

In the same file:

```go
func TestDashboardSeriesStripsTheBucketSuffix(t *testing.T) {
	t.Parallel()
	d := grafanaDashboard{Panels: []grafanaPanel{{Targets: []grafanaTarget{
		{Expr: "rate(dittofs_journal_sync_duration_seconds_bucket[$__rate_interval])"},
	}}}}
	got := dashboardSeries(d)
	if len(got) != 1 || got[0] != "dittofs_journal_sync_duration_seconds" {
		t.Errorf("dashboardSeries = %v, want [dittofs_journal_sync_duration_seconds]", got)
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
		{"byName matches the filled legend", panel("{{journal}} used", struct{ id, options string }{"byName", journalHex + " used"}), 0},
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
```

- [ ] **Step 3: Run the new tests**

Run: `go test ./internal/node -run 'TestJournalDashboards|TestJournalDashboardOverrides|TestJournalTraces|TestDashboardSeries|TestOverrideProblems|TestTraceQLStrings' -count=1 -v`
Expected: all PASS.

- [ ] **Step 4: Commit**

```bash
git add internal/node/journaldash_test.go
git commit -m "test(observability): tie the journal dashboards to the exported series"
```

---

### Task 5: Verify the tests can fail, then run the suites

**Files:** none (mutations are reverted)

- [ ] **Step 1: Mutation — an unknown series**

In `scripts/monitoring/grafana/dashboards/journal.json`, change one `dittofs_journal_spares_target` to `dittofs_journal_spares_target_bogus`.

Run: `go test ./internal/node -run TestJournalDashboardsUseExportedSeries -count=1`
Expected: FAIL with `journal.json: dittofs_journal_spares_target_bogus is not a series internal/node/stats.go declares`.
Revert the edit.

- [ ] **Step 2: Mutation — an override that drifts**

In `journal.json`, in the "Reclaim" panel, change the `byRegexp` matcher `.* segment reopens` to `byName` `{{journal}} segment reopens`.

Run: `go test ./internal/node -run TestJournalDashboardOverridesMatchLegends -count=1`
Expected: FAIL naming the Reclaim panel and the unmatched `byName` matcher.
Revert the edit.

- [ ] **Step 3: Mutation — an invalid TraceQL escape**

In `journal-traces.json`, in the heatmap target's query, replace `journal[.](?:$op)$` with `journal\\.$op$` in the file's raw JSON text (two backslashes in the file, so the decoded query holds one backslash).

Run: `go test ./internal/node -run TestJournalTracesQueriesHaveValidStrings -count=1`
Expected: FAIL with `panel "Journal-root duration heatmap": TraceQL string "journal\.$op$" is invalid: invalid syntax`.
Revert the edit.

- [ ] **Step 4: Run the touched packages' tests**

Run:

```bash
go test ./internal/node -run 'TestJournal|TestDashboard|TestOverrideProblems|TestTraceQLStrings' -count=1
go test ./pkg/journal -count=1
go test ./pkg/journal/internal/datapath -count=1
go test ./pkg/journal/internal/segment -count=1
```

Expected: all PASS.

- [ ] **Step 5: Lint and format**

Run: `gofmt -l internal/node pkg/journal` (expect no output), `go vet ./internal/node ./pkg/journal/...` (expect no output), `test/grafana-dashboards.sh` (expect `ok: 7 dashboards`).

- [ ] **Step 6: Commit any formatting fixups**

```bash
git add -A && git commit -m "chore: formatting" || true
```

---

### Task 6: Open the PR

- [ ] **Step 1: Read the PR instructions**

Read `.github/instructions/pr-opening.instructions.md` and follow it (base branch, title, description, assignee `didimelli`, no auto-merge unless asked).

- [ ] **Step 2: Push and open the PR**

Target `feat/journal-dashboard-multi-journal` (PR #8121's branch). Title: `feat(observability): export journal spare targets and version bound`. Body: summarize the three issues, the new series, the dashboard changes and the test; note the dependency on #8121; no "unverified"/"unknown" claims; no AI attribution.