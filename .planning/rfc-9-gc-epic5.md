# Epic 5: GC service: lifecycle, deleter, recheck, claim and drain
**Sources:** [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §2.5, §3.4, §3.6–§3.7, §7.1–§7.3, §7.5–§7.6, §8–§11; [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) §2.1; [RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) §3.3; [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §7.1; [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md) Appendix B.1–B.2; plan §4.2 D4, D6, D8, D9.
**Track:** B.
**Epic 5 estimate: 11 subtasks, 32 man-days.**
**Depends on:** S2, S3; S5; RFC 8 offload plan epics 13, 14 (scheduler bounds and tenancy).
**Blocks:** epics 6, 7, 10 through S6.
## 1. Goal
Epic 5 builds the GC service's core. **At the end of the epic:**
- `New`..`Close`, contexts, lease keeper and one scheduler instance run (RFC 9 §2.5, §7.1, §7.3; plan §5 epic 5 bullet 1); deleter/recheck sources, `Claim`/`AcceptCopy`/`Settle`, `Forget` and drain meet RFC 9 §2.5, §3.6–§3.7, §7.1–§7.3, §7.5–§7.6, §8 and RFC 27 §2.1; the rows, series and conditions of plan §5 epic 5 pass (S6 with epics 6 and 7).
### 1.1 In scope
RFC 9 §2.5 behavior, §3.6–§3.7, §7.1–§7.3, §7.5–§7.6, §8 methods, §10 deleter/recheck series and conditions; RFC 27 §2.1 `Claim`/`AcceptCopy`/`Settle`; RFC 23 §3.3 `AcceptCopy`; RFC 4 §7.1 `Recheck`/repair rows with epic 8; #8611 rows.
### 1.2 Out of scope
- Epics 3–4: block metadata transactions, gates and records; epic 6: compactor; epic 7: collector and auditor; epics 8–9: remote/syncer/scheduler seams and `Keys`; epic 10: node wiring, operations, CLI and registration; epic 11: benchmarks and soak.
### 1.3 Names used here
- **S2**, test foundations built: `gctest`, model, fault wrappers, clock and leak checks.
- **S3**, block life built: block-life transactions and gates pass `metadatatest`.
- **S5**, component seams built: epics 8 and 9 seams real and green.
- **S6**, GC service built: epics 5, 6 and 7 end; every RFC 9 §8 method has behaviour.
## 2. How the general rules apply
Rules are [rfc-9-gc-plan.md §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic)'s, cited by number and bold title without copying.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, **Independent unit tests** ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `gctest` composition, real metadata on Badger/FDB, RFC 4 memory store/fault wrapper, RFC 3 syncer, RFC 5 chain over `keystest` at S5; `-race`. |
| rule 2, **Fuzz tests where relevant** | T5.8 | RFC 9 §11.7 `Recheck` drift target; seeds `unit`, target nightly `fuzz`. |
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
| R1 | `New`..`Close` lifecycle and contexts as RFC 9 §2.5, §8 define; no delete before a passed first `Recheck` | MUST | RFC 9 §2.5, §8, §11.1 | T5.1, T5.2, T5.8 |
| R2 | Lease keeper and lease non-safety as RFC 9 §7.3, §9 G18 define | MUST | RFC 9 §2.5, §7.3, §8, §9 G18 | T5.2, T5.3 |
| R3 | One scheduler instance, sources, bounds and bounded-work invariants as RFC 9 §7.1–§7.3, §9 G9–G10; `recheck` fifth source (plan §4.2 D8) | MUST | RFC 9 §2.5, §7.1–§7.3, §9 G9–G10; plan §4.2 D8 | T5.1, T5.3, T5.6, T5.8 |
| R4 | Deleter gate, prune wait, self-fence, pause read and drift stop as RFC 9 §3.6, §7.5, §9 G14, G16; RFC 27 §2.1 | MUST | RFC 9 §3.6, §7.5, §9 G14, G16; RFC 27 §2.1 | T5.6, T5.8 |
| R5 | Delete result and failure handling as RFC 9 §3.6, §9 G8, §11.3 | MUST | RFC 9 §3.6, §9 G8, §11.3 | T5.6, T5.7 |
| R6 | Deletion invariants, store-time/clock-skew stop and late-put bound as RFC 9 §3.4, §3.7, §9 G1–G4, G11, §11.1 | invariant | RFC 9 §3.4, §3.7, §8 `MarkDue`, §9 G1–G4, G11, §11.1 | T5.6, T5.7 |
| R7 | `Recheck` schedule, small calls, drift rule, claim nonce rewrite and `SetDrift` as RFC 9 §7.5, §8, §11.7; RFC 4 §7.1; RFC 27 §2.1 | MUST | RFC 9 §7.5, §8, §11.7; RFC 4 §7.1; RFC 27 §2.1 | T5.1, T5.8 |
| R8 | Versioning repair, `repair` proof and `Keys.Repair` as RFC 9 §7.5; RFC 4 §7.1; RFC 5 Appendix B.1–B.2 | MUST | RFC 9 §7.5; RFC 4 §7.1; RFC 5 Appendix B.1–B.2 | T5.9 |
| R9 | `Claim` read order, no writes and answers as RFC 9 §2.5, §8; RFC 27 §2.1 | MUST | RFC 9 §2.5, §8; RFC 27 §2.1 | T5.4 |
| R10 | `AcceptCopy`/`Settle` steps and nonce contract as RFC 9 §2.5, §3.7, §8, §9 G17; RFC 23 §3.3; RFC 27 §2.1 | MUST | RFC 9 §2.5, §3.7, §8, §9 G17; RFC 23 §3.3; RFC 27 §2.1 | T5.5 |
| R11 | `Forget` record-only drain and retry as RFC 9 §7.6, §8; RFC 27 §2.1 | MUST | RFC 9 §7.6, §8; RFC 27 §2.1 | T5.10 |
| R12 | Held drain steps 1–3 and mark resume as RFC 9 §7.6, §8 | MUST | RFC 9 §7.6, §8 | T5.6, T5.11 |
| R13 | Observability: `Conditions`, series, spans and logs as RFC 9 §8, §10; scheduler labels plan §4.2 D8 | MUST | RFC 9 §8, §10; plan §4.2 D8 | T5.1, T5.7, T5.8 |
| R14 | RFC 9 §11.1–§11.3 and §11.7 rows named in plan §5 epic 5 pass | test row | RFC 9 §11.1–§11.3, §11.7; plan §5 epic 5 | T5.1, T5.3, T5.4, T5.5, T5.6, T5.7, T5.8, T5.10, T5.11 |
| R15 | RFC 4 §7.1 `Recheck`/repair rows with epic 8 and #8611 bounded-calls, no-lock-held, uncertain-delete rows pass | test row | RFC 4 §7.1; plan §5 epic 5 | T5.6, T5.8, T5.9, T5.11 |
## 4. Decisions this epic takes
- **D1, claim and accept-copy (plan §4.2 D4; RFC 27 §2.1).** `Claim` writes nothing, `AcceptCopy` records acceptance, runs `Settle`, ends with `Claim`; v1.0 refusal and node gate stay in epic 10; prior art: RFC 27 §2.1.
- **D2, bounds and constants (plan §4.2 D6; RFC 9 §7.1, §7.3, §7.5, §3.7).** One deletes-in-flight constant also GC's client-limit term; fixed partition count, lease duration/third renewal, `Recheck` period and skew limit with `decision:` markers; prior art: none found.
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
- **Track:** B. **Depends on:** S2, S3. **Covers:** R1, R3, R7, R13, R14. **Deliverables:** `gc.go`/`deps.go` lifecycle, contexts, `Conditions`, `Metrics` (plan §5 epic 5 bullet 1). **Acceptance criteria:** RFC 9 §2.5, §8; plan §5 epic 5. **Tests:** RFC 9 §11.1 `lifecycle`, `namespace churn`; `-race`, `internal/prof`. **Rules:** §2 rules 1, 3, 5, 7, 10, 11, 12.
### T5.2 Lease keeper
**Subtask T5.2 estimate: 2 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1. **Covers:** R1, R2. **Deliverables:** `lease.go` lease keeper over `Blocks.Lease`, constants with `decision:` markers (RFC 9 §7.3; plan §5 epic 5 bullet 1). **Acceptance criteria:** RFC 9 §2.5, §7.3, §9 G18. **Tests:** RFC 9 §11.1 `lifecycle` epoch assertion, sim clock, `-race`. **Rules:** §2 rules 1, 3, 9, 10, 12.
### T5.3 Scheduler instance, bounds and pass gates
**Subtask T5.3 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1, T5.2; RFC 8 offload plan epics 13, 14. **Covers:** R2, R3, R14. **Deliverables:** scheduler setup, registration, re-derivation, pause snapshot (RFC 9 §2.5, §7.1; plan §4.2 D6, D8). **Acceptance criteria:** RFC 9 §7.1, §11.1; plan §5 epic 5 bullets 1 and 3. **Tests:** RFC 9 §11.1 `scheduler drop`, random drops at ½, sim clock, `-race`. **Rules:** §2 rules 1, 3, 5, 9, 10, 12.
### T5.4 Claim check
**Subtask T5.4 estimate: 2 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.1. **Covers:** R9, R14. **Deliverables:** `Claim` in `gc.go` (RFC 9 §2.5, §8; RFC 27 §2.1). **Acceptance criteria:** RFC 27 §2.1 answer order; writes nothing; no `Start`/flow. **Tests:** held/copy/foreign/pending table, nonce in either read, zero writes; `gctest`. **Rules:** §2 rules 1, 5, 11, 12.
### T5.5 AcceptCopy and Settle
**Subtask T5.5 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.4. **Covers:** R10, R14. **Deliverables:** `AcceptCopy` and `Settle` contract over epic 3's `Blocks.Settle` (RFC 9 §2.5, §3.7, §8; RFC 23 §3.3; RFC 27 §2.1). **Acceptance criteria:** RFC 9 §9 G17; RFC 27 §2.1; plan §5 epic 5 bullet 4. **Tests:** crash resume, nonce changed, RFC 9 §11.2 `state machine`; epic 3 `metadatatest` enforces transition half. **Rules:** §2 rules 1, 5, 10, 12.
### T5.6 Deleter source
**Subtask T5.6 estimate: 4 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1, T5.3. **Covers:** R3–R6, R12, R14, R15. **Deliverables:** `deleter.go` source (RFC 9 §3.6, §7.1, §7.5, §8; plan §5 epic 5 bullet 2). **Acceptance criteria:** RFC 9 §3.6, §7.5, §9 G1–G4, G8, G14, G16. **Tests:** RFC 9 §11.1 `time never permits`, `late put`, `reply`, `restore within one Recheck period`; §11.3 remote-fault, two-namespace/two-store, drift-mid-drain; §11.2 `no loss`/`no leak`/`state machine`; #8611 uncertain-delete; fault transport, `-race`. **Rules:** §2 rules 1, 3, 4, 5, 8, 10, 12.
### T5.7 Deleter failures, clock skew and observability
**Subtask T5.7 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, T5.1, T5.6. **Covers:** R5, R6, R13, R14. **Deliverables:** failures, clock skew, `gc_clock_skew`/`gc_deletion_backlog`, deleter series and logs (RFC 9 §3.6–§3.7, §10; plan bullet 2). **Acceptance criteria:** RFC 9 §3.6, §10. **Tests:** RFC 9 §11.3 throttling/partial/lost-reply; §11.1 `time never permits` skew; condition/metric tests; `-race`. **Rules:** §2 rules 1, 3, 4, 9, 10, 12.
### T5.8 Recheck source
**Subtask T5.8 estimate: 4.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.3, T5.4. **Covers:** R1, R3, R4, R7, R13, R14, R15. **Deliverables:** `recheck.go` source and drift fuzz target (RFC 9 §7.5, §8, §11.7; RFC 4 §7.1; plan bullet 3). **Acceptance criteria:** RFC 9 §7.5, §11.7; RFC 4 §7.1. **Tests:** RFC 9 §11.1 `drift`, `restore within one Recheck period`; §11.3 drift-mid-drain; §11.7 drift target; RFC 4 §7.1 `Recheck` rows; #8611 bounded-calls/no-lock-held; `-race`. **Rules:** §2 rules 1, 2, 3, 4, 5, 8, 9, 10, 12.
### T5.9 Recheck version repair and Keys.Repair
**Subtask T5.9 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.8. **Covers:** R8, R15. **Deliverables:** `recheck.go` version repair, `repair` proof, `Keys.Repair` (RFC 9 §7.5; RFC 4 §7.1; RFC 5 Appendix B.1–B.2; plan §4.2 D9). **Acceptance criteria:** RFC 9 §7.5; RFC 4 §7.1. **Tests:** RFC 4 §7.1 `Recheck`/repair rows; failed-step `Keys.Repair`; `keystest` at S5. **Rules:** §2 rules 1, 5, 8, 10, 12.
### T5.10 Forget
**Subtask T5.10 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.1. **Covers:** R11, R14. **Deliverables:** `Forget` (RFC 9 §7.6, §8; RFC 27 §2.1; plan bullet 4). **Acceptance criteria:** RFC 9 §7.6. **Tests:** RFC 9 §11.2 `no leak`; crash replay each batch; epic 9 chain and epic 2 crash hooks at S5. **Rules:** §2 rules 1, 5, 8, 9, 10, 12.
### T5.11 Held drain
**Subtask T5.11 estimate: 2.5 man-days.**
- **Track:** B. **Depends on:** S2, S3, S5, T5.1, T5.6. **Covers:** R12, R14, R15. **Deliverables:** held drain steps 1–3 (RFC 9 §7.6, §8; plan bullet 4). **Acceptance criteria:** RFC 9 §7.6 order and mark resume. **Tests:** RFC 9 §11.3 drift-mid-drain; §11.2 `no leak`; #8611 no-lock-held; `-race`. **Rules:** §2 rules 1, 3, 5, 8, 9, 10, 12.
## 7. Order of work
```mermaid
flowchart TD
  S2(["S2 test foundations"]):::sync --> T5_1["T5.1 Lifecycle"]
  S3(["S3 block life"]):::sync --> T5_1
  T5_1 --> T5_2["T5.2 Lease keeper"] --> T5_3["T5.3 Scheduler and gates"] --> C1(["after T5.3: usable by epics 6/7"]):::sync
  T5_1 --> T5_4["T5.4 Claim"] & T5_6["T5.6 Deleter"] & T5_10["T5.10 Forget"] & T5_11["T5.11 Held drain"]
  S5(["S5 component seams"]):::sync --> T5_4 & T5_8["T5.8 Recheck"] & T5_10 & T5_11
  T5_4 --> T5_5["T5.5 AcceptCopy/Settle"] & T5_8
  T5_3 --> T5_6 & T5_8
  T5_6 --> T5_7["T5.7 Deleter failures"] & T5_11
  T5_8 --> T5_9["T5.9 Recheck repair"] --> C2(["after T5.9: epic 5 core ready for S6"]):::sync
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
