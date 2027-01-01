# Epic 10: Integration: the node composes GC
**Sources:** [RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) §2.1, §2.2 (step 2, step 5, stop order), §3.3, §4.1, §4.6; [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) §2.5, §7.4, §7.6, §8, §10, §11.1; [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) §2.1, §2.3, §2.9, §3.9, §7, §8; [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B (`gc`/`backups` rows), Appendix C, §2.2, §9; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md) §2.3.2 step 7, §3.2, §4.2, §4.2.1; [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) §2.1; [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §10.5; [RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §6.2; plan §4.2 D2/D4/D7 and §5 E10.
**Track:** the team.
**Epic 10 estimate: 9 subtasks, 26 man-days.**
**Depends on:** S5, S6; RFC 8 offload plan S7 (stores, syncer, content wiring).
**Blocks:** E11 through S7.
## 1. Goal
At the end of the epic a node builds, starts, drains and closes `*gc.GC`; namespaces enter GC only on `Claim` held; first-claim, accept-copy, rebuilds, drain and `Forget` work through the API, CLI and runner; settings, zero series, conditions, alerts and logs are registered.
### 1.1 In scope
Node composition, View adapters and lifecycle order; Claim gate and `CGEN`; first-claim operation and creation record; accept-copy and rebuild actions with CLI; drain gate, `Forget` retry and context removal; `gc`/`backups` settings and `backups.spill_path`; observability registration; background CPU token wiring.
### 1.2 Out of scope
RFC 9 §11.6/§11.4 scale rows and GC source internals: E11, E5–E7; v1.0-rc→v1.0 upgrades: plan §6.1 row "Upgrading a v1.0-rc installation to v1.0"; RFC 27 beyond D4 and cross-installation legs (engine `Fenced` bind on copy shares; copy shares stay unattached/detach in v1.0): plan §6.1 ledger row; dashboards: none.
### 1.3 Names used here
- **E1** interfaces (frozen surface, view types, claim record codecs); **E10** this epic; **E11** E2E green.
- **E3** block metadata block life/gates (drain gate, `Blocks` transactions); **E4** compaction/audit/rebuilds (rebuild operations); **E5** GC lifecycle/claim/drain (`Claim`, `AcceptCopy`, `Forget`); **E6** compactor; **E7** collection/audit.
- **E8** remote/syncer/scheduler seams; **E9** transforms retirement/key removal (`Keys.RemoveAll`); **S5** seams built; **S6** GC service built; **S7** node composition built (end of this epic); **RFC 8 offload plan S7** external stores/syncer/content wiring.
## 2. How the general rules apply
The rules are those of [the RFC 9 GC plan's §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | node/API/CLI tests over `nodetest`, real metadata, in-memory remote and fault wrapper; doubles only clock and fault wrapper |
| rule 2, Fuzz tests where relevant | none | no new record decoder; `ClaimRecord` codec and fuzz target are E1 T1.1's; `CGEN` is a counter key |
| rule 3, Observability follows RFC 25 | T10.2, T10.5, T10.9 | sink adapter, zero series, GC `health.Source`, `namespace_unclaimed`, alerts, logs |
| rule 4, Profiling | all | tests under `internal/prof`; no cost assertion here (E11) |
| rule 5, Public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | behaviour through node/API/CLI; `-race` on gate, drain and resumes |
| rule 6, Known failures shrink | none | no `known.yaml` entry added or burned |
| rule 7, v2 ignores v1 and imports only contracts | T10.2 | GC import walk unchanged; node wiring imports implementations |
| rule 8, Real dependencies for properties of those dependencies | T10.1, T10.3, T10.6, T10.7 | real journal dirs, metadata backends, in-memory remote, fault wrapper |
| rule 9, Code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T10.1, T10.2, T10.3, T10.4, T10.5, T10.7, T10.8 | `decision:` markers of §4 D1–D3; RFC 9 §7.6's `ponytail:` at `Forget` retry |
| rule 10, A test must be able to fail | all | planted-break assertions; no test asserts a stub |
| rule 11, A symbol is exported only if the RFC's interface uses it | T10.1, T10.4, T10.8 | Appendix C bootstrap field and four `OpKind` values only |
| rule 12, Each subtask creates only what it declares | all | files and helpers land with their named first consumer |
## 3. Requirements and invariants
**Composition, claims and actions**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `node.New` builds one `*gc.GC` from `Deps` as engine sibling, opens only metadata store, hands declared `View`/`Deps` and contexts, and drives build/start/drain/close in RFC 23 §2.2 order; API changes only records | MUST | RFC 23 §2.1, §2.2; RFC 9 §2.5, §8; RFC 16 §3.2; RFC 25 §8; RFC 8 §10.5 | T10.2, T10.5, T10.8 |
| R2 | Node adapts `*metrics.Registry` to GC `Metrics` sink and metadata recorder; supplies `pkg/remote/codec` background CPU token to GC reads | MUST | RFC 25 §2.9, §8.2; RFC 9 §8, §10; RFC 24 §6.2; plan §4.2 D2 | T10.2 |
| R3 | Creation transaction writes unclaimed `NS‖ns‖claim` if absent (E3 `PutNamespace`); step 2 refuses a pre-claim v1.0-rc store before node record, `released` excluded; failed first claim keeps record; `Claim` reruns when `CGEN` moves | MUST | RFC 23 §2.2, §3.3; RFC 27 §2.1; RFC 16 §4.2; RFC 9 §7.6; plan §4.2 D4 | T10.3, T10.5, T10.7 |
| R4 | `Claim` gates GC `Add` and share binding: held attaches shares and adds to GC; copy leaves shares unattached in v1.0 (engine `Fenced` bind deferred, plan §6.1) and adds to no GC; foreign, pending or unread leaves unattached; a serving namespace that stops answering held is removed from GC and its shares detach (copy included in v1.0); every answer but held raises `namespace_unclaimed`; `Claim` reruns with backoff on claim-generation moves; unread retries `Claim` and drains nothing; no answer fails start | MUST | RFC 23 §2.2; RFC 25 §3.9; RFC 27 §2.1; RFC 9 §2.5; plan §4.2 D4, §6.1 | T10.5 |
| R5 | `namespace.first-claim` is resumable (intended/written nonce, `claimed`), undoes its records on foreign/`released` raising `ShareList`, fails an existing prefix, and fails without creating records when the namespace was deleted or carries a drain mark; delete during it is refused `409 operation_running` | MUST | RFC 27 §2.1; RFC 23 §3.3, §4.6; plan §4.2 D4 | T10.4, T10.6 |
| R6 | `OpKind` adds `namespace.first-claim`, `namespace.accept-copy`, `namespace.rebuild-index`, `share.rebuild-reverse-index`; runner steps are durable and idempotent, one operation per target (`409 operation_running`); `:accept-copy` route/CLI drives `AcceptCopy`, refusing `409 not_a_copy` unless claim answers copy | MUST | RFC 23 §3.3, §4.1, §4.6; RFC 9 §2.5; plan §4.2 D4 | T10.4, T10.8 |
| R7 | `rebuild-index`/`rebuild-reverse-index` routes and CLI are operations with `check=true`, mismatch result and reverse hold set before start; API only starts | MUST | RFC 23 §3.3, §4.1; RFC 9 §7.4 | T10.8 |
| R8 | Share removal step 7 and `DeleteNamespace` run E3's drain gate and write `NS‖ns‖drain` on pass; `DeleteNamespace` leaves an existing mark unchanged, refuses `409 namespace_in_use` (not `not_empty`) when the gate fails, and keeps record, prefix and scope settings until final delete; T10.6 switches `DeleteNamespace` and updates `metadatatest`/`clisuite` | MUST | RFC 9 §7.6; RFC 23 §3.3; RFC 16 §2.3.2 step 7, §4.2 | T10.6, T10.7 |
**Drain, settings and observability**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | Non-held drain: pending, foreign or copy call `Forget` (marking node and restart) with backoff, re-running `Claim` before each retry so a copy accepted meanwhile becomes a held drain; unread waits and retries `Claim` (no `Forget`); held drain step 3 that no longer answers held routes the same way at once (pending, foreign or copy to `Forget`, unread to `Claim` retries); `Forget` issues no remote delete; both drains run `Keys.RemoveAll`; `DeleteControl` and the remote claim's delete are held step 3's only; both end with `FinishDrain` deleting `NS‖ns‖info`, `NSR`, `NS‖ns‖claim`, mark and scope settings; node `Remove`s context; T10.7 tests `Forget` makes no remote change, an unread drain waits, a copy-to-held during backoff becomes a held drain, and failed `DrainRecords` after the claim delete completes through `Forget` | MUST | RFC 9 §7.6, §2.5, §8; RFC 23 §2.2; RFC 16 §4.2 | T10.7 |
| R10 | RFC 9 §11.1 "census added during the key check" row passes over drain key removal | test row | RFC 9 §11.1, §7.6 | T10.7 |
| R11 | `gc` six live settings and `Deps.Settings`; `backups.spill_max` live; `backups.spill_path` bootstrap fact in `pkg/bootstrap`/Appendix C journal-checked, refused as record field; refusal spills nothing | MUST | RFC 13 Appendix B, §2.2, Appendix C; RFC 9 §8; plan §4.2 D7 | T10.1, T10.2 |
| R12 | `gc_` collectors and alert counters export at zero; scheduler `source` labels stay the closed five-value set | MUST | RFC 9 §10; RFC 25 §2.1, §2.3 | T10.9 |
| R13 | GC is a `health.Source` with §10's five conditions and `Conditions`, registered in RFC 25 §3.9 and added/removed by node; `namespace_unclaimed` and `work_queue_stalled` registered | MUST | RFC 9 §10, §8; RFC 23 §2.2; RFC 25 §3.9, §8.2 | T10.5, T10.9 |
| R14 | Alert rules follow RFC 25 §7 classes; GC log lines carry `component=gc` and pass trace ID per RFC 9 §10 | MUST | RFC 25 §7, §3.9, §8.1; RFC 9 §10 | T10.2, T10.9 |
## 4. Decisions this epic takes
- **D1 — Node and Claim gate (plan §4.2 D4; RFC 27 §2.1).** Claim before `Add`/share binding, `Claimant`/`Scoped`, `CGEN` reruns; pre-claim refusal, `released` exclusion, copy's shares unattached and serving shares detach when Claim stops answering held in v1.0 (`Fenced` bind deferred plan §6.1). Prior art: RFC 27 §2.1. Marker: `decision:` at refusal and attach gate.
- **D2 — First-claim steps (new; RFC 23 §4.6, RFC 27 §2.1).** Operation drives `View` adapters (`Blocks.State`, `RecordNonce`, `Remote.PutControl`) and metadata views; no new GC API. Prior art: none found. Marker: `decision:` at step table.
- **D3 — Sink, settings and retry (plan §4.2 D2, D7; RFC 9 §7.6).** Node adapts `*metrics.Registry` to `Metrics`, declares `gc`/`backups` once, keeps RFC 9 §7.6's uncapped `Forget` backoff. Prior art: store's `Metrics(reg)`, `internal/node/content`, RFC 9 §7.6. Markers: `decision:` at adapter/section table; RFC 9's `ponytail:` at retry.
## 5. Target tree
```text
internal/node/  gc_settings.go T10.1; gc.go T10.2, T10.3, T10.5; gc_ops.go T10.4, T10.7; gc_metrics.go T10.2, T10.9; api/res_{namespaces,shares}.go T10.6, T10.8
pkg/metadata/   T10.6  namespaces.go (DeleteNamespace calls E3 gate); metadatatest/namespaces.go expectations
pkg/bootstrap/  T10.1  backups.spill_path
pkg/node/apiv1/opkind.go  T10.4, T10.8  four operation kinds
cmd/dfsctl/     T10.6, T10.8  namespace accept-copy, namespace rebuild-index, share rebuild-reverse-index; clisuite delete expectation
```
## 6. Subtasks
### T10.1 The `gc` and `backups` settings and `backups.spill_path`
**Subtask T10.1 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** none. **Covers:** R11.
- **Deliverables:** `internal/node/gc_settings.go`, `pkg/bootstrap`: `gc` six live settings, `backups` live cap and `backups.spill_path` bootstrap fact; consumed by node/E6/E8. **Acceptance criteria:** RFC 13 Appendix B `gc`/`backups` rows, §2.2, Appendix C; refusal spills nothing; **Tests:** RFC 13 §9 "§6 refused", "§2.2 scratch paths"; `dt docs --check`; **Rules:** §2 (rules 1, 4, 5, 8, 9, 10, 11, 12).
### T10.2 Node composition: GC build, View adapters and start/stop order
**Subtask T10.2 estimate: 4.5 man-days.**
- **Track:** the team. **Depends on:** T10.1; S5; S6; RFC 8 offload plan S7. **Covers:** R1, R2, R11, R14.
- **Deliverables:** `internal/node/gc.go`, `gc_metrics.go`: `node.New` builds `*gc.GC` from `Deps` as engine sibling, `View` adapters (`Blocks`, `Remote`, `Flow`, `Keys` including E9 `RemoveAll`), contexts, start/stop order, `Claimant`/`Scoped`, and the client-limit term handed from E8 T8.2; consumed by node lifecycle. **Acceptance criteria:** RFC 23 §2.1, §2.2; RFC 9 §2.5; **Tests:** RFC 23 §12 "§2.2 order", "§2.1 API writes only records"; RFC 9 §2.5 "lifecycle", "namespace churn"; **Rules:** §2 (rules 1, 3, 4, 5, 7, 9, 10, 12).
### T10.3 Claim record at namespace creation and v1.0-rc refusal
**Subtask T10.3 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.2; S6. **Covers:** R3.
- **Deliverables:** `internal/node/gc.go` `node.Start` v1.0-rc refusal before node record (uses E3 `PutNamespace` creation record); consumed by node start. **Acceptance criteria:** RFC 23 §2.2 step 2, §3.3; RFC 16 §4.2; **Tests:** node start/crash tests over RFC 23 §3.3 rows, E3 `metadatatest` raw keys; **Rules:** §2 (rules 1, 4, 5, 8, 9, 10, 12).
### T10.4 First-claim operation `namespace.first-claim`
**Subtask T10.4 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T10.3; S6. **Covers:** R5, R6.
- **Deliverables:** `pkg/node/apiv1/opkind.go`, `internal/node/gc_ops.go`: `namespace.first-claim` (drives `View`/`Remote.PutControl`, undo on foreign/`released`, existing-prefix failure, deleted/drain-mark failure writes nothing); consumed by API/runner. **Acceptance criteria:** RFC 27 §2.1; RFC 23 §3.3, §4.6; deleted/drain-mark case creates no records; **Tests:** RFC 23 §12 "§4.6 runner claim"; kill/restart; RFC 27 §2.1 cases; deleted/drain-mark failure; **Rules:** §2 (rules 1, 4, 5, 9, 10, 11, 12).
### T10.5 Claim gate, claim-generation reruns and `namespace_unclaimed`
**Subtask T10.5 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.4; S6. **Covers:** R1, R3, R4, R13.
- **Deliverables:** `internal/node/gc.go`: Claim gate at start step 5 and on `CGEN` moves, `namespace_unclaimed`, copy's shares unattached in v1.0 (engine `Fenced` bind deferred plan §6.1), serving shares detach when Claim stops answering held; consumes E1 claim codec and E3 `CGEN`; consumed by node start/add. **Acceptance criteria:** RFC 23 §2.2 step 5; RFC 25 §3.9; plan §4.2 D4, §6.1; **Tests:** RFC 23 §2.2 step 5 node/API tests, copy shares unattached and held-to-copy detaches, RFC 25 §3.9 registry, `-race`; **Rules:** §2 (rules 1, 3, 4, 5, 9, 10, 12).
### T10.6 Drain gate and drain-mark wiring
**Subtask T10.6 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.3, T10.4; S6. **Covers:** R5, R8.
- **Deliverables:** `pkg/metadata/namespaces.go`: switch `DeleteNamespace` to E3's drain gate/mark (refuses `409 namespace_in_use`, leaves existing mark unchanged, keeps record/prefix/scope settings), refusing a delete during a `namespace.first-claim` operation with `409 operation_running`; wire share removal step 7 and `internal/node/api/res_namespaces.go`; update expectations in `metadatatest/namespaces.go`, `pkg/transform/keystest/recordsuite.go`, `internal/node/api/stores_test.go`, `internal/node/api/namespace_prefix_test.go`, `internal/node/api/writepath_test.go`, `internal/node/api/provision_prune_test.go`, `internal/node/content/encrypts_test.go`, `internal/node/content/keys_internal_test.go` (`TestRotationRewrapsDeletedAndOrphanedNamespaces`) and `clisuite/stores.go`; consumed by API/CLI/E5/E9. **Acceptance criteria:** RFC 9 §7.6; RFC 23 §3.3; RFC 16 §2.3.2 step 7; E3 gate/mark used; all nine test sites green; pruning a namespace and its store in one provisioning apply refuses the store; delete during first-claim refused `409 operation_running`. **Tests:** RFC 23 §3.3 rows, the nine updated test sites, delete during first-claim refused `409 operation_running`, provisioning prune of namespace and store refuses the store, fault-wrapper gate; **Rules:** §2 (rules 1, 4, 5, 8, 10, 12).
### T10.7 Drain execution: `Forget`, keys and context removal
**Subtask T10.7 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.3, T10.5, T10.6; S5. **Covers:** R3, R8, R9, R10.
- **Deliverables:** node drain execution in `internal/node/gc_ops.go`: pending, foreign or copy call `Forget` with backoff on marking node/restart, re-running `Claim` before each retry (a copy accepted meanwhile becomes a held drain and stops `Forget`); unread waits and retries `Claim` (no `Forget`); held drain calls, `Keys.RemoveAll`, context `Remove` (consumes E5 `Forget`/held drain, E3 `DrainRecords`/`FinishDrain`, E9 `RemoveAll`); a held drain whose step 3 no longer answers held routes the answer at once by the same rule (pending, foreign or copy to `Forget`, unread to `Claim` retries); `Forget` makes no remote change; consumed by node lifecycle. **Acceptance criteria:** RFC 9 §7.6; no remote delete on `Forget`; unread drain waits for `Claim`; each `Forget` retry re-runs `Claim`; step 3's non-held answer routes at once. **Tests:** RFC 9 §11.1 "census added during the key check", restart/backoff, unread drain waits and retries `Claim` (no `Forget`), copy accepted during `Forget` backoff re-`Claim`s held and stops `Forget`, `DrainRecords` failing after the remote claim delete routes through `Forget` and finishes, `Forget` no remote call; **Rules:** §2 (rules 1, 4, 5, 8, 9, 10, 12).
### T10.8 Operator actions, routes and CLI
**Subtask T10.8 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.5; S6. **Covers:** R1, R6, R7.
- **Deliverables:** `internal/node/api/res_{namespaces,shares}.go`, `pkg/node/apiv1/opkind.go`, `cmd/dfsctl/`: accept-copy and two rebuild routes/CLI over operations; consumed by API/CLI/runner. **Acceptance criteria:** RFC 23 §3.3, §4.1; operations start only; **Tests:** RFC 23 §12 "§5.2 roles", API/CLI tests, `dt docs --check`; **Rules:** §2 (rules 1, 4, 5, 9, 10, 11, 12).
### T10.9 Observability: collectors, conditions, alerts and logs
**Subtask T10.9 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.5; S6. **Covers:** R12, R13, R14.
- **Deliverables:** `internal/node/gc_metrics.go`: `gc_` zero-export collectors, GC health source conditions, RFC 25 alert rules, logs; consumes E5–E7 series; consumed by health evaluator/registry. **Acceptance criteria:** RFC 9 §10; RFC 25 §3.9, §7; **Tests:** RFC 25 §12 "§2.3 zero start", "§3.9 registry", alert/log captures; **Rules:** §2 (rules 1, 3, 4, 5, 10, 12).
## 7. Order of work
```mermaid
flowchart TD
  S5(["S5 seams built"]):::sync --> T10_2 & T10_7; S6(["S6 GC service built"]):::sync --> T10_2 & T10_3 & T10_4 & T10_5 & T10_6 & T10_8 & T10_9; R8S7["RFC 8 offload plan S7"]:::sync --> T10_2
  T10_1["T10.1 Settings"] --> T10_2["T10.2 Node/views"]; T10_2 --> T10_3["T10.3 Claim record"] & T10_5["T10.5 Claim gate"] & T10_7["T10.7 Drain"] & T10_8["T10.8 Actions"] & T10_9["T10.9 Observability"]
  T10_3 --> T10_4["T10.4 First claim"] & T10_6["T10.6 Drain gate"] & T10_7; T10_4 --> T10_5 & T10_6
  T10_5 --> T10_7 & T10_8 & T10_9; T10_6 --> T10_7
  T10_4 --> C1(["after T10.4: first claim answered"]):::sync; T10_5 --> C2(["after T10.5: Claim gate usable"]):::sync; T10_7 & T10_8 & T10_9 --> S7(["S7 node composition built"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```
## 8. Suggested pull requests
| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T10.1, T10.2 | 7 | — | settings and node composition |
| 2 | T10.3, T10.4, T10.5, T10.6, T10.7 | 13.5 | PR 1 | claim record, first claim, Claim gate, drain |
| 3 | T10.8, T10.9 | 5.5 | PR 2 | actions and observability |

A suggestion only: one pull request per subtask works as well.
## 9. Open points
- `View` shape awaits RFC 8 offload plan S7; estimate provisional (plan §6 risks).
- RFC 27 §2.1 runs ahead of its plan; T10.3–T10.5 follow shape changes (plan §4.2 D4).
- T10.6 and T10.7 must merge together in suggested PR 2: T10.6 switches the gate and writes the mark, T10.7 makes the node drain call; shipping T10.6 alone leaves deleted namespaces undrained.
- v1.0 leaves copy shares unattached and detaches serving shares when Claim stops answering held instead of binding them `Fenced` (plan §6.1); RFC 27 §2.1, RFC 25 §3.9 and RFC 23 §2.2 (whose develop text already has unread detach) need a separate follow-up amendment.
- Refusing `:accept-copy` while a namespace's drain mark exists after `Forget` has deleted the namespace's block records is a follow-up (plan §6.1 ledger row "Refusing `:accept-copy` while a namespace's drain mark exists after `Forget` has deleted the namespace's block records"): a copy accepted after `Forget` deleted its block records leaves its remote objects behind with no record.
- Subtask estimates keep the plan's totals; sizing is settled at issue creation (plan §1.5).
