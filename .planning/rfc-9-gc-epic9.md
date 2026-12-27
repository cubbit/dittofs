# Epic 9: Transforms retirement, key read-back and removal
**Sources:** [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md) §3.1, §5.2, §5.3, Appendix B.1–B.3, §8.2 (T13 and Appendix B.2 rows); [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §7.5, §7.6, §11.1; [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §4.13; plan D3, D5, D9; RFC 5 plan D8, D9.
**Track:** C.
**Epic 9 estimate: 5 subtasks, 12 man-days.**
**Depends on:** S2, test foundations built: frozen stubs and test composition; RFC 8 offload plan epics 15, 19 (census and encodings); T9.2 also needs T4.1; T9.5 also waits on S3's drain mark from E3.
**Blocks:** S5: E5's `Recheck`, E6's retirement rows and E10's drain.
## 1. Goal
Epic 9 makes RFC 5's removal, key read-back and retirement pieces real.
**At the end of the epic:**
- `Remove` fences pins, checks censuses/exports and erases material or a transform's removal (T9.1, T9.2);
- `Repair` keeps the `keys` object current and runs the shared custody read per `Recheck` (T9.3, T9.4);
- `RemoveAll` removes a drained namespace's keys all or none under the drain token (T9.5).
### 1.1 In scope
RFC 5 `Provider.Remove`, fence/pins/census/erasure, transform removal, `keys` read-back, primary-version/key-state read, retirement removal step; RFC 9 §7.5 `Keys.Repair` and §7.6 key removal; metadata census/export view read by removal.
### 1.2 Out of scope
- Relocation, census walk and the first partition holder's loop: E6 and E4; E9 supplies the removal step they call.
- Operator retire/destroy trigger and CLI, two-node fencing, cluster key-state read and copying-backup folder-block transform coverage: the deferral ledger rows "The trigger that marks material or transform as retiring, and the operator's destroy operation and `dfsctl` command", "Rows needing a second node or process: … RFC 5 §8.2's two-node erasure and unreachable-node fencing", "Cluster-wide propagation of the key-state read" and "RFC 26 file restores, … and a transform's coverage of copying-backup folder blocks" (plan §6.1).
- Drain gate, `Forget`, step-3 control-object deletion and wiring: E3, E5 and E10.
### 1.3 Names used here
- **E3**, epic 3, block metadata block life: the drain mark `NS‖ns‖drain` and gates.
- **E4**, epic 4, block metadata walks and retirement set: census and retiring records.
- **E5**, epic 5, GC service lifecycle/recheck/drain: caller of `Keys.Repair` and `Forget`.
- **E6**, epic 6, compactor: first partition holder calling `Keys.Remove` for `Retiring` rows.
- **E10**, epic 10, integration: `Keys` adapters and drain wiring.
- **S2**, test foundations built: end of epic 2.
- **S3**, block life built: end of E3 (drain mark).
- **S5**, component seams built: end of E8 and E9.
## 2. How the general rules apply
The rules are [the RFC 9 plan's §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests | all | `keystest` real chain/provider, `gctest` Keys wiring; T9.5 adds the real metadata store; faults injected |
| rule 2, Fuzz tests where relevant | none | keys-object and key-record codecs are RFC 5 plan's; no new decoder |
| rule 3, Observability follows RFC 25 | T9.1, T9.4 | existing `material_destroyed`/`material_unavailable` conditions; no new `gc_` series |
| rule 4, Profiling | all | `internal/prof` leak checks; no §11.4/§11.6 hot path here |
| rule 5, Public interface and internals | all | `keys.Provider`/`gc.Keys` API tests under `-race`; frozen surface tests updated |
| rule 6, Known failures shrink | all | rows land green; no `known.yaml` |
| rule 7, v2 ignores v1 and imports only contracts | all | `pkg/transform` contracts only; no production `internal/gc` change |
| rule 8, Real dependencies for properties of those dependencies | T9.1, T9.5 | real chain over `keystest`; T9.5 adds the real metadata store; crash/erase fault injected at the store |
| rule 9, Code comment conventions | all | markers at fence, token and repair sites |
| rule 10, A test must be able to fail | all | each test fails on a broken fence, token or erasure |
| rule 11, A symbol is exported only if the RFC's interface uses it | all | frozen `Remove`/`RemoveAll`/`Repair`/`ErrMaterialInUse` only; helpers unexported |
| rule 12, Each subtask creates only what it declares | all | each lands with its consumer (E5, E6, E10) |
## 3. Requirements and invariants
Binding obligations, grouped; Source names the RFC or plan section.

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Removal refuses while the material is current in an open chain, fences new pins, and waits bounded by ctx for open pins to release; `Pin`/`Release` feed the count | MUST | RFC 5 §3.1, §5.3 | T9.1 |
| R2 | After pins release, removal refuses while a block or folder census or retained export names it, fails closed on unreadable backup locations and skips declared-lost ones; a move pin refuses too | MUST | RFC 5 §5.3, Appendix B.2 | T9.1 |
| R3 | Erasure removes every copy and leaves only ID/fingerprint/`destroyed`; an already destroyed retry finishes erasure; destroy owns its `keys` put, queues a failed repair and makes no put for the current export key | MUST | RFC 5 §5.3, Appendix B.2; RFC 9 §7.5 | T9.1, T9.3 |
| R4 | A transform runs the open-chain, open-pin and block-census checks without erasure or folder censuses; `Keys.Remove` serves `Retiring` rows without cursor gating and `ClearRetiring` follows success; rotating a data key schedules nothing | MUST | RFC 5 §5.3; RFC 9 §7.2, §8; plan D5; RFC 5 plan D9 | T9.2 |
| R5 | `Repair(ctx, ns)` re-puts a lagging `keys` object under the key lock, retries destroy-queued repair, retries failure at the next `Recheck` and removes the provider ticker; keys object writes keep sequence/MAC and use `pkg/remote/memory` in tests | MUST | plan D3, D9; RFC 5 Appendix B.2; RFC 9 §7.5; RFC 5 plan D8 | T9.3 |
| R6 | Recheck's shared primary-version/key-state read refuses `Pin` on non-active, starts `rotate-master-key` on a new primary, marks records under a destroyed master key and runs once per period per node | MUST | RFC 5 Appendix B.1, Appendix B.2; RFC 9 §7.5; plan D9 | T9.4 |
| R7 | `Provider.RemoveAll(ctx, ns)` reads `NS‖ns‖drain` with a tracked `Get` and does nothing without a mark; with a mark it checks folder censuses and retained exports from metadata under a fresh `NS‖ns‖drain` token, removes all keys or none in the tracked-read transaction that still holds its token and rewrites the mark, deletes key records after erasure, and skips missing keys while the mark exists | MUST | RFC 5 §5.3; RFC 9 §7.6; plan D3 | T9.5 |
| R8 | RFC 5 §8.2 Appendix B.2 delayed-object row passes | test row | RFC 5 §8.2 | T9.3 |
| R9 | RFC 5 §8.2 T13 single-node row passes | test row | RFC 5 §8.2 | T9.1, T9.5 |
| R10 | RFC 9 §11.1 drain-token row's unit half passes | test row | RFC 9 §11.1 | T9.5 |
| R11 | RFC 5 §8.2 §5.3 drain row (another namespace's folder census names the key) passes | test row | RFC 5 §8.2 | T9.5 |
## 4. Decisions this epic takes
- **D1, process-local removal fence.** Per-namespace fence and open-pin count in the provider; `ponytail:` process-local, add RFC 11 epoch fencing with multi-node removal (§6.1). Prior art: provider key lock, in repo; none external found (plan D3).
- **D2, transform retirement and `Keys.Remove`.** Dispatch material to `Remove` and a transform to the applicable checks without erasure; `decision:` a transform row skips only erasure; data-key rotation schedules nothing (RFC 5 plan D9; plan D5). Prior art: none found (plan D5).
- **D3, keys read-back and shared custody read.** `Repair` re-puts the lagging `keys` object under the key lock; one custody read per period per node, ticker removed (plan D9; RFC 5 Appendix B.1–B.2; RFC 5 plan D8). `decision:` failed repair waits the next `Recheck`. Prior art: provider ticker/repair queue, in repo.
- **D4, token-checked drain removal.** `RemoveAll` checks metadata censuses/exports under a fresh token and removes all or none (RFC 5 §5.3; RFC 9 §7.6). `decision:` a moved token reruns the check. Prior art: RFC 9 §7.6's decision; none external found.
## 5. Target tree
```text
pkg/transform/keys/provider/  T9.1–T9.5  remove, transform checks, repair/read-back, custody read, removeall
pkg/transform/keystest/       T9.3        keys object over pkg/remote/memory
internal/gc/gctest/           T9.2        Keys.Remove wiring over keystest
```
## 6. Subtasks
### T9.1 Provider.Remove
**Subtask T9.1 estimate: 3.5 man-days.**
- **Track:** C. **Depends on:** S2; RFC 8 offload plan epics 15, 19. **Covers:** R1–R3, R9.
- **Deliverables:** lands first the metadata census/export view interface and its verified in-memory implementation (tracked drain mark, folder censuses in K-bounded batches, retained-export lists) shared with T9.5; then `Provider.Remove` fence, pins, census/export checks over that view and erasure (RFC 5 §3.1/§5.3; D1); consumed by T9.2, T9.5 and E6/E10. **Acceptance criteria:** R1–R3, R9; view shape and contract fixed before Remove checks. **Tests:** view contract over injected folder-census/retained-export state; RFC 5 §8.2 T13 row, retained-export and erase-fault cases, `-race`. **Rules:** §2.
### T9.2 Transform retirement and `Keys.Remove` wiring
**Subtask T9.2 estimate: 1.5 man-days.**
- **Track:** C. **Depends on:** T9.1; T4.1. **Covers:** R4.
- **Deliverables:** transform checks and `gctest` `Keys.Remove` wiring for `Retiring` rows (RFC 5 §5.3; RFC 9 §7.2; D2); consumed by E6. **Acceptance criteria:** R4; data-key rotation schedules nothing. **Tests:** `gctest` material/transform refusal and row retention over T4.1's `Retiring` rows, `-race`. **Rules:** §2.
### T9.3 Keys object and Repair read-back
**Subtask T9.3 estimate: 2 man-days.**
- **Track:** C. **Depends on:** S2. **Covers:** R3 (repair part), R5, R8.
- **Deliverables:** `Repair(ctx, ns)` read-back/re-put and destroy-queued repair, keys object over `pkg/remote/memory`, repair loop removed (RFC 5 Appendix B.2; RFC 9 §7.5; D3); consumed by E5's `Keys.Repair`. **Acceptance criteria:** R5, R8; delayed sequence repaired. **Tests:** RFC 5 §8.2 Appendix B.2 delayed-object row, sequence/MAC and retry cases, `-race`. **Rules:** §2.
### T9.4 Primary-version and key-state read
**Subtask T9.4 estimate: 2 man-days.**
- **Track:** C. **Depends on:** T9.3. **Covers:** R6.
- **Deliverables:** shared per-period primary-version/key-state read, `Pin` refusal states, rotation start and destroyed-key marking, ticker removed (RFC 5 Appendix B.1; RFC 9 §7.5; D3); consumed by E5. **Acceptance criteria:** R6. **Tests:** changed/destroyed/unknown state reads, shared read across namespaces, crash-short marking, `-race`. **Rules:** §2.
### T9.5 Provider.RemoveAll and the drain token
**Subtask T9.5 estimate: 3 man-days.**
- **Track:** C. **Depends on:** T9.1; S3. **Covers:** R7, R9–R11.
- **Deliverables:** `Provider.RemoveAll` token check, tracked all-or-none removal and key-record delete, and the view's real-store half over S3's `NS‖ns‖drain` mark in the tracked-read transaction (folder censuses and retained-export lists injected, since no epic defines the `NS‖ns‖bk`/`NS‖ns‖backup` records; RFC 5 §5.3; RFC 9 §7.6; D4); consumed by E5/E10. **Acceptance criteria:** R7, R9–R11; no-op without mark; census/export view reads tracked. **Tests:** RFC 9 §11.1 drain-token unit half, RFC 5 §8.2 §5.3 drain row, T13 `RemoveAll` retry, no-mark no-op, T9.1's view contract against the real-store half, real-store drain mark and tracked-read tests with injected folder-census/retained-export state, `-race`. **Rules:** §2.
## 7. Order of work
```mermaid
flowchart TD
  S2(["S2 test foundations built"]):::sync --> T9_1["T9.1 Remove"] & T9_3["T9.3 Keys repair"]
  XRO["RFC 8 offload epics 15, 19"]:::dep --> T9_1
  T9_1 --> T9_2["T9.2 Transform retirement"] & T9_5["T9.5 RemoveAll"]
  T4_1["T4.1 Retiring set"]:::dep --> T9_2
  T9_3 --> T9_4["T9.4 Custody read"]
  S3(["S3 block life built: drain mark"]):::sync --> T9_5
  classDef dep stroke:#c0392b,stroke-width:3px
  T9_1 & T9_2 --> C9a(["after T9.2: retirement removal usable"]):::sync
  T9_3 & T9_4 --> C9b(["after T9.4: Recheck read-back usable"]):::sync
  T9_1 & T9_2 & T9_3 & T9_4 & T9_5 --> S5(["S5 component seams built"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T9.1, T9.2 | 5 | — | material and transform removal path |
| 2 | T9.3, T9.4 | 4 | — (parallel with PR 1) | keys read-back and custody read |
| 3 | T9.5 | 3 | PR 1, and S3 | drain key removal under the token |
A suggestion only: one pull request per subtask works as well.
## 9. Open points
- `RemoveAll` and census checks consume T9.1's metadata census/export view (tracked drain mark, folder censuses in K-bounded batches, retained-export lists); T9.1 lands its interface and verified in-memory implementation first, and T9.5 adds the real-store half for S3's `NS‖ns‖drain` mark with folder-census and retained-export state injected (no epic defines the `NS‖ns‖bk`/`NS‖ns‖backup` records).
- Retained-export checks leave backup/location wiring open (RFC 26 has no plan); two-node fencing and cluster propagation stay deferred (plan §6.1).
