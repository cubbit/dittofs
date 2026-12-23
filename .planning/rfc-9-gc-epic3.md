# Epic 3: Block metadata: block life, intents and gates
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §2.1–§2.4, §3.1–§3.7, §6.4, §7.2 (block/BR/BD/BC, hold), §7.3, §7.5 (`RecordRecheck`/`RecordNonce`/`State`), §7.6, §8, §11.1–§11.2; [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md) §6, §7.1, §7.2, §7.6, §10.1–§10.2, §11.1; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md) §2.3.2 step 7, §3, §4.2, §4.2.1; [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) §2.1.
**Track:** A.
**Epic 3 estimate: 10 subtasks, 28 man-days.**
**Depends on:** S2 (E2's `metadatatest` helpers, `gctest`, model driver, clock and leak checks).
**Blocks:** E4 and E5 from S3; E9's drain key removal; E10's drain wiring.

---
## 1. Goal
Epic 3 builds the block-metadata side of a block's life; S3 ends when its transactions, gates, codecs and rows are green.
### 1.1 In scope
Block life/index keys/adoption/recorder; `MarkDue`–`Prune`; intents; namespace/claim/settle records; drain gate, mark and drain-delete methods; codecs/fuzz; `Store.Check`; E3 rows.
### 1.2 Out of scope
E5 (remote deletes, Recheck/deleter source, Claim/AcceptCopy/Forget); E4 (compaction, collection/audit, rebuilds); E9 (transform checks/removal); E10 (node/API/CLI); deferred rows in plan §6.1 ("The offload-adoption path..." and "RFC 26 file restores...").
### 1.3 Names used here
- **E1**, epic 1, interfaces: frozen `internal/gc` surface, `entity` types and errors.
- **E2**, epic 2, test foundations: `gctest`, `metadatatest` helpers, model driver, clock and leak checks.
- **E3**, this epic, block life, intents and gates.
- **E4**, epic 4, compaction, collection, audit and rebuilds.
- **E5**, epic 5, GC service: lifecycle, deleter, recheck, claim and drain.
- **E6**, epic 6, GC compactor source.
- **E7**, epic 7, GC collection and audit sources.
- **E9**, epic 9, transforms retirement and key removal.
- **E10**, epic 10, integration: node composes GC and drain wiring.
- **S2**, test foundations built (end of E2); **S3**, block life built (end of E3).
- **plan §4.2/§5/§6.1**: the plan's decisions, epic bullets and deferral ledger.
## 2. How the general rules apply
The rules are those of [rfc-9-gc-plan.md §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `metadatatest` on Badger/FDB; kind 1 clock, kind 2 `gctest`, kind 3 fault wrappers; tests at the consumer |
| rule 2, Fuzz tests where relevant | T3.3, T3.4, T3.5, T3.6, T3.9 | new record decoders have fuzz targets (no panic, bounds, round-trip); seeds in `unit`; each target registered in `test/suites.yaml`'s nightly `fuzz` suite and `test/fuzz-weekly/tests.txt` with owner; the subtask adding it splits the `fuzz` cell or `fuzz-weekly` owner shard when full |
| rule 3, Observability follows RFC 25 | T3.1, T3.7, T3.10 | D2 recorder records `gc_retirements_total`, `gc_resurrections_total`, `gc_verify_refusals_total`; no `pkg/metrics` import |
| rule 4, Profiling | all | `internal/prof`; no leaks; counted rows flat in store size |
| rule 5, Public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | `-race`; tests at `metadata.Blocks` and RFC 6 conformance |
| rule 6, Known failures shrink | none | no `known.yaml` in suites touched |
| rule 7, v2 ignores v1 and imports only contracts | all | no v1 code; contract imports kept; import walk passes |
| rule 8, Real dependencies for properties of those dependencies | T3.1, T3.4, T3.5, T3.7, T3.9 | real metadata backends; kind 1/2/3 only as allowed |
| rule 9, Code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | all | `decision:` at `SetHold` (D4) and D3's claim record; no IDs in Go comments |
| rule 10, A test must be able to fail | all | each test names the row/requirement and fails on its assertion |
| rule 11, A symbol is exported only if the RFC's interface uses it | all | only the frozen `entity` types and `gc.Blocks` methods; helpers unexported |
| rule 12, Each subtask creates only what it declares | all | codecs/helpers land with their first consumer; no stub without caller |
## 3. Requirements and invariants
| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Refs are the sole authority; no hold/pin/time/memory/lock/lease liveness; snapshot via refs; one namespace partition and store, `Blocks` scoped | MUST NOT | RFC 9 §2.1, §2.3, §2.4, §3.6; RFC 6 §6.1, §6.5, §10.1 | T3.1, T3.2, T3.7, T3.10 |
| R2 | Refcount = `CR` keys, `live` = nonzero chunk records, in one tx; history counts like live; underflow fails not clamps/recounts; carried list immutable ≤`N` | MUST | RFC 6 §6.1, §6.3; RFC 9 §3.1, §6.3, §7.2 | T3.1, T3.2, T3.7, T3.10 |
| R3 | Block states `live`/`retired`/`deleted`; each transition one tx with `BC`/`BR`/`BD`; retirement where `live` hits zero; `not_before` trash/put rules; resurrection; `deleted` final | invariant | RFC 9 §3.1, §3.7; RFC 6 §7.1, §7.2; RFC 16 §4.2 | T3.1, T3.2 |
| R4 | Adoption by state: `retired` resurrects, `deleted` refuses (clone Lost, restore fails); carrying commit repoints; both writers serialize; offload adoption deferred | MUST | RFC 9 §3.3; RFC 6 §7.2; plan §6.1 | T3.2 |
| R5 | `MarkDue`: `K`-bounded, §3.5 verification/refusal (`Refused`/`ErrReferenced`), tracked `Recheck`/hold/pause gates (`ErrDeleterHeld`/`ErrPaused`), added alongside `Due`/`MarkDeleted`; `Due` and `MarkDeleted` are removed with their callers in T3.8 | MUST | RFC 9 §2.1, §3.1, §3.5, §6.4, §7.5, §8; RFC 6 §10.1, §11.1; plan §1.3 | T3.7, T3.8 |
| R6 | `Marked`/`MarkGone`/`Prune`: `MarkedBlock` times, `BD` success, prune waits later passed `Recheck`, own chunks only; replaces `Deleted` and the old `Prune` form and callers | MUST | RFC 9 §3.1, §8; RFC 6 §10.1, §11.1; plan §1.3 | T3.8 |
| R7 | Record before delete; `MarkedAt` + σ < `started`; restart from `BD`/`BR` without scan; per-block isolation; conflict retry re-reads; metadata unwritable changes nothing | MUST | RFC 9 §3.1, §3.2, §3.6, §3.7 | T3.7, T3.8 |
| R8 | Name minted once; intent durable before put; commit consumes/fails absent; state forward; delete only with no non-deleted record/intent; late delete safe; commit guards shard fence | invariant | RFC 9 §3.2, §3.4; RFC 6 §7.6 | T3.4, T3.7 |
| R9 | A shard intent is superseded only once the shard record no longer names its (node, node epoch), a GC partition's by a higher partition epoch; single-node start abandons own-shard intents; abandonment tx/put bound; `Intend`/`Abandon`/`AbandonSuperseded`/`AbandonShardIntents`; commit/abandon conflict | MUST | RFC 9 §3.4, §5.2, §7.6, §8; RFC 6 §7.6, §10.1 | T3.4 |
| R10 | Partitions by first byte (P ≤ 256) with `BR`/`BC` key; `Lease` epoch rises, release never lowers, two holders safe; `State` one snapshot | MUST | RFC 9 §7.3, §7.5, §8; RFC 6 §10.1 | T3.6 |
| R11 | `RecordRecheck` before/after claim put; `RecordNonce` intended/written/`Mismatch`; `NS‖ns‖claim` installation-local; `SetHold` trip reason only preserving other reasons; tracked hold stops later deletes | MUST | RFC 9 §3.5, §6.4, §7.2, §7.4, §7.5, §8; RFC 6 §10.1; RFC 16 §4.2 | T3.3, T3.6, T3.7 |
| R12 | `Settle` K-bounded `BR` move without verification + final nonce tx; `CGEN` raised on claim-answer changes (`0x50`); `PutNamespace` writes unclaimed `NS‖ns‖claim` if absent | MUST | RFC 9 §3.7, §8; RFC 16 §3, §4.2, §4.2.1; RFC 27 §2.1; plan §1.3 | T3.5 |
| R13 | Every GC record has a §7.2 row; new keys follow RFC 16 §4.2.1 (`lease`/`recheck`/`hold`/`pause`/`claim`/`drain`/`CGEN`); each decoder fuzz-tested | MUST | RFC 9 §7.2; RFC 16 §4.2, §4.2.1; plan §1.4, §5 E3 | T3.3, T3.5, T3.6, T3.9 |
| R14 | Drain gate reads share, parked-ref, use, backup and folder records with tracking (`GuardRange`), writes `NS‖ns‖drain` token on pass and leaves an existing mark unchanged; share creation, clone and restore into a drained namespace are refused while the mark exists; keeps `NS‖ns‖info`, `NSR`, claim, key records and mark until final delete; gate lands uncalled in T3.9 and callers switch in T10.6 | MUST | RFC 9 §7.6; RFC 16 §2.3.2 step 7, §3, §4.2 | T3.9, T10.6 |
| R15 | D2 metadata recorder records `gc_retirements_total`, `gc_resurrections_total`, `gc_verify_refusals_total` (and E4's `gc_index_mismatches_total`, `gc_lost_refs_dropped_total`); no `pkg/metrics` import | MUST | RFC 9 §10; plan §4.2 D2 | T3.1, T3.7, T3.10 |
| R16 | E3 test rows: RFC 9 §11.1 block-life rows and §11.2 invariants, RFC 6 §11.1 `Blocks` rows, `Store.Check` `BR`/`BD`/`BC` derivation | test row | RFC 9 §7.4, §11.1, §11.2; RFC 6 §11.1 | T3.10 |
| R17 | `DrainRecords` deletes in K-bounded batches the namespace's `B`/`C`/`CR`/`I` records, derived `BR`/`BD`/`BC` keys and every `NS‖ns` record except `NS‖ns‖info`, `NSR`, `NS‖ns‖claim`, key records and drain mark; `FinishDrain` deletes `info`, `NSR`, `claim`, mark and namespace scope settings in one transaction; each transaction reads `NS‖ns‖drain` with tracked `Get` and does nothing without it; both idempotent, no remote delete | MUST | RFC 9 §7.6, §8; RFC 6 §10.1; RFC 16 §4.2 | T3.9 |
## 4. Decisions this epic takes
- **D1 — view types in `pkg/metadata/entity` (plan §4.2 D1).** Structural `metadata.Blocks`; own calls outside GC view; no marker. Prior art: engine views over `entity` (`pkg/engine/deps.go`).
- **D2 — metadata recorder (plan §4.2 D2).** In-transaction counters through a node-supplied recorder; no `pkg/metrics`; no marker. Prior art: store `Metrics(reg)` and engine recorders.
- **D3 — first-claim record (plan §4.2 D4, RFC 27 §2.1).** `PutNamespace` writes unclaimed `NS‖ns‖claim`; `RecordNonce`/`Settle` follow RFC 27 §2.1. Prior art: RFC 27 §2.1; existing namespace record writes in `pkg/metadata/namespaces.go`, in repo. `decision:` at the codec.
- **D4 — hold reasons (this epic).** `NS‖ns‖gc‖hold` lists reasons; `SetHold` touches the §6.4 trip reason only. `decision:` at `SetHold`; prior art: none found (RFC 9 §7.2).
## 5. Target tree
```text
pkg/metadata/
  blocks.go, blocks_life.go     T3.1, T3.2
  blocks_deleter.go             T3.7, T3.8
  blocks_intents.go             T3.4
  blocks_namespace.go           T3.3, T3.5, T3.6
  blocks_drain.go               T3.9
  check.go, metadatatest/blocks.go  T3.10
pkg/metadata/entity/            T3.3, T3.5, T3.6, T3.9 codecs/fuzz
```
## 6. Subtasks
### T3.1 Block record life, index keys and recorder
**Subtask T3.1 estimate: 3.5 man-days.**
- **Track:** A. **Depends on:** S2. **Covers:** R1, R2, R3, R15. **Deliverables:** `blocks_life.go`: block fields, `BC`/`BR`/`BD` keys, retirement/resurrection, D2 recorder; consumed by T3.2–T3.10, E4/E5. **Acceptance criteria:** R1–R3, R15; counts/keys consistent at commit. **Tests:** RFC 6 §11.1 `refcount`, `offload never resurrects`, `two stores`; RFC 9 §11.2 block-life invariants; fuzz. **Rules:** rules 2, 3, 8, 10, 12.
### T3.2 Adoption and carrying commits
**Subtask T3.2 estimate: 2.5 man-days.**
- **Track:** A. **Depends on:** T3.1. **Covers:** R1, R2, R3, R4. **Deliverables:** adoption/carrying branches in `blocks_life.go` and offload/clone/restore paths; consumed by T3.4 and E5 adoptions. **Acceptance criteria:** R4; adoption/resurrection race safe. **Tests:** RFC 9 §11.1 `serialisation`, `resurrection counts every chunk`; RFC 6 §11.1 `resurrection counts every chunk`, `resurrection race`, `offload never resurrects`. **Rules:** rules 1, 8, 10.
### T3.3 Recheck and hold records
**Subtask T3.3 estimate: 2.5 man-days.**
- **Track:** A. **Depends on:** S2. **Covers:** R11, R13. **Deliverables:** `RecordRecheck`, hold record/`SetHold`, tracked gate read; codecs/fuzz targets registered in both fuzz files (splitting the fuzz cell or weekly shard if full); consumed by T3.6, T3.7, E5, E7. **Acceptance criteria:** R11, R13. **Tests:** hold reasons/commit orders, pause refusal, Recheck/hold fuzz. **Rules:** rules 2, 3, 8, 9 (D4), 10, 12.
### T3.5 Claim nonce, `Settle`, `CGEN` and `PutNamespace`
**Subtask T3.5 estimate: 3.5 man-days.**
- **Track:** A. **Depends on:** T3.1. **Covers:** R12, R13. **Deliverables:** `blocks_namespace.go`/`namespaces.go`: `RecordNonce`, `Settle`, `CGEN`, `PutNamespace` claim; `DeleteNamespace` also deletes the unclaimed `NS‖ns‖claim` record with `info` until T10.6 switches it to the drain gate; codecs/fuzz targets registered in both fuzz files (splitting the fuzz cell or weekly shard if full); consumed by T5.4, T5.5, T5.8, T10.3, T10.5. **Acceptance criteria:** R12, R13; no orphan claim record after delete. **Tests:** `metadatatest` Settle/PutNamespace/CGEN and delete-with-claim-record cleanup; RFC 9 §11.1 `recovered retired blocks` store layer; fuzz. **Rules:** rules 2, 8, 9 (D3), 10, 12.
### T3.6 `Lease` and `State`
**Subtask T3.6 estimate: 2 man-days.**
- **Track:** A. **Depends on:** T3.3, T3.5. **Covers:** R10, R11, R13. **Deliverables:** `Lease`, `State` snapshot, lease codec/fuzz target registered in both fuzz files (splitting the fuzz cell or weekly shard if full); consumed by E5 lease keeper and `Claim`. **Acceptance criteria:** R10, R11, R13. **Tests:** epoch/state snapshot on Badger/FDB, `-race`, lease fuzz. **Rules:** rules 2, 8, 10, 12.
### T3.4 Intents and abandonment
**Subtask T3.4 estimate: 3 man-days.**
- **Track:** A. **Depends on:** T3.1, T3.2, T3.6. **Covers:** R8, R9. **Deliverables:** `blocks_intents.go`: `Intend`/`Abandon`/`AbandonSuperseded`/`AbandonShardIntents`, commit consumption, intent fuzz target registered in both fuzz files (splitting the fuzz cell or weekly shard if full); consumed by E4 `Relocate`/`RetireUnrecorded`, E5 `Forget`, E7 collector. **Acceptance criteria:** R8, R9. **Tests:** RFC 9 §11.1 `intents`, `epoch domain`, `single-node restart`; RFC 6 §11.1 `put intents`, `single-node restart`; fuzz. **Rules:** rules 2, 8, 10, 12.
### T3.7 `MarkDue` verified move and gates
**Subtask T3.7 estimate: 3.5 man-days.**
- **Track:** A. **Depends on:** T3.1, T3.3. **Covers:** R1, R2, R5, R7, R8, R11, R15. **Deliverables:** `blocks_deleter.go`: `MarkDue` and gates added alongside existing `Due`/`MarkDeleted` (old methods stay until T3.8); consumed by E5 deleter source. **Acceptance criteria:** R1, R2, R5, R7, R8, R11, R15. **Tests:** RFC 9 §11.1 `verification`, `gates in both commit orders` (hold and pause legs), `move without a clock`, `mark against Recheck`; RFC 6 §11.1 `verified delete`; commit-order hooks, `-race`. **Rules:** rules 1, 3, 5, 8, 9, 10, 12.
### T3.8 `Marked`, `MarkGone`, `Prune` and callers
**Subtask T3.8 estimate: 3 man-days.**
- **Track:** A. **Depends on:** T3.1, T3.3, T3.7. **Covers:** R5, R6, R7. **Deliverables:** `Marked`/`MarkGone`/`Prune`; remove `Due`, `MarkDeleted`, `Deleted` and old `Prune(names)`; move callers/tests including build-tagged `pkg/engine/conformance/rfc8_offload_test.go`, `.planning/rfc-5-transforms-epic10.md` rename and `docs/internals/kv-layer-guide.md` view row and state diagram/notes (lines 191, 494–502); consumed by E5 deleter and conformance. **Acceptance criteria:** R5, R6, R7. **Tests:** RFC 9 §11.1 `mark against Recheck` (prune wait); RFC 6 §11.1 `prune only its own`; callers green with and without build tags. **Rules:** rules 1, 5, 10, 12.
### T3.9 Drain gate and mark
**Subtask T3.9 estimate: 2.5 man-days.**
- **Track:** A. **Depends on:** T3.5, T3.6. **Covers:** R13, R14, R17. **Deliverables:** `blocks_drain.go` gate/mark/token (gate uncalled; `DeleteNamespace` success path unchanged), tracked drain-mark reads, `DrainRecords`/`FinishDrain` (both read `NS‖ns‖drain` with tracked `Get` per transaction and no-op without it), codec/fuzz target registered in both fuzz files (splitting the fuzz cell or weekly shard if full); consumed by T10.6 callers and E5 `Forget`/held drain. **Acceptance criteria:** R13, R14, R17; gate and drain methods green without changing `DeleteNamespace`'s success path. **Tests:** RFC 9 §11.1 `census added during the key check` read half; gate/idempotence/tracked tests; drain-delete content prefixes/batch/final tests; no-mark no-op and tracked guard conflict tests; fuzz; existing `DeleteNamespace` tests unchanged. **Rules:** rules 1, 2, 8, 10, 12.
### T3.10 Conformance rows, `Store.Check` and model hooks
**Subtask T3.10 estimate: 2 man-days.**
- **Track:** A. **Depends on:** T3.1, T3.2, T3.3, T3.4, T3.5, T3.6, T3.7, T3.8, T3.9. **Covers:** R1, R2, R15, R16. **Deliverables:** `check.go` index checks, `metadatatest/blocks.go` E3 rows/hooks; consumed by E2 model driver, E5/E6. **Acceptance criteria:** R1, R2, R15, R16; E3 rows and invariants green on Badger/FDB. **Tests:** RFC 9 §11.1 `resurrection against the deleter` and E3 rows, §11.2 invariants/seeds; RFC 6 §11.1 `Blocks` rows; Badger/FDB, `-race`, profile. **Rules:** rules 1, 4, 5, 6, 10, 12.
## 7. Order of work
```mermaid
flowchart TD
  S2(["S2"]):::sync --> T3_1["T3.1"] & T3_3["T3.3"]
  T3_1 --> T3_2["T3.2"] & T3_4["T3.4"] & T3_5["T3.5"] & T3_7["T3.7"] & T3_8["T3.8"]
  T3_2 --> T3_4
  T3_3 --> T3_6["T3.6"] & T3_7 & T3_8
  T3_5 --> T3_6 & T3_9["T3.9"]
  T3_6 --> T3_4
  T3_7 --> T3_8
  T3_6 --> T3_9
  T3_8 --> C1(["after T3.8: deleter surface built"]):::sync
  T3_1 & T3_2 & T3_3 & T3_4 & T3_5 & T3_6 & T3_7 & T3_8 & T3_9 --> T3_10["T3.10"]
  T3_10 --> S3(["S3"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T3.1, T3.2, T3.3 | 8.5 | — | block life, adoption, gate records |
| 2 | T3.4, T3.5, T3.6, T3.7, T3.8 | 15 | PR 1 | intents, claim/settle, lease/state, deleter path |
| 3 | T3.9, T3.10 | 4.5 | PR 1, PR 2 | drain mark and conformance rows/Check |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- RFC 27 §2.1 claim/nonce shape has no RFC 27 plan yet; D3 follows it and plan D4 (E1 owns the claim codec; E5/E10 follow). Put-bound wait uses RFC 8 §6.3's D and RFC 0 §1.4's ρ/σ; T3.4 records a `decision:` marker if that constant is not exported.
- T3.5 makes `DeleteNamespace` delete the new `NS‖ns‖claim` record with `info`; T3.9 leaves its success path otherwise unchanged (today's `metadatatest`/`clisuite` expect immediate removal/404); T10.6 switches `DeleteNamespace` and share removal step 7 to E3's gate and updates those expectations.
- T3.4 is listed after T3.6 in order of work because `AbandonSuperseded` needs the partition lease epoch; its id is kept.
- Subtask estimates keep the plan's totals; sizing is settled at issue creation (plan §1.5).
