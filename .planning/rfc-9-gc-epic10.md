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
RFC 9 §11.6/§11.4 scale rows and GC source internals: E11, E5–E7; v1.0→v1.1 upgrades: plan §6.1 row "Upgrading a v1.0 installation to v1.1"; RFC 27 beyond D4 and cross-installation legs: plan §6.1 ledger rows; dashboards: none.
### 1.3 Names used here
- **E1** interfaces (frozen surface, view types, claim record codecs); **E10** this epic; **E11** E2E green.
- **E3** block metadata block life/gates (drain gate, `Blocks` transactions); **E4** compaction/audit/rebuilds (rebuild operations); **E5** GC lifecycle/claim/drain (`Claim`, `AcceptCopy`, `Forget`); **E6** compactor; **E7** collection/audit.
- **E8** remote/syncer/scheduler seams; **E9** transforms retirement/key removal (`Keys.RemoveAll`); **S5** seams built; **S6** GC service built; **S7** node composition built (end of this epic); **RFC 8 offload plan S7** external stores/syncer/content wiring.
## 2. How the general rules apply
The rules are those of [the RFC 9 GC plan's §1.5](rfc-9-gc-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | node/API/CLI tests over `nodetest`, real metadata, in-memory remote and fault wrapper; doubles only clock and fault wrapper |
| rule 2, Fuzz tests where relevant | none | no new record decoder; `CGEN` is a counter key, codecs are E1's |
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
| R1 | Node composes and drives GC: `node.New` builds one `*gc.GC` from `Deps` as engine sibling, opens only metadata store, hands declared `View`/`Deps`, contexts and lifecycle order; API only through records | MUST | RFC 23 §2.1, §2.2; RFC 9 §2.5, §8; RFC 16 §3.2; RFC 25 §8; RFC 8 §10.5 | T10.2, T10.5, T10.8 |
| R2 | Node adapts `*metrics.Registry` to GC `Metrics` sink and metadata recorder; supplies `pkg/remote/codec` background CPU token to GC reads | MUST | RFC 25 §2.9, §8.2; RFC 9 §8, §10; RFC 24 §6.2; plan §4.2 D2, §5 E8 | T10.2 |
| R3 | Creation writes unclaimed `NS‖ns‖claim` (`PutNamespace`); step 2 refuses pre-claim v1.0 before node record, `released` excluded; failed first claim keeps record; `Claim` reruns on `CGEN` moves | MUST | RFC 23 §2.2, §3.3; RFC 27 §2.1; RFC 16 §4.2; RFC 9 §7.6 | T10.3, T10.5, T10.7 |
| R4 | `Claim` gates GC `Add` and share serving (`Fenced` reads-only on copy, unattached otherwise), reruns with backoff, raises `namespace_unclaimed`; no answer fails start | MUST | RFC 23 §2.2; RFC 25 §3.9; RFC 27 §2.1; RFC 9 §2.5 | T10.5 |
| R5 | `namespace.first-claim` is resumable (intended/written nonce, `claimed`), undoes on foreign/`released` raising `ShareList`, fails an existing prefix; delete during it is refused `409 operation_running` | MUST | RFC 27 §2.1; RFC 23 §3.3, §4.6; plan §4.2 D4 | T10.4, T10.6 |
| R6 | `OpKind` adds the four kinds (§3.3/§4.6, plan §5 E10); runner steps durable/idempotent, one per target (`409 operation_running`); `accept-copy` route/CLI drives `AcceptCopy` (`409` `not_a_copy`) | MUST | RFC 23 §3.3, §4.1, §4.6; RFC 9 §2.5; plan §5 E10 | T10.4, T10.8 |
| R7 | `rebuild-index`/`rebuild-reverse-index` routes and CLI are operations with `check=true`, mismatch result and reverse hold set before start; API only starts | MUST | RFC 23 §3.3, §4.1; RFC 9 §7.4; plan §4.1 | T10.8 |
| R8 | Drain gate runs in share removal step 7 and `DeleteNamespace` transaction, writes `NS‖ns‖drain` on pass, refuses `409 namespace_in_use` (not `not_empty`), idempotent; record/prefix/scope settings kept to final delete | MUST | RFC 9 §7.6; RFC 23 §3.3; RFC 16 §2.3.2 step 7, §4.2; plan §5 E10 | T10.6, T10.7 |
**Drain, settings and observability**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | Non-held drain calls `Forget` (marking node and restart) with backoff; `Forget` and held step 3 run `Keys.RemoveAll`, `DeleteControl`, final delete of `NS‖ns‖info`, `NSR`, `NS‖ns‖claim`, mark and scope settings; node `Remove`s context | MUST | RFC 9 §7.6, §2.5, §8; RFC 23 §2.2; RFC 16 §4.2 | T10.7 |
| R10 | RFC 9 §11.1 "census added during the key check" row passes over drain key removal | test row | RFC 9 §11.1, §7.6 | T10.7 |
| R11 | `gc` six live settings and `Deps.Settings`; `backups.spill_max` live; `backups.spill_path` bootstrap fact in `pkg/bootstrap`/Appendix C journal-checked, refused as record field; refusal spills nothing | MUST | RFC 13 Appendix B, §2.2, Appendix C; RFC 9 §8; plan §4.2 D7, §5 E10 | T10.1, T10.2 |
| R12 | `gc_` collectors and alert counters export at zero; scheduler `source` labels stay the closed five-value set | MUST | RFC 9 §10; RFC 25 §2.1, §2.3 | T10.9 |
| R13 | GC is a `health.Source` with §10's five conditions and `Conditions`, registered in RFC 25 §3.9 and added/removed by node; `namespace_unclaimed` and `work_queue_stalled` registered | MUST | RFC 9 §10, §8; RFC 23 §2.2; RFC 25 §3.9, §8.2 | T10.5, T10.9 |
| R14 | Alert rules follow RFC 25 §7 classes; GC log lines carry `component=gc` and pass trace ID per RFC 9 §10 | MUST | RFC 25 §7, §3.9, §8.1; RFC 9 §10 | T10.2, T10.9 |
## 4. Decisions this epic takes
- **D1 — Node and Claim gate (plan §4.2 D4; RFC 27 §2.1).** Claim before `Add`/share binding, `Claimant`/`Scoped`, `CGEN` reruns; pre-claim refusal and `released` exclusion. Prior art: RFC 27 §2.1. Marker: `decision:` at refusal and attach gate.
- **D2 — First-claim steps (new; RFC 23 §4.6, RFC 27 §2.1).** Operation drives `View` adapters (`Blocks.State`, `RecordNonce`, `Remote.PutControl`) and metadata views; no new GC API. Prior art: none found. Marker: `decision:` at step table.
- **D3 — Sink, settings and retry (plan §4.2 D2, D7; RFC 9 §7.6).** Node adapts `*metrics.Registry` to `Metrics`, declares `gc`/`backups` once, keeps RFC 9 §7.6's uncapped `Forget` backoff. Prior art: store's `Metrics(reg)`, `internal/node/content`, RFC 9 §7.6. Markers: `decision:` at adapter/section table; RFC 9's `ponytail:` at retry.
## 5. Target tree
```text
internal/node/  T10.1, T10.2, T10.4, T10.5, T10.7, T10.8, T10.9  gc.go, gc_settings.go, gc_ops.go, gc_metrics.go, api/res_{namespaces,shares}.go
pkg/metadata/   T10.3, T10.5, T10.6, T10.7  blocks*.go, entity/claim_gen.go
pkg/bootstrap/  T10.1  backups.spill_path
pkg/node/apiv1/opkind.go  T10.4, T10.8  four operation kinds
cmd/dfsctl/     T10.8  namespace accept-copy, namespace rebuild-index, share rebuild-reverse-index
```
## 6. Subtasks
### T10.1 The `gc` and `backups` settings and `backups.spill_path`
**Subtask T10.1 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** none. **Covers:** R11.
- **Deliverables:** `internal/node/gc_settings.go`, `pkg/bootstrap` (plan §5 E10 bullet 5, D7); **Acceptance criteria:** RFC 13 Appendix B `gc`/`backups` rows, §2.2, Appendix C; **Tests:** RFC 13 §9 "§6 refused", "§2.2 scratch paths"; `dt docs --check`; **Rules:** §2 (rules 1, 4, 5, 8, 9, 10, 11, 12).
### T10.2 Node composition: GC build, View adapters and start/stop order
**Subtask T10.2 estimate: 4.5 man-days.**
- **Track:** the team. **Depends on:** T10.1; S5; S6; RFC 8 offload plan S7. **Covers:** R1, R2, R11, R14.
- **Deliverables:** `internal/node/gc.go`, `gc_metrics.go`: View adapters and order per plan §5 E10 bullet 1; **Acceptance criteria:** RFC 23 §2.1, §2.2; RFC 9 §2.5; **Tests:** RFC 23 §12 "§2.2 order", "§2.1 API writes only records"; RFC 9 §2.5 "lifecycle", "namespace churn"; **Rules:** §2 (rules 1, 3, 4, 5, 7, 9, 10, 12).
### T10.3 Claim record at namespace creation and v1.0 refusal
**Subtask T10.3 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.2; S6. **Covers:** R3.
- **Deliverables:** `pkg/metadata` creation record and `node.Start` refusal per plan §5 E10 bullet 4; **Acceptance criteria:** RFC 23 §2.2 step 2, §3.3; RFC 16 §4.2; **Tests:** `metadatatest` raw keys, node start/crash tests over RFC 23 §3.3 rows; **Rules:** §2 (rules 1, 4, 5, 8, 9, 10, 12).
### T10.4 First-claim operation `namespace.first-claim`
**Subtask T10.4 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T10.3; S6. **Covers:** R5, R6.
- **Deliverables:** `pkg/node/apiv1/opkind.go`, `internal/node/gc_ops.go`: `namespace.first-claim` per plan §5 E10 bullet 2, D4; **Acceptance criteria:** RFC 27 §2.1; RFC 23 §3.3, §4.6; **Tests:** RFC 23 §12 "§4.6 runner claim"; kill/restart; RFC 27 §2.1 cases; **Rules:** §2 (rules 1, 4, 5, 9, 10, 11, 12).
### T10.5 Claim gate, claim-generation reruns and `namespace_unclaimed`
**Subtask T10.5 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.4; S6. **Covers:** R1, R3, R4, R13.
- **Deliverables:** `internal/node/gc.go`, `pkg/metadata/entity/claim_gen.go`: Claim gate and `CGEN` `0x50` per plan §5 E10 bullet 2, D4; **Acceptance criteria:** RFC 23 §2.2 step 5; RFC 25 §3.9; **Tests:** RFC 23 §2.2 step 5 node/API tests, RFC 25 §3.9 registry, `-race`; **Rules:** §2 (rules 1, 3, 4, 5, 9, 10, 12).
### T10.6 Drain gate and drain-mark wiring
**Subtask T10.6 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.3; S6. **Covers:** R5, R8.
- **Deliverables:** `pkg/metadata` drain gate/mark and `internal/node/api/res_namespaces.go` per plan §5 E10 bullet 3; **Acceptance criteria:** RFC 9 §7.6; RFC 23 §3.3; RFC 16 §2.3.2 step 7; **Tests:** RFC 23 §3.3 rows, `clisuite`, fault-wrapper gate; **Rules:** §2 (rules 1, 4, 5, 8, 10, 12).
### T10.7 Drain execution: `Forget`, keys and context removal
**Subtask T10.7 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.3, T10.5, T10.6; S5. **Covers:** R3, R8, R9, R10.
- **Deliverables:** `internal/node/gc_ops.go`, `pkg/metadata` final delete and `Forget` retry per plan §5 E10 bullet 3; **Acceptance criteria:** RFC 9 §7.6; **Tests:** RFC 9 §11.1 "census added during the key check", restart/backoff; **Rules:** §2 (rules 1, 4, 5, 8, 9, 10, 12).
### T10.8 Operator actions, routes and CLI
**Subtask T10.8 estimate: 3 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.5; S6. **Covers:** R1, R6, R7.
- **Deliverables:** `internal/node/api/res_{namespaces,shares}.go`, `pkg/node/apiv1/opkind.go`, `cmd/dfsctl/` per plan §5 E10 bullet 2; **Acceptance criteria:** RFC 23 §3.3, §4.1; **Tests:** RFC 23 §12 "§5.2 roles", API/CLI tests, `dt docs --check`; **Rules:** §2 (rules 1, 4, 5, 9, 10, 11, 12).
### T10.9 Observability: collectors, conditions, alerts and logs
**Subtask T10.9 estimate: 2.5 man-days.**
- **Track:** the team. **Depends on:** T10.2, T10.5; S6. **Covers:** R12, R13, R14.
- **Deliverables:** `internal/node/gc_metrics.go`: zero series, conditions, alerts, logs per plan §5 E10 bullet 6; **Acceptance criteria:** RFC 9 §10; RFC 25 §3.9, §7; **Tests:** RFC 25 §12 "§2.3 zero start", "§3.9 registry", alert/log captures; **Rules:** §2 (rules 1, 3, 4, 5, 10, 12).
## 7. Order of work
```mermaid
flowchart TD
  S5(["S5 seams built"]):::sync --> T10_2 & T10_7; S6(["S6 GC service built"]):::sync --> T10_2 & T10_3 & T10_4 & T10_5 & T10_6 & T10_8 & T10_9; R8S7["RFC 8 offload plan S7"]:::sync --> T10_2
  T10_1["T10.1 Settings"] --> T10_2["T10.2 Node/views"]; T10_2 --> T10_3["T10.3 Claim record"] & T10_5["T10.5 Claim gate"] & T10_7["T10.7 Drain"] & T10_8["T10.8 Actions"] & T10_9["T10.9 Observability"]
  T10_3 --> T10_4["T10.4 First claim"] & T10_6["T10.6 Drain gate"] & T10_7; T10_4 --> T10_5
  T10_5 --> T10_7 & T10_8 & T10_9; T10_6 --> T10_7
  T10_4 --> C1(["after T10.4: first claim answered"]):::sync; T10_5 --> C2(["after T10.5: Claim gate usable"]):::sync; T10_9 --> S7(["S7 node composition built"]):::sync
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
