# Epic 8: Remote, syncer and scheduler seams
**Sources:** [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §4.1, §4.5, §4.10, §4.11, §4.13, §7.1; [RFC 3](../docs/internals/rfcs/rfc-3-syncer.md) §1.3, §2.2, §2.8, §2.10, §7.2; [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §6.1.1, §15.2; [RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §6.2, §9 R13; [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §7.1, §7.5; [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B's `backups` rows; plan D3, D6, D7.
**Track:** C.
**Epic 8 estimate: 7 subtasks, 18 man-days.**
**Depends on:** S2, test foundations built: frozen `Store`/`Flow` surface and stubs, test composition, RFC 4 fault wrapper, clock and leak checks.
**Blocks:** S5: E5, E6 and E7 need these seams; E10 wires them.
## 1. Goal
Epic 8 makes the deferred RFC 4, RFC 3, RFC 8 and RFC 24 seams real.
**At the end of the epic:**
- the five `Store` calls, `RoleRepair` and client limit work in memory and S3 (T8.1, T8.2);
- `Small`, drift, staging/spill, pacing and the codec token hold their rows (T8.3–T8.7).
### 1.1 In scope
RFC 4 §4.1/§4.5/§4.10/§4.11/§4.13, RFC 3 §1.3/§2.2/§2.8/§2.10, RFC 8 §6.1.1 pacing, RFC 24 §6.2 token.
### 1.2 Out of scope
- Copy-staging/raw-transfer legs and backup-location callers: the deferral ledger rows "Raw transfers `FetchRaw`, `UploadRaw`, `FetchVersion`, and copy staging outside relocation" and "RFC 26 file restores, re-home, snapshots, backup-folder legs, parked refs, …" (plan §6.1); `Recheck`'s caller, repair-proof writes, GC `Rate`/`Cost` values and node wiring are E5–E7 and E10.
### 1.3 Names used here
- **E5**, epic 5, GC service lifecycle/recheck: caller of `Recheck`, `Small` and `SetDrift`.
- **E6**, epic 6, compactor: caller of staging and background CPU tokens.
- **E7**, epic 7, collection and audit: a paced GC source.
- **E10**, epic 10, integration: supplies `backups` values and the token source.
- **E11**, epic 11, E2E green: composed-node rows.
- **S2**, test foundations built: end of epic 2.
- **S5**, component seams built: end of E8 and E9.
- **S3**, the S3-compatible object storage service, not a synchronisation point.
## 2. How the general rules apply
The rules are [the RFC 9 plan's §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests | all | memory store under fault wrapper, real syncer, LocalStack over HTTPS, `gctest` |
| rule 2, Fuzz tests where relevant | none | no new decoder; §11.7 drift target is E5's |
| rule 3, Observability follows RFC 25 | T8.6 | no new `gc_` series; E10 registers §10's |
| rule 4, Profiling | T8.3–T8.7 | `internal/prof` leak checks; hot-path rows are E5–E7's |
| rule 5, Public interface and internals | all | package API tests under `-race`; frozen-surface tests updated |
| rule 6, Known failures shrink | all | rows land green; no `known.yaml` |
| rule 7, v2 ignores v1 and imports only contracts | all | codec uses contracts only; no `internal/gc` import change |
| rule 8, Real dependencies for properties of those dependencies | T8.1, T8.3, T8.5 | LocalStack and fault transport; real syncer; real filesystem spill |
| rule 9, Code comment conventions | all | markers at bounds, spill, pacing and token sites |
| rule 10, A test must be able to fail | all | each test names its breakage |
| rule 11, A symbol is exported only if the RFC's interface uses it | T8.1–T8.4 | frozen surface only; helpers unexported |
| rule 12, Each subtask creates only what it declares | all | no stub without its caller; frozen stubs excepted |
## 3. Requirements and invariants
Binding obligations, grouped; Source names the RFC or plan section.

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | The five `Store` calls and `RoleRepair` obey RFC 4's recheck, delete, control-object and repair-proof rules | MUST | RFC 4 §4.1, §4.5, §4.11, §4.13; RFC 9 §7.5 | T8.1 |
| R2 | RFC 4 §7.1's store-call and repair-proof rows pass | test row | RFC 4 §7.1 | T8.1 |
| R3 | One client per store configuration; `Close` refcounts, closed store is `ErrInvalid`, no connection setting | MUST | RFC 4 §4.10 | T8.2 |
| R4 | The limit derives from `upload_workers` + `fetch_workers`, GC's delete/list bound and two probe directions; RFC 4 §7.1 client-limit rows pass | MUST | RFC 4 §4.10, §7.1; RFC 3 §2.10; RFC 9 §7.1 | T8.2 |
| R5 | `Small` is one scheduled transfer request (or one read-then-write) with the 30 s bound, 256 KiB cap and direction health | MUST | RFC 3 §1.3, §2.10 | T8.3 |
| R6 | Those bounds are fixed; the syncer has exactly `upload_workers` and `fetch_workers` as settings | MUST NOT | RFC 3 §2.10; RFC 13 Appendix B | T8.3 |
| R7 | `SetDrift`/`ErrDrift` make only the put direction unhealthy with cause `ErrDrift`; refusal is immediate and gets stay served | MUST | RFC 3 §1.3, §2.8; RFC 4 §4.11 | T8.4 |
| R8 | RFC 3 §7.2's drift and small-body-cap unit rows and RFC 8 §15.2's syncer drift half pass | test row | RFC 3 §7.2; RFC 8 §15.2 | T8.3, T8.4 |
| R9 | One staging budget per process, arrival-order reservations, spill under `backups.spill_path` capped by `backups.spill_max`, cleared at start, budget above the put limit | MUST | RFC 3 §2.2; RFC 13 Appendix B; RFC 9 §4.2 | T8.5 |
| R10 | Sources pace by `Rate`/`Cost`; `Throttled` lowers only its tenant's pace until `Done`; GC registers `Rate`/`Cost`, engine `Rate` 0 | MUST | RFC 8 §6.1.1 | T8.6 |
| R11 | Background CPU holds at most three quarters of parallelism via FIFO tokens per chunk; request path takes none; parallelism is not overridden | MUST | RFC 24 §6.2 | T8.7 |
| R12 | RFC 24 §9 R13's token high-water assertion passes on four cores (its composed `GETATTR` p99 leg is E11 T11.3) | test row | RFC 24 §9 R13 | T8.7 |
## 4. Decisions this epic takes
- **D1, repair-proof role.** Fill frozen stubs; `RoleRepair` takes the next role number and maps by name (plan D3; RFC 4 §4.13). `decision:` roles are sent by name. Prior art: none found (plan D3).
- **D2, client-limit GC term.** Use E5/E6's one per-source bound as a caller term, not a setting (plan D6; RFC 4 §4.10). `decision:` at that constant. Prior art: none found.
- **D3, staging values.** Take `backups` values as plain inputs from E10 (plan D7; RFC 13 Appendix B); `ponytail:` spill is not resumed (RFC 9 §4.2). Prior art: `internal/node/content`, in repo.
- **D4, fixed seams.** Fixed bounds move together (RFC 3 §2.10's `decision:`); FIFO tokens use RFC 24 §6.2's `ponytail:`. Prior art: RFC 3 §2.8 health in repo; Go `x/sync/semaphore` (from memory).
## 5. Target tree
```text
pkg/remote/          T8.1–T8.2, T8.7  store calls, RoleRepair, client limit, codec token
pkg/syncer/pool/     T8.3–T8.5        Small, drift, staging/spill
pkg/workqueue/       T8.6             Rate/Cost pacing and throttled tenant pace
internal/gc/gctest/  T8.3–T8.5 tests  composition for syncer and remote seams
```
## 6. Subtasks
### T8.1 Remote store calls, `RoleRepair` and repair proof
**Subtask T8.1 estimate: 4.5 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R1–R2.
- **Deliverables:** memory/S3 implementations, `remotetest` rows and surface tests (RFC 4 §4.1/§4.5/§4.11/§4.13; D1); consumed by E5. **Acceptance criteria:** R1–R2; frozen surfaces updated. **Tests:** RFC 4 §7.1 store-call/repair-proof rows over memory and S3 (LocalStack, fault transport); `-race`. **Rules:** §2.
### T8.2 Client limit with GC's term
**Subtask T8.2 estimate: 1.5 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R3–R4.
- **Deliverables:** shared client limit from caller terms (RFC 4 §4.10; D2); consumed by E5/E10 wiring. **Acceptance criteria:** R3–R4. **Tests:** RFC 4 §7.1 client-limit rows; close/refcount and closed-store cases; `-race`. **Rules:** §2.
### T8.3 Flow.Small
**Subtask T8.3 estimate: 2.5 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R5–R6, R8.
- **Deliverables:** `Flow.Small` with fixed bounds and updated surface test (RFC 3 §1.3/§2.10; D4); consumed by E5's `Recheck`. **Acceptance criteria:** R5–R6, R8. **Tests:** RFC 3 §7.2 small-body-cap unit legs; request/bound/direction cases; `-race`. **Rules:** §2.
### T8.4 SetDrift and ErrDrift
**Subtask T8.4 estimate: 1.5 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R7–R8.
- **Deliverables:** `SetDrift`/`ErrDrift` put-direction state and cause (RFC 3 §2.8; D4); consumed by E5. **Acceptance criteria:** R7–R8; nil clears without a probe. **Tests:** RFC 3 §7.2 drift row; RFC 8 §15.2 syncer half; `-race`. **Rules:** §2.
### T8.5 Staging budget and spill
**Subtask T8.5 estimate: 3.5 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R9.
- **Deliverables:** one process budget, reservations, spill and start-clear with E10 values (RFC 3 §2.2; D3); consumed by E6/E10. **Acceptance criteria:** R9. **Tests:** relocation-half unit rows: wait without worker, spill cap/path/restart, no-path wait; real filesystem; `-race`. **Rules:** §2.
### T8.6 Workqueue rate pacing
**Subtask T8.6 estimate: 2.5 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R10.
- **Deliverables:** `Rate`/`Cost` pacing and tenant `Throttled` pace in `pkg/workqueue` (RFC 8 §6.1.1); consumed by E5–E7. **Acceptance criteria:** R10. **Tests:** two-tenant isolation, recover on `Done`, `Rate` 0, virtual clock; `-race`. **Rules:** §2.
### T8.7 Codec background CPU token
**Subtask T8.7 estimate: 2 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R11–R12.
- **Deliverables:** per-call token seam on codec `Get`/decode, FIFO pool, request path none (RFC 24 §6.2); consumed by E6/E10. **Acceptance criteria:** R11–R12; token high-water at most three on four cores. **Tests:** token high-water on four cores, FIFO order, request path never waits; `-race`; composed `GETATTR` p99 row is E11 T11.3. **Rules:** §2.
## 7. Order of work
```mermaid
flowchart TD
  S2(["S2 test foundations built"]):::sync --> T8_1["T8.1 Store calls"] & T8_2["T8.2 Client limit"] & T8_3["T8.3 Small"] & T8_4["T8.4 Drift"] & T8_5["T8.5 Staging"] & T8_6["T8.6 Pacing"] & T8_7["T8.7 CPU token"]
  T8_1 & T8_2 --> C8a(["after T8.2: remote seams usable"]):::sync
  T8_3 & T8_4 & T8_5 --> C8b(["after T8.5: syncer seams usable"]):::sync
  T8_1 & T8_2 & T8_3 & T8_4 & T8_5 & T8_6 & T8_7 --> S5(["S5 component seams built"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T8.1–T8.5 | 13.5 | — | remote and syncer seams |
| 2 | T8.6, T8.7 | 4.5 | — (parallel with PR 1) | scheduler pacing and codec token |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- GC's limit term and pacing values are E5/E6 inputs proposed from §11.6; composed `Recheck` rows wait on E5/E10 and the composed `GETATTR` p99 is E11 T11.3.
