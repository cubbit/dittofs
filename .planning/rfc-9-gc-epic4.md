# Epic 4: Block metadata: compaction, collection, audit and rebuilds
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §4.2 (move), §4.4 (indexes, candidates), §4.5 (generation, `Died`), §4.6, §5.2 (`Names`), §5.4 (`RetireUnrecorded`), §6–§6.4, §7.2 (suspect, forward, cursor, retiring), §7.4, §7.5 (pause gates), §8, §10, §11.1–§11.2; [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md) §6.3, §7.3–§7.5, §10.1, §11.1; [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md) §5.3; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md) §4.2, §4.2.1.
**Track:** A.
**Epic 4 estimate: 9 subtasks, 26 man-days.**
**Depends on:** S2 (E2's `metadatatest` helpers, `gctest`, model driver, clock and leak checks), S3 (E3's block life, intents, index keys, hold record, recorder); RFC 8 offload plan epics 15 and 19 (`encodings` at commit, `Census` view) for T4.3's census delta.
**Blocks:** E6 and E7 from S4; E10's rebuild actions; E9's retirement checks read T4.1's rows.

---
## 1. Goal
Epic 4 builds the block-metadata transactions that walk records and move chunks; S4 ends when compaction, collection, audit, rebuilds and their rows are green.
### 1.1 In scope
`BC`/retirement-walk candidates, `LiveChunks`, `Relocate`, pause gates, `Names`/`RetireUnrecorded`, three audit walks, corrections/lowering/`Recount`, `RebuildIndex`/`RebuildReverse`, retiring set/`Retiring`/`ClearRetiring`/`SetRetiring`, codecs/fuzz, E4 rows/hooks.
### 1.2 Out of scope
E6/E7 sources (scoring, transfers, holder `Keys.Remove`, collection proof, coverage/conditions), E5 remote deletes; E9 transform checks/erasure/`RemoveAll`; E10 routes/runner/CLI/drain wiring; plan §6.1 rows "RFC 26 file restores..." and "The offload-adoption path...".
### 1.3 Names used here
- **E1**, epic 1, interfaces: frozen `internal/gc` surface, `entity` types and errors.
- **E2**, epic 2, test foundations: `gctest`, `metadatatest` helpers, model driver, clock and leak checks.
- **E3**, epic 3, block life, intents and gates.
- **E4**, this epic, compaction, collection, audit and rebuilds.
- **E5**, epic 5, GC service: lifecycle, deleter, recheck, claim and drain.
- **E6**, epic 6, GC compactor source.
- **E7**, epic 7, GC collection and audit sources.
- **E9**, epic 9, transforms retirement and key removal.
- **E10**, epic 10, integration: node composes GC and rebuild actions.
- **E11**, epic 11, E2E green: benchmark and scale rows.
- **S2** test foundations (E2); **S3** block life (E3); **S4** block metadata built (end of E4).
- **plan §4.2/§5/§6.1**: the plan's decisions, epic bullets and deferral ledger.
## 2. How the general rules apply
The rules are those of [rfc-9-gc-plan.md §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `metadatatest` on Badger/FDB; kind 1 clock, kind 2 `gctest`, kind 3 fault wrappers; tests at the consumer |
| rule 2, Fuzz tests where relevant | T4.1, T4.5, T4.6, T4.7 | new codecs have fuzz targets (no panic, bounds, round-trip); seeds in `unit`; each target registered in `test/suites.yaml`'s nightly `fuzz` suite and `test/fuzz-weekly/tests.txt` with owner; the subtask adding it splits the `fuzz` cell or `fuzz-weekly` owner shard when full |
| rule 3, Observability follows RFC 25 | T4.5, T4.6, T4.7, T4.8 | D2 recorder records `gc_index_mismatches_total`; event names key; no `pkg/metrics` import |
| rule 4, Profiling | all | `internal/prof`; bounded walks/batches; no leaks |
| rule 5, Public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | `-race` relocation/audit/rebuild; tests at `metadata.Blocks` and conformance rows |
| rule 6, Known failures shrink | none | no `known.yaml` in suites touched |
| rule 7, v2 ignores v1 and imports only contracts | all | no v1 code; contract imports kept; E1 import walk passes |
| rule 8, Real dependencies for properties of those dependencies | T4.3, T4.5, T4.6, T4.7, T4.8 | real metadata backends and file fences; kind 1/2/3 only as allowed |
| rule 9, Code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | all | `decision:` at bucket constants (D4) and check mode (D5); `ponytail:` at retirement walk; no IDs in comments |
| rule 10, A test must be able to fail | all | each test names the row/requirement and fails on its assertion |
| rule 11, A symbol is exported only if the RFC's interface uses it | all | only E1's frozen `entity` types and `gc.Blocks` methods; helpers unexported |
| rule 12, Each subtask creates only what it declares | all | codecs/cursors land with first consumer; `SetRetiring` write half tested through `gctest` |
## 3. Requirements and invariants
| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Retiring row `NS‖ns‖gc‖retiring‖kind‖id`; `Retiring`/`ClearRetiring` after `Keys.Remove` success, `ErrMaterialInUse` leaves row; `SetRetiring` writes/clears row, true clears `retirement` cursors | MUST | RFC 9 §4.4, §7.2, §8; RFC 16 §4.2.1; RFC 5 §5.3; plan §4.2 D5, §6.1 | T4.1, T4.2 |
| R2 | `retirement` walk per partition yields census blocks first, resumable cursor no completion record/re-walk while row remains; then `BC` buckets highest, `small`, settings-independent, O(candidates) | MUST | RFC 9 §4.4, §7.2, §8; RFC 16 §4.2; RFC 6 §10.1 | T4.2 |
| R3 | `LiveChunks` yields nonzero-ref chunks naming the block with `Died` (newest history cut or zero); zero-ref chunks not moved | MUST | RFC 9 §4.5, §8; RFC 6 §10.1 | T4.2 |
| R4 | `Relocate` one tx consumes intent (fails absent), repoints chunks, creates target with carried/encodings/census delta, moves `live`, retires sources full trash; refs/source carried unchanged; give-up `Abandon` | MUST | RFC 9 §4.2, §8; RFC 6 §7.3, §10.1; RFC 5 §5.3 | T4.3 |
| R5 | Target generation cap 2; adoption/relocation serialize; census written with block/never changes/counts all records until prune; relocation re-encodes; retirement compacts fully live | MUST | RFC 9 §4.4, §4.5, §4.6; RFC 6 §7.3; RFC 5 §5.3 | T4.2, T4.3 |
| R6 | `NS‖ns‖gc‖pause` tracked `Get` refuses `Relocate`/`RetireUnrecorded`; before-pause commit ordered; pause binds readers | MUST | RFC 9 §7.5, §8; RFC 16 §4.2 | T4.3, T4.4 |
| R7 | `Names` ascending `B‖ns‖`/`I‖ns‖` no cursor; collection not correctness; `RetireUnrecorded` writes `retired` due now only if no record/intent, no mtime | MUST | RFC 9 §5.2, §5.4, §7.5, §8; RFC 6 §10.1 | T4.4 |
| R8 | Audit walks: merge `C‖ns‖hash`/`CR` hash-order bounded; block walk computes `live`/`dead`; forward refs/history/parked point-reads `CR`, `Versions` per page | MUST | RFC 9 §6; RFC 6 §7.5; RFC 16 §4.2 | T4.5, T4.6 |
| R9 | Audit checks: Lost/orphan (`LiveCut`, `File`), reverse defect writes key/recounts/resurrects or Lost, stale `CR` deleted; a removal or release that drops a ref whose chunk record is absent drops the ref and its reverse key, changes no count and increments `gc_lost_refs_dropped_total` (snapshot-deletion leg deferred plan §6.1); index repair | MUST | RFC 9 §6.1, §6.3, §10; RFC 6 §6.3, §7.5; plan §6.1 | T4.5, T4.6 |
| R10 | Corrections max(current,computed) maintain `live`/`dead`/`dead_at`/state; lowering needs two walks, unchanged `stamp`, full forward between; `NS‖ns‖gc‖forward`/`NS‖ns‖gc‖suspect‖hash` | MUST | RFC 9 §6.2, §7.2; RFC 6 §7.5; RFC 16 §4.2 | T4.5, T4.6 |
| R11 | Walk cursor `NS‖ns‖gc‖cursor‖walk‖partition` resumes/clears; `Recount` O(refs) max; underflow targeted recount in call/deadline | MUST | RFC 9 §6.1, §6.2, §7.2, §8; RFC 6 §6.3, §7.5, §10.1; RFC 16 §4.2 | T4.5, T4.6 |
| R12 | Audit reports every low-count mismatch and yields it to the auditor; the trip tally is E5 T5.1's (it calls `SetHold(true)` on crossing), clearing (`SetHold(false)`) and `gc_hold` belong to E7 T7.5; hold stops deletes while retirements continue and clears after the clean period | MUST | RFC 9 §6.4, §10; RFC 6 §10.1 | T4.5, T4.6 |
| R13 | Derived `BR`/`BD`/`BC`/cursors rebuilt from block records; audit repairs guarded; `RebuildIndex` drops/rewrites resumable guarded `B‖ns‖` walk, no pause, check writes nothing, metric/event | MUST | RFC 9 §7.4, §10; RFC 6 §10.1; RFC 16 §4.2 | T4.5, T4.7 |
| R14 | `RebuildReverse` sets its share's `reverse` hold reason first and clears only that reason last, so concurrent share rebuilds keep the hold until all finish; writes missing `CR` keys before deletes; guards file fences; check mode writes nothing; metric/event | MUST | RFC 9 §7.4, §10; RFC 6 §10.1 | T4.8 |
| R15 | Authoritative records never dropped; §7.2 rows/max; new encodings (`retiring` `0x08` byte strings, cursor `audit`/`block walk`/`index rebuild`/`retirement` `0x04`, `suspect`/`forward`); fuzz targets | MUST | RFC 9 §7.2, §7.4; RFC 16 §4.2, §4.2.1; plan §1.4, §5 E4 | T4.1, T4.5, T4.6, T4.7, T4.8 |
| R16 | `metadata.Blocks` structural (D1); D2 recorder `gc_index_mismatches_total`; E4 test rows RFC 9 §11.1/§11.2 and RFC 6 §11.1 | test row | RFC 9 §7.4, §10, §11.1, §11.2; RFC 6 §10.1, §11.1; plan §4.2 D1, D2, §5 E4 | T4.1, T4.5, T4.6, T4.7, T4.8, T4.9 |
## 4. Decisions this epic takes
- **D1 — view types in `pkg/metadata/entity` (plan §4.2 D1).** Structural `metadata.Blocks`; own calls outside GC view; no marker. Prior art: engine views over `entity` (`pkg/engine/deps.go`).
- **D2 — retiring set (plan §4.2 D5).** Row per item; `SetRetiring(true)` clears `retirement` cursors; cursor not completion signal; write half deferred. No marker; prior art: none found (RFC 9 §7.2/I7).
- **D3 — metadata recorder (plan §4.2 D2).** `gc_index_mismatches_total` and `gc_lost_refs_dropped_total` through D2 recorder; no `pkg/metrics`; no marker. Prior art: store `Metrics(reg)` and engine recorders.
- **D4 — bucket constants (RFC 9 §4.4).** Sixteenths bucket, quarter small fraction; `decision:` at bucket table; prior art: none found beyond RFC 9 §4.4.
- **D5 — check mode writes nothing (this epic).** `RebuildReverse` check sets no hold; write mode sets/clears its share's `reverse` reason; `decision:` at check mode; prior art: none found (RFC 9 §7.4).
## 5. Target tree
```text
pkg/metadata/
  blocks_compact.go        T4.1, T4.2, T4.3
  blocks_collect.go        T4.4
  blocks_audit.go          T4.5, T4.6
  blocks_rebuild.go        T4.7, T4.8
  removal.go               T4.5  Lost-drop counter on ref-drop paths
  metadatatest/blocks.go   T4.9
pkg/metadata/entity/       T4.1, T4.5, T4.6, T4.7 codecs/fuzz
```
## 6. Subtasks
### T4.1 Retiring set, walk cursors, `Retiring`, `ClearRetiring`, `SetRetiring`
**Subtask T4.1 estimate: 3.5 man-days.**
- **Track:** A. **Depends on:** S3. **Covers:** R1, R15, R16. **Deliverables:** `blocks_compact.go` retiring/cursor codecs, `Retiring`/`ClearRetiring`/`SetRetiring`; fuzz (D5) registered in both fuzz files (splitting its fuzz cell or weekly shard if full); consumed by T4.2–T4.9, E6, E9. **Acceptance criteria:** R1, R15, R16. **Tests:** set/list/clear/cursor tx, `gctest` write half, fuzz. **Rules:** rules 2, 8, 10, 12.
### T4.2 `CompactionCandidates`, `LiveChunks` and retirement walk
**Subtask T4.2 estimate: 2 man-days.**
- **Track:** A. **Depends on:** T4.1. **Covers:** R1, R2, R3, R5. **Deliverables:** `CompactionCandidates`, `LiveChunks`, retirement walk/cursor; consumed by T4.3 and E6. **Acceptance criteria:** R1–R3, R5. **Tests:** bucket/`small`, walk resume/re-walk/empty census, `LiveChunks` history/live; RFC 9 §11.2 compaction invariants. **Rules:** rules 1, 8, 9 (`ponytail:`), 10, 12.
### T4.3 `Relocate`, census delta and pause gate
**Subtask T4.3 estimate: 3.5 man-days.**
- **Track:** A. **Depends on:** T4.2; RFC 8 offload plan epics 15 and 19. **Covers:** R4, R5, R6. **Deliverables:** `Relocate` move/census delta/generation/pause read; E3 `Abandon` (RFC 8 epics 15/19); consumed by E6. **Acceptance criteria:** R4–R6. **Tests:** RFC 6 §11.1 `relocation`; RFC 9 §11.1 pause legs of `gates in both commit orders`/`move without a clock`; §11.2 compaction invariants; `-race`. **Rules:** rules 1, 5, 8, 10, 12.
### T4.4 `Names` and `RetireUnrecorded`
**Subtask T4.4 estimate: 2.5 man-days.**
- **Track:** A. **Depends on:** S3. **Covers:** R6, R7. **Deliverables:** `blocks_collect.go`: `Names`, `RetireUnrecorded`; consumed by E7 T7.3. **Acceptance criteria:** R6, R7. **Tests:** RFC 9 §11.1 pause legs of `gates in both commit orders`/`move without a clock`; Names/Retire guards, race. **Rules:** rules 1, 5, 8, 10, 12.
### T4.5 Audit merge and block walks, `Recount`, index repair
**Subtask T4.5 estimate: 4 man-days.**
- **Track:** A. **Depends on:** T4.1. **Covers:** R8, R9, R10, R11, R12, R13, R15, R16. **Deliverables:** `blocks_audit.go` merge/block walks, corrections, `Recount`, index repair, cursor; `gc_index_mismatches_total` on audit/check mismatches and `gc_lost_refs_dropped_total` on ref-drop paths (snapshot deletion deferred plan §6.1); metric/event; fuzz targets registered in both fuzz files (splitting its fuzz cell or weekly shard if full); consumed by E7/E11. **Acceptance criteria:** R8–R13, R15, R16; Lost-drop count on removal/release. **Tests:** RFC 9 §11.1 `raise never lowers`, `orphan refs`; §11.2 audit invariants; `metadatatest` Recount/underflow; removal/release with absent chunk record increments counter and changes no count. **Rules:** rules 1, 3, 5, 8, 10, 12.
### T4.6 Audit forward walk, lowering and suspect/forward
**Subtask T4.6 estimate: 4 man-days.**
- **Track:** A. **Depends on:** T4.5. **Covers:** R8, R9, R10, R11, R12, R15, R16. **Deliverables:** forward walk, lowering, forward/suspect records/fuzz targets registered in both fuzz files (splitting its fuzz cell or weekly shard if full); yields low mismatches to E7 T7.5 (no tally, hold trip, clearing or `gc_hold` here); consumed by T4.9 and E7. **Acceptance criteria:** R8–R12, R15, R16. **Tests:** RFC 9 §11.1 `raise never lowers`, `a running pass does not count`, `lowering needs the forward walk`, `orphan refs`; RFC 6 §11.1 `audit under load`, `lowering needs the forward walk`; `-race`. **Rules:** rules 1, 2, 3, 5, 8, 10, 12.
### T4.7 `RebuildIndex`
**Subtask T4.7 estimate: 2 man-days.**
- **Track:** A. **Depends on:** S3, T4.1. **Covers:** R13, R15, R16. **Deliverables:** `RebuildIndex`; fuzz target registered in both fuzz files (splitting its fuzz cell or weekly shard if full); consumed by E10 T10.8 rebuild action. **Acceptance criteria:** R13, R15, R16. **Tests:** rebuild/check mode/concurrent transition/resume; §11.2 index-derivation. **Rules:** rules 1, 3, 5, 8, 10, 12.
### T4.8 `RebuildReverse`
**Subtask T4.8 estimate: 2.5 man-days.**
- **Track:** A. **Depends on:** S3. **Covers:** R14, R15, R16. **Deliverables:** `RebuildReverse`, per-share `reverse` hold reasons, check mode (D5); consumed by E10 T10.8 rebuild action. **Acceptance criteria:** R14–R16. **Tests:** missing/extra keys, crash per batch, hold ends, two shares rebuilding at once keep the hold until both finish, race. **Rules:** rules 1, 3, 5, 8, 9 (D5), 10, 12.
### T4.9 Conformance rows, model hooks
**Subtask T4.9 estimate: 2 man-days.**
- **Track:** A. **Depends on:** T4.1, T4.2, T4.3, T4.4, T4.5, T4.6, T4.7, T4.8. **Covers:** R16. **Deliverables:** `metadatatest/blocks.go` E4 rows/hooks; consumed by E2 model driver, E6/E7/E11. **Acceptance criteria:** R16; E4 rows and invariants green on Badger/FDB. **Tests:** RFC 9 §11.1/§11.2 rows, RFC 6 §11.1 `relocation`, `audit under load`, `lowering needs the forward walk`; Badger/FDB, `-race`, profile. **Rules:** rules 1, 4, 5, 6, 10, 12.
## 7. Order of work
```mermaid
flowchart TD
  S3(["S3"]):::sync --> T4_1["T4.1"] & T4_4["T4.4"] & T4_7["T4.7"] & T4_8["T4.8"]
  T4_1 --> T4_2["T4.2"] & T4_5["T4.5"] & T4_7
  T4_2 --> T4_3["T4.3"]
  T4_5 --> T4_6["T4.6"]
  T4_1 & T4_2 & T4_3 & T4_4 & T4_5 & T4_6 & T4_7 & T4_8 --> T4_9["T4.9"]
  T4_8 --> C1(["after T4.8: block metadata surface built"]):::sync
  T4_9 --> S4(["S4"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T4.1, T4.2, T4.3, T4.4 | 11.5 | — | retiring set, candidates, move, collection |
| 2 | T4.5, T4.6 | 8 | PR 1 | audit walks, corrections, lowering |
| 3 | T4.7, T4.8, T4.9 | 6.5 | PR 1, PR 2 | rebuilds and conformance rows/hooks |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- RFC 8 offload plan epics 15/19 (`encodings`, `Census` view) are in progress; T4.3's census delta and tests wait on them.
- RFC 9 §4.4 bucket constants are unmeasured until RFC 9 §11.6; D4 markers name the trigger.
- A share removed while its failed rebuild's `reverse` reason is set leaves the namespace held; tracked in the plan's §6.1 deferral ledger row "Clearing a removed share's `reverse` hold reason when its rebuild failed before removal".
