# Epic 2: Test foundations
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §2.6, §11.0–§11.7 (foundations, model and suites; rows belong to their epics); [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §7.1, §7.2; [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md) §11.1–§11.2; [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §4.7–§4.9, §4.11; plan §1.4, §1.5 rules 1, 4, 8, §5 Epic 2, §6.1.
**Track:** the team.
**Epic 2 estimate: 5 subtasks, 16 man-days.**
**Depends on:** **S1** (E1's frozen surface and stubs).
**Blocks:** **S2** and all testing in E3–E9; the model, hooks and wrappers serve E3–E11.
## 1. Goal
Epic 2 delivers the test foundations with no red known-failure file: `gctest`, fault wrappers, the Group B model/driver/crash seam/shrink and `metadatatest` helpers.
**At the end of the epic:**
- `gctest` compiles and tests pass with one `sim.TestClock`, real dependencies and `internal/prof` checks (T2.2); every named fault fires in its own test (T2.1); model invariants pass self-tests; the driver restarts a child process at crash hooks and shrinks failures (T2.3, T2.4);
- `metadatatest` helpers land for E3/E4 (T2.5); no E2 test needs E3/E9 bodies.
### 1.1 In scope
`internal/gc/gctest`; Group B model, driver, crash seam and shrink; kind-3 wrappers in `pkg/remote/memory` and RFC 4's fault transport; `metadatatest` helpers; suite placement and no-`known.yaml` rule.
### 1.2 Out of scope
- Real `Blocks` model run and rows: E3, E4; `Keys` wiring: E9; source hooks/fuzz targets/benchmarks: E3–E11; rows deferred by plan §6.1 stay out.
### 1.3 Names used here
- **E2**, this epic: test foundations; **S1**, interfaces frozen: E1's end; **S2**, test foundations built: the end of this epic; **E1**, interfaces; **E3, E4**, block metadata; **E5**, GC service core; **E6**, compactor; **E7**, collection and audit; **E8**, remote/syncer/scheduler seams; **E9**, transforms retirement; **E10**, node composition; **E11**, E2E green.
## 2. How the general rules apply
The rules are those of [RFC 9's plan §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `gctest` verified composition and real metadata backends; RFC 29 §4.11 kinds 2/3 only |
| rule 2, fuzz tests where relevant | none | no decoder here; seeds/targets are E3–E7's |
| rule 3, observability follows RFC 25 | none | adds no series, span or condition |
| rule 4, profiling ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | every test/self-test runs under `internal/prof` |
| rule 5, public interface and internals | all | tests assert at wrapper/model/driver APIs and consuming layer |
| rule 6, known failures shrink | all | no `known.yaml` in `unit`/`integration`; self-tests land green |
| rule 7, v2 ignores v1 and imports only contracts | T2.2, T2.5 | test packages compose implementations; no production code |
| rule 8, real dependencies for properties of those dependencies | all | real Badger/FDB backends, real syncer/`Store`, real carver, memory store wrapper, fault transport in integration |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T2.1–T2.4 | `decision:` markers for §4's D1–D2; hooks from `export_test.go` |
| rule 10, a test must be able to fail | all | planted fault, invariant violation or missing hook fails |
| rule 11, a symbol is exported only if the RFC's interface uses it | T2.2, T2.5 | test-support packages only; no production export |
| rule 12, each subtask creates only what it declares | all | helpers land with their consumer; E3/E9 wire real `Blocks`/`Keys` |
## 3. Requirements and invariants
Every obligation RFC 9 §11 and the named sources place on these foundations.
**Composition, doubles and wrappers**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `gctest` composes `Blocks` over real metadata on Badger in memory, `Remote` over memory, `Syncer`/`Flow` over real syncer/`Store`, `Keys` over `keystest`/memory store; one `sim.TestClock`, `internal/prof` checks; real `Blocks` E3's, `Keys` E9's | MUST | RFC 9 §2.6, §11.0; plan §1.4, §5 Epic 2 | T2.2 |
| R2 | Doubles are RFC 29 §4.11 kinds 2/3; verified in-memory implementations pass the same conformance suite; external systems run real in integration | MUST | RFC 29 §4.11; plan §1.4 | T2.1, T2.2 |
| R3 | No canned stub, call-recording fake, double without conformance suite or package-level swap; hooks are per-instance from `export_test.go`, never answering for code | MUST NOT | RFC 29 §4.11; RFC 9 §11.2 | T2.1, T2.2, T2.4 |
| R4 | Model run in `unit`; fault races in `integration`; `unit`/`integration` keep no `known.yaml` and E2 adds no entry | MUST NOT | RFC 9 §11 suites; RFC 29 §4.7; plan §1.4, rule 6 | T2.1, T2.2, T2.3, T2.4, T2.5 |
| R5 | Kind-3 wrappers in memory's wrapper and RFC 4's fault transport drive each RFC 9 §11.3 fault in its own test | MUST | RFC 9 §11.3; RFC 4 §7.2; plan §1.4, §5 Epic 2 | T2.1 |
| R6 | Wrappers never answer success or report a setting the service lacks; no-fault path passes through | MUST NOT | RFC 4 §7.2; RFC 29 §4.11 | T2.1 |
| R7 | Reference model holds per namespace refs (live/history/parked), reverse keys, chunk counts/blocks, block `live`/`dead`/state/carried, intents and object set | MUST | RFC 9 §11.2 | T2.3 |
**Model, driver, rig rules and helpers**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R8 | Five invariants pass after every step: no loss, no leak, counts equal index, index equals derivation, state machine | invariant | RFC 9 §11.2 | T2.3 |
| R9 | Driver generates every operation family RFC 9 §11.2 lists and applies each to system and model | MUST | RFC 9 §11.2; plan §1.4 | T2.4 |
| R10 | Every transition has a crash hook; driver kills/restarts a child process and continues, covering §11.2's hook list (sites E3–E9) | MUST | RFC 9 §11.2 | T2.4 |
| R11 | Failing sequences are shrunk to a minimal regression case | MUST | RFC 9 §11.2 | T2.4 |
| R12 | Rig rules: no single-process rig for §2.1, no synthetic-only input, no crash-only rig for §3.1, no non-interleaved run for Group A; at least one check per group carves real content | MUST NOT | RFC 9 §11.5; RFC 9 §11.1; plan rule 8 | T2.1, T2.2, T2.4 |
| R13 | Trash/verification do not stand in for counts: Group A/B run retention zero, and once verification disabled; model/driver self-test fixes retention zero | MUST NOT | RFC 9 §11.5 | T2.3, T2.4 |
| R14 | `metadatatest` gains durable and race helpers E3/E4 use; every `Blocks` conformance check runs against every metadata backend | MUST | RFC 9 §11.0, §11; RFC 6 §11; plan §1.4, §5 Epic 2 | T2.5 |
R4 is enforced by the suite registry's lack of `known.yaml`; multi-holder §2.1 rows stay in plan §6.1.
## 4. Decisions this epic takes
- **D1, `gctest` composes real dependencies and verified in-memory doubles under one clock** (plan §1.4; RFC 29 §4.11). Prior art: `pkg/syncer/syncertest`, `pkg/remote/remotetest`, in repo. `decision:` at `internal/gc/gctest/gctest.go`.
- **D2, model/driver oracle, per-instance crash hooks and kind-3 wrappers** (RFC 9 §11.2; RFC 29 §4.11; RFC 4 §7.2). Prior art: RFC 6 §11.1 model driver; `pkg/remote/memory.Wrapper`, in repo. `decision:` at model, hook seam and wrapper effects.
## 5. Target tree
```text
internal/gc/gctest/  gctest.go T2.2; model.go T2.3; driver.go T2.4; gctest_test.go T2.2-T2.4
pkg/remote/{memory/wrap.go,s3/s3fault}  T2.1  named kind-3 faults; no-fault pass-through
pkg/metadata/metadatatest/{durable,races}.go  T2.5  durable and race helpers for E3/E4
```
## 6. Subtasks
### T2.1 Kind-3 fault wrappers
**Subtask T2.1 estimate: 2.75 man-days.**
- **Track:** the team. **Depends on:** S1. **Covers:** R2, R4, R5, R6, R12. **Deliverables:** memory wrapper effects and `s3fault` extensions for the named faults; per-fault tests; consumed by T2.2, E5–E8, E11. **Acceptance criteria:** each fault fires and no-fault matches underlying store/transport; wrapper never answers success; failing write leaves process running. **Tests:** per-fault with planted absent-fault failure; conformance through wrapper; real transport; no other double. **Rules:** rules 1, 6, 8, 9, 10, 12.
### T2.2 `gctest` verified composition
**Subtask T2.2 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T2.1. **Covers:** R1, R2, R3, R4, R12. **Deliverables:** `internal/gc/gctest/` verified composition, one `sim.TestClock`, `internal/prof` checks, real-carver self-test; consumed by E3–E11. **Acceptance criteria:** compiles and tests pass; one clock; no leaks; conformance suites pass; no E3/E9 bodies. **Tests:** real-carver self-test, `prof.Watch`, shared clock pointer, conformance through composition. **Rules:** rules 1, 3, 4, 5, 8, 10, 11, 12.
### T2.3 Group B reference model
**Subtask T2.3 estimate: 4 man-days.**
- **Track:** the team. **Depends on:** none. **Covers:** R4, R7, R8, R13. **Deliverables:** `model.go`: RFC 9 §11.2 state, five invariants and self-test sequence; consumed by T2.4 and E3–E9. **Acceptance criteria:** self-test mutates every state category; each invariant fails on a planted violation; retention zero enforced. **Tests:** randomized self-test with one planted violation per invariant. No double; model is oracle. **Rules:** rules 1, 5, 9, 10, 12.
### T2.4 Random-sequence driver, crash-hook seam and shrink
**Subtask T2.4 estimate: 4 man-days.**
- **Track:** the team. **Depends on:** T2.2, T2.3. **Covers:** R3, R4, R9, R10, R11, R12, R13. **Deliverables:** `driver.go`: §11.2 operation families, per-instance crash hook (`export_test.go`), child-process kill/restart, shrink helper; consumed by E3–E9. **Acceptance criteria:** sequence runs against system/model; crash restarts child; planted failure shrinks; unreached hook fails; retention zero. **Tests:** shrink, child-process crash, unreached-hook, failing-write-continues, retention-zero config. **Rules:** rules 1, 4, 5, 8, 9, 10, 12.
### T2.5 `metadatatest` durable and race helpers
**Subtask T2.5 estimate: 2.25 man-days.**
- **Track:** the team. **Depends on:** none. **Covers:** R4, R14. **Deliverables:** `durable.go`, `races.go` helpers for E3/E4 over Badger memory/disk and FoundationDB where it runs. **Acceptance criteria:** self-test over available backends; every `Blocks` row can run through the shared suite. **Tests:** helper self-test; planted lost write and planted race fail (catches missing reopen/overlap); real backends, no double. **Rules:** rules 1, 4, 8, 10, 12.
## 7. Order of work
```mermaid
flowchart TD
  S1(["S1 interfaces frozen"]):::sync --> T2_1["T2.1 Fault wrappers"]
  T2_1 --> T2_2["T2.2 gctest composition"] --> T2_4["T2.4 Driver, crash seam and shrink"]
  T2_3["T2.3 Reference model"] --> T2_4
  T2_4 --> S2(["S2 test foundations built"]):::sync
  T2_5["T2.5 metadatatest helpers"] --> S2
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T2.1, T2.2 | 5.75 | — | wrappers and verified composition |
| 2 | T2.3, T2.4 | 8 | PR 1 | model, driver, crash seam and shrink |
| 3 | T2.5 | 2.25 | — | `metadatatest` helpers, parallel with PR 2 |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- E2 self-tests need no E3/E9 bodies (plan §5 Epic 2); first real `Blocks` model run is E3's and `Keys` wiring E9's.
- Crash-hook signature and IDs are chosen in T2.4; missing E3–E9 sites stay open until those epics land; re-home/adoption hooks stay deferred by plan §6.1.
