# RFC 9 — GC: retirement, trash, compaction and remote deletion: implementation plan

**Scope:** all of [RFC 9](../docs/internals/rfcs/rfc-9-gc.md) (`status: draft`). Related RFCs, with how far each is in scope (owning epics in brackets):

- **Only the parts RFC 9 cannot work without:**
  - [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md) §6, §7.1–§7.6, §10.1, §10.2, §11.1, §11.2: the GC-facing `Blocks` transactions and their `metadatatest` rows. RFC 6 has no plan; its implementation is split across the RFC 4, 5, 8 offload and 16 plans (store, commit, intents, census/encodings, node wiring), and this plan carries only the GC-facing transactions. [E3, E4]
  - [RFC 3](../docs/internals/rfcs/rfc-3-syncer.md) §1.3, §2.2, §2.8, §2.10: `Small` and its two fixed values, `SetDrift`/`ErrDrift`, the staging budget and spill. [E8]
  - [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md) §4.1, §4.5, §4.10, §4.11, §4.13: `Settings`, `RecheckSetting`, `VersionsPage`, `DeleteVersions`, `DeleteControl`, the repair proof and `RoleRepair`, the `Recheck` pass, GC's client-limit term; [RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §6.2's background-read CPU token. [E5, E8, E10]
  - [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md) §3.1, §5.2, §5.3, Appendix B.1–B.3, §8.2: `Provider.Remove`, fence, open pins, census check and erasure; retirement relocation; the `keys` read-back and primary-version/key-state read; drained-namespace key removal. [E4, E6, E9]
  - [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) §6.1.1, §7.7, §10.5: positive-rate pacing and `Throttled`'s pace; the relocation leg of re-resolution; the census legs of relocation. [E6, E8, E10]
  - [RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) §2.1, §2.2, §3.3, §4.1, §4.6: GC in the node, `rebuild-index`/`rebuild-reverse-index`, the drain and prefix hold, the first-claim operation. [E5, E10]
  - [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B's `gc`/`backups` rows and §2.2's `backups.spill_path`; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md) §2.3.2 step 7, §3.2, §4.2, §4.2.1: the GC/claim/drain records RFC 9 defines. [E3, E4, E10]
  - [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md) §2.1 only — **highlighted: this comes from an RFC with no plan yet:** the first-claim write as an operation, the claim record and codec, the node's `Claim` gate, and the `:accept-copy` verb. GC cannot hold a namespace without it, so this plan carries it. [E5, E10]
- **Constraints only:** RFC 0, 2, 12, 25, 29; RFC 13, 16, 23 and 27 beyond the rows above.

**Tracks:** A, B and C (§3.4).

