# Epic 6: GC service: compactor
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §3.7, §4.1–§4.6, §7.1, §7.2, §8, §10, §11.1, §11.3, §11.4, §11.6, §11.7; [RFC 2](../docs/internals/rfcs/rfc-2-carver.md) §4.2, §5; [RFC 3](../docs/internals/rfcs/rfc-3-syncer.md) §2.2; [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §3.4; [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md) §5.2, §5.3, §8.2; [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §7.7, §15.1.
**Track:** B.
**Epic 6 estimate: 7 subtasks, 21 man-days.**
**Depends on:** S4; E5; S5; RFC 8 offload plan epics 15, 19 and 16, 17.
**Blocks:** S6 (with E5 and E7), then E10.

---
## 1. Goal
Epic 6 builds RFC 9 §4's compactor and §4.3's reader rule. **At the end of the epic:** policy, score and placement rewrite under target without deleting; relocation stages within budget, re-plans after crash and finishes retirement through `Retiring`/`Keys.Remove`/`ClearRetiring`; readers re-resolve moving locations; series, `gc.compact`, source and bounds are wired.
### 1.1 In scope
Policy, score, buckets, placement, candidates, staging/transfers, mint/intend/put/relocate, retirement finish, read re-resolution, bounds, metrics, rows.
### 1.2 Out of scope
Metadata transactions (`CompactionCandidates`, `LiveChunks`, `Intend`, `Relocate`, `Abandon`, `Retiring`, `ClearRetiring`, `SetRetiring`, census delta), `Keys.Remove` checks/erasure, syncer staging/flow, node wiring/settings, §11.6 benchmark runs (this epic supplies constants).
### 1.3 Names used here
- **E5**, GC lifecycle; **E7**, collection/audit sibling; **E10**, node wiring.
- **S4**, block metadata built; **S5**, component seams built; **S6**, GC service built.
- **D2, D5, D6**, plan §4.2 decisions: metrics sink/recorder, retiring set, bounds constants.
## 2. How the general rules apply
Rules are those of [the GC plan's §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and exact title, not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, **Independent unit tests** ([Writing tests](../CLAUDE.md#writing-tests)) | all | `gctest` composition and real metadata/remote/syncer/chain dependencies per RFC 9 §2.6, RFC 3 §2.2 |
| rule 2, **Fuzz tests where relevant** | T6.1 | RFC 9 §11.7 bucket/score target; seeds `unit`, target registered in `test/suites.yaml`'s nightly `fuzz` suite and `test/fuzz-weekly/tests.txt` with owner; T6.1 splits the `fuzz` cell or `fuzz-weekly` owner shard when adding it overflows the limit |
| rule 3, **Observability follows RFC 25** | T6.6 | `Deps.Metrics` sink (D2) and RFC 9 §10 compactor series/span/source |
| rule 4, **Profiling** | T6.1, T6.3, T6.7 | `internal/prof` leak checks; cost assertions on pass memory, candidate reads, bucket/score |
| rule 5, **Public interface and internals** | all | consumer-layer tests under `-race` ([Verifying a change](../CLAUDE.md#verifying-a-change)) |
| rule 6, **Known failures shrink** | all | RFC 9 rows land green with their subtask; no `known.yaml` |
| rule 7, **v2 ignores v1 and imports only contracts** | all | `arch_test.go`; T6.5 touches `pkg/engine` only |
| rule 8, **Real dependencies for properties of those dependencies** | T6.3, T6.7 | real metadata store, RFC 4 fault wrapper/transport, real carver/chain, filesystem spill |
| rule 9, **Code comment conventions** ([Code comments](../CLAUDE.md#code-comments)) | all | `decision:`/`ponytail:` markers at sites (§4) |
| rule 10, **A test must be able to fail** | all | §6 Tests cites the row/cases it checks |
| rule 11, **A symbol is exported only if the RFC's interface uses it** | all | frozen surface; helpers unexported |
| rule 12, **Each subtask creates only what it declares** | all | Deliverables name their consumers |
## 3. Requirements and invariants
Binding obligations; metadata transactions are out of scope (§1.2).
**Policy, transfers and retirement**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Compactor MUST NOT delete an object or move a block to `deleted`; it moves records/counts only and a move emptying a source retires it | MUST NOT | RFC 9 §4.1 | T6.3 |
| R2 | Compaction is on by default under `gc.space_amp_target` (0 off), measures bytes and stops under target; blocks whose `dead` grew within `gc.interval` are skipped | MUST | RFC 9 §4.4 | T6.1, T6.6 |
| R3 | Score uses `dead` × age over live bytes with `dead_at` (no divide by zero); `small` under a quarter target is its own bucket | bound | RFC 9 §4.4, §11.7 | T6.1 |
| R4 | `BC‖ns‖b‖bucket‖name` buckets are monotone in dead ratio; read highest first with stop bound and no scan except the `retirement` walk; fully referenced non-small blocks are never compacted except retirement | bound | RFC 9 §4.4, §11.7 | T6.1, T6.2 |
| R5 | Placement by `generation` (one above highest source, capped at 2) and history-only `Died`; placement never changes whether/what a chunk moves | SHOULD | RFC 9 §4.5 | T6.1, T6.2 |
| R6 | Transfers run on a syncer flow (pool memory/retries/health/fair share), one target per worker, ranged live-chunk reads only, no dead bytes | MUST | RFC 9 §4.2 | T6.3 |
| R7 | One whole-block put under the current chain (no multipart/server-side copy; retry reuses name/plan); codec verifies reads, compactor MUST NOT parse/verify; corrupt chunk is reported/left, rest moves | MUST | RFC 9 §4.2, §11.3; RFC 4 §3.4; RFC 5 §5.2 | T6.3 |
| R8 | Staging uses one byte budget (`backups.spill_path`, `backups.spill_max`), reservation before read, release on put, cleared at start, crash re-plans; §11.1 "staging bound" relocation half | test row | RFC 9 §4.2, §11.1; RFC 3 §2.2 | T6.3, T6.7 |
| R9 | Assembly P1–P3, fresh-nonce name, intent under partition/epoch before put, one `Relocate` consuming it, empty target born dead, §4.6 races safe | MUST | RFC 9 §4.2, §4.6, §8; RFC 2 §4.2, §5 | T6.3, T6.7 |
| R10 | `retirement` walk first, no completion record/rescan, cursor not completion; first holder lists `Retiring`, calls `Keys.Remove` with bounded wait, leaves `ErrMaterialInUse`, clears via `ClearRetiring` only on success | MUST | RFC 9 §4.4, §7.2; RFC 5 §5.3 | T6.2, T6.4 |
| R11 | RFC 5 §8.2 §5.2/§5.3 rows; RFC 9 §11.1 retiring-set rows (empty census, `Remove` crash, transform census) | test row | RFC 5 §8.2; RFC 9 §11.1 | T6.3, T6.4, T6.7 |
**Read rule, bounds and rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R12 | Read re-resolves an absent block while its name changes (bounded by deadline); `Lost` only on repeat miss or missing/deleted block; corrupt never re-resolves; RFC 8 §15.1 relocation leg | MUST | RFC 9 §4.3; RFC 8 §7.7, §15.1 | T6.5 |
| R13 | Encoded-byte syncer share constant (`decision:` marker) with namespace fairness; yield/pause under journal pressure; pass memory flat in store size | MUST | RFC 9 §4.4, §7.1 | T6.6 |
| R14 | `gc_compactions_total`, `gc_compacted_bytes_total`, `gc_space_amplification_ratio`, `gc_pass_seconds` (`op=compact`), source `gc_compactor`, span `gc.compact` | MUST | RFC 9 §10 | T6.6 |
| R15 | Rows: §11.4 "default", §11.1 metadata recovery/retiring rows, §11.7 "bucket and score", #8611 bounded/no-lock clauses | test row | RFC 9 §11.1, §11.4, §11.7 | T6.1, T6.4, T6.6, T6.7 |
## 4. Decisions this epic takes
- **D1, RFC 9's policy markers.** Adopt score age, one-`Died` grouping and fixed small fraction/bucket width; place RFC 9 §4.4–§4.5 `decision:`/`ponytail:` markers with §11.6 triggers. Prior art: LSM compaction score (RocksDB, from memory).
- **D2, D5, D6.** Encoded-byte syncer share constant (`decision:` marker, D6; none found), retirement finish via `Retiring`/`Keys.Remove`/`ClearRetiring` (`decision:` marker, D5; none found), `Deps.Metrics` resolved once (`decision:` marker, D2; in-repo recorder prior art).
## 5. Target tree
```text
internal/gc/score.go      T6.1  policy, score, buckets, placement
internal/gc/compactor.go  T6.2, T6.3, T6.4, T6.6  plan, transfers, retirement finish, source
internal/gc/metrics.go    T6.6  series and gc.compact span
pkg/engine/               T6.5  §4.3 re-resolution leg (RFC 8 §7.7)
```
## 6. Subtasks
### T6.1 Policy, score, buckets and placement
**Subtask T6.1 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S4; E5. **Covers:** R2–R5, R15. **Deliverables:** `score.go` policy/score/bucket/placement (consumed T6.2/T6.3) with RFC 9 §4.4–§4.5 markers; bucket/score fuzz target registered in both fuzz files (splitting its fuzz cell or weekly shard if full).
- **Acceptance criteria:** R2–R5; RFC 9 §11.7 "bucket and score". **Tests:** unit/fuzz target over pure functions (§4.4–§4.5, §11.7; no double). **Rules:** §2.
### T6.2 Candidate planning and retirement order
**Subtask T6.2 estimate: 3 man-days.**
- **Track:** B. **Depends on:** T6.1. **Covers:** R4, R5, R10. **Deliverables:** `compactor.go` planning over `CompactionCandidates`/`LiveChunks` (RFC 9 §8), retirement first (consumed T6.3/T6.4).
- **Acceptance criteria:** R4, R5, R10; RFC 9 §4.4 bounds. **Tests:** over `gctest`: retirement order, read-count bound, non-small refusal (catches wrong order/scan; no double). **Rules:** §2.
### T6.3 Relocation transfers and crash safety
**Subtask T6.3 estimate: 4.5 man-days.**
- **Track:** B. **Depends on:** T6.2; S5. **Covers:** R1, R6–R9, R11. **Deliverables:** transfer path per RFC 9 §4.2/§4.6, RFC 2 §4.2/§5, RFC 4 §3.4, RFC 5 §5.2, RFC 3 §2.2 (`Intend`/`Upload`/`Relocate`/`Abandon`; consumed T6.4/T6.7).
- **Acceptance criteria:** R1, R6–R9, R11. **Tests:** `gctest` + RFC 4 fault wrapper (kind 3): §11.3 wrong bytes, §11.1 staging bound, crash hooks, §4.6 races, RFC 5 §8.2 rows. **Rules:** §2.
### T6.4 Retirement walk and retiring finish
**Subtask T6.4 estimate: 3.5 man-days.**
- **Track:** B. **Depends on:** T6.2, T6.3; S5; RFC 8 offload plan epics 15, 19. **Covers:** R10, R11, R15. **Deliverables:** retirement driver per RFC 9 §4.4/§7.2, RFC 5 §5.3, D5 (`Retiring`/`Keys.Remove`/`ClearRetiring`; consumed T6.6/T6.7).
- **Acceptance criteria:** R10, R11, R15. **Tests:** `gctest` with real `Keys`: RFC 9 §11.1 retiring rows, RFC 5 §8.2 §5.3 row. **Rules:** §2.
### T6.5 Engine read re-resolution
**Subtask T6.5 estimate: 2 man-days.**
- **Track:** B. **Depends on:** T6.3; RFC 8 offload plan epics 16, 17. **Covers:** R12. **Deliverables:** §4.3 re-resolution leg in `pkg/engine` per RFC 8 §7.7 and existing read metrics (consumed by engine readers).
- **Acceptance criteria:** R12; RFC 8 §15.1 relocation leg. **Tests:** RFC 8 §15.1 "§7.7 re-resolution" over `gctest` at the read consumer; `-race`/leak. **Rules:** §2.
### T6.6 Compactor source, bounds and observability
**Subtask T6.6 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** T6.3, T6.4; S5. **Covers:** R2, R13–R15. **Deliverables:** source registered on E5's scheduler, live settings, yield to offload, syncer share constant with marker (D6); `metrics.go` R14 series/span (consumed T6.7).
- **Acceptance criteria:** R2, R13–R15; RFC 9 §11.4 "default". **Tests:** `gctest` clock/scheduler: §11.4 row, capacity yield, metric labels/zero, leak. **Rules:** §2.
### T6.7 Compaction conformance, races and #8611
**Subtask T6.7 estimate: 3 man-days.**
- **Track:** B. **Depends on:** T6.1, T6.2, T6.3, T6.4, T6.5, T6.6. **Covers:** R8, R9, R11, R15. **Deliverables:** compaction crash hooks and row/race/#8611 conformance tests (consumes all earlier subtasks).
- **Acceptance criteria:** R8, R9, R11, R15; #8611 clauses. **Tests:** RFC 9 §11.1 recovery/retiring rows, §11.4 "default", §11.7 "bucket and score", §4.6 races, §11.2 model, #8611 probe; `-race`/leak. **Rules:** §2.
## 7. Order of work
```mermaid
flowchart TD
  S4(["S4 block metadata built"]):::sync --> T6_1["T6.1 Policy and score"]
  E5["E5 GC lifecycle"]:::dep --> T6_1
  T6_1 --> T6_2["T6.2 Candidate planning"] --> T6_3["T6.3 Relocation transfers"]
  S5(["S5 component seams built"]):::sync --> T6_3 & T6_4 & T6_6
  T6_2 & T6_3 & XRO["RFC 8 offload epics 15, 19"]:::dep --> T6_4["T6.4 Retirement finish"]
  T6_3 & XRP["RFC 8 offload epics 16, 17"]:::dep --> T6_5["T6.5 Read re-resolution"]
  T6_3 & T6_4 --> T6_6["T6.6 Source, bounds, metrics"]
  T6_4 --> C1(["after T6.4: relocation and retirement usable"]):::sync
  T6_2 & T6_3 & T6_4 & T6_5 & T6_6 --> T6_7["T6.7 Conformance and rows"]
  classDef dep stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
Checkpoint after T6.4: relocation and retirement finish work end to end; T6.5–T6.6 continue to T6.7.
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T6.1, T6.2 | 5.5 | — | policy and candidate planning with fuzz/unit tests |
| 2 | T6.3, T6.4 | 8 | PR 1 | relocation end to end through retirement finish |
| 3 | T6.5, T6.6, T6.7 | 7.5 | PR 2 | read rule, observability and conformance rows |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- §11.6 measurements settle unmeasured constants (score fractions, share, spill-resume); values stay proposed with markers until measured.
- Confirm RFC 8 offload epics 15/19 census/encodings and 16/17 read shape at S5/S6; confirm the share constant and series names (D6).
