# Epic 5: GC service: lifecycle, deleter, recheck, claim and drain
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §2.5, §3.4, §3.6–§3.7, §7.1–§7.3, §7.5–§7.6, §8–§11; [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) §2.1; [RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) §3.3; [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §7.1; [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md) Appendix B.1–B.2; plan §4.2 D4, D6, D8, D9.
**Track:** B.
**Epic 5 estimate: 11 subtasks, 32 man-days.**
**Depends on:** S2, S3; S5; RFC 8 offload plan epics 13, 14 (scheduler bounds and tenancy).
**Blocks:** epics 6, 7, 10 through S6.
## 1. Goal
Epic 5 builds the GC service's core. **At the end of the epic:**
- `New`..`Close`, contexts, lease keeper and one scheduler instance run (RFC 9 §2.5, §7.1, §7.3); deleter/recheck sources, `Claim`/`AcceptCopy`/`Settle`, `Forget` and drain meet RFC 9 §2.5, §3.6–§3.7, §7.1–§7.3, §7.5–§7.6, §8 and RFC 27 §2.1; §3's rows, series and conditions pass (S6 with epics 6 and 7).
### 1.1 In scope
RFC 9 §2.5 behavior, §3.6–§3.7, §7.1–§7.3, §7.5–§7.6, §8 methods, §10 deleter/recheck series and conditions; RFC 27 §2.1 `Claim`/`AcceptCopy`/`Settle`; RFC 23 §3.3 `AcceptCopy`; RFC 4 §7.1 `Recheck`/repair rows with epic 8; #8611 rows.
### 1.2 Out of scope
- Epics 3–4: block metadata transactions, gates and records; epic 6: compactor; epic 7: collector and auditor; epics 8–9: remote/syncer/scheduler seams and `Keys`; epic 10: node wiring, operations, CLI and registration; epic 11: benchmarks and soak.
### 1.3 Names used here
- **E1**, epic 1, interfaces: frozen `internal/gc` surface and claim codec.
- **E3**, epic 3, block life: block records, gates and drain records.
- **E5**, this epic, GC service core.
- **E6**, epic 6, GC compactor source.
- **E7**, epic 7, GC collection and audit sources.
- **E8**, epic 8, remote/syncer/scheduler seams.
- **E9**, epic 9, transforms retirement and key removal.
- **E10**, epic 10, integration: node composes GC.
- **E11**, epic 11, E2E green: benchmarks and measurements.
- **S2**, test foundations built: `gctest`, model, fault wrappers, clock and leak checks.
- **S3**, block life built: block-life transactions and gates pass `metadatatest`.
- **S5**, component seams built: epics 8 and 9 seams real and green.
- **S6**, GC service built: epics 5, 6 and 7 end; every RFC 9 §8 method has behaviour.
## 2. How the general rules apply
Rules are [rfc-9-gc-plan.md §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic)'s, cited by number and bold title without copying.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, **Independent unit tests** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `gctest` composition, real metadata on Badger/FDB, RFC 4 memory store/fault wrapper, RFC 3 syncer, RFC 5 chain over `keystest` at S5; `-race`. |
| rule 2, **Fuzz tests where relevant** | T5.8 | RFC 9 §11.7 `Recheck` drift target; seeds `unit`, target registered in `test/suites.yaml`'s nightly `fuzz` suite and `test/fuzz-weekly/tests.txt` with owner; T5.8 splits the `fuzz` cell or `fuzz-weekly` owner shard when adding it overflows the limit. |
| rule 3, **Observability follows RFC 25** | T5.1, T5.7, T5.8, T5.9 | `Deps.Metrics`, §10 deleter/recheck series, conditions, `gc.delete`/`gc.recheck` spans and logs; epic 3 recorder keeps count counters. |
| rule 4, **Profiling** | all | `internal/prof` leak checks; flat memory and verification reads assertions (T5.6, T5.8). |
| rule 5, **Public interface and internals** | all | tests at RFC 9 §8 methods and source boundaries under `-race` ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)). |
| rule 6, **Known failures shrink** | none | `unit` and `integration` keep no `known.yaml`; rows land green. |
| rule 7, **v2 ignores v1 and imports only contracts** | all | epic 1's `internal/gc/arch_test.go` enforces the import set; no new import. |
| rule 8, **Real dependencies for properties of those dependencies** | T5.6–T5.11 | kind-3 fault wrappers and RFC 4 fault transport, real metadata backends, real RFC 5 chain at S5. |
| rule 9, **Code comment conventions** ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T5.3, T5.6–T5.8, T5.10 | `decision:` markers on constants (D2) and `ponytail:` on `Forget` backoff (D4). |
| rule 10, **A test must be able to fail** | all | each test names the R it breaks; no test asserts a stub. |
| rule 11, **A symbol is exported only if the RFC's interface uses it** | all | only RFC 9 §8 methods exported from epic 1; helpers unexported. |
| rule 12, **Each subtask creates only what it declares** | all | no empty package or callerless stub; every deliverable names its consumer. |
## 3. Requirements and invariants

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `New` validates `Deps` and starts nothing; `Start` registers sources; `Add`/`Remove` add and remove namespace contexts; `Drain` stops posting while in-flight batches commit or abort; `Close` releases leases keeping epochs and closes flows, closing nothing it was handed; no delete before a passed first `Recheck` | MUST | RFC 9 §2.5, §8, §11.1 | T5.1, T5.2, T5.6, T5.8 |
| R2 | Lease keeper acquires on `Add`, renews at a third, releases on `Remove`/`Close`; acquisition raises epoch and release never lowers it; two holders of one partition are safe because every step is conditional on records | MUST | RFC 9 §2.5, §7.3, §8, §9 G18 | T5.2, T5.3 |
| R3 | One scheduler instance per process, tenants the leased (namespace, partition) pairs; bounds stated: deletes in flight, their memory, compactor's encoded-byte share, namespace fairness; each node spends at most a fixed per-node deferred-work metadata-time budget per interval and yields the rest to client operations; dropped posts re-derive from index keys and cursors; `recheck` is the fifth source | MUST | RFC 9 §2.5, §7.1–§7.3, §9 G9–G10; plan §4.2 D8 | T5.1, T5.3, T5.6, T5.8 |
| R4 | Before each delete batch the deleter reads the claim and `Recheck` record: delete a name only while the claim names this installation `owned`, the last `Recheck` passed within two periods, and `MarkedAt` + σ < `started` of that passed `Recheck` (a claim rewrite later than the mark); no delete or prune on drift and drift is raised through `SetDrift`; no delete more than two `Recheck` periods after the claim read was sent (self-fence); pause record stops deletes; `MarkDue` refusals (`MarkResult.Refused`) feed the per-namespace trip tally declared in T5.1; held drain step 3 reads the claim before `DeleteControl` and the remote claim's delete and stops if it no longer answers held | MUST | RFC 9 §3.1, §3.5, §3.6, §6.4, §7.5, §7.6, §9 G14, G16; RFC 27 §2.1 | T5.1, T5.6, T5.8, T5.11 |
| R5 | Delete results: absent is success; each name's result is its own; successes recorded in `BD`, failures stay `deleted` and retry with backoff and jitter; throttling lowers store rate; unavailable remote accumulates backlog and raises a health condition; conflicts retry re-reading the record; metadata unwritable deletes nothing; one block's failure stops no other | MUST | RFC 9 §3.6, §9 G8, §11.3 | T5.6, T5.7 |
| R6 | A remote object is deleted only once its block record is `deleted`, reached from `retired` after `not_before` with no reverse ref key and no intent; GC times are store time; deleter stops and raises a condition while local clock differs from store time by more than the clock skew limit; abandonment waits the put bound; retirement/resurrection moves only forward | invariant | RFC 9 §3.1–§3.4, §3.7, §8 `MarkDue`, §9 G1–G4, G11, §11.1 | T5.6, T5.7 |
| R7 | `Recheck` runs every `Recheck` period on every store of a namespace as small calls (`Flow.Small`), reads each setting and one version page per call, retries transient errors, records `passed` false without drift when unread, raises drift only on a differing read or two unread periods; an undecodable claim puts nothing and records `passed` false; reads the claim before rewriting; records intended nonce before put and written after; a mismatch records `Mismatch` and raises the claim generation; every node reads the record at `Add` and each period and applies `SetDrift` | MUST | RFC 9 §7.5, §8, §11.7; RFC 4 §7.1; RFC 27 §2.1 | T5.1, T5.8 |
| R8 | Each `Recheck` calls `Keys.Repair` (reads `keys` object back, re-puts if lagging under key lock, retries destroy-queued repair) and runs RFC 5 Appendix B.1 primary-version/key-state read even after an earlier step fails; version drift is repaired through `DeleteVersions` and `RoleRepair` proof; a failed step or `Keys.Repair` retries next period | MUST | RFC 9 §7.5; RFC 4 §7.1; RFC 5 Appendix B.1–B.2 | T5.9 |
| R9 | `Claim` reads nonce record through `Blocks.State`, then claim through `Remote.GetControl`, then record again; answers first applicable of foreign (claim names another installation or `released`, or missing when `claimed` set), copy (nonce not recorded under current instance part or `Mismatch` set), pending (`claimed` not set), held; writes nothing and opens no flow; undecodable claim bytes or read error answer unread (retry; no delete) | MUST | RFC 9 §2.5, §8; RFC 27 §2.1; RFC 4 §4.13 | T5.4 |
| R10 | `AcceptCopy` records the claim nonce as accepted (`RecordNonce`), runs `Blocks.Settle`, then runs `Claim`; each step idempotent; `Settle` last transaction only while accepted sets instance to current, writes accepted nonce as written, clears accepted/mismatch/intended, sets claimed; a claim nonce changed meanwhile fails (copy) | MUST | RFC 9 §2.5, §3.7, §8, §9 G17; RFC 23 §3.3; RFC 27 §2.1 | T5.5 |
| R11 | `Forget` deletes content records (`B`/`C`/`CR`/`I`), derived `BR`/`BD`/`BC` keys and `NS‖ns` records except `NS‖ns‖info`, its `NSR` key, `NS‖ns‖claim`, key records and drain mark in K-bounded transactions (`DrainRecords`, each reading the mark with tracked `Get`), issues no remote delete, runs `Keys.RemoveAll`, then `FinishDrain` deletes `info`, `NSR`, claim, mark and namespace scope settings in one transaction after reading the mark with tracked `Get`; retries with uncapped backoff while mark remains; idempotent | MUST | RFC 9 §7.6, §8; RFC 27 §2.1 | T5.10 |
| R12 | Held drain runs steps 1–3: GC drains blocks to none, trash empty and intents empty; `Keys.RemoveAll` destroys keys or none under check token; step 3 reads the claim and, when it no longer answers held, stops and routes pending/foreign/copy to `Forget` and unread to `Claim` retries at once, otherwise deletes other control objects through `DeleteControl`, the remote claim, `DrainRecords` and `FinishDrain`; pause record stops passes/batches; draining intents abandon at once; drain resumes from mark | MUST | RFC 9 §7.6, §8, §3.4 | T5.6, T5.10, T5.11 |
| R13 | `Conditions` derives `gc_deletion_backlog` and `gc_clock_skew` from current evidence; deleter/recheck record `gc_` series, `gc_pass_seconds` op=delete/recheck and `gc.delete`/`gc.recheck` spans; logs carry `component=gc` and trace ID; scheduler `source` label stays the closed five-value set with `gc_recheck` | MUST | RFC 9 §8, §10; RFC 25 §3.9; plan §4.2 D8 | T5.1, T5.7, T5.8 |
| R14 | RFC 9 test rows pass: §11.1 `lifecycle`, `namespace churn`, `scheduler drop`, `time never permits`, `drift`, `late put`, `reply`, `restore within one Recheck period`; §11.3 remote-fault, two-namespace/two-store, drift-mid-drain; §11.2 `no loss`/`no leak`/`state machine`; §11.7 drift target | test row | RFC 9 §11.1–§11.3, §11.7 | T5.5, T5.6, T5.7, T5.8, T5.9, T5.10, T5.11 |
| R15 | RFC 4 §7.1 `Recheck`/repair rows pass with E8; #8611 bounded-calls, no-lock-held and uncertain-delete rows pass | test row | RFC 4 §7.1; plan §1.4 | T5.6, T5.8, T5.9, T5.11 |
## 4. Decisions this epic takes
- **D1, claim and accept-copy (plan §4.2 D4; RFC 27 §2.1).** `Claim` writes nothing, `AcceptCopy` records acceptance, runs `Settle`, ends with `Claim`; v1.0-rc refusal and node gate stay in epic 10; prior art: RFC 27 §2.1.
- **D2, bounds and constants (plan §4.2 D6; RFC 9 §7.1, §7.3, §7.5, §3.7; RFC 4 §4.10).** One delete-and-list bound constant also GC's client-limit term; per-node deferred-work metadata-time budget `deferredWorkBudget` (tested in T5.3); fixed partition count, lease duration/third renewal, `Recheck` period and skew limit with `decision:` markers; prior art: none found.
- **D3, recheck fifth source (plan §4.2 D8).** `recheck` joins scheduler sources and `gc_recheck` the closed `source` label set; prior art: RFC 8 §6.1.1 labels.
- **D4, `Forget` backoff and `Keys.Repair` (plan §4.2 D9; RFC 9 §7.6, §7.5).** `Forget` uses uncapped backoff with `ponytail:` and no stuck-drain condition; `Keys.Repair` runs each `Recheck` with Appendix B.1's shared read; prior art: provider `Run` ticker, in repo.
## 5. Target tree
```text
internal/gc/: gc.go deps.go T5.1/T5.3/T5.4/T5.5/T5.10/T5.11; lease.go T5.2; deleter.go T5.6/T5.7;
  recheck.go T5.8/T5.9; metrics.go T5.7/T5.8; recheck_fuzz_test.go T5.8 — as §6.
```
## 6. Subtasks
### T5.1 Lifecycle, contexts and conditions
**Subtask T5.1 estimate: 4.5 man-days.**
- **Track:** B. **Depends on:** S2, S3. **Covers:** R1, R3, R4, R7, R13. **Deliverables:** `gc.go`/`deps.go` lifecycle, contexts, `Conditions`, `Metrics`, and the unexported per-namespace trip tally and threshold trip (RFC 9 §6.4): counts lows, resets at process start and when T7.5 starts a new audit period, calls `View.Blocks.SetHold(true)` on crossing and retries a failed call with backoff until it succeeds or the namespace's context ends, a period reset not cancelling a pending trip; consumed by node, E6/E7 sources, T5.6 refused counter and T7.5 audit lows/period/clearing. **Acceptance criteria:** RFC 9 §2.5, §8, §10; `New` starts nothing, `Drain`/`Close` order; tally resets and calls `SetHold` on threshold; a failed `SetHold(true)` is retried with backoff until success or context end, across a period reset. **Tests:** tally threshold/reset, refusal crossing calls `SetHold`, failed `SetHold` retry with backoff survives a period reset, lifecycle order; `-race`, `internal/prof`. **Rules:** §2 rules 1, 3, 5, 7, 10, 11, 12.
### T5.2 Lease keeper
**Subtask T5.2 estimate: 2 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1. **Covers:** R1, R2. **Deliverables:** `lease.go` lease keeper over `Blocks.Lease`, constants with `decision:` markers; consumed by T5.3/T5.6/T5.8. **Acceptance criteria:** RFC 9 §2.5, §7.3, §9 G18. **Tests:** RFC 9 §11.1 `lifecycle` epoch assertion, sim clock, `-race`. **Rules:** §2 rules 1, 3, 9, 10, 12.
### T5.3 Scheduler instance, bounds and pass gates
**Subtask T5.3 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1, T5.2; RFC 8 offload plan epics 13, 14. **Covers:** R2, R3. **Deliverables:** scheduler setup, registration, re-derivation, pause snapshot; `deferredWorkBudget` constant (D2) and accounting/yield for GC sources; consumed by E6/E7 sources. **Acceptance criteria:** RFC 9 §7.1, §11.1; per-node interval budget accounted and yielded. **Tests:** random drops at ½, sim clock, `-race`; deferred work yields when the interval budget is spent. **Rules:** §2 rules 1, 3, 5, 9, 10, 12.
### T5.4 Claim check
**Subtask T5.4 estimate: 2 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.1. **Covers:** R9. **Deliverables:** `Claim` in `gc.go` over E1 claim codec and E3 `State`; consumed by node/E10. **Acceptance criteria:** RFC 27 §2.1 answer order; writes nothing; no `Start`/flow; undecodable claim is an error (unread). **Tests:** held/copy/foreign/pending table, nonce in either read, zero writes, undecodable bytes -> unread error; `gctest`. **Rules:** §2 rules 1, 5, 11, 12.
### T5.5 AcceptCopy and Settle
**Subtask T5.5 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.4. **Covers:** R10, R14. **Deliverables:** `AcceptCopy` and `Settle` contract over E3 `Blocks.Settle`; consumed by E10 accept-copy operation. **Acceptance criteria:** RFC 9 §9 G17; RFC 27 §2.1. **Tests:** crash resume, nonce changed, RFC 9 §11.2 `state machine`; §11.1 `recovered retired blocks` E5 half (`AcceptCopy` settles recovered retired blocks before `Claim`/serving); E3 `metadatatest` enforces transition half. **Rules:** §2 rules 1, 5, 10, 12.
### T5.6 Deleter source
**Subtask T5.6 estimate: 4 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1, T5.3. **Covers:** R1, R3–R6, R12, R14, R15. **Deliverables:** `deleter.go` source: `MarkDue`→claim/`Recheck` check→`Remote.Delete` batches→`MarkGone`→`Prune`, self-fence, pause read, drift stop, delete only when `MarkedAt` + σ < `started`, `MarkResult.Refused` recorded in T5.1's per-namespace trip tally (which calls `SetHold(true)` on crossing); consumed by E7/E11. **Acceptance criteria:** RFC 9 §3.6, §7.5, §9 G1–G4, G8, G14, G16. **Tests:** RFC 9 §11.1 `lifecycle`, `namespace churn`, `scheduler drop`, `time never permits`, `late put`, `reply`; §11.3 remote-fault, two-namespace/two-store; §11.2 `no loss`/`no leak`/`state machine`; `MarkedAt` + σ < `started`; self-fence bound *T*; refusal feeds T5.1 tally; #8611 uncertain-delete; fault transport, `-race`. **Rules:** §2 rules 1, 3, 4, 5, 8, 10, 12.
### T5.7 Deleter failures, clock skew and observability
**Subtask T5.7 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1, T5.6. **Covers:** R5, R6, R13, R14. **Deliverables:** failures, clock skew, `gc_clock_skew`/`gc_deletion_backlog`, deleter series and logs; consumed by E10 alerts. **Acceptance criteria:** RFC 9 §3.6, §10. **Tests:** RFC 9 §11.3 throttling/partial/lost-reply; §11.1 `time never permits` skew; condition/metric tests; `-race`. **Rules:** §2 rules 1, 3, 4, 9, 10, 12.
### T5.8 Recheck source
**Subtask T5.8 estimate: 4.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.3, T5.4, T5.6. **Covers:** R1, R3, R4, R7, R13, R14, R15. **Deliverables:** `recheck.go` source and drift fuzz target registered in both fuzz files (splitting the `fuzz` cell or `fuzz-weekly` owner shard if full); consumed by E10 `Recheck` wiring. **Acceptance criteria:** RFC 9 §7.5, §11.7; RFC 4 §7.1; undecodable claim puts nothing and records `passed` false. **Tests:** RFC 9 §11.1 `restore within one Recheck period`, `stale image` crash between intended nonce and put; §11.7 drift target; undecodable claim puts nothing/`passed` false; RFC 4 §7.1 `Recheck` rows; #8611 bounded-calls/no-lock-held; `-race`. **Rules:** §2 rules 1, 2, 3, 4, 5, 8, 9, 10, 12.
### T5.9 Recheck version repair and Keys.Repair
**Subtask T5.9 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.8. **Covers:** R8, R14, R15. **Deliverables:** version repair, `repair` proof and the `Keys.Repair` call added to T5.8's `recheck.go` (consumes E8's `DeleteVersions`/`RoleRepair` and E9's `Keys.Repair`); part of the Recheck pass E10 wires; owns RFC 9 §11.1's `drift` row whole. **Acceptance criteria:** RFC 9 §7.5; RFC 9 §11.1 `drift` row end to end; RFC 4 §7.1. **Tests:** RFC 9 §11.1 `drift` whole row (wait for `Recheck`, purge by version ID, no early prune, resume, claim change stops deletes) and §11.3 drift-mid-drain version-ID assertions; RFC 4 §7.1 `Recheck`/repair rows; failed-step `Keys.Repair`; `keystest` at S5. **Rules:** §2 rules 1, 5, 8, 10, 12.
### T5.10 Forget
**Subtask T5.10 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.1. **Covers:** R11, R12, R14. **Deliverables:** `Forget` over `Blocks.DrainRecords`/`Keys.RemoveAll`/`Blocks.FinishDrain`, no remote calls; consumed by T5.11's non-held routing and E10 drain. **Acceptance criteria:** RFC 9 §7.6, §8. **Tests:** RFC 9 §11.2 `no leak`; crash replay each batch; `Forget` makes no remote call; epic 9 chain and epic 2 crash hooks at S5. **Rules:** §2 rules 1, 5, 8, 9, 10, 12.
### T5.11 Held drain
**Subtask T5.11 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.1, T5.4, T5.6, T5.8, T5.10. **Covers:** R4, R12, R14, R15. **Deliverables:** held drain steps 1–3: block drain to none/trash empty; `Keys.RemoveAll` under check token; step 3 re-reads the claim with T5.4's `Claim`; when it no longer answers held, stops and routes the answer at once (pending, foreign or copy to `Forget`, unread waits and retries `Claim`), otherwise `DeleteControl`, remote claim delete, `DrainRecords`, `FinishDrain`; consumed by E10 drain execution. **Acceptance criteria:** RFC 9 §7.6 order, claim read and routing before step 3, and mark resume. **Tests:** §11.2 `no leak`; claim changed after step 2 routes pending/foreign/copy to `Forget` and unread to `Claim` retries before any step 3 delete; `DrainRecords` failing after the remote claim delete routes through `Forget` and finishes the drain; #8611 no-lock-held; `-race`. **Rules:** §2 rules 1, 3, 5, 8, 9, 10, 12.
## 7. Order of work
```mermaid
flowchart TD
  S2(["S2 test foundations"]):::sync --> T5_1["T5.1 Lifecycle"]
  S3(["S3 block life"]):::sync --> T5_1
  T5_1 --> T5_2["T5.2 Lease keeper"] --> T5_3["T5.3 Scheduler and gates"] --> C1(["after T5.3: usable by epics 6/7"]):::sync
  T5_1 --> T5_4["T5.4 Claim"] & T5_6["T5.6 Deleter"] & T5_10["T5.10 Forget"] & T5_11["T5.11 Held drain"]
  S5(["S5 component seams"]):::sync --> T5_4 & T5_8["T5.8 Recheck"] & T5_10 & T5_11
  T5_4 --> T5_5["T5.5 AcceptCopy/Settle"] & T5_8 & T5_11
  T5_3 --> T5_6 & T5_8
  T5_6 --> T5_7["T5.7 Deleter failures"] & T5_8 & T5_11
  T5_8 --> T5_9["T5.9 Recheck repair"] & T5_11
  T5_10 --> T5_11
  T5_9 --> C2(["after T5.9: epic 5 core ready for S6"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T5.1, T5.2, T5.3 | 9 | — | lifecycle, leases, scheduler and gates every source shares |
| 2 | T5.4, T5.5, T5.6, T5.7 | 11 | PR 1, S5 | claim/settle and deleter end to end |
| 3 | T5.8, T5.9, T5.10, T5.11 | 12 | PR 2, S5 | recheck, repair, Forget and held drain |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- RFC 9 §12's unmeasured constants (lease, `Recheck` period, skew limit, partition count) stay proposals with `decision:` markers until epic 11's measurements; RFC 27's plan does not exist, so epic 5 follows RFC 27 §2.1 ahead of it (plan §4.2 D4).
- The per-node deferred-work budget's removal-phase-2 half is tracked in the plan's §6.1 deferral ledger row "The deferred-work metadata-time budget's removal-phase-2 half" (engine RFC 8 offload epic 14, T14.5/R29); E11 R12 lists `deferredWorkBudget` among the constants to settle.
- Held drain step 3 deletes the remote claim before GC's sources stop; a `Recheck` already past its claim read can put the claim back. Tracked in the plan's §6.1 deferral ledger row "Stopping a namespace's `Recheck` before held drain step 3 deletes the remote claim"; stop `Recheck` before step 3 as a follow-up RFC 9 §7.6 / T5.11 change.