**Programme:** roadmap epic [#3620](https://github.com/cubbit/dittofs/issues/3620), "roadmap v1.0: RFC 9 — GC", release v1.0. No umbrella programme issue exists for GC; its sub-issue [#8611](https://github.com/cubbit/dittofs/issues/8611)'s two test rows are carried in §1.4. The plan takes over the deferral rows other plans hand to RFC 9 (RFC 3, 4, 5, 8 offload and 23 plans' §6.1 ledgers); each epic's **Owns:** and §7 name them.

**Naming:** v1's `pkg/block/gc` (`CollectGarbage`) and the v1 block tier were deleted by #3119's stage 4 (RFC 9 Appendix A D25); no live v1 remains. v2 is `internal/gc` and the metadata layer's GC transactions; no user-visible name carries a version.

**Transition:** new installations only: nothing of v1 (0.x) is read, migrated or run beside it, and v1.0-rc→v1.0 upgrades are unsupported — a pre-claim v1.0-rc namespace has no `NS‖ns‖claim` record and would answer pending, so E10 refuses a store holding one at start, before step 3 writes the node record, rather than attach its shares or drain it; every v1.0 namespace gets that record unclaimed in its creation transaction if absent and keeps it until its records' final delete; no first-claim migration or pre-GC scan is built (§6.1).

**Branch and dependencies:** plan, RFC amendments and code land on `develop`. No external PR or plan must merge before the plan merges. The RFC 8 offload plan's remaining epics are in progress on `develop` and gate build work (§3.2, §3.3): its scheduler bounds and tenancy (epics 13, 14), the offload pass and remote reads (epics 16, 17), the census and commit encodings (epics 15, 19), and the node's content wiring, stores and syncer (epic 21, its S7).

**RFC amendments in this pull request** (settled with the user):
- RFC 9 §4.4, §6.4, §8, §12 item 3 and RFC 13 §10 item 6: `gc.interval` and `gc.hold_threshold` are live namespace settings; `gc.interval` is settable from 1 min (a value below refused); `gc.Settings` has six fields (RFC 13's `Config` reads `Settings`).
- RFC 9 §3.1, §7.1, §10 and RFC 8 §6.1.1, §14: `recheck` joins the scheduler source list and `gc_recheck` its `source` label set, keeping five sources per RFC 9 §2.5; the recheck source is per namespace (its first partition's holder), not per lease partition.
- RFC 9 §4.4, §7.2, RFC 16 §4.2, §4.2.1, RFC 5 §5.3: the authoritative retiring-set record `NS‖ns‖gc‖retiring‖kind‖id` (`kind` and `id` byte strings), sub-kind `0x08` under `NS‖ns‖gc`, and the `retirement` cursor kind `0x04`; the walk keeps no completion record and its cursors are not a completion signal (`SetRetiring(item, true)` deletes them), the first partition's holder lists the rows and calls `Keys.Remove` for each, and the row is cleared through `ClearRetiring` only after `Keys.Remove` succeeds (RFC 5 §5.3; a retry for an already destroyed item finishes any erasure a crash left undone; `ErrMaterialInUse` leaves it; a transform runs the open-chain, open-pin and block-census checks without erasure, folder censuses name material only so copying-backup folder blocks are not counted); RFC 9 §4.4 points at §7.2 for it.
- RFC 9 §7.5, §8 and RFC 6 §10.1, §11.1: the `Blocks` sketch aligned to RFC 9 §8's method set plus block metadata's own calls (`Holders`, `Census`, `RebuildIndex`, `RebuildReverse`, `SetRetiring`) and `Retiring`/`ClearRetiring` on GC's compactor view (the first partition's holder clears the row only after `Keys.Remove` succeeds); the stale `Due`/`MarkDeleted`/`Deleting`/`Deleted`/`Prune(names)` names go (`MarkDue` folds `Due`+`MarkDeleted`, `Marked`/`MarkGone` replace `Deleting`/`Deleted`, `Prune` takes the partition), and the existing partial `pkg/metadata/blocks.go` methods move in E3; `Recount` takes a `ChunkHash`; `ErrDeleterHeld` and `ErrPaused` replace `ErrHeld` in the contract error set (the live `metadata.ErrHeld` is a file hold); RFC 6 §11.1's `MarkDue` rows report `MarkResult.Refused`; `gc.Keys` gains `Remove` (waits for open pins, returns `ErrMaterialInUse` while an open chain, census or retained export names it; a transform runs the checks that apply, skipping only erasure) and `RemoveAll` for §7.6 step 2; `gc.View` gains `Claimant` (identity and instance part) and `Scoped` (the §5.3 keyspace proof); `Deps.Metrics` is the declared `Metrics` sink interface, resolving each series once (RFC 25 §2.9); `Keys.Repair` also runs RFC 5 Appendix B.1's primary-version and key-state read even on a failed `Recheck`, shared across namespaces in a period, and retries a failed destroy repair next period.
- RFC 16 §4.2.1 and §3.2, §4.2, RFC 23 §2.2 step 2, §3.3, RFC 27 §2.1: `CGEN` kind code `0x50`; the transaction that creates a namespace writes its unclaimed `NS‖ns‖claim` record if absent (`PutNamespace`; a recovery import's nonces stay), so a missing record means a pre-claim v1.0-rc namespace and a failed first claim leaves it (Claim answers pending or copy); the v1.0-rc refusal runs before step 3 writes the node record, and a move's `released` record is excluded; a namespace's delete runs RFC 9 §7.6's drain gate in its own transaction, refuses `409 namespace_in_use` when the gate does not pass (replacing today's `not_empty` when a share names it), leaves an existing drain mark unchanged (idempotent), writes the mark only when it passes and keeps the record and prefix until the drain deletes them; `Forget` keeps `NS‖ns‖info`, its `NSR` key, its `NS‖ns‖claim` record, its key records and the drain mark through step 2's key check, which destroys the keys, deletes the key records, or returns `ErrMaterialInUse` if a census/export or moved token refuses; its final transaction deletes `info`, `NSR`, `claim`, the mark and the namespace's scope settings together and a failed `Forget` retries with backoff; step 3 deletes the other control objects through `DeleteControl`, then the remote claim, then the metadata records; deleting a namespace while its `namespace.first-claim` operation runs is refused `409 operation_running`; a pre-claim v1.0-rc namespace (no claim record) refuses start.

**Inputs settled with the user (Step 0):** the RFC path; v1 gone, greenfield, new installations only; the related-RFC scope above, including the highlighted RFC 27 piece; the programme #3620; `develop`, nothing must land first; the output path; no dashboards; the RFC amendments above. **Defaults used from Step 0:** v2's location as §1.3/§4.1 proposes (§6's open point); no dashboards; the output path `.planning/rfc-9-gc-plan.md`.

---

## 1. Introduction

### 1.1 What we are building

The component [RFC 9's Start here](../docs/internals/rfcs/rfc-9-gc.md#Start%20here) and §1–§10 describe: retirement and resurrection, trash, verified remote deletion, compaction, collection, audit, `Recheck`, claims, the drain, and GC's composition in the node. This plan adds who builds what, in which order. There is no v1 to replace; §1.3 lists the new surface and §4.1 the target tree.

**Dependency limits.** `develop` has part of `pkg/metadata`'s `Blocks` view (the old `Due`/`MarkDeleted`/`Deleted`/`Prune(names)` shape) and the GC key constants; there is no `internal/gc`, no claim/drain/pause codec, no `gc` settings section, and no remote stores, syncer or GC in `node.New`. The RFC 8 offload plan is building scheduler bounds, the offload pass, remote reads, the census/encodings and the node's content wiring in parallel; §3.2 and §3.3 name what each epic waits on. RFC 6's implementation is split across the RFC 4, 5, 8 offload and 16 plans (its store, commit, intents, census/encodings and node wiring come through those); RFC 6, 12, 26 and 27 have no plans of their own, and the rows RFC 9 takes from RFC 12, 26 and 27 are in §6.1's ledger; E3/E4 own the metadata layer's GC changes.

### 1.2 How the plan is organised

E1 and E2 are the team's and run first: the frozen surface, then the test foundations. Seven middle epics follow RFC 9's seams: block life (E3) and the walks/compaction/audit (E4) on track A; the GC service's lifecycle/recheck/deleter (E5), compactor (E6) and collection/audit (E7) on track B; the remote/syncer/scheduler seams (E8) and transforms retirement (E9) on track C. E10 composes GC into the node, and E11 runs the benchmarks, scale and soak.

### 1.3 What epic 1 must deliver

The exported surface frozen at S1 with stub bodies (rule 11):

- **`internal/gc`** (RFC 9 §8): `Deps` (six-field `Settings`, GC's metric sink, tracer, clock, scheduler, syncer, settings closure), the `Metrics` sink interface, `View` (the four dependencies plus `Claimant` and `Scoped`), `ClaimState` and its constants, `New`, `Start`, `Drain`, `Close`, `Conditions`, `Add`, `Remove`, `Claim`, `AcceptCopy`, `Forget`, the composed `Blocks` interface and its five unexported sub-interfaces, `Remote`, `Syncer`, `Flow`, `Keys` (`Repair`, `Remove` and `RemoveAll`), and the compactor view's `Retiring` and `ClearRetiring`.
- **Shared contract types in `pkg/metadata/entity`**: `Partition`, `MarkResult`, `MarkedBlock`, `RecheckRecord`, `NonceRecord`, `NamespaceState`, `Candidate`, `ChunkLoc`, `NameState`, `Mismatch`, `NewBlock`, `Retiring`, `Intent` (moved from `pkg/metadata`, aliased where it was), the claim object's `ClaimRecord`, and the error values `ErrDeleterHeld` and `ErrPaused`; existing `BlockName`, `ChunkHash` and `NamespaceID` are reused. `internal/gc` references these; `metadata.Blocks` is to satisfy `gc.Blocks` structurally (E3/E4 add its methods and update the old `Due`/`MarkDeleted`/`Prune` callers and tests).
- **Contract additions other components' deferred rows need**, with stubs in their implementations so E2 and the middle epics compile against them (D3):
  - `pkg/remote`: `Setting`, `VersionMarker`, `RoleRepair`, and on `Store` `Settings`, `RecheckSetting`, `VersionsPage`, `DeleteVersions`, `DeleteControl` (RFC 4 §4.1); stubs in `pkg/remote/memory` and `pkg/remote/s3`; update the frozen-surface tests and `remotetest` (E8).
  - `pkg/syncer`: `Flow.Small`, `SetDrift`, `ErrDrift`, and RFC 3 §2.10's two fixed values; stubs in `pkg/syncer/pool`; update the surface test (E8).
  - `pkg/transform/keys`: `Provider.Remove(ctx, id MaterialID) error` and `ErrMaterialInUse` (RFC 5 §3.1), `Provider.RemoveAll(ctx, ns) error` for RFC 5 §3.1 / RFC 9 §7.6 step 2's all-or-none drain removal under the mark's check token, and `Provider.Repair(ctx, ns)` for RFC 5 Appendix B.2's read-back and Appendix B.1's periodic read; stubs in `provider` and `keystest`.
- **The import rule** (`internal/gc/arch_test.go`): GC's production code imports only the standard library, the tracing API, and the contracts `pkg/metadata/entity`, `pkg/remote`, `pkg/syncer`, `pkg/workqueue`, `pkg/health`; it refuses `pkg/metrics`, `pkg/metadata`, `pkg/engine`, `internal/node` and every implementation.
- **The S1 review** with the RFC 6 metadata, RFC 3/4/5, RFC 8 offload and node wiring owners.

### 1.4 What epic 2 must deliver

**The suites.** RFC 9's suites paragraph puts §11.1's Group A rows, §11.2's model run, §11.4's counted rows and §11.7's fuzz seeds in `unit`, and Group A against a remote that fails a delete after doing it plus §11.3's store faults in `integration`. Neither suite keeps a `known.yaml` (rule 6), so no test starts red: each row lands green with its epic. E11 registers §11.6's benchmark/soak suite.

**The scenario catalogue, by source.** Every row is carried into an epic's **Done when** or expected content; names here, by RFC section:
- **RFC 9 §11.1 Group A**: `Blocks` rows in `metadatatest` (E3, E4); GC-source rows (E5, E6, E7); the remote-fault row (E5); the drain token row (E3, E9, E10). Rows whose legs need RFC 26 file restores, re-home, snapshots, backup folders or a second node/process are §6.1; metadata-store snapshot/recovery rows are E3/E5/E6's (not deferred).
- **RFC 9 §11.2 Group B**: E2 builds the model, driver and crash-hook seam; hooks and regression shrinking in E3–E9; snapshot/re-home sequences §6.1.
- **RFC 9 §11.3 Group C**: E5/E6/E7/E8 over E2's fault wrappers and RFC 4's fault transport; the two-namespace/two-store row E5.
- **RFC 9 §11.4 Group D**: E6 (default compaction), E7 (no intervention, forward reads, coverage, intents collect crashes), E11 (no scan, born dead, deletion storm, I7 at scale); the dedup row §6.1.
- **RFC 9 §11.7**: new GC record codecs' decode targets (E3, E4); drift rules (E5); bucket and score (E6); listing merge-join (E7); seeds in `unit`, targets in the nightly `fuzz` suite.
- **RFC 6 §11.1's `Blocks` rows** (RFC 9 §11.0): E3/E4 in `metadatatest` over every backend.
- **Other plans' rows**: RFC 3 §7.2's drift-condition and small-body-cap rows (E5 with E8's seams; its raw-transfer rows §6.1); RFC 4 §7.1's `Recheck`/repair-proof rows (E5 with E8) and §4.10's client-limit row (E8); RFC 5 §8.2's single-node T13 and Appendix B.2 delayed-object row (E9), and §5.2/§5.3 retirement-relocation rows (E6); RFC 8 §15.1's "§7.7 re-resolution" relocation leg (E6), §15.2's drift row (E8's syncer half with E5; E11 composed); RFC 23 §3.3's rebuild/drain rows (E10); #8611's rows (E3/E5 for an uncertain delete; E5/E6 for bounded calls and no lock held).

**The test components.** `internal/gc/gctest` (RFC 9 §2.6): a verified in-memory composition (CLAUDE.md "Writing tests", "By kind", kinds 2 and 3) of `Blocks` over the real `pkg/metadata` store on Badger in memory, `Remote` over RFC 4's `pkg/remote/memory`, `Syncer`/`Flow` over RFC 3's real syncer and its in-memory `Store`, `Keys` over `keystest` and RFC 4's `pkg/remote/memory` for the keys object (RFC 5 plan D8; E9, rule 12), one `sim.TestClock` and `internal/prof` leak checks. The Group B reference model and driver with its crash-hook seam. The kind-3 fault wrappers (deletes failing after doing them, lost replies, partial/omitted batch results, throttling, listing lag on puts and deletes, corrupt ranged reads) in `pkg/remote/memory`'s wrapper and RFC 4's fault transport. `metadatatest`'s durable and race helpers.

### 1.5 General rules for each epic

> **Instruction for whoever expands an epic into its detailed description and subtasks, human or AI:**
>
> - **Creating an epic from this plan: use the `epic-breakdown` skill.** Whenever the user asks to create an epic from this plan, or to expand, detail or break one down, run the `epic-breakdown` skill (`.claude/skills/epic-breakdown/SKILL.md`) on this plan and that epic, rather than writing the epic document freehand. It extracts the RFC's MUST and MUST NOT into numbered requirements, estimates each subtask in man-days and suggests the pull requests. A human doing it by hand follows the same skill.
> - **Epic and subtask, nothing else.** The units of work are the epic and its subtasks, with subtask ids `<e>.<n>` (`subtask 4.3`, or `T4.3` for short), assigned by the epic document. No other word names them: not task, ticket, story, step or phase, in headings, tables, ids or prose.
> - **The epic stands alone for what to build.** Its requirements, subtasks and decisions are in the epic document itself, which never refers to this plan for them or says "see the plan": the RFC sections it implements, the interfaces it builds on, the subtasks, and a short legend of the names it borrows from this plan (E1, E2, S1, the integration epic, …). It cites the numbered rules below, without copying them, in a table of how each applies: each row names its rule by number and bold title, which says what the rule requires, and the table links this §1.5 with a full link (the plan's path and the section's anchor) and the `CLAUDE.md` sections that hold a rule, so the epic reads alone and its reader can still open each rule's text in one click.
> - **The epic document records decisions, not progress, like this plan.** It has no status fields, no checkboxes to tick and no sections to keep up to date as the work goes on. It is revised through a pull request only when a decision changes.
> - **Subtasks are not pull requests.** A subtask is ideally up to 5 man-days. The owner ships subtasks as they see fit, one pull request each or several together; the epic document only suggests a grouping, each suggested pull request ideally up to 15 man-days. Cut and group by logic, readability, dependencies and a deliverable that can be named, not to hit a number.
> - **Every subtask states how it meets each rule that applies to it.** A rule that does not apply is named, with the reason.
> - **In the issue tracker, once each document merges,** following `epic-breakdown` Step 6, their one description. Issues point at the documents and copy nothing; once created, their `Estimate` and blocked-by links are the current estimate and dependencies, and the documents are not revised to follow them. The epic issues exist before E2's pull request lands, because each red test's `known.yaml` entry names one; subtask issues come once their epic document has merged. The release an epic ships in is set by the RFC's roadmap epic that its epic issue sits under, never in a document and never on the epic issue on its own: the epic issue and its subtask issues copy that roadmap epic's milestone, and an epic changes release only by moving under the roadmap epic of the other release.

1. **Independent unit tests.** Each epic carries its own unit tests over `gctest`'s verified in-memory composition, the real `pkg/metadata` store on Badger (in memory, on disk) and FoundationDB where it runs, RFC 4's in-memory store under its fault wrapper, RFC 3's real syncer and RFC 5's real chain over `keystest`, as CLAUDE.md "Writing tests", "By kind" allows (kinds 2 and 3). E1 declares no interface for a test to stand in for (rule 12).
2. **Fuzz tests where relevant.** Every new GC record decoder gets a Go native fuzz target asserting CLAUDE.md "Writing tests", "By kind"'s invariant; RFC 9 §11.7's three targets assert their properties. Seeds run in `unit`; the subtask adding a target registers it in `test/suites.yaml`'s nightly `fuzz` suite and `test/fuzz-weekly/tests.txt` with its owner, and splits the `fuzz` cell or the `fuzz-weekly` owner shard when adding it would overflow that cell's or shard's limit.
3. **Observability follows RFC 25.** GC's metrics are RFC 9 §10's `gc_` series (RFC 25 §2.1), the scheduler's series labelled by RFC 9 §10's closed `source` set (as amended), spans RFC 9 §10's five pass names, and conditions RFC 9 §10's five in RFC 25 §3.9's registry; the three counters RFC 9 §10 names are exported at zero from start (RFC 25 §2.3). E10 registers collectors, conditions and RFC 25 §7 alert rules; each epic owns the series its `Done when` requires (D2).
4. **Profiling.** Tests and benchmarks run under `internal/prof` and fail on goroutine, descriptor or memory leaks. Allocation and cost assertions sit on RFC 9 §11.4/§11.6's hot paths: verification reads per delete, records read per pass flat in store size (§2.2, §4.4, §6.1), pass memory flat in blocks, and the listing merge-join and score (RFC 9 §5.2, §4.4, §11.7).
5. **Public interface and internals.** Tests cover the internal package API and public behaviour the epic enables, including concurrency under `-race`, at the layer that consumes a value (CLAUDE.md, "Verifying a change").
6. **Known failures shrink.** RFC 9's rows run in `unit` and `integration`, which keep no `known.yaml` (RFC 29 §4.7); each lands green with its epic, and no `known.yaml` entry is added or burned (CLAUDE.md, "Writing tests", "By kind").
7. **v2 ignores v1 and imports only contracts.** No v1 GC remains (RFC 9 Appendix A D25). `internal/gc/arch_test.go` enforces RFC 0 §1.2 as #5774 amends it: GC imports only the standard library, the tracing API, `pkg/metadata/entity`, `pkg/remote`, `pkg/syncer`, `pkg/workqueue` and `pkg/health` in production; tests may import what they compose; E10's wiring may import implementations.
8. **Real dependencies for properties of those dependencies** (CLAUDE.md, "Writing tests"): real metadata backends for `Blocks` conformance; LocalStack over HTTPS and RFC 4's fault transport for store faults; a real filesystem for staging spill; the real carver for born-dead blocks and the deletion storm; RFC 4's in-memory store where RFC 4's suite holds it.
9. **Code comment conventions** (CLAUDE.md, "Code comments"). RFC 9's `decision:` and `ponytail:` notes go at the code sites implementing them; the deferred rows' markers stay at their sites.
10. **A test must be able to fail** (CLAUDE.md, "Writing tests"): nothing else would catch the change it guards; a review rule that no test can check stays a review rule.
11. **A symbol is exported only if the RFC's interface uses it.** Everything exported is frozen at S1; helpers stay unexported.
12. **Each subtask creates only what it declares.** No empty package, no stub without a caller; E1's stub bodies behind final signatures are the one exception, and a package, option, record or test helper lands with its first consumer.

## 2. Epics at a glance

| # | Epic | Content | Subtasks | Man-days | Track | Blocks |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | **Interfaces** ⛔ | RFC 9 §8's `internal/gc` surface, shared `entity` types and claim record, the deferred contract additions with stubs, the import walk | 4 | 7 | team | **everything** |
| 2 | **Test foundations** ⛔ | `gctest` verified composition, reference model and crash driver, fault wrappers, clock and leak checks | 5 | 16 | team | **all testing** in 3 to 9 |
| 3 | **Block metadata: block life, intents and gates** ⛔ | block fields and index keys, `MarkDue`/`Marked`/`MarkGone`/`Prune`, intents, leases, state, recheck/nonce records, settle, hold/pause/drain gates, `metadatatest` rows | 10 | 28 | A | 4, 5 |
| 4 | **Block metadata: compaction, collection, audit and rebuilds** ⛔ | candidates, `LiveChunks`, `Relocate`, `Names`, `RetireUnrecorded`, audit walks and corrections, recount, hold, index rebuilds, retiring set | 9 | 26 | A | 6, 7 |
| 5 | **GC service: lifecycle, deleter, recheck, claim and drain** ⛔ | `New`..`Close`, contexts, lease keeper, scheduler bounds, deleter, `Recheck` and claim drift, `Claim`/`AcceptCopy`/`Settle`/`Forget`, drain | 11 | 32 | B | 6, 7, 10 |
| 6 | **GC service: compactor** | score, buckets, placement, staging and flow transfers, relocation, retirement relocation, engine read re-resolution | 7 | 21 | B | 10 |
| 7 | **GC service: collection and audit** | abandoned intents, listing merge-join, proven namespace, audit scheduling and coverage, trip, Lost refs | 6 | 17 | B | 10 |
| 8 | **Remote, syncer and scheduler seams** | RFC 4 `Recheck` calls, `DeleteVersions`, repair proof, client limit, CPU token; RFC 3 `Small`, `SetDrift`, staging budget and spill; RFC 8 positive pacing | 7 | 18 | C | 5, 6, 7 |
| 9 | **Transforms retirement, key read-back and removal** | `Provider.Remove`, fence/pins/census/erasure, `Repair` on each `Recheck`, primary-version read, drain key removal | 5 | 12 | C | 5, 6, 7 |
| 10 | **Integration: the node composes GC** | node build/start/stop order, first-claim operation and Claim gate, contexts, settings sections and bootstrap fact, rebuild and accept-copy actions and CLI, drain gate and prefix hold, metrics/conditions/alerts | 9 | 26 | team | 11 |
| 11 | **E2E green** 🔀 | §11.6 benchmarks, scale and soak, their suite and RFC 9's suites paragraph, remaining §11.4 rows, measurements | 5 | 14 | team | release |
| | **Total** | | **78** | **217** | | |

**Plan estimate: 78 subtasks, 217 man-days.**

RFC 9 is 2,514 lines, which gives N = round(2514 / 400) = 6, clamped to 3..8. Its cohesive areas are seven rather than six — block metadata splits into block life (E3) and the walks/rebuilds (E4), the GC service into lifecycle/recheck (E5), compactor (E6) and collection/audit (E7), and the component seams into remote/syncer/scheduler (E8) and transforms retirement (E9) — so with the four fixed epics (E1 interfaces, E2 test foundations, E10 integration, E11 E2E green) the plan has 4 + 7 = 11 epics, one more than N + 4.

⛔ = blocker: other epics cannot finish until this one has delivered.
🔀 = synchronisation point: the team converges, and the work that follows depends on everything before it.

## 3. Synchronisation points, blockers and the split

### 3.1 Dependency graph

```mermaid
flowchart TD
  E1["E1 Interfaces ⛔"]:::blocker --> S1(["S1 interfaces frozen"]):::sync
  S1 --> E2["E2 Test foundations ⛔"]:::blocker --> S2(["S2 test foundations built"]):::sync
  S2 --> E3 & E8 & E9
  subgraph A["Track A"]
    E3["E3 Block metadata: block life ⛔"]:::blocker --> S3(["S3 block life built"]):::sync
    E3 --> E4["E4 Block metadata: walks, compaction, audit, rebuilds ⛔"]:::blocker --> S4(["S4 block metadata built"]):::sync
  end
  subgraph B["Track B"]
    E5["E5 GC service: lifecycle, deleter, recheck, claim, drain ⛔"]:::blocker --> E6["E6 GC service: compactor"]
    E5 --> E7["E7 GC service: collection and audit"]
  end
  subgraph C["Track C"]
    E8["E8 Remote, syncer and scheduler seams"] --> S5(["S5 component seams built"]):::sync
    E9["E9 Transforms retirement, key read-back, removal"] --> S5
  end
  S3 --> E5
  S3 -. "drain mark" .-> E9
  S4 --> E6 & E7
  S5 -. "Recheck calls, Small, SetDrift, staging, keys read-back" .-> E5
  S5 -. "staging, retirement" .-> E6
  S5 -. "key removal, read-back" .-> E7
  E5 & E6 & E7 --> S6(["S6 GC service built"]):::sync --> E10["E10 Integration: node composes GC"]
  XS["RFC 8 offload plan epics 13, 14 scheduler bounds"]:::blocker -.-> E5
  XR8(["RFC 8 offload plan S7 node composes offload"]):::sync -. "stores, syncer, codec, engine offload" .-> E10
  XRO["RFC 8 offload plan epics 15, 19 census and encodings"]:::blocker -.-> E4 & E6 & E9
  XRP["RFC 8 offload plan epics 16, 17 offload passes and reads"]:::blocker -.-> E6 & E11
  E10 --> S7(["S7 node composition built"]):::sync --> E11["E11 E2E green 🔀"]:::sync
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

### 3.2 Synchronisation points

| Point | Name | What it is |
| --- | --- | --- |
| S1 | interfaces frozen | end of E1: the surface of §1.3 compiles with stubs; import walk passes. |
| S2 | test foundations built | end of E2: `gctest`, the reference model and driver, fault wrappers, clock and leak checks. |
| S3 | block life built | end of E3: block-life transactions and gates pass `metadatatest`; E5 starts and E9 has its drain mark. |
| S4 | block metadata built | end of E4: compaction, collection, audit and rebuilds pass `metadatatest`; E6 and E7 start. |
| S5 | component seams built | end of E8 and E9: the remote/syncer/scheduler seams and transforms removal/read-back are real and hold their suites. |
| S6 | GC service built | end of E5, E6 and E7: every RFC 9 §8 method has its behaviour; the §11 rows whose seams exist are green. |
| S7 | node composition built | end of E10: the node builds, starts, drains and closes GC; claims answer held; routes, CLI, settings, conditions and alerts are wired. |

External dependencies (in progress on `develop`, none blocking this plan's merge): **RFC 8 offload plan S7** (epic 21: stores, a `codec.Store` per store, syncer registration, content wiring and engine offload) gates E10 and E11's through-node rows; **its epics 13 and 14** (workqueue bounds, backoff, reservations, fairness, watchdog turns) gate E5's sources; **its epics 15 and 19** (`encodings` at commit and the `Census` view) gate E4's relocation census delta, E6's retirement relocation and E9's census check; **its epics 16 and 17** (offload passes, flows, remote reads) gate E6's §4.3 leg and E11's values. E1–E3 and E8/E9 build against E1's surfaces and `gctest` meanwhile.

### 3.3 Blockers

- **E1 ⛔ and E2 ⛔** block every middle epic; keep them short and land them together.
- **E3 ⛔** blocks E4 and E5; **E4 ⛔** blocks E6 and E7.
- **E5 ⛔** blocks E6 and E7 (their sources run on its contexts, scheduler instance, leases and gates).
- **E5, E6 and E7** block E10 through S6; **E10** blocks E11 through S7.
- **S5 (E8, E9)** blocks E5–E7's finish, and E10/E11 through them.
- The external epics of §3.2 block E4/E5/E6/E9/E10/E11 as their graph edges show.

### 3.4 Splitting the work

- **Track A, block metadata:** E3, then E4. Both live in `pkg/metadata` and `metadatatest`; E3 builds block life and gates, E4 the walks over them. Busy from S2 to S4.
- **Track B, the GC service:** E5, then E6 and E7 in parallel. E5 owns the lifecycle, scheduler instance, leases and gates every source shares; E6 and E7 are separate sources over the same `Blocks` view. It waits on S3 from S2; that stretch is filled by track B taking the `metadatatest` rows and model-harness work of E3/E2. Busy from S3 to S6.
- **Track C, component seams:** E8 and E9 in parallel from S2, finishing at S5. E9's drain key removal waits on S3's drain mark. After S5 track C has no middle epic left until E11; its idle stretch is filled by building §11.6's benchmark and soak harness early for E11.
- The team converges at S1/S2, S5, S6, S7 and E11.

## 4. Implementation decisions

### 4.1 Directory layout

```text
internal/gc/                       E1 surface with stub bodies; E5-E7 behaviour (RFC 9 §2.6)
  gc.go deps.go                    E1; E5: New, View, lifecycle, contexts, conditions
  lease.go                         E5: lease keeper
  deleter.go                       E5: MarkDue to Prune, delete batches, failures
  recheck.go                       E5: settings, claim nonce, drift, pause, drain, Forget
  compactor.go score.go            E6: plan, fetch, assemble, intend, put, relocate; bucket, score, placement
  collector.go                     E7: abandoned intents, listing merge-join
  auditor.go                       E7: audit scheduling, coverage, trip
  metrics.go                       E1 names; E5-E7 calls
  gctest/                          E2: verified composition, reference model and crash driver; E9 Keys wiring
  arch_test.go                     E1: import rule (RFC 9 §11.0)
pkg/metadata/
  blocks.go, blocks_*.go           E3: block life, intents, gates, namespace records, drain mark; E4: compaction, collection, audit, rebuilds, retiring set; E10: drain wiring
  metadatatest/blocks.go           E3, E4: Blocks conformance rows; E2: shared helpers
pkg/metadata/entity/               E1: view types, claim record, errors, Intent; E3/E4: codecs; E10: claim generation
pkg/remote/                        E1: Setting, VersionMarker, RoleRepair, Store calls; E8: memory/S3 behaviour, remotetest rows, client limit
pkg/syncer/                        E1: Small, SetDrift, ErrDrift; E8: pool behaviour, staging budget and spill
pkg/workqueue/                     E8: positive-rate pacing and Throttled's pace
pkg/transform/                     E1: Provider.Remove/Repair; E9: fence, pins, census check, keys read-back, retirement flow, drain removal
pkg/engine/                        E6: §4.3 re-resolution leg (RFC 8 §7.7)
internal/node/                     E10: node builds/drives GC, Claim gate, first-claim operation, View adapters, gc/backups settings, drain, operations
  gc.go gc_settings.go             E10: GC wiring, the gc and backups sections
  api/res_namespaces.go, res_shares.go  E10: accept-copy and the two rebuild actions
pkg/node/apiv1/opkind.go           E10: four operation kinds (first-claim, accept-copy, two rebuilds)
cmd/dfsctl/                        E10: namespace accept-copy, namespace rebuild-index, share rebuild-reverse-index; clisuite's removeAtEnd accepts namespace_in_use and its namespace delete row no longer expects a 404 right after the call
test/suites.yaml                    E11: gc-bench suite and manual soak option, tag, tiers, needs
```

### 4.2 Decisions

- **D1 — GC's view types live in `pkg/metadata/entity`; `internal/gc` declares `Blocks` over them.** The metadata layer is an implementation, not a contract (amended RFC 0 §1.2); Go's structural interfaces make `metadata.Blocks` satisfy `gc.Blocks` when both use `entity`'s types. No new contract package: `entity` already holds `Block`, `Chunk`, `BlockName`, `ChunkHash` and `NamespaceID`; `Intent` moves there with an alias, and the claim object's `ClaimRecord` type and `ErrDeleterHeld`/`ErrPaused` join it. Block metadata's own calls (`Holders`, `Census`, `RebuildIndex`, `RebuildReverse`, `SetRetiring`) stay on `metadata.Blocks`, outside GC's view; `Retiring` and `ClearRetiring` are on the compactor's view, which clears the row only after `Keys.Remove` succeeds. RFC 6 §10.1's sketch is aligned. Prior art: the engine's declared views over `entity` (`pkg/engine/deps.go`), in repo. Epics 1, 3, 4, 5.
- **D2 — Metrics: GC declares a sink; metadata records the counters its transactions change.** `Deps.Metrics` is GC's resolved-series sink interface (RFC 25 §2.9: a series is resolved at `Add` or first use, and recording allocates nothing) and the node's wiring adapts `*metrics.Registry` to it (RFC 8 offload plan D6's pattern); GC imports no `pkg/metrics`. The series incremented inside count changes and audit (`gc_retirements_total`, `gc_resurrections_total`, `gc_verify_refusals_total`, `gc_index_mismatches_total`) are recorded through a recorder `pkg/metadata` declares and the node's GC wiring supplies, alongside RFC 6 §10.2's `blockmeta_` series; GC's own sources record the rest. `Conditions` takes and returns `[]health.Condition`; the tracer is the tracing API's `trace.Tracer`. Prior art: the store's `Metrics(reg)` option and the engine's recorders, in repo. Epics 1, 3, 4, 5, 6, 7, 10.
- **D3 — The deferred cross-component surfaces freeze in E1 with stubs.** RFC 4's five `Store` calls — `Settings`, `RecheckSetting`, `VersionsPage`, `DeleteVersions` and `DeleteControl(ctx, role Role) error` — plus `Setting`, `VersionMarker`, `RoleRepair`; RFC 3's `Small`, `SetDrift`, `ErrDrift` and §2.10's two fixed values; RFC 5 `Provider.Remove(ctx, id MaterialID) error`, `Provider.RemoveAll(ctx, ns) error`, `ErrMaterialInUse` and the provider's `Repair(ctx, ns)` entry (RFC 5 Appendix B.2's read-back and Appendix B.1's read). Their implementations, frozen-surface test updates (`pkg/remote/arch_test.go`, `pkg/syncer/surface_test.go`, `remotetest`, `keystest`, `transformtest`) and conformance rows land in E8/E9; `RoleRepair` takes the next role number (roles are sent by name). Prior art: none found. Epics 1, 8, 9.
- **D4 — The minimal RFC 27 §2.1 piece is built here and highlighted.** The first claim is a resumable operation (`namespace.first-claim`, run by RFC 23 §4.6's operation runner, undoing its records on a foreign or released claim); the claim object's `ClaimRecord` codec lives with the metadata contract; `gc.View` carries the installation identity/instance part and the configuration's keyspace-scope proof. The node calls `Claim` before adding to GC or serving shares, reruns on the claim generation, and `:accept-copy` is an operation calling `GC.AcceptCopy`. RFC 27's re-home, move and `Fenced` bind stay its plan's. v1.0-rc→v1.0 upgrades are unsupported: E10 refuses a store holding a pre-claim namespace with no `NS‖ns‖claim` record; every v1.0 namespace gets that record unclaimed in its creation transaction if absent and keeps it until its records' final delete, so a failed first claim is not refused at start (Claim answers pending or copy), and a move's `released` record is excluded (§6.1). Prior art: RFC 27 §2.1. Epics 1, 5, 10.
- **D5 — The retiring set is one record per item, listed by block metadata and finished by the first partition's holder.** `NS‖ns‖gc‖retiring‖kind‖id` holds one authoritative row per material or transform being retired; `Retiring(ctx) iter.Seq2[Retiring, error]` on GC's compactor view lists the rows, `Blocks.ClearRetiring(ctx, item Retiring) error` on that view clears one, and `Blocks.SetRetiring(ctx, item Retiring, on bool) error` on block metadata's own calls writes or clears one — its write half serves the deferred operator trigger (§6.1) and is tested through `gctest`. `CompactionCandidates`' `retirement` walk yields its blocks first; the first partition's holder lists the rows through `Retiring` and calls `Keys.Remove(item)` for each with a bounded per-row wait, not gated on cursor state (a cursor is not a completion signal; `SetRetiring(item, true)` clears them), leaving a row whose wait ends for the next pass; `Keys.Remove` enforces RFC 5 §5.3's checks (refuses with `ErrMaterialInUse` while an open chain names it, waits under its fence for open pins to release, bounded by that call, then refuses with `ErrMaterialInUse` while a block or folder census or retained export names it), finishes any unfinished erasure before returning nil on an already destroyed item, and leaves the row for retry; only after it succeeds does the holder call `ClearRetiring(item)`. An item with an empty census has no candidates and is finished from the listing alone. A transform has no material to erase: `Keys.Remove` runs the checks that apply — refuses with `ErrMaterialInUse` while in an open chain or a block record's census names it, waits bounded for open pins — and skips only the erasure; folder censuses name material only, so copying-backup folder blocks are not counted. Prior art: none found; RFC 9 §7.2's record table and I7 require the row. Epics 1, 4, 6, 9.
- **D6 — GC's bounds and its term in the RFC 4 client limit are one constant per source.** The deleter's "deletes in flight per process" (RFC 9 §7.1) is also the value content wiring passes as GC's term to the store client limit (RFC 4 §4.10); the compactor's syncer share is in encoded bytes, with weights giving fairness between namespaces. The values are E5/E6 constants with `decision:` markers, proposed from §11.6's measurements; the client-limit test takes them as inputs. Prior art: none found. Epics 5, 6, 8, 10.
- **D7 — The `gc` and `backups` settings are declared once in E10; their consumers take plain values.** The `gc` section has RFC 13 Appendix B's six namespace live fields (defaults and ranges: `gc.interval` at least 1 min, `gc.hold_threshold` 1..1,024); `Deps.Settings` reads the live snapshot per namespace at each pass. `backups.spill_max` is an installation live field; `backups.spill_path` is a bootstrap fact checked against every journal at start (RFC 13 §2.2, Appendix C). E8 and E6 consume the cap and path E10 hands them. Prior art: `internal/node/content`'s sections, in repo. Epics 1, 8, 10.
- **D8 — `Recheck` is the fifth scheduler source.** RFC 9 §2.5 names five sources; §3.1, §7.1 and §10 and RFC 8 §6.1.1/§14 are amended to include `recheck` and `gc_recheck`, so the scheduler's `source` label is a closed five-value set and `work_queue_stalled` names it. Prior art: RFC 8 §6.1.1's labels. Epics 5, 10.
- **D9 — `Keys.Repair` runs both RFC 5 Appendix B.1 and B.2's reads.** The per-`Recheck` `Keys.Repair` call (RFC 9 §7.5) reads the `keys` object back, re-puts it when it lags under the namespace key lock, retries any destroy-queued repair for that namespace, and runs the provider-wide primary-version and key-state read even when an earlier `Recheck` step failed; the provider shares that read across namespaces within a period (one custody read per period, not one per namespace). A failed repair retries at the next `Recheck` period; E9 removes the provider's own ticker and repair loop. Prior art: the provider's `Run` ticker and repair queue, in repo. Epics 5, 9.

### 4.3 Knowingly simple implementations

RFC 9's own `ponytail:` notes go at their implementing sites by rule 9; the plan adds none.

## 5. The epics in detail

### Epic 1 — Interfaces ⛔

**Epic 1 estimate: 4 subtasks, 7 man-days.**

Epic 1 freezes §1.3's surface with stub bodies. **Owns:** RFC 9 §8's declarations (the GC surface, `Settings`' six fields, `View`'s `Claimant` and `Scoped`, errors, interfaces), §2.5's lifecycle signatures, RFC 6 §10.1's `Blocks` view, the contract additions of RFC 3 §1.3/§2.8/§2.10, RFC 4 §4.1/§4.13 and RFC 5 §3.1/Appendix B.1–B.2 (D3). **Done when:** S1: the packages build with every symbol of §1.3, the frozen-surface tests are updated, the import walk passes, and the S1 review agrees the signatures.

**Expected content:**
- `internal/gc`'s §1.3 surface with stub bodies, including the six-field `Settings`, the `Metrics` sink interface, `Claimant`/`Scoped`, and `Keys`' `Repair`, `Remove` and `RemoveAll`.
- The shared `entity` types and error values, the `Intent` move/alias and `ClaimRecord` (D1).
- The stubbed contract additions of D3 with their implementations and surface tests touched: `pkg/remote`, `pkg/syncer`, `pkg/transform/keys` + `provider`/`keystest`.
- `internal/gc/arch_test.go`; the S1 review. Existing `metadata.Blocks` methods stay until E3/E4 replace their callers.

### Epic 2 — Test foundations ⛔

**Epic 2 estimate: 5 subtasks, 16 man-days.**

Epic 2 delivers §1.4's harness with no red known-failure file: `unit` and `integration` have no `known.yaml`, so E2 has no red-suite half. **Owns:** RFC 9 §2.6's `gctest/`, §11.0, §11.2's model and driver, §11.5's rig rules. **Done when:** S2: `gctest` compiles and its own tests pass; the reference model's invariants pass their self-test sequence; the kind-3 fault wrappers drive each named fault in tests of their own; no test of E2 needs E3's or E9's bodies.

**Expected content:**
- `gctest`: the verified composition (real metadata store on Badger in memory, RFC 4's in-memory store and fault wrapper, RFC 3's real syncer and in-memory `Store`, RFC 5's chain and `keystest`), one `sim.TestClock`, `internal/prof` leak checks; `Keys`' wiring lands with E9, and the first model run over real `Blocks` with E3.
- The Group B reference model, random-sequence driver, crash-hook seam and shrink helper (RFC 9 §11.2), with model self-tests.
- The kind-3 fault wrappers of §1.4 in `pkg/remote/memory`'s wrapper and RFC 4's fault transport; E8 uses them.
- `metadatatest`'s durable and race helpers for E3/E4.

### Epic 3 — Block metadata: block life, intents and gates ⛔

**Epic 3 estimate: 10 subtasks, 28 man-days.**

Epic 3 builds the block-metadata side of a block's life. **Owns:** RFC 6 §6, §7.1, §7.2, §7.6, §10.1–§10.2; RFC 9 §2.1–§2.4, §3.1–§3.7, §6.4's hold record, §7.2's block/BR/BD/BC and hold rows, §7.3 leases/state, §7.5's `RecordRecheck`/`RecordNonce`/`State`, §7.6's gate and drain mark; D2's metadata recorder. **Done when:** S3: the §11.1 rows on `MarkDue`, adoption/resurrection, the hold leg of "gates in both commit orders", "mark against `Recheck`", intents, single-node restart, verification and refcounts pass in `metadatatest`; the §11.2 count/index/state invariants pass for block-life transitions; the RFC 6 §11.1 `Blocks` rows it owns pass.

**Expected content:**
- Block record GC fields (`live`, `dead`, `dead_at`, state, `not_before`, `marked_at`, generation, size, carried) maintained by every count-changing transaction, with retirement and resurrection inside it and `BC`/`BR`/`BD` keys written and deleted with it (RFC 9 §2.2, §3.1–§3.3, RFC 6 §6.1, §7.1), instrumented through D2's recorder.
- `MarkDue` (K-bounded transactions, §3.5's verification and refusal, §7.5's tracked `Recheck` read, tracked hold/pause gates, `ErrDeleterHeld`/`ErrPaused`), `Marked`, `MarkGone` and `Prune` (RFC 9 §3.1–§3.2, §3.5–§3.6, §7.5; RFC 6 §7.1), replacing the old `Due`, `MarkDeleted`, `Deleted` and `Prune(names)` methods and moving their callers and tests (`Due`+`MarkDeleted` fold into `MarkDue`; `Deleted` becomes `MarkGone`; `Prune` takes the partition and reads the `Recheck` record); update `.planning/rfc-5-transforms-epic10.md`'s `MarkDeleted` reference with the rename.
- Intents: `Intend`, `Abandon`, `AbandonSuperseded`, `AbandonShardIntents` (whose single-node start call RFC 8 offload plan epic 19 owns; E3 keeps it working) (RFC 9 §3.4, §5.2, §7.6; RFC 6 §7.6).
- Namespace records: `Lease`, `State`, `RecordRecheck`, `RecordNonce`, `SetHold` (the §6.4 trip reason), `Settle`, and the `CGEN` counter (RFC 9 §3.7, §6.4, §7.3, §7.5; RFC 16 §4.2, §4.2.1). `PutNamespace` creates a namespace's unclaimed `NS‖ns‖claim` record in its transaction if absent (RFC 16 §3, §4.2; RFC 27 §2.1).
- The drain gate `NS‖ns‖drain`: tracked-read check, token and write in the transaction that removes the last thing it reads and in `DeleteNamespace`'s own transaction, which runs RFC 9 §7.6's gate (refusing `409 namespace_in_use` when it does not pass) and leaves an existing mark unchanged (idempotent success); the mark is read with tracking by share creation, clone and restore into the namespace, refusing while it exists (RFC 9 §7.6; RFC 16 §2.3.2 step 7, §3), for E10.
- New record codecs and their fuzz targets; `Store.Check`'s index-derivation checks; the `metadatatest` rows of §11.1/§11.2 and RFC 6 §11.1 that this epic turns green.

### Epic 4 — Block metadata: compaction, collection, audit and rebuilds ⛔

**Epic 4 estimate: 9 subtasks, 26 man-days.**

Epic 4 builds the block-metadata transactions that walk records and move chunks. **Owns:** RFC 6 §7.3–§7.5, §10.1; RFC 9 §4.2's move, §4.4's indexes and candidates, §5.2's `Names`, §5.4's `RetireUnrecorded`, §6, §7.2's suspect/forward/cursor/retiring rows, §7.4, §7.5's pause gates on `Relocate`/`RetireUnrecorded`; RFC 5 §5.3's retirement; D5's retiring-set record, `Retiring`, `ClearRetiring` and `SetRetiring`. **Done when:** S4: the §11.1 rows on relocation, audit corrections and lowering, orphan refs, index repair, rebuilds, the drain-token read half, and the pause legs of "gates in both commit orders" and "move without a clock" pass in `metadatatest`; the §11.2 index/count/state invariants pass for compaction, audit and rebuild sequences; the RFC 6 §11.1 `Blocks` rows it owns pass.

**Expected content:**
- `CompactionCandidates` (the `retirement` walk over `B‖ns‖` using D5's rows first, then the `BC` buckets), `LiveChunks`, `Relocate` (intent consumed, chunks repointed, target created with carried list and census delta, `live` moved, sources retired, keys kept; pause read) and `Abandon` (RFC 9 §4.2, §4.4–§4.5, §7.5; RFC 6 §7.3; RFC 5 §5.3; RFC 8 offload plan epics 15/19 supply commit encodings and the `Census` view).
- `Names` and `RetireUnrecorded` (with its pause read) (RFC 9 §5.2, §5.4), and the retiring-set record's type/codec, `Retiring` and `ClearRetiring` on GC's compactor view (cleared only after `Keys.Remove` succeeds; `ErrMaterialInUse` leaves the row); `SetRetiring` on block metadata's own calls, its write half used only by the deferred operator trigger and tested through `gctest`; `SetRetiring(item, true)` clears the `retirement` cursors, and a completed walk leaves no cursor so the next pass rewalks while a retiring row remains (RFC 9 §4.4, §7.2; D5).
- The three audit walks and coverage stream, corrections by max, the lowering path, `Recount` (targeted recount), low-count mismatches yielded to E7, and `RebuildReverse`'s per-share `reverse` reason, Lost reporting and orphan-ref handling (RFC 9 §6–§6.4, §7.5; RFC 6 §7.5); `gc_index_mismatches_total` and the §7.4 event naming the key.
- `RebuildIndex` and `RebuildReverse` with check mode and the per-share reverse rebuild hold (RFC 9 §7.4); new record codecs and fuzz targets; the `metadatatest` rows this epic turns green.

### Epic 5 — GC service: lifecycle, deleter, recheck, claim and drain ⛔

**Epic 5 estimate: 11 subtasks, 32 man-days.**

Epic 5 builds the GC service's core. **Owns:** RFC 9 §2.5 (behaviour), §3.6, §3.7, §7.1, §7.3, §7.5, §7.6, §8's methods, §10's deleter/recheck series and conditions; RFC 27 §2.1's `Claim`/`AcceptCopy`/`Settle` rules (D4); RFC 23 §3.3's `AcceptCopy` target; RFC 4 §7.1's Recheck rows with E8; #8611's rows. **Done when:** S6 (with E6/E7): the §11.1 rows on lifecycle, namespace churn, scheduler drop, time-never-permits, drift (with E8), "late put", "reply" and restore within a Recheck period, §11.3's remote-fault, two-namespace/two-store and drift-mid-drain rows, and #8611's bounded-calls, no-lock-held and uncertain-delete rows pass; the §11.2 deleter/claim/settle invariants and §11.7 drift target pass; RFC 4 §7.1's `Recheck`/repair rows (with E8) pass.

**Expected content:**
- `New`, `Start`, `Add`, `Remove`, `Drain`, `Close`, `Conditions`, namespace contexts and their `View`; the lease keeper; one scheduler instance with GC's bounds, tenants, fairness and re-derivation (RFC 9 §2.5, §7.1, §7.3; D6, D8); the deleter and recheck sources register here, E6/E7 register theirs.
- The deleter source: `MarkDue`/`Marked`, claim and passed-`Recheck` gate, direct `Remote.Delete` batches, `MarkGone`, `Prune`; RFC 9 §3.6's failure table, backoff, deletion-backlog condition, clock-skew stop, metrics and `gc.delete` span (RFC 9 §3.1–§3.6, §7.1, §10).
- The recheck source: first-partition holder; `Flow.Small` per setting/page; drift rule, `RecordRecheck`, claim read / intended nonce / `PutControl` / written nonce and mismatch, `SetDrift` at `Add` and each period, self-fence bound, `DeleteVersions` repair and `RoleRepair` proof, `Keys.Repair`, pause reads (RFC 9 §7.5; RFC 4 §4.11; RFC 5 Appendix B.1–B.2).
- `Claim`, `AcceptCopy`, `Forget`, `Settle`, and the drain: the four answers, `Settle`'s nonce record, `Forget`'s record-only drain (deletes the block, chunk, reverse-ref and put-intent records, the derived GC index keys and the `NS‖ns` records except `info`, its `NSR` key, the claim record, the key records and the drain mark, keeping those and the namespace's scope settings; step 2's key check through `Keys.RemoveAll` destroys the keys and deletes the key records; the final transaction deletes `info`, `NSR`, the claim record, the drain mark and the namespace's scope settings; a failed `Forget` is retried with backoff while the mark remains, running `Claim` again before each retry), the held namespace's steps 1–3 (step 3 reads the claim and, when it no longer answers held, stops and routes pending/foreign/copy to `Forget` and unread to `Claim` retries at once, otherwise deletes the other control objects through `DeleteControl`, the remote claim, every remaining content and derived index record and every `NS‖ns` record except `info`, `NSR`, the claim record and the drain mark, then those four and the namespace's scope settings in one transaction) and refusing share creation, clone or restore into a draining namespace by tracked read of `NS‖ns‖drain`, immediate abandonment of draining intents (RFC 9 §2.5, §3.7, §7.6; RFC 27 §2.1).
- The series, spans and conditions RFC 9 §10 assigns to these sources, and the `Recheck` drift fuzz target.

### Epic 6 — GC service: compactor

**Epic 6 estimate: 7 subtasks, 21 man-days.**

Epic 6 builds the compactor source and the reader rule relocation needs. **Owns:** RFC 9 §4.1–§4.6, §10's compactor series, §11.6's compaction rows; RFC 3 §2.2's staging budget as used here; RFC 5 §5.2, §5.3's relocation; RFC 8 §7.7's relocation leg; §11.7's bucket/score target. **Done when:** S6 (with E5/E7): §11.1's staging-bound row's relocation half (its copying-backup half §6.1), §11.3's ranged-read-corruption row, §11.4's default-compaction row, the metadata-store recovery rows "metadata recovery within the trash" and "recovered retired blocks" (with E5), the rows "retiring item with an empty census", "retiring clear after `Remove` crash" and "transform retirement waits for its census", RFC 8 §15.1's "§7.7 re-resolution" relocation leg, RFC 5 §5.2/§5.3's retirement-relocation rows (with E9 and RFC 8 offload plan epic 19's census) and §11.7's bucket/score target pass; #8611's compaction-calls bounded and no-lock clauses pass.

**Expected content:**
- The compactor source: amplification against `gc.space_amp_target` (0 off), cost-benefit score, pass interval, skipping recently changed blocks, small-block candidates, retirement candidates before the index, generation cap 2 and placement by generation and `Died`, yielding to offload (RFC 9 §4.1, §4.4–§4.5).
- Transfers on a background syncer flow: ranged `Fetch` verified by the codec, assembly through the carver, minting a name, `Intend`, one `Upload`, `Relocate`; abandon on give-up/cancel; E8's staging budget/spill; crash re-plan (RFC 9 §4.2, §4.6; RFC 2 §4.2, §5; RFC 4 §3.4).
- Re-encoding under the current chain with the census delta; driving D5's retirement walk; the first partition's holder lists `Retiring` rows and calls `Keys.Remove` for each with a bounded wait (a stuck pin leaves that row for the next pass, not holding up later rows) without treating cursor state as completion, retrying on `ErrMaterialInUse` and having a retry on an already destroyed item finish any unfinished erasure before it returns nil, then `ClearRetiring(item)` only after success; an empty-census item finishes from the listing alone; a transform has no material to erase, so `Keys.Remove` runs the checks that apply — open chain, bounded pin wait, block census — and skips only erasure; folder censuses name material only, so copying-backup folder blocks are not counted; the walk rescans while a retiring row remains, RFC 9 §4.4's stated exception (RFC 5 §5.2–§5.3; D5).
- The §4.3 reader rule in `pkg/engine` (RFC 8 §7.7), its metrics, `gc.compact` span, bucket/score fuzz target and rows.

### Epic 7 — GC service: collection and audit

**Epic 7 estimate: 6 subtasks, 17 man-days.**

Epic 7 builds the collector and auditor sources. **Owns:** RFC 9 §5.1–§5.4, §6, §6.1, §10's collection/audit series and `gc_hold`/`gc_audit_behind`/`gc_lost_refs` conditions, §11.7's listing merge-join target. **Done when:** S6 (with E5/E6): the §11.1 namespace row, §11.3's listing-lag row, §11.4's no-intervention, forward-reads, coverage and intents-collect-crashes rows, the §11.2 collection/audit invariants and §11.7 merge-join target pass; the auditor's Lost reporting with E4's transactions passes.

**Expected content:**
- The collector source: `AbandonSuperseded`; the listing backstop merging `List` with `Names` from a zero cursor and restarting a stopped pass; the proven-namespace checks (RFC 9 §5.3, including key derivation with the namespace ID); `RetireUnrecorded`; `gc_collection_total` (RFC 9 §5.1–§5.4).
- The auditor source: `gc.audit.period`/`gc.audit.forward_period` coverage and derived rate, full vs incremental passes, cursors, `gc_audit_behind`; `gc.hold_threshold` trip and clearing over E5 T5.1's shared tally (E4 yields low mismatches); Lost refs recorded/dropped with `gc_lost_refs` (RFC 9 §6, §6.1–§6.4).
- Metrics, `gc.audit`/`gc.collect` spans, merge-join fuzz target and rows.

### Epic 8 — Remote, syncer and scheduler seams

**Epic 8 estimate: 7 subtasks, 18 man-days.**

Epic 8 makes the deferred seams in RFC 4, RFC 3, RFC 8's scheduler and RFC 4's codec real. **Owns:** RFC 4 §4.1, §4.5, §4.10, §4.11, §4.13; RFC 3 §1.3, §2.2, §2.8, §2.10; RFC 8 §6.1.1's pacing; RFC 24 §6.2's background-read CPU token. **Done when:** S5: the `remotetest` rows for the five `Store` calls and `RoleRepair`, RFC 3 §7.2's drift-condition and small-body-cap unit rows (the Recheck-pass rows run with E5 at S6), the syncer half of RFC 8 §15.2's drift row, RFC 4 §4.10's client-limit row and the staging budget/spill unit rows (the relocation half; the copy-staging and copying-backup legs §6.1) pass; frozen-surface tests updated.

**Expected content:**
- `pkg/remote`: `Setting`, `VersionMarker`, `RoleRepair`; `Settings`, `RecheckSetting`, `VersionsPage`, `DeleteVersions`, `DeleteControl` and the repair-proof control object in the memory and S3 stores; `remotetest` rows and the client limit's GC term (RFC 4 §4.1, §4.5, §4.10, §4.11, §4.13; D6).
- `pkg/syncer`: `Flow.Small` (one request or one read-then-write; 30 s and 256 KiB), `ErrDrift`/`SetDrift` (put direction unhealthy with cause `ErrDrift` until cleared; gets unaffected), the one process staging budget and spill consuming E10's `backups` values, start-clear and the reservation API (RFC 3 §1.3, §2.2, §2.8, §2.10; D7).
- `pkg/workqueue`: positive-rate pacing per source and `Throttled` lowering only its tenant's pace until `Done`; GC's sources register `Rate`/`Cost` (RFC 8 §6.1.1 as amended).
- `pkg/remote/codec`: a per-call background token on `Get`/decode for GC's compaction reads; demand reads/read-ahead pass none; node wiring supplies it (RFC 24 §6.2).

### Epic 9 — Transforms retirement, key read-back and removal

**Epic 9 estimate: 5 subtasks, 12 man-days.**

Epic 9 makes RFC 5's removal, read-back and retirement pieces real. **Owns:** RFC 5 §3.1, §5.2, §5.3, Appendix B.1–B.3, §8.2's T13 and Appendix B.2 rows; RFC 9 §7.5's `Keys.Repair` call and §7.6's key removal. **Done when:** S5: RFC 5 §8.2's single-node T13 row, Appendix B.2's delayed-object row, and the unit half of §11.1's drain-token row pass (the §5.2/§5.3 retirement-relocation rows run in E6 at S6 with the census).

**Expected content:**
- `Provider.Remove(ctx, id MaterialID) error`, `ErrMaterialInUse`: check the material is current in no open chain (`ErrMaterialInUse`), fence against new pins, open-pin count fed by chain pins/release, wait for every pin to release (bounded by ctx), then check the block and folder censuses and retained exports (`ErrMaterialInUse`; RFC 5 §5.3), erasure from provider memory/storage and the namespace key record's `destroyed` mark, with a retry for an already destroyed item finishing any erasure a crash left undone (RFC 5 §3.1, §5.3).
- `Provider.Repair(ctx, ns)`: read the `keys` object back and re-put when lagging under the key lock, retry a destroy-queued repair for `ns`, and run RFC 5 Appendix B.1's primary-version and key-state read even when an earlier `Recheck` step failed; share that provider-wide read across namespaces within a period on the node running `Recheck` (other nodes' read is the cluster row §6.1); the keys object on RFC 4's `pkg/remote/memory` store (RFC 5 plan D8); the provider's ticker and repair loop removed, failed repairs retried at the next `Recheck` (D9; RFC 5 Appendix B.1–B.2).
- The retirement flow's removal step (called by E6's first partition holder from the `Retiring` rows, not gated on walk cursors; it enforces RFC 5 §5.3's checks — refuses with `ErrMaterialInUse` while the item is current in an open chain, waits under its fence for open pins to release (bounded by the call, leaving the row if still waiting), then refuses with `ErrMaterialInUse` while a block or folder census or retained export names it, leaving the retiring row, and a retry for an already destroyed item finishes any unfinished erasure; for a transform it runs the checks that apply — open chain, open pins (bounded), block census — skipping only the material erasure, and copying-backup folder blocks are not counted) and `Provider.RemoveAll(ctx, ns)` behind `Keys.RemoveAll` for the draining namespace's all-or-none key removal: it reads `NS‖ns‖drain` with a tracked `Get` and does nothing without a mark; with a mark it writes a fresh token in `NS‖ns‖drain`, checks every namespace's folder censuses and every retained export's material list, and only in the transaction that still holds its token removes all the namespace's keys or none, rewriting the mark; a listing or moved token returns `ErrMaterialInUse` and removes none, and a retry on keys already marked destroyed finishes any unfinished erasure before deleting the key records (RFC 5 §5.3, RFC 9 §7.6); `RotateDataKey` schedules nothing (RFC 5 plan D9).

### Epic 10 — Integration: the node composes GC

**Epic 10 estimate: 9 subtasks, 26 man-days.**

Epic 10 composes GC into the node and adds its settings, operations, routes, CLI, conditions and alerts. It waits on RFC 8 offload plan S7 for the remote-store/syncer wiring (external, §3.2); its estimate is provisional until S7 lands. **Owns:** RFC 23 §2.1, §2.2 (step 2's v1.0-rc refusal, step 5 and stop order), §3.3, §4.1, §4.6; RFC 9 §2.5 (the node's side), §7.6 (the node's side), §10's registration; RFC 25 §3.9/§7/§8; RFC 13 Appendix B's `gc`/`backups` rows and §2.2's `backups.spill_path`; RFC 16 §2.3.2 step 7's caller, §3.2/§4.2; RFC 27 §2.1's first claim, Claim gate and `:accept-copy` (D4); RFC 8 §10.5; RFC 24 §6.2's wiring. **Done when:** S7: a node builds, starts, drains and closes GC; the first-claim operation makes `Claim` answer held and GC runs on that namespace; `Claim` gates GC addition and share serving, and reruns on the claim generation; a v1.0-rc namespace (no `NS‖ns‖claim` record) refuses start before step 3 writes the node record naming upgrades unsupported while a move's released record is ignored, and a v1.0 namespace whose first claim failed still has its unclaimed claim record (Claim answers pending or copy) and does not refuse start; deleting a namespace while its first-claim operation runs is refused `operation_running`; `:accept-copy`, `:rebuild-index` and `:rebuild-reverse-index` routes, CLI and runner steps work; the drain gate runs on a last-share removal and a namespace deletion (namespace deletion is idempotent with an existing mark and answers `409 namespace_in_use` when the gate fails), the namespace's record and prefix stay through the drain, the drain's end clears its record, NSR, claim, scope settings and mark, the node that wrote the drain mark calls `Forget` for a namespace whose `Claim` answers pending, foreign or copy (an unread one waits and retries `Claim`) and retries a failed `Forget` with backoff, a held drain whose step 3 stops on a non-held answer routes by the same rule, and `Keys.RemoveAll` runs; the `gc`/`backups` settings and `backups.spill_path` are registered; conditions and alert rules are registered; `dt docs --check` passes.

**Expected content:**
- `node.New` builds `*gc.GC` with `Deps` (scheduler instance, syncer adapter, live settings closure, clock, metrics sink/recorder, tracer, logger); RFC 23 §2.2's build/start/stop order (Claim before engine at step 5; GC starts step 5; drains step 5, closes step 7); contexts added/removed on namespace records; `View` adapters for `Blocks`, `Remote`, `Flow` and `Keys` (E9's `Repair`/`Remove`/`RemoveAll`), carrying `Claimant` and `Scoped` (D4).
- The Claim gate (`held`/`copy`/`foreign`/`pending`/`unread`, the `namespace_unclaimed` condition) at start step 5 and on claim-generation moves; the four operation kinds `namespace.first-claim`, `namespace.accept-copy`, `namespace.rebuild-index`, `share.rebuild-reverse-index` with idempotent runner steps, crash resume, `first-claim`'s undo on foreign/released, and `dfsctl` verbs for the three operator actions; the creation transaction writes the namespace's unclaimed `NS‖ns‖claim` record if absent (`PutNamespace`; a recovery import's nonces stay), so a failed first claim leaves the record (`Claim` answers pending or copy) and the node starts; deleting a namespace while its first-claim operation runs is refused `409 operation_running`, and a first-claim whose namespace was deleted or carries a drain mark fails without creating records (D4; RFC 23 §3.3, §4.1, §4.6; RFC 9 §7.4).
- The drain wiring: share removal's last transaction and `DeleteNamespace`'s own transaction run E3's gate and write `NS‖ns‖drain` only when it passes (`DeleteNamespace` answers `409 namespace_in_use` — replacing today's `not_empty` when a share names the namespace, so `cmd/dfsctl/internal/clisuite/stores.go`'s `removeAtEnd` accepts it too and its namespace delete row no longer expects a 404 right after the call — when the gate does not pass, and is idempotent when a mark exists); the namespace's record and prefix stay through the drain; the drain's final transaction deletes `NS‖ns‖info`, its `NSR` key, its claim record, the drain mark and the namespace's scope settings together (D7 of `rfc-13-config-epic5.md`); the node whose transaction wrote the drain mark calls `Forget` for a namespace whose `Claim` answers pending, foreign or copy, and on restart any node finding the mark does (an unread one waits and retries `Claim`), retrying a failed `Forget` with backoff while the mark remains and re-running `Claim` before each retry; a held drain whose step 3 no longer answers held routes pending/foreign/copy to `Forget` and unread to `Claim` retries at once; then E9's `Keys.RemoveAll` runs, and the node `Remove`s the context; no one-time pre-GC scan (v1.0-rc→v1.0 upgrades are unsupported, §6.1).
- v1.0-rc upgrade refusal: a start over a store holding a namespace with no `NS‖ns‖claim` record is refused before step 3 writes the node record, naming v1.0-rc→v1.0 upgrades unsupported; it is not attached, drained or marked with a claim. Every v1.0 namespace has that record from its creation transaction (written unclaimed if absent; a recovery import records its nonces first) through the drain's final delete, so a failed first claim is not refused (Claim answers pending or copy) and a draining namespace resumes; a move's `released` record (RFC 27 §2.2 step 9) is excluded from the test (D4/§6.1).
- The `gc` and `backups` sections in the node's table with their Appendix B test rows, and `backups.spill_path` in `pkg/bootstrap` with its start check against journals (D7).
- Observability: the `gc_` collectors and zero series, GC as a health source, RFC 25 §7 alert rules and logs (RFC 9 §10; RFC 25 §3.9/§7/§8).

### Epic 11 — E2E green 🔀

**Epic 11 estimate: 5 subtasks, 14 man-days.**

Epic 11 runs the benchmarks, scale, soak and composed-node checks and closes the RFC's measurement items. **Owns:** RFC 9 §11.6, §11.4's remaining rows, §11's suites paragraph (amended), §12's measurements. **Done when:** §11.6's benchmark, scale and soak rows run and meet their targets (the deferred rows §6.1); the suite/option is registered and RFC 9's suites paragraph amended; §11.4's no-scan, born-dead, deletion-storm and I7 rows pass through the composed node and real carver; §12 items 1–3, 5 and 6's measurements or confirmations are recorded with the RFC index's benchmark fields; no known failure remains (none exists).

**Expected content:**
- A `gc-bench` suite and its `soak` option in `test/suites.yaml` (RFC 29 §4.9's group, tag, tier): `gc-bench` tier `nightly` and `needs: [linux, host:dedicated]` for the reference box, so it runs in the dedicated host's nightly `dt run --tier nightly --place dedicated` and not the hosted plan select; `soak` tier `manual`, `needs: [linux]` so it can run on its own, with a `timeout` above its 72 h run; the tag in `lint-go`'s `go vet -tags=` list, and RFC 9's suites paragraph amended with a `dt docs` run.
- RFC 9 §11.6's rows (deleter throughput, verification cost, cost flat in store size, backlog drain, pass memory, deletion storm, compaction under load, space amplification, audit coverage at scale for merge and block walk, index rebuild, 72-hour soak); the `resurrection` and partition-scaling rows §6.1's.
- RFC 9 §11.4's no-scan, born-dead, deletion-storm and I7 rows over the composed node and real carver; the composed-node halves of #8611's rows; the measurements of §12 items 1–3, 5 and 6 and of the constants RFC 9 marks unmeasured.

## 6. Risks and open points

**Risks and least certain estimates.**
1. **Epic 5 (32 man-days) is the largest and most entangled:** lifecycle, leases, scheduler bounds, deleter, `Recheck`, claim and drain mix transactions, clocks and the scheduler. Epic 3 (28 man-days) is next: verification, guards and gates under every backend's conflict rules.
2. **Epic 10 depends on work in flight.** RFC 8 offload plan epics 13–21 are open on `develop` (§3.2); E10 and E11's through-node rows wait on its S7, so E10's estimate is provisional until S7 lands. E1–E9 build meanwhile against E1's surfaces and `gctest`.
3. **RFC 27's piece is taken ahead of its plan.** D4's first-claim operation, claim codec, Claim gate and `:accept-copy` are RFC 27 §2.1's, whose plan does not exist; if that plan changes the claim/nonce shapes, E1/E5/E10 follow it. v1.0-rc→v1.0 upgrades are unsupported: E10 refuses a store holding a pre-claim namespace with no `NS‖ns‖claim` record (§6.1).
4. **RFC 9's proposed values are unmeasured.** RFC 9 §12's open questions (space-amplification target, forward period, `gc.hold_threshold`'s default, trash retention scope, partition count) and the constants/defaults it marks proposed (clock skew limit, `Recheck` period, lease, small-block fraction and bucket width, plus `gc.interval`'s default and 1 min floor) stand until E11's measurements or a real-store audit replace them; each constant has its `decision:` at its site.
5. **Rows that need another RFC's behaviour, a second node or the dedup path** are in §6.1; they cannot run before those plans change.

**Open points.**
- **v2's location (Step 0 #5):** `internal/gc` and the shared types in `pkg/metadata/entity`, as §1.3/§4.1 propose; flagged for the reviewer, with no alternate chosen.
- **Measurements:** RFC 9 §12 items 1–3, 5 and 6 settle with E11 or a later real-store audit; the plan leaves their proposed values standing.
- **E10's `View` adapters** take their exact shape from RFC 8 offload plan S7's node content wiring when it lands; no RFC change is needed.

### 6.1 Deferral ledger

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| RFC 26 file restores, re-home, snapshots, backup-folder legs, parked refs, the folder-store `Recheck` row, the copy-transaction census check, the census legs of RFC 26/27 imports, the copying-backup halves of §11.1's staging-bound and RFC 3 §7.2's copy-staging rows, and a transform's coverage of copying-backup folder blocks (folder censuses name material, not transforms, so transform retirement counts block records only) | RFC 12, 26 and 27 have no plans; those operations do not exist | RFC 12, RFC 26 and RFC 27 plans | each plan starts |
| The RFC 8 offload plan's remaining epics the plan builds on: 13, 14 (scheduler bounds and tenancy), 15, 19 (commit `encodings`, `Census` view), 16, 17 (offload passes, reads), 21 (stores, syncer, content wiring, S7) | in-progress work of another plan, on `develop` | RFC 8 offload plan | each epic lands |
| The offload-adoption path and cheap re-save of RFC 9 §3.3, §11.1's adopted-offload legs, §11.2's offload-adoption sequence, §11.4's atomic-save row and born-dead's "fully adopted" clause, and §11.6's resurrection row | deduplication is off in the first release (RFC 0 §3.1, RFC 9 §3.3's note) | unowned | deduplication is re-added, post-v1 |
| Rows needing a second node or process: §11.1's two-holders and two-node drift rows, §11.6's partition-scaling row, and RFC 5 §8.2's two-node erasure and unreachable-node fencing | single node first; RFC 9 §11 says no suite runs them yet | the cluster stage's plan (RFC 11/RFC 15; RFC 5 plan's ledger for the erasure leg) | a second node or process is supported |
| Cluster-wide propagation of the key-state read: RFC 9 §7.5's `Keys.Repair` runs RFC 5 Appendix B.1's master-key state read on the node running `Recheck`, the first partition's holder, so in a cluster other nodes' providers would never refresh the last key-state read and refuse `Pin` | single node first; v1.0 runs one node | the cluster stage's plan (RFC 11/RFC 15; RFC 5 plan's ledger for the state read) | a second node is supported |
| Cross-installation legs of §11.1's stale-image (shares bound `Fenced`) and slow-clock (claim takeover wait) rows, and RFC 27's move/re-home rules beyond D4 | RFC 27 has no plan; the engine's `Fenced` bind state is RFC 27's (RFC 8 offload plan D8) | RFC 27's plan | that plan starts |
| Raw transfers `FetchRaw`, `UploadRaw`, `FetchVersion`, and copy staging outside relocation | no caller in v1.0; only relocation's staging is RFC 9's (RFC 3 plan §6.1) | RFC 26 and RFC 27 plans | their plan starts, or a copier/re-home lands |
| Parallel delete on a remote service without batch delete (RFC 4 §4.3's `ponytail:`) | GC's delete rate on such a service shows as a backlog, not a correctness gap | unowned | GC's delete rate on such a service shows in its backlog |
| The trigger that marks material or transform as retiring, and the operator's destroy operation and `dfsctl` command (RFC 5 plan D15) | RFC 23 specifies no such action; `Provider.Remove`, `Retiring`, the retirement walk, relocation, `Keys.Remove`/`ClearRetiring`, and the deferred write half `SetRetiring(item, true)` are built and tested through `gctest` | unowned | an operator needs to retire or destroy a key or transform |
| The scenario scripts' `store block gc`, `reclaim`, `audit-refcounts`, `trash` and `stats call` calls (RFC 23 plan §6.1) | RFC 23 names no GC, trash or statistics action or resource; this plan adds `:accept-copy` and the two rebuild actions | unowned (`system drain-uploads` stays with the syncer's row) | an RFC names a trash or statistics resource, or the scripts move to the v2 verbs |
| Upgrading a v1.0-rc installation to v1.0: a pre-claim namespace has no `NS‖ns‖claim` record and would answer pending, so E10 refuses a store holding one at start rather than attach its shares or drain it (every v1.0 namespace has that record from creation through its drain's final delete) | v1.0-rc→v1.0 upgrades are unsupported (new installations only; no first-claim migration or pre-GC namespace scan is built) | unowned | a v1.0-rc→v1.0 upgrade must be supported |
| RFC 9's own `ponytail:` upgrades (score age §4.4; history-only grouping §4.5; block-walk period and full-pass point-reads §6.1; per-file/per-prefix slots §7.1; fixed partition count §7.3) | knowingly simple, each with its ceiling at the marker | unowned | the marker's trigger (benchmark, soak or scale) |
| The per-node deferred-work metadata-time budget's removal-phase-2 half (RFC 9 §7.1), run by the engine (RFC 8 offload epic 14, T14.5/R29) | no epic in this plan owns engine removal phase 2 | RFC 8 offload plan | that plan extends its per-node budget to removal phase 2 |
| Stopping a namespace's `Recheck` before held drain step 3 deletes the remote claim (RFC 9 §7.6): a `Recheck` already past its claim read can put the claim back after the drain deleted it | RFC 9 §7.6 does not order the drain and `Recheck`; the window is one in-flight `Recheck` across step 3 | unowned | T5.11's drain ordering is revisited, or an overlapping `Recheck` and drain step 3 is seen |
| Clearing a removed share's `reverse` hold reason when its rebuild failed before removal (RFC 9 §7.4; RFC 16 §2.3.2) | share removal neither refuses nor clears the reason, so the namespace's deletes stay held | unowned | a share is removed while its failed rebuild's `reverse` reason is set |
| Refusing `:accept-copy` while a namespace's drain mark exists after `Forget` has deleted the namespace's block records (RFC 9 §7.6; RFC 23 §3.3) | a copy accepted after `Forget` deleted the block records drains as held with nothing left to retire, leaving its remote objects behind with no record | unowned | a copy is accepted during a drain, or an operator needs those objects collected |

## 7. RFC coverage

| RFC section | Epic(s) |
| --- | --- |
| RFC 9 Start here, Scenarios, §1, §1.1, §1.2, Appendix A | — (explanatory, scope, words, v1 gone) |
| RFC 9 §2, §2.1 | E3 (references, verification, gates), E5 (deletes; two-holders row §6.1), E7 (proven claim) |
| RFC 9 §2.2, §2.3, §2.4 | E3, E4 (retirement, scope), E6 (relocation), E7 |
| RFC 9 §2.5 | E1 (surface), E5 (lifecycle, contexts, Claim, AcceptCopy, Forget), E10 (node order, wiring) |
| RFC 9 §2.6 | E1, E2 (`gctest`), E3–E9 (§4.1 tree) |
| RFC 9 §3.1, §3.2, §3.5, §3.6, §3.7 | E3 (block side), E5 (deleter, recheck, claim, settle, clock); §3.1's scheduler rows E5/E7 |
| RFC 9 §3.3, §3.4 | E3 (adoption, intents), E5 (abandonment, late put), E7 (collector); §3.3's offload-adoption path §6.1 |
| RFC 9 §4, §4.1, §4.3, §4.6 | E6; §4.2 also E4 (Relocate), E8 (staging) |
| RFC 9 §4.4, §4.5 | E4 (indexes, candidates, generation, `Died`, retiring), E6 (policy, score, placement, retirement), E10 (`space_amp_target`) |
| RFC 9 §5, §5.1–§5.4 | E7 (collector), E4 (`Names`, `RetireUnrecorded`), E3 (intents), E5 (drain), E9 (key removal) |
| RFC 9 §6, §6.1–§6.4 | E3 (`SetHold`), E4 (transactions, corrections, recount), E7 (auditor, coverage, trip), E10 (`hold_threshold`) |
| RFC 9 §7.1 | E5 (instance, sources, bounds), E6, E7, E8 (pacing), E10 (client-limit term) |
| RFC 9 §7.2 | E3 (block/BR/BD/BC, hold, lease, recheck, nonce), E4 (suspect, forward, cursor, retiring set), E5, E7; amendments E1/E4/E9 |
| RFC 9 §7.3, §7.4 | E3/E5 (leases, state, partitions), E6 (candidates); E4/E10 (rebuilds, actions, CLI, runner) |
| RFC 9 §7.5 | E3 (MarkDue gates, records), E4 (pause gates, audits), E5 (recheck, drift, claim, pause), E8 (`Small`, `SetDrift`, calls, repair proof), E9 (`Repair`), E10 (wiring) |
| RFC 9 §7.6 | E3 (gate, mark, token), E5 (`Forget`, settle, drain, intent abandonment), E9 (`Keys.RemoveAll`), E10 (share and namespace deletion, prefix hold) |
| RFC 9 §8 | E1 (surface), E3/E4 (`Blocks`), E5/E6/E7 (behaviour), E10 (node) |
| RFC 9 §9 (G1–G18) | G1–G4, G11, G16, G17: E3, E4, E5; G5–G7: E6, E7; G8–G10, G14: E5; G12, G13: E4, E7; G15: E3, E10; G18: E5, E10 |
| RFC 9 §10 | E3–E7 (series, spans, conditions), E10 (registration, alert rules); E1 (names) |
| RFC 9 §11.0–§11.7 | E2 (foundations, model, catalogue), E3–E9 (rows by section), E11 (§11.6, soak, suites); deferred rows §6.1 |
| RFC 9 §12 | E11 (measurements); §6 (proposed values) |
| RFC 6 §6, §7.1–§7.6, §10.1, §10.2, §11.1, §11.2 | E3, E4; E2 (`metadatatest`); amendment E1 |
| RFC 3 §1.3, §2.2, §2.8, §2.10, §7.2 | E1 (signatures), E8; raw transfers §6.1 |
| RFC 4 §4.1, §4.5, §4.10, §4.11, §4.13, §7.1 | E1, E5, E8; §4.3's parallel delete §6.1 |
| RFC 5 §3.1, §5.2, §5.3, Appendix B.1–B.3, §8.2 | E1 (`Remove`/`RemoveAll`/`Repair`), E4, E6 (relocation/census, retirement rows), E9 (T13, read-back, removal) |
| RFC 8 §6.1.1, §7.7, §10.5, §15.1/§15.2 | E8 (pacing), E6 (§7.7 leg), E10 (§10.5), rows by epic; amendment E8 |
| RFC 23 §2.1, §2.2, §3.3, §4.1, §4.6 | E10 (E5/E10 for Claim, AcceptCopy, first-claim operation); amendment E10 |
| RFC 27 §2.1, §2.2, §2.7 | E5, E10 (D4 first claim, Claim, AcceptCopy; E3/E4/E5 pause reads); rest §6.1 |
| RFC 16 §2.3.2 step 7, §3.2, §4.1, §4.2, §4.2.1 | E3, E4, E10; amendments E1/E4/E9/E10 |
| RFC 13 Appendix B (gc, backups), §2.2, §10 item 6 | E1 (`Settings`), E10 (sections, bootstrap fact); E8/E6 consume (D7) |
| RFC 24 §6.2 | E8 (background-read CPU token), E10 (wiring) |
| RFC 25 §2.1, §2.3, §2.4, §3.9, §5, §6, §7, §8 | E1 (surface), E3–E7 (series, conditions), E10 (registration, alert rules) |
| RFC 0 §1.2, §1.4, §9.1, §9.2 | rule 7, E5 (I8 retries), E3/E7 (I7 rows) |
| RFC 29 §4.7, §4.8, §4.9, §4.11 | E2, rules 1 and 6; E11 (suite registration) |
