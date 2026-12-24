# Epic 11: E2E green
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §3.7, §4.4, §7.3, §8, §11.4, §11.6, §11's suites paragraph, §12; [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §15.2; [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §4.1, §4.3, §4.7–§4.9, §4.11; [RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §6.2, §9 R13; [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B; [RFC index](../docs/internals/rfcs/rfc-index.md) "Recording results" and "Test tiers"; plan §1.4, §1.5 rules 1, 4, 6, 8, §5 Epic 11, §6.1.
**Track:** the team.
**Epic 11 estimate: 5 subtasks, 14 man-days.**
**Depends on:** **S7** (E10's node composition built); the RFC 8 offload plan's node-composition sync point and epics 16, 17 for through-node rows and values.
**Blocks:** release; no later epic.
## 1. Goal
Epic 11 runs the benchmarks, scale, soak and composed-node checks and closes the measurement items.
**At the end of the epic:**
- `gc-bench` is registered with its CI tag, nightly tier and dedicated-host need, its `soak` option manual with `[linux]`, and RFC 9's suites paragraph amended (T11.1); §11.6 gating rows meet targets and `report` rows are recorded (T11.2–T11.4);
- §11.4's no-scan, born-dead, deletion-storm and I7 rows, #8611's composed-node halves and RFC 8 §15.2's drift row pass through the composed node and real carver (T11.3);
- §12 items 1–3, 5, 6 and the unmeasured constants are measured or confirmed and recorded with the RFC index's benchmark fields; no known failure remains (T11.5).
### 1.1 In scope
Suite/CI/docs registration; the §11.6 harness and rows; §11.4 remaining rows; composed-node halves of #8611 and RFC 8 §15.2's drift row; §12 measurements and unmeasured constants; results records and site updates.
### 1.2 Out of scope
- §11.6 rows deferred by plan §6.1 (`resurrection`, partition scaling) and born-dead's "fully adopted" clause; snapshot legs deferred by plan §6.1 (RFC 26 file restores, re-home, snapshots): the soak's snapshot workload and the "Delete a snapshot" half of §11.4's deletion-storm row; §11.1/§11.3/§11.7 and §11.2's model belong to E2 and E3–E9; §11.4 rows E6/E7 own; #8611 core rows are E3/E5/E6's.
- Harness/runner changes beyond the suite entry, tag, tier and dedicated-host need (RFC 29 §4.9–§4.10); production fixes from a measured finding are follow-up work.
### 1.3 Names used here
- **S7**, node composition built: E10's end state; **E10**, node composition; **E11**, this epic: E2E green; **E2**, test foundations; **E3, E4**, block metadata; **E5**, GC service core; **E6**, compactor; **E7**, collection and audit; **E8**, remote/syncer/scheduler seams; **E9**, transforms retirement; **E3–E9**, the middle epics and their rows.
## 2. How the general rules apply
The rules are those of [RFC 9's plan §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | composed node, real carver/metadata backend, RFC 9 §11.6 emulator; no test double |
| rule 2, fuzz tests where relevant | T11.1 | no new decoder; checks every GC target is registered by its epic (each registering subtask splits a full `fuzz` cell or `fuzz-weekly` owner shard) |
| rule 3, observability follows RFC 25 | T11.2–T11.5 | reads existing `gc_`/scheduler series and conditions; adds none |
| rule 4, profiling ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | tests/benchmarks under `internal/prof`; hot-path allocation/cost assertions |
| rule 5, public interface and internals | all | assertions at composed node, carver and recorded reports |
| rule 6, known failures shrink | T11.1, T11.5 | no `known.yaml` added; no known failure remains |
| rule 7, v2 ignores v1 and imports only contracts | all | no production code; test code composes implementations |
| rule 8, real dependencies for properties of those dependencies | all | reference box, real metadata backend/carver/node, emulator over real transport |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T11.1, T11.5 | `decision:` markers for D1–D3; site notes updated on settled values |
| rule 10, a test must be able to fail | all | planted break/missed target fails; a row not run fails |
| rule 11, a symbol is exported only if the RFC's interface uses it | all | test/benchmark code only |
| rule 12, each subtask creates only what it declares | all | suite entry and each row's test land with its subtask |
## 3. Requirements and invariants
Every obligation RFC 9 §11–§12 and the named sources place on these runs and records.
**Suite, run rules and §11.6 rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `gc-bench` suite with `soak` option registered in `test/suites.yaml` (group/tag/tier; `gc-bench` `needs: [linux, host:dedicated]` so the dedicated host's nightly `dt run --tier nightly --place dedicated` runs it and the hosted plan select does not; `soak` `needs: [linux]` so it can run on its own); build tag in `lint-go` `go vet -tags=`; a check that every GC fuzz target is registered in the `fuzz` suite and `test/fuzz-weekly/tests.txt`; RFC 9 §11 suites paragraph amended with `dt docs --check` | MUST | RFC 29 §4.1, §4.3, §4.9 | T11.1 |
| R2 | No known failure remains and no `known.yaml` entry added | MUST NOT | rule 6; RFC 29 §4.7 | T11.1, T11.5 |
| R3 | Rows run on the reference box against the remote emulator and reference metadata backend; `report` rows gate nothing and every other row fails the run | MUST | RFC 9 §11.6; RFC index "Recording results" | T11.2, T11.3, T11.4 |
| R4 | Results record absolute numbers with commit, box, OS/filesystem/mount options and concurrency; one reference box carries the series; >10% regression needs a recorded decision; proposed target replaced once by measured value + headroom, miss is a design finding | MUST | RFC index "Recording results" | T11.2, T11.3, T11.4, T11.5 |
| R5 | §11.6 core rows meet targets: deleter throughput ≥1,000/s/partition, verification ≤2 reads/chunk, cost and pass memory flat within 10% over 10⁵–10⁸ blocks, backlog drain ≤10⁶/throughput | bound | RFC 9 §11.6 | T11.2 |
| R6 | Report rows: index rebuild seconds per 10⁶ blocks and space amplification per target/bytes rewritten (feeds §12 item 1) | test row | RFC 9 §11.6 | T11.2, T11.3 |
| R7 | §11.6 load/scale rows: deletion storm p99 within 20% of idle, compaction under load fair share/p99, audit coverage merge/block walk ≤ `gc.audit.period` | bound | RFC 9 §11.6 | T11.3 |
| R8 | 72 h soak of mixed writes, releases, compaction and audit (snapshots excluded, plan §6.1), Group B invariants hourly, Group C faults on; zero failures, memory and backlog flat | bound | RFC 9 §11.6; plan §6.1 | T11.4 |
**§11.4, composed rows and §12**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | §11.4 rows: no-scan flat; born-dead through real carver (fully adopted deferred plan §6.1); deletion storm p99 bound and drops finish (its "Delete a snapshot" leg deferred plan §6.1; file-release leg runs); I7 within RFC 9 §7.2 rows | test row | RFC 9 §11.4, §7.2; plan §6.1 | T11.3 |
| R10 | #8611's composed-node halves pass; RFC 8 §15.2 drift: puts stop and reads continue until a later `Recheck` passes | test row | plan §1.4; RFC 8 §15.2 | T11.3 |
| R11 | §12 items 1–3, 5, 6 measured/confirmed: space-amp target churn, 90-day forward period, `gc.hold_threshold` default, trash retention scope/48 h, partition count at 10⁴ namespaces | MUST | RFC 9 §12 items 1–3, 5, 6; RFC 13 App. B | T11.5 |
| R12 | Measure unmeasured constants (clock skew limit, `Recheck` period, lease, small-block fraction, bucket width, `gc.interval` default/1 min, `deferredWorkBudget`) and update site `decision:` notes when replaced | MUST | RFC 9 §12, §8, §3.7, §4.4, §7.1, §7.3; RFC 13 App. B | T11.5 |
| R13 | RFC 24 §9 R13's reference-box `GETATTR` p99 stays within twice idle: offload compressible data with 128 workers on four cores while a client sends `GETATTR` | test row | RFC 24 §6.2, §9 R13 | T11.3 |
R2 is enforced by the suite registry; R3's report-row gate by the benchmark reader; a row not run fails.
## 4. Decisions this epic takes
- **D1, one `gc-bench` suite with a `soak` option**: `gc-bench` in `perf` group, tier `nightly`, `needs: [linux, host:dedicated]` so the reference box's nightly run executes it and the hosted plan select does not; `soak` at tier `manual`, `needs: [linux]` so it can run on its own, with a `timeout` above its 72 h run (as `journal-soak` sets one above its 2 h run). Prior art: `integration` options, in repo. `decision:` at the `test/suites.yaml` entry.
- **D2, results in `docs/internals/gc-bench-results.md`** with RFC index recording fields on the named reference box. Prior art: `docs/internals/journal-bench-results.md`, `vfs-bench-results.md`, in repo. `decision:` at the results doc.
- **D3, measured findings follow RFC index settling** (RFC index "Recording results"): targets replaced once by measured value + headroom; setting defaults from RFC 13's settling measurement; site `decision:` notes updated. Prior art: the RFC index rule, in repo. `decision:` at each settled site.
## 5. Target tree
```text
test/suites.yaml                        T11.1  gc-bench, soak option, tag/tier, host:dedicated need; lint-go tag
docs/internals/rfcs/rfc-9-gc.md          T11.1, T11.5  suites paragraph; measured-value references
internal/gc/                             T11.2-T11.5  benchmark, scale, composed-row and soak tests
docs/internals/gc-bench-results.md       T11.5  recorded reference-box results and settling records
```
## 6. Subtasks
### T11.1 `gc-bench` suite and `soak` option registration
**Subtask T11.1 estimate: 1.5 man-days.**
- **Track:** the team. **Depends on:** S7. **Covers:** R1, R2. **Deliverables:** suite/option, tag, tier, `gc-bench`'s `host:dedicated` need, `soak`'s `[linux]` need and a `timeout` above its 72 h run, RFC 9 suites paragraph (D1), and a check that every GC fuzz target (registered by its epic) is in `test/suites.yaml` and `test/fuzz-weekly/tests.txt`; consumed by T11.2–T11.5. **Acceptance criteria:** RFC 29 §4.1/§4.9 fields present; `dt docs --check` passes; no `known.yaml`; every GC target listed in both files; `soak`'s timeout exceeds 72 h. **Tests:** registry/plan asserts suite, option, tag, tier, needs and `soak` timeout; the dedicated-host plan includes `gc-bench` and the hosted select does not; `soak` runs without the dedicated place; planted missing target fails; paragraph-vs-registry catches omission. **Rules:** rules 2, 6, 7, 9, 10, 12.
### T11.2 §11.6 core benchmark rows
**Subtask T11.2 estimate: 3.5 man-days.**
- **Track:** the team. **Depends on:** T11.1. **Covers:** R3–R6. **Deliverables:** harness and §11.6 core/report rows with RFC index fields; consumed by T11.3, T11.5. **Acceptance criteria:** rows run on reference box/emulator/backend; gating rows fail below target, report row does not; every field recorded. **Tests:** planted missed target fails, report row passes; `internal/prof`; missing row fails. **Rules:** rules 1, 3, 4, 5, 8, 9, 10, 12.
### T11.3 Scale, load and composed-node rows
**Subtask T11.3 estimate: 3.5 man-days.**
- **Track:** the team. **Depends on:** T11.2; the RFC 8 offload plan's epics 16 and 17. **Covers:** R3, R4, R6, R7, R9, R10, R13. **Deliverables:** §11.6 load/scale rows, §11.4 rows, #8611 composed halves, RFC 8 §15.2 drift row and RFC 24 §9 R13 GETATTR p99 over composed node/real carver; consumed by T11.4/T11.5. **Acceptance criteria:** rows meet targets/report; born-dead "fully adopted" and snapshot-deletion leg excluded (plan §6.1); GETATTR p99 within twice idle; real carver/node. **Tests:** planted cost/audit/load regressions fail; drift stops puts/keeps reads; GETATTR p99 under background CPU token; file-release deletion storm leg; no double. **Rules:** rules 1, 3, 4, 5, 8, 9, 10, 12.
### T11.4 72-hour soak
**Subtask T11.4 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T11.3. **Covers:** R3, R4, R8. **Deliverables:** `soak` option's 72 h workload (writes, releases, compaction and audit; snapshots excluded, plan §6.1) with hourly Group B invariants and Group C faults, plus shortened self-test; consumed by T11.5. **Acceptance criteria:** shortened self-test catches planted invariant/leak; 72 h run has zero failures, flat memory/backlog. **Tests:** planted violation/leak fails shortened soak; hourly wiring asserted; run recorded. **Rules:** rules 1, 3, 4, 5, 8, 9, 10, 12.
### T11.5 Measurements and §12 records
**Subtask T11.5 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T11.4. **Covers:** R2, R4, R11, R12. **Deliverables:** `docs/internals/gc-bench-results.md`; §12 items/constants measurements; site `decision:` updates and RFC row replacements per D3; no known failure. **Acceptance criteria:** every §12 item/constant recorded with all fields; R4 target rules followed. **Tests:** record check fails missing commit/box/OS/filesystem/mount/concurrency field or missing §12 row; no double. **Rules:** rules 3, 6, 9, 10, 12.
## 7. Order of work
```mermaid
flowchart TD
  S7(["S7 node composition built"]):::sync --> T11_1["T11.1 Suite registration"] --> T11_2["T11.2 Core benchmark rows"]
  T11_2 --> T11_3["T11.3 Scale, load and composed rows"] --> T11_4["T11.4 Soak"]
  T11_4 --> T11_5["T11.5 Measurements and §12 records"] --> C(["after T11.5: release ready"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T11.1, T11.2 | 5 | — | suite registration and core §11.6 rows/harness |
| 2 | T11.3 | 3.5 | PR 1 | scale/load and composed-node rows |
| 3 | T11.4, T11.5 | 5.5 | PR 2 | soak and §12 measurement records |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- The reference box owner, manual soak runner and bench series are team decisions; D2 records them in the results doc.
- §12 measurements may replace proposed values; RFC 9/13 text and site `decision:` notes update per D3 in follow-up PRs; plan §6.1's deferred rows join when the ledger trigger fires.
