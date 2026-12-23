# Epic 7: GC service: collection and audit
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §5.1–§5.4, §6, §6.1–§6.4, §8, §10, §11.1, §11.2, §11.3, §11.4, §11.7; [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md) §2.6, §7.5.
**Track:** B.
**Epic 7 estimate: 6 subtasks, 17 man-days.**
**Depends on:** S4; E5; S5.
**Blocks:** S6 (with E5 and E6), then E10.

---
## 1. Goal
Epic 7 builds RFC 9 §5–§6's collector and auditor sources. **At the end of the epic:** abandoned intents collect first; the listing backstop merge-joins only in a proven namespace with complete enumeration; audit covers records per period, derives its rate and raises `gc_audit_behind`; the hold trips and clears with `gc_hold`; Lost refs report/count in `gc_lost_refs`; series, spans and rows pass.
### 1.1 In scope
Collector source, listing merge-join, proven-namespace checks, listing retirement, auditor coverage/rate, full vs incremental passes, cursors, hold trip/clearing, Lost refs/conditions, collection/audit metrics and spans, rows.
### 1.2 Out of scope
Metadata audit/collection transactions (`Audit`, `Recount`, `Names`, `RetireUnrecorded`, corrections, lowering, cursors, Lost-drop paths, `SetHold`, `AbandonSuperseded`), GC lifecycle/scheduler/claim/deleter (`E5`), node wiring/settings/alerts, §11.6 benchmarks/soak.
### 1.3 Names used here
- **E4**, block metadata: audit transactions, Lost-drop recorder.
- **E5**, GC lifecycle; **E6**, compactor sibling; **E10**, node wiring.
- **S4**, block metadata built; **S5**, component seams built; **S6**, GC service built.
- **D2**, plan §4.2 decision: metrics sink and metadata recorder.
## 2. How the general rules apply
Rules are those of [the GC plan's §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and exact title, not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, **Independent unit tests** ([Writing tests](../CLAUDE.md#writing-tests)) | all | `gctest` composition and real metadata/remote/fault dependencies per RFC 9 §2.6 |
| rule 2, **Fuzz tests where relevant** | T7.2 | RFC 9 §11.7 listing merge-join target; seeds `unit`, target registered in `test/suites.yaml`'s nightly `fuzz` suite and `test/fuzz-weekly/tests.txt` with owner; T7.2 splits the `fuzz` cell or `fuzz-weekly` owner shard when adding it overflows the limit |
| rule 3, **Observability follows RFC 25** | T7.4, T7.5 | `Deps.Metrics` sink (D2) and RFC 9 §10 collection/audit series, spans, conditions |
| rule 4, **Profiling** | T7.2, T7.4, T7.6 | `internal/prof` leak checks; cost assertions on merge-join and page reads |
| rule 5, **Public interface and internals** | all | consumer-layer tests under `-race` ([Verifying a change](../CLAUDE.md#verifying-a-change)) |
| rule 6, **Known failures shrink** | all | RFC 9 rows land green with their subtask; no `known.yaml` |
| rule 7, **v2 ignores v1 and imports only contracts** | all | `arch_test.go`; only contracts in production code |
| rule 8, **Real dependencies for properties of those dependencies** | T7.3, T7.5, T7.6 | real metadata store, RFC 4 store/wrapper, real carver/chain |
| rule 9, **Code comment conventions** ([Code comments](../CLAUDE.md#code-comments)) | all | `decision:`/`ponytail:` markers at sites (§4) |
| rule 10, **A test must be able to fail** | all | §6 Tests cites the row/cases it checks |
| rule 11, **A symbol is exported only if the RFC's interface uses it** | all | frozen surface; helpers unexported |
| rule 12, **Each subtask creates only what it declares** | all | Deliverables name their consumers |
## 3. Requirements and invariants
Binding obligations; metadata transactions are out of scope (§1.2).
**Collection**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Correctness never depends on collection (a deployment never running it only leaks); two sources: abandoned intents primary, listing backstop rare | MUST NOT | RFC 9 §5.2 | T7.1, T7.2 |
| R2 | Superseded intent abandoned in one transaction deleting it and writing the name's block record `retired` due after put-bound wait; GC never abandons a live writer's intent however old | MUST | RFC 9 §5.2, §5.4 | T7.1 |
| R3 | Listing backstop merge-joins listing pages with ordered `B‖ns‖`/`I‖ns‖` scans: transaction only for a listed name in neither, one sequential scan each, memory bounded | MUST | RFC 9 §5.2 | T7.2 |
| R4 | Every pass lists from zero `Cursor`, keeps no walk cursor, restarts a stopped pass and `Names` follows listing names; GC never reads a `Cursor` | MUST | RFC 9 §5.2 | T7.2 |
| R5 | Listing retirement MUST NOT run without RFC 6 §2.6 keyspace proof verified from config, claim held by this installation, and complete enumeration; failed/skipped listing stops backstop for whole namespace | MUST NOT | RFC 9 §5.3 | T7.3 |
| R6 | Listed name with neither intent nor record gets block record `retired` with empty chunk list and `not_before` = store time in a transaction finding neither; modification time never consulted | MUST | RFC 9 §5.4 | T7.3 |
| R7 | RFC 9 §11.1 "namespace" and §11.3 listing-lag rows | test row | RFC 9 §11.1, §11.3 | T7.2, T7.3 |
| R8 | RFC 9 §11.4 "intents collect crashes" row | test row | RFC 9 §11.4 | T7.1, T7.6 |
| R9 | `gc_collection_total`, `gc_intents_stale`, span `gc.collect`, source `gc_collect`, refusal logs store at `Warn` | MUST | RFC 9 §10 | T7.1, T7.2, T7.3 |
**Audit, hold and Lost refs**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R10 | Audit covers every record per `gc.audit.period` and changed refs incrementally; full forward pass per `gc.audit.forward_period` replaces last incremental; forward reads bounded by change; above-cap rate or missed range raises `gc_audit_behind`; `gc_audit_coverage_age_seconds` and cursor resume (metadata owns walk/records) | MUST | RFC 9 §6, §6.1, §10 | T7.4 |
| R11 | RFC 9 §11.4 "forward reads" and "coverage" rows | test row | RFC 9 §11.4 | T7.4 |
| R12 | More than `gc.hold_threshold` low-count mismatches since the later of the current audit period's start and this process's start — counted from audit low mismatches and refused verifications (`MarkResult.Refused`) — trigger `SetHold(true)` from T5.1's tally and set `gc_hold`, deleter stops, retire/resurrect continue; T7.5 resets the tally at each new audit period, clears `SetHold(false)` after a full audit period that began after both the hold was set and this process started completes under the threshold, and clears `gc_hold` on last reason; tally is in GC's memory, resets at process start, and every delete still passes §3.5 verification until the hold is set | MUST | RFC 9 §6.4, §10 | T7.5 |
| R13 | Lost refs report file/offset and raise `gc_lost_refs` until last drop (never acknowledgement); `retired` record raises count/resurrects; dropping never wedges and E4's metadata recorder increments `gc_lost_refs_dropped_total` | MUST | RFC 9 §6.3, §10 | T7.5, T7.6 |
| R14 | `gc_audit_mismatches_total` (`kind`/`direction`; low/lost alert), zero-exported counters, `gc_pass_seconds` `op=audit`, span `gc.audit`, source `gc_audit`, `Error` logs | MUST | RFC 9 §10 | T7.4, T7.5 |
| R15 | RFC 9 §11.4 "no intervention", §11.2 collection/audit invariants, §11.7 "listing merge-join" fuzz target | test row | RFC 9 §11.2, §11.4, §11.7 | T7.2, T7.5, T7.6 |
## 4. Decisions this epic takes
- **D1, D4.** Trip tally is in-memory per namespace in GC (declared in E5 T5.1) and resets at process start and each new audit period; it counts audit low mismatches and the deleter's `MarkResult.Refused` and calls `SetHold(true)` on crossing, while T7.5 clears `SetHold(false)` after a full period beginning after both hold and process start and owns `gc_hold` (RFC 9 §6.4; `decision:` marker); Lost condition re-derives from audit/drop notices (no §7.2 row; `decision:` marker). Prior art: circuit-breaker counters reset on restart (Hystrix, from memory); none found for Lost.
- **D2, D3.** Proof each pass with refuse-on-doubt (`View.Scoped` fixed, claim each pass, complete enumeration; markers) and no modification-time guard (RFC 9 §5.4 marker); metrics through `Deps.Metrics` resolved once (D2); `gc_lost_refs_dropped_total` is recorded by E4's metadata transactions (D3). Prior art: in-repo `Metrics(reg)`/recorders; none found for proof.
## 5. Target tree
```text
internal/gc/collector.go  T7.1, T7.2, T7.3  intents, merge-join, proof and listing retirement
internal/gc/auditor.go    T7.4, T7.5        scheduling, coverage, trip and Lost condition
internal/gc/metrics.go    T7.1, T7.4, T7.5  collection/audit series and spans
```
## 6. Subtasks
### T7.1 Collector source and abandoned intents
**Subtask T7.1 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S4; E5. **Covers:** R1, R2, R8, R9. **Deliverables:** `collector.go` source on scheduler, `AbandonSuperseded` path per RFC 9 §5.2/§5.4 and §10 series/span (consumed T7.2/T7.3).
- **Acceptance criteria:** R1, R2, R8, R9. **Tests:** `gctest` clock/scheduler: superseded vs live-writer intent, §11.4 "intents collect crashes", metric labels/zero. **Rules:** §2.
### T7.2 Listing merge-join backstop
**Subtask T7.2 estimate: 3 man-days.**
- **Track:** B. **Depends on:** T7.1. **Covers:** R1, R3, R4, R7, R9, R15. **Deliverables:** `collector.go` merge-join per RFC 9 §5.2 (zero `Cursor`, restart, candidates to T7.3) and §11.7 fuzz target registered in both fuzz files (splitting its fuzz cell or weekly shard if full).
- **Acceptance criteria:** R1, R3, R4, R7, R9, R15. **Tests:** §11.7 fuzz target; `gctest` lagged listing, mid-pass restart, read/allocation bound (no double). **Rules:** §2.
### T7.3 Proven namespace and listing retirement
**Subtask T7.3 estimate: 3 man-days.**
- **Track:** B. **Depends on:** T7.2; E5. **Covers:** R5, R6, R7, R9. **Deliverables:** proof gate per RFC 9 §5.3–§5.4 (`View.Scoped`, claim held, complete enumeration), `RetireUnrecorded` call and `Warn` log (consumed T7.6).
- **Acceptance criteria:** R5, R6, R7, R9. **Tests:** `gctest` + RFC 4 memory store/fault wrapper: §11.1 "namespace", §11.3 listing lag, proof refusals, mtime ignored. **Rules:** §2.
### T7.4 Auditor source, coverage and derived rate
**Subtask T7.4 estimate: 3.5 man-days.**
- **Track:** B. **Depends on:** S4; E5. **Covers:** R10, R11, R14. **Deliverables:** `auditor.go` source per RFC 9 §6, §6.1, §10 (pass choice, cursors, coverage gauge, derived rate/`gc_audit_behind`, series/span) consuming `Audit` (consumed T7.5/T7.6).
- **Acceptance criteria:** R10, R11, R14. **Tests:** `gctest` clock/scheduler: §11.4 "forward reads"/"coverage", period/cursor/rate cases, labels/zero/leak. **Rules:** §2.
### T7.5 Hold trip and Lost refs
**Subtask T7.5 estimate: 3 man-days.**
- **Track:** B. **Depends on:** T7.4; T5.1, T5.6. **Covers:** R12–R15. **Deliverables:** `auditor.go` adds audit lows to T5.1's per-namespace tally and resets it at each new audit period (T5.1's tally calls `SetHold(true)` on crossing), owns clearing `SetHold(false)` after a period begun after hold and process start and `gc_hold`, and Lost report/condition per RFC 9 §6.3–§6.4, §10 (markers D1/D4; consumed T7.6).
- **Acceptance criteria:** R12–R15. **Tests:** `gctest` with metadata transactions: §11.4 "no intervention", Lost reporting/clearing on drop, threshold boundary from audit and refused verifications (refusal crossing calls `SetHold(true)`), low counts split across two periods do not trip, trip then restart mid-period keeps hold until a full period begun after hold and restart completes under threshold, restart-missed trip still verifies per block, labels/zero. **Rules:** §2.
### T7.6 Collection/audit crash conformance and invariants
**Subtask T7.6 estimate: 2 man-days.**
- **Track:** B. **Depends on:** T7.1, T7.2, T7.3, T7.4, T7.5; S5. **Covers:** R8, R13, R15. **Deliverables:** crash hooks and conformance rows for §11.2/§11.4/§11.7 (consumes all earlier subtasks).
- **Acceptance criteria:** R8, R13, R15. **Tests:** §11.2 model with hooks, §11.4 intents crash, Lost drop no-wedge; `-race`/leak. **Rules:** §2.
## 7. Order of work
```mermaid
flowchart TD
  S4(["S4 block metadata built"]):::sync & E5["E5 GC lifecycle"]:::dep --> T7_1["T7.1 Collector and intents"]
  T7_1 --> T7_2["T7.2 Listing merge-join"] --> T7_3["T7.3 Proof and listing retirement"]
  E5 --> T7_3
  T7_3 --> C1(["after T7.3: collection usable"]):::sync
  S4 & E5 --> T7_4["T7.4 Auditor coverage and rate"]
  T7_4 --> T7_5["T7.5 Hold trip and Lost refs"]
  T5_1["T5.1 Tally"]:::dep & T5_6["T5.6 Deleter"]:::dep --> T7_5
  T7_1 & T7_2 & T7_3 & T7_4 & T7_5 & S5(["S5 component seams built"]):::sync --> T7_6["T7.6 Crash conformance and invariants"]
  classDef dep stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
Checkpoint after T7.3: collection usable end to end; audit branch T7.4–T7.5 runs in parallel and converges at T7.6.
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T7.1, T7.2, T7.3 | 8.5 | — | collector source, merge-join, proof and listing retirement |
| 2 | T7.4, T7.5 | 6.5 | — (parallel with PR 1) | auditor scheduling, coverage, trip and Lost conditions |
| 3 | T7.6 | 2 | PR 1, PR 2 | crash hooks, model invariants and remaining rows |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- RFC 9 §6.4: the trip tally lives in E5 T5.1 and resets at process start and each new audit period; T5.6 feeds `MarkResult.Refused`, T5.1 calls `SetHold(true)` on crossing, and T7.5 adds audit lows, resets per period and clears `SetHold(false)` only after a full period begun after hold and process start.
- `gc_lost_refs` can clear on restart because D4 re-derives it from audit/drop notices; RFC 9 §10 clears it only when the last Lost ref is dropped. A persisted Lost-ref record row (or §10 amendment) is a follow-up.
- Listing backstop order: run the listing and `Names` scans as two passes, or keep a capped candidate set for a listed name; choose by the merge-join allocation bound (T7.2) and record a `decision:` marker.
- RFC 9 §12 items 2–3 and §6.1 settle audit/forward periods and `gc.hold_threshold` defaults; values stay proposed with markers.
