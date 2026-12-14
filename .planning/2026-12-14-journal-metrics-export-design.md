# Journal metrics export: spare targets, version bound, dashboard tie-in

Date: 2026-12-14
Issues: #7813, #7814, #7872 (all in one PR; no follow-up issues)
Base: stacked on PR #8121's branch `feat/journal-dashboard-multi-journal`

## Intent

The journal dashboard can draw spare levels and `versions_left`, but not the
bounds those levels are meant to reach, so saturation cannot be drawn as a
ratio. Export the missing figures, wire them into the dashboard, and add the
Go test that keeps the dashboards tied to the exported series and to their own
override matchers.

## Goals

- `dittofs_journal_spares_target`, `dittofs_journal_headroom_spares_target`,
  `dittofs_journal_reconcile_spares_target` exported from the pool's actual
  targets.
- `dittofs_journal_version_limit` and `dittofs_journal_next_version` exported
  from the version counter.
- The journal dashboard shows the version counter and its moving bound as
  neutral numbers, keeps `versions_left` as the exhaustion signal, and shows
  spare levels beside their targets.
- A Go test parses `journal.json` and `journal-traces.json` and asserts:
  1. every `dittofs_journal_*` name (less `_bucket`) is a series
     `internal/node/stats.go` declares;
  2. every `byName`/`byRegexp` field-override matcher matches at least one
     `legendFormat` in its own panel, with `{{journal}}` filled in;
  3. every TraceQL query's string literals are valid to the rule Tempo's lexer
     applies to them (`strconv.Unquote`).

## Non-goals

- A repack-reserve target: no reserve *level* in segments is exported to
  compare it against (`repack_reserve_bytes` is bytes, not spares).
- A spare-pool ratio panel: the Limits row's bar chart shows levels and
  targets side by side; the ratio is left to the reader.
- A version saturation ratio: the limit is a moving block mark
  (`limitTarget = max(last, next) + block`), so `next/limit` tends to 1 on a
  healthy journal. The dashboard shows it as a neutral number and keeps
  `versions_left` as the alert.
- Full TraceQL parsing. Grafana validates TraceQL in the editor and Tempo at
  query time; the gap is the provisioned JSON, which no human re-types. The
  lexer's string rule is what catches the `journal\.$op$` class of bug, so
  string literals are validated with it and the rest of the grammar is left to
  Grafana/Tempo.

## Constraints

- One PR for all three issues; no follow-up issues.
- Stack on #8121 so the dashboard edits apply to its reworked `journal.json`
  and #8121 stays independent of this change.
- `journal.Stats` field-coverage reflection test: every new field needs a
  series or an exclusion; the datapath `statsUnserved` test needs an entry or
  a scenario for every new field.
- No new dashboard drift: the override/legend test must pass on the final
  `journal.json`.

## Approaches considered

1. **Targets from the pool (chosen).** `Pool.Targets()` returns the immutable
   targets the pool was built with; `datapath.Stats` carries them;
   `journal.Stats` mirrors them; the exporter adds three gauges. This is the
   authoritative source: the datapath recomputes the headroom target and may
   override the content target, so `buildTargets(s)` at open is not the value
   the pool runs with.
2. Targets from `journal.Open`'s settings. Rejected: it misses the datapath's
   headroom recomputation and the content override, so the exported bound
   could disagree with the pool.
3. Export only the two targets #7813 names (content, reconcile), skipping
   headroom. Rejected: `Targets.Headroom` is a distinct target and the
   dashboard shows `headroom_spares_short` against it.

For the version pair, export both `VersionLimit.Counter` and
`NextVersion.Counter` (epoch is always zero in this format) rather than a
single used/limit pair: the issue allows either, and the raw pair keeps the
export faithful to `Stats`.

For TraceQL validation, three options were considered:

1. `text/scanner` + `strconv.Unquote` over the query's string tokens
   (chosen). Tempo's lexer does exactly this for string tokens — verified at
   v1.5.0 and v2.10.11 — so the check is behaviorally identical for the bug
   class, with no dependency.
2. `github.com/grafana/tempo/pkg/traceql` at v1.5.0, parsing each extracted
   literal in a synthetic `{ name = <literal> }` query. Rejected: Tempo's v2
   module path is unimportable (its `go.mod` keeps the v1 path) and the v1
   parser rejects the `span:` intrinsics, so the official package would be
   used only for a rule the standard library already provides.
3. A standalone third-party TraceQL parser. Rejected: the available one is a
   zero-star fork and does not build against its own pinned dependencies.

## Design

Exporter (`internal/node/stats.go`, `pkg/journal`):

- `segment.Pool.Targets() Targets` returns the pool's immutable targets.
- `datapath.Stats` gains `SparesTarget`, `HeadroomSparesTarget`,
  `ReconcileSparesTarget int`, filled in `Core.Stats` from the pool.
- `journal.Stats` gains the same three fields, mapped in `statsFrom`.
- `journalGauges` gains `spares_target`, `headroom_spares_target`,
  `reconcile_spares_target`, `version_limit`, `next_version`; the
  `VersionLimit`/`NextVersion` exclusions are removed.
- `statsSnapshot` and `TestStatsFromDistinct` carry distinct sentinels for
  the new fields; the datapath `statsUnserved` table names the reconcile
  target (zero in the test core; the "headroom" scenario serves the headroom
  target) and a focused test drives all three from `coreOptions.targets`.
- Naming: the spare series are `_target`, not `_limit`. RFC 25 §2.2 reserves
  `_limit` for a value that bounds a measured metric, and the pool's content
  goal can exceed its target (`contentGoalLocked`:
  `max(target-slack, pending) + max(held, opening)`), so the target is a level
  the pool works back to, not a ceiling on `Spares`. `version_limit` is a true
  bound — no version is issued at or above it — and keeps `_limit`.

Dashboard (`journal.json`, on top of #8121):

- Panel 5 stays the "Versions left" stat: the engine keeps the limit a block
  ahead of use, so this level is the exhaustion signal.
- New panel 26, "Version counter", shows `next_version`, `version_limit` and
  `next/limit` as neutral numbers with no saturation thresholds. The ratio is
  absent when the limit is zero, which means no version may be issued and
  writes are refused.
- Panel 7 ("Spares and segments") gains `Spares target`, `Reconcile target`,
  `Headroom target` rows.
- Panel 15 ("Segment and spare levels") gains the three target series as
  lines.

Test (`internal/node/journaldash_test.go`):

- Parses both dashboard files with small local JSON structs; walks rows'
  nested panels.
- Series check: every `dittofs_journal_[a-zA-Z0-9_:]+` in panel expressions
  and templating queries, minus a `_bucket` suffix, must be a key of
  `journalDescs`.
- Override check: for each panel, fill `{{journal}}` in non-empty
  `legendFormat`s with the test journal's hex id; each `byName` matcher must
  equal one, each `byRegexp` matcher must match one. Panels whose targets
  carry no `legendFormat` name their fields through transformations
  (`labelsToFields`/`groupingToMatrix`), so there is no legend to drift and
  they are skipped.
- TraceQL check: for each `queryType: traceql` target, extract string tokens
  with `text/scanner` and validate each with `strconv.Unquote`, the rule
  Tempo's lexer applies to a string token; an invalid escape fails the test
  naming the panel and token.

## Verification

- `go test ./internal/node ./pkg/journal ./pkg/journal/internal/datapath`
  (targeted) and `go test ./pkg/journal/internal/segment`.
- `test/grafana-dashboards.sh`.
- Mutation checks: temporarily add a bogus `dittofs_journal_*` name, a
  `byName "{{journal}} …"` matcher, and a `\\.` TraceQL escape to the
  dashboards; each new assertion must fail on its own message, then revert.
- `go vet` on the touched packages; `gofmt`.
