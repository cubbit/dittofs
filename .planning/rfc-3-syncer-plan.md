# RFC 3 — syncer v2: implementation plan

**Scope.** [RFC 3, the syncer](../docs/internals/rfcs/rfc-3-syncer.md), as v1.1 calls it:
- the interface;
- both halves;
- the fair scheduler;
- termination and retries;
- store health;
- the fetcher's single flight;
- the memory bound and `Stats`;
- the two settings.

RFC 3's status is `draft`, not `deferred`, so the whole RFC is planned (Step 0 #11). What has no
caller in v1.1 lands with its first caller, as the user decided for #5488's plans. RFC 3 §1.3 is
amended in this pull request to name those callers ("What lands with its first caller"), and §6.1
holds one row for each.

Related RFCs, with how far each is in scope:

- **Constraints only.** Each has, or will have, its own plan.
  - [RFC 2](../docs/internals/rfcs/rfc-2-carver.md), the carver; [RFC 4](../docs/internals/rfcs/rfc-4-remote-tier.md),
    the remote tier; [RFC 5](../docs/internals/rfcs/rfc-5-transforms.md), transforms; and the
    [RFC 8](../docs/internals/rfcs/rfc-8-engine.md) offload plan, which composes them all
    (`.planning/rfc-8-offload-engine-plan.md`). The seams are listed in §1.1.
  - [RFC 0](../docs/internals/rfcs/rfc-0-data-lifecycle.md) §1.2, as amended by #5774; [RFC 1](../docs/internals/rfcs/rfc-1-journal.md) and
    [RFC 28](../docs/internals/rfcs/rfc-28-journal-format.md); [RFC 6](../docs/internals/rfcs/rfc-6-block-metadata.md);
    [RFC 9](../docs/internals/rfcs/rfc-9-gc.md); [RFC 12](../docs/internals/rfcs/rfc-12-snapshots.md);
    [RFC 13](../docs/internals/rfcs/rfc-13-configuration.md); [RFC 26](../docs/internals/rfcs/rfc-26-catalog-backups.md);
    [RFC 27](../docs/internals/rfcs/rfc-27-namespace-migration.md).
  - [RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §6.2 and §7.2, which RFC 3 §2.1 and §2.10 cite
    (O4).
- **The rules every epic follows:** [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) and
  [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) (§1.5, rules 3 and 6).

**Tracks.** A, B and C, with no owner (§3.4).

**Programme.** The umbrella issue #5488, "offload: RFC 2–5 and the engine's offload part", release
v1.1. Roadmap epic: #3619. The work builds on the journal-only engine
(`.planning/rfc-8-journal-only-engine-plan.md`). #4276's syncer half, composing the syncer in the
node, is RFC 8 offload plan epic 21's, which closes #4276's row; this plan builds what it composes. The
synchronisation points shared across #5488 are the RFC 8 offload plan's, and this plan cites them
by name. GC (RFC 9, roadmap #3620) is planned later.

**Naming.** v1 was `pkg/block/syncer` and the rest of the v1 block tier, which #3119's stage 4
deleted (PR #5484, merged 23 Nov; `pkg/block` is gone from `feat/storage-v2`). v2 is the syncer RFC 3 describes, built at the new path `pkg/syncer`. v2
ignores v1 (rule 7), and no epic touches v1 code or waits on #5484.

**Transition policy.** New installations only (#3119). No metric, log key or setting carries a
version.

**Branches.** The plan, the RFC 3 amendment and the code land on `develop`, where `pkg/sim`, `pkg/health`, `pkg/metrics` and `pkg/settings` live.

**Defaults used from Step 0:** no dashboards (#9); output path `.planning/rfc-3-syncer-plan.md`
(#10).

**Reviews.** An independent architect proposal was reconciled with this plan, and §4.1 takes its
smaller package split. Adversarial, correctness and simplification passes ran, followed by a
five-lens review of all five #5488 plans. Every finding is folded in. A later ponytail review
simplified the seam on top of amended RFC 0 §1.2 (#5774), which lets a component import another's
contract: the syncer imports `pkg/remote`'s contract, keeps only a get-and-probe `Store`, takes
a put as a closure, and merges its two health backoffs into one (D2, D8, D10, epic 5).

**Pending the user's answer.** O9 (§6). The user settled the put closure (D8) and the CPU
token (§1.1), and RFC 8 offload plan epic 21 settles the alert rules' form (O7).

---

## 1. Introduction

### 1.1 What we are building

RFC 3's "Start here" and "In short" describe the result. There is one syncer per process, with two
worker pools. Work is served by class, and fairly across stores and flows. Health is kept per store
and per direction. The fetcher joins concurrent demand for the same chunk.

| v1 | v2 | Fate |
| --- | --- | --- |
| `pkg/block/syncer` (`upload_controller.go`, `dynsem.go`) | `pkg/syncer` (D1), RFC 3 §1.3's surface | v1 deleted by #5484; v2 written fresh |
| `pkg/block/remote/memory`, v1's in-memory remote store | `pkg/remote/memory` and its fault wrapper (RFC 4 plan epic 2), under `pkg/remote/codec`'s `codec.Store` (RFC 4 plan epic 6); the syncer keeps no store of its own | v1 deleted by #5484 |
| no setting | `upload_workers` and `fetch_workers` (RFC 13 Appendix B), in the node's content wiring (`internal/node/content`) | new, epic 8 |

**Seams with the other plans of #5488.** RFC 3's `Store` is a get and a probe. Its one
production implementation is RFC 4's `codec.Store`, the codec over a remote store (RFC 4 plan
epic 6); nothing adapts it, and nothing maps errors, since the syncer reads RFC 4's own (D9).

- **RFC 4 plan.** It owns the contract the syncer imports (`pkg/remote`: names, ranges, `Chunk`,
  `ChunkRange`, `Direction`, `Version`, `Checksum`, `StoredSum`, `Meter`, the errors with
  `ErrMalformed` and `Cause`), `codec.Store` and its `NewPut` (D8), the in-memory store and its
  load record, and the fault wrapper this plan's epic 2 extends per call (D2).
- **RFC 8 offload plan, epic 21.** It builds a `codec.Store` per store and registers it with
  `ProbeKey`, spreads connections across addresses, builds RFC 24 §6.2's CPU token (which RFC 4's
  codec takes as an input per chunk's encode), and runs RFC 3 §8.1's real-backend checks (D2) over
  `codec.Store` on the S3 store in `integration`. It also builds the root's single syncer, passes
  it the per-worker memory inputs (D7), and registers this plan's collector and conditions in
  `internal/node`. The wiring lives in `internal/node/content`, the node's content wiring.
- **The engine's calls on the syncer, by RFC 8 offload plan epic.** The engine calls none today:
  the engine's `Deps` has no `Syncer`, and the engine's import test (`TestImportRule`'s allowlist)
  names no `pkg/syncer`; the engine will import only its root, the contract (D1).
  - Epic 15: `Upload`, the pipeline's Put step, with the attempt `codec.Store.NewPut` builds, between `kvstore`'s `Content.Intend` and
    `Content.Commit` (`pkg/metadata/kvstore/offload.go`), or `Blocks.Abandon`
    (`pkg/metadata/kvstore/blocks.go`). It holds RFC 5's chain pin from Mint to Commit or Abandon,
    so every attempt of one `Upload` encodes under one chain (D8), and it bounds a pass by
    `upload_workers` block targets, a key epic 8 declares.
  - Epic 16: a share's flow, opened at `Bind` and closed at `Drop` and `Close`.
  - Epic 17: `Fetch` per missing extent of a carved run, and `Prefetch` from the speculator's
    read-ahead.
  - Epic 20: `Flow.Healthy` and `Flow.Health`, read as the share's per-direction health.
- **The journal's offload half is not a seam of this plan.** `Offload`, `OffloadMany`,
  `MarkOffloaded`, `Unmark` and `Release` return `ErrNotImplemented` on `feat/storage-v2`
  (`pkg/journal/offload.go`) until the journal plan's epic 9b. That gates RFC 8 offload plan
  S6 and its first end-to-end pass, never an epic here: the syncer never calls the journal.
- **RFC 4 plan.** Epic 3 delivers LocalStack with HTTPS in `integration`, at
  `LOCALSTACK_HTTPS_ENDPOINT` (the shared `LOCALSTACK_ENDPOINT` stays plain HTTP), which B5 needs. The
  codec owns the codec part of RFC 3 §2.2's memory-bound row.
- **RFC 2 and RFC 5 plans.** The chunk-count cap, the block target, `MaxEncodedLen` and
  `MaxDecodeLen` reach the syncer as numbers in its configuration (D7), never as an import. The
  transforms' material errors reach it as errors it returns as they are (D9).

**Dependency limits.** The syncer's packages import the standard library, `pkg/remote`'s contract
and each other, as rule 7 lists (RFC 3 §1.3, §1.4 and §2.12; amended RFC 0 §1.2). None imports the
metrics, health or settings packages, which hold contract and implementation together and so count
as implementations: the node's content wiring builds the collector, the conditions and the settings
section from the syncer's `Stats`, `Flow.Health` and configuration, and passes the worker counts in
as plain values (D4). Tests import what they need (amended RFC 0 §1.2 binds production code only).

### 1.2 How the plan is organised

- Epic 1 freezes the surface. Epic 2 builds the test harness over RFC 4's in-memory store: the
  per-call faults RFC 4's wrapper lacks and the Group A suite's frame.
- Five middle epics are cut along RFC 3's seams:
  - Track A: registration, flows and the fair scheduler (epic 3), then the fetcher (epic 6). Epic 3
    also builds a minimal single-attempt `Upload`, `Fetch` and `Prefetch`, so the scheduler's checks
    run real transfers.
  - Track B: termination, retries and the uploader (epic 4), then the memory bound, `Stats` and the
    fault sweep (epic 7).
  - Track C: store health (epic 5), and epic 8 below.
- Epic 8 is the syncer's own integration: its settings, and its collector and conditions, which RFC
  8 offload plan epic 21 registers. The alert rules are epic 21's (O7).
- Epic 9 runs the benchmarks.

RFC 3 §8.6's suites paragraph, amended here, places the checks:
- every check in `unit`, and the allocation count in `unit/syncer-allocs` on pull requests;
- §8.1's real-backend checks over `codec.Store` on the S3 store in `integration`, under RFC 8
  offload plan epic 21;
- the scheduler's fuzz target in RFC 2's nightly `fuzz` suite;
- the benchmarks in `syncer-bench`;
- the soak in a nightly, hours-long cell against LocalStack with outages on a cycle (RFC 3 §8.1),
  under RFC 8 offload plan epic 22: `engine-soak` today is a `tier: pr` cell of 20 minutes with no
  emulator, which cannot hold it.

None of the suites this plan's own tests run in keeps a `known.yaml`, so each test lands green,
with the epic that makes it pass. `engine-soak` keeps one (`test/engine/soak-known.yaml`), but the
soak and its entries are epic 22's. The `fuzz` suite does not exist yet; RFC 2 plan epic 2
registers it.

### 1.3 What epic 1 must deliver

Epic 1 delivers the exported surface of the syncer, with stub bodies, frozen at S1 (D1):

- RFC 3's contract in the root `pkg/syncer`: §1.3's `Store`, `Probes`, `StoreID`, `ErrDrift`, and
  `Syncer` and `Flow` as interfaces with §1.3's methods, written in `pkg/remote`'s types, without
  those that land with their first caller (RFC 3 §1.3, as amended);
- `Stats`, with a field for every RFC 3 §2.12 series;
- in `pkg/syncer/pool`, the implementation, the constructor and its configuration (D7), and the
  `Clock` (D3);
- rule 7's import test.

It declares no internal interface. `Store` is RFC 3's own narrow seam, and RFC 4's `codec.Store`
satisfies it structurally. O6 lists the names RFC 3 §1.3 leaves undefined, which epic 1 settles.

### 1.4 What epic 2 must deliver

**The suite.** No suite this plan's own tests run in keeps a `known.yaml` (§1.2), so no test lands
red. The §1.5
instruction's clause that epic issues must exist before E2 lands is there for `known.yaml`
entries, so it binds nothing here.

**The scenario catalogue**, by source:

- **RFC 3 §7.1 and §7.2, every row.** §7 below names the epic that lands each row, or the §6.1 row
  that defers it.
- **RFC 3 §8.1's kinds:**
  - the scheduler model, epic 3;
  - structure, epic 1;
  - memory, epic 7;
  - real backend, the Group A suite of D2 (epics 2, 3, 4 and 6), run by RFC 8 offload plan epic 21;
  - benchmark, epic 9;
  - soak, RFC 8 offload plan epic 22.
- **RFC 3 §8.2, §8.3 and §8.4.** Each epic's **Done when** places them. §8.3's table of store
  changes is a set of rows epic 7 runs with the sweep.
- **RFC 0 §1.4's single-node checks.** None land here; RFC 8 offload plan epic 21 builds and stops
  the syncer in the composition root's order.
- **Other sources.** v1's two bugs here (RFC 3 §10, D6 and D9) are covered by RFC 3 §7.2's "§4.3
  joining" row.

**The test components:**

- **RFC 4's in-memory store** (kind 2), verified by `remotetest`, and its load record (RFC 3 §1.4),
  reached through `codec.Store`. Both are RFC 4's; this plan builds no store and no `Store` suite.
- **RFC 4's fault wrapper** (kind 3), extended here per call (D2): a set latency and time per byte,
  a committed put whose response is lost, a put cut short part-way through its body, one chunk's
  bytes corrupted on a get, a call held until released, and probes failed or passed per direction.
- **The Group A suite** (D2), over a remote store the caller opens.
- **No recording log handler and no heap helper**: epic 5's logging row records through
  `slog.NewJSONHandler` over a buffer, and epic 7's held-pool check reads `internal/prof`'s
  `LiveHeap`, each where it is consumed.

### 1.5 General rules for each epic

> **Instruction for whoever expands an epic into its detailed description and subtasks,
> human or AI:**
>
> - **Creating an epic from this plan: use the `epic-breakdown` skill.** Whenever the user
>   asks to create an epic from this plan, or to expand, detail or break one down, run the
>   `epic-breakdown` skill (`.claude/skills/epic-breakdown/SKILL.md`) on this plan and that
>   epic, rather than writing the epic document freehand. It extracts the RFC's MUST and
>   MUST NOT into numbered requirements, estimates each subtask in man-days and suggests
>   the pull requests. A human doing it by hand follows the same skill.
> - **Epic and subtask, nothing else.** The units of work are the epic and its subtasks,
>   with subtask ids `<e>.<n>` (`subtask 4.3`, or `T4.3` for short), assigned by the epic
>   document. No other word names
>   them: not task, ticket, story, step or phase, in headings, tables, ids or prose.
> - **The epic stands alone for what to build.** Its requirements, subtasks and decisions
>   are in the epic document itself, which never refers to this plan for them or says "see
>   the plan": the RFC sections it implements, the interfaces it builds on, the
>   subtasks, and a short legend of the names it borrows from this plan (E1, E2, S1, the
>   integration epic, …). It cites the numbered rules below, without copying them, in a
>   table of how each applies: each row names its rule by number and bold title, which
>   says what the rule requires, and the table links this §1.5 with a full link (the
>   plan's path and the section's anchor) and the `CLAUDE.md` sections that hold a rule,
>   so the epic reads alone and its reader can still open each rule's text in one click.
> - **The epic document records decisions, not progress, like this plan.** It has no
>   status fields, no checkboxes to tick and no sections to keep up to date as the work
>   goes on. It is revised through a pull request only when a decision changes.
> - **Subtasks are not pull requests.** A subtask is ideally up to 5 man-days. The owner
>   ships subtasks as they see fit, one pull request each or several together; the epic
>   document only suggests a grouping, each suggested pull request ideally up to 15
>   man-days. Cut and group by logic, readability, dependencies and a deliverable that can
>   be named, not to hit a number.
> - **Every subtask states how it meets each rule that applies to it.** A rule that does
>   not apply is named, with the reason.
> - **In the issue tracker, once each document merges,** following `epic-breakdown`
>   Step 6, their one description. Issues point at the documents and copy nothing; once
>   created, their `Estimate` and blocked-by links are the current estimate and
>   dependencies, and the documents are not revised to follow them. The
>   epic issues exist before E2's pull request lands, because each red test's
>   `known.yaml` entry names one; subtask issues come once their epic document has
>   merged. The release an epic ships in is set by the RFC's roadmap epic that its epic
>   issue sits under, never in a document and never on the epic issue on its own: the epic
>   issue and its subtask issues copy that roadmap epic's milestone, and an epic changes
>   release only by moving under the roadmap epic of the other release.

1. **Independent unit tests.** Each epic carries its own unit tests. They run over `codec.Store`
   on RFC 4's in-memory store, under RFC 4's fault wrapper as epic 2 extends it, `pkg/sim`'s
   `TestClock`, and any epic it depends on once that epic has landed. An upload check needs no
   codec: its `attempt` may be a closure over the in-memory store's `Put`.
   - The scheduler (epic 3) is a pure package, `pkg/syncer/pool/internal/sched`. The health state machine (epic 5)
     is a pure function, `next(state, event, now)`, unexported in `pkg/syncer/pool`: an
     `internal/health` package would collide in name with `pkg/health`, whose `Source` epic 5
     publishes.
   - Every other rule is unexported code, tested through `export_test.go`.
   - E1 declares no internal interface (rule 12).
2. **Fuzz tests where relevant** (`CLAUDE.md`, "Writing tests", "By kind"). The syncer decodes no
   bytes; RFC 4's codec does. One sequence target joins the nightly `fuzz` suite that RFC 2 plan
   epic 2 registers, and the suites paragraph names it: arrivals, classes, sizes, joins and
   cancellations, against the scheduler's reference model (epic 3). Health has no fuzz target: its
   step function is small enough for table tests to state every transition (epic 5).
3. **Observability follows RFC 25, with RFC 3's own exception.** `pkg/syncer/pool` keeps counters,
   returns them in `Stats`, and logs only RFC 3 §2.8's two lines (RFC 3 §1.4, §2.12). Each epic
   names the `Stats` fields it fills, and the syncer opens no spans (D5). The bridge lives in
   the node's content wiring, `internal/node/content` (D4):
   - the collector under the `syncer_` prefix (RFC 25 §2.1, §2.8), epic 8's;
   - the conditions `store_put_unhealthy` and `store_get_unhealthy` (RFC 25 §3.9), as a
     `health.Source` over `health.ScopeStore` (`pkg/health/condition.go`) that reads
     `Flow.Health`, epic 5's. `pkg/health` only publishes them; the state machine is the syncer's.

   RFC 8 offload plan epic 21 registers them, and owns their alert rules (RFC 25 §7, O7).
4. **Profiling.** Tests and benchmarks run under `internal/prof`'s leak check. Two hot paths carry
   assertions:
   - upload and fetch, asserting no allocation per chunk once warm (RFC 3 §8.4, "allocations"), in
     `unit/syncer-allocs` (`tier: pr`);
   - one dispatch, asserting a flat count of queue operations (RFC 3 §8.4, "scheduler work per
     dispatch").
5. **Public interface and internals.** Each epic tests its internal code, and the behaviour it
   enables through `Syncer` and `Flow`, under `-race`. A value is tested where it is consumed
   (`CLAUDE.md`, "Verifying a change"):
   - a health cause, at `Flow.Health`;
   - a throttle limit and a count in flight, at RFC 4's in-memory store's own record of calls in
     flight and their peak (RFC 3 §1.4, §8.4), so a store call that outlives its worker, such as
     attempt 1's put still running when a slow-tail retry dispatches attempt 2, is counted; the
     real-backend suite, whose S3 store exports no such record, asserts them at `Stats`' busy
     workers;
   - every other counter, at `Stats`.
6. **Known failures shrink.** No suite this plan's own tests run in keeps a `known.yaml` (§1.2), so
   this rule binds no epic.
7. **v2 ignores v1.** No epic imports, copies from or depends on the behaviour of `pkg/block/syncer`,
   `pkg/block/remote` or `pkg/block/blockcodec`.
   - Epic 1's import test checks each syncer package on its own, under amended RFC 0 §1.2, and
     follows imports transitively. It allows:
     - `pkg/syncer`, the contract: `pkg/remote`'s contract;
     - `pkg/syncer/pool`, the implementation: `pkg/syncer`, `pkg/syncer/pool/internal/sched` and
       `pkg/remote`'s contract;
     - `pkg/syncer/pool/internal/sched`: nothing more;
     - `pkg/syncer/syncertest`: `pkg/syncer`, `pkg/remote`'s contract and `internal/prof`; it
       imports no codec, no store and no `pkg/sim`, since its caller opens both and moves time (D2).

     Every package also has the standard library, and a package missing from the list fails the
     test. It names no exception, and checks production code only: tests import what they need,
     RFC 4's codec and in-memory store and RFC 5's transforms among them (amended RFC 0 §1.2).
   - The import test is also RFC 3 §7.2's "§1.3 RFC 4's errors, as they are" row.
8. **Real dependencies for properties of those dependencies** (`CLAUDE.md`, "Writing tests"):
   - RFC 3 §7.1's "§2.6 no inference" row, and §8.1's real-backend runs, need `codec.Store` over
     the S3 store against LocalStack over HTTPS (`LOCALSTACK_HTTPS_ENDPOINT`, RFC 4 plan epic 3). RFC 8 offload plan epic
     21 runs them.
   - B5 needs a real store and credentials (epic 9, a `manual` suite).

   Nothing needs a real disk for durability, since the syncer persists nothing (RFC 3 §2.7).
9. **Code comment conventions** (`CLAUDE.md`, "Code comments"). Each `decision:` note in RFC 3 goes
   at the code site that implements it: §2.4's on slow-tail retries and re-gets, §2.8's on the
   15-minute backoff cap, §2.10's on the fixed values. §4.3's `ponytail:` markers, and RFC 3 §2.8's
   on the probe cost, go at their own sites.
10. **A test must be able to fail** (`CLAUDE.md`, "Writing tests"). Many RFC 3 §7 rows name the wrong
    design they catch ("A design that…"). Each such test is verified by building that wrong design
    and watching the test fail on its assertion.
11. **A symbol is exported only if the RFC's interface uses it.** The exported surface is RFC 3
    §1.3's in the root contract, plus `pool`'s constructor and its configuration (D7) and
    `syncertest`'s Group A suite (D2).
12. **Each subtask creates only what it declares.** No empty package, and no stub without a caller.
    A package, an option or a test helper lands with its first consumer.

## 2. Epics at a glance

| # | Epic | Content | Subtasks | Man-days | Track | Blocks |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | **Interfaces** ⛔ | RFC 3 §1.3's surface for v1.1 in `pkg/remote`'s types, `Stats`, the configuration, `Clock`, the transitive import test | 4 | 5 | team | **everything** |
| 2 | **Test foundations** ⛔ | per-call faults on RFC 4's fault wrapper, the Group A suite's frame | 3 | 8.5 | team | **all testing** in 3 to 7 and 9 |
| 3 | **Registration, flows and the fair scheduler** ⛔ | registry, flows, lifecycle, two pools, classes, two-level DRR, caps, queues, the waiter bound, the reference model; a minimal single-attempt `Upload`, `Fetch` and `Prefetch` | 11 | 35 | A | 4, 5, 6 |
| 4 | **Termination, retries and the uploader** ⛔ | both halves' attempt loop, the wire-byte meter, the retry budget, throttling, the floor, the first-byte bound, slow tail, unknown outcomes; `Upload` complete | 7 | 23 | B | 5, 6, 7 |
| 5 | **Store health** | the step function and its one backoff, probe loops, the failure window, causes, refusal, the two log lines, the `health.Source` | 5 | 13 | C | 7, RFC 8 offload plan epic 21 |
| 6 | **The fetcher** | fetch resume, the verification re-get, single flight, join, re-home, detach | 9 | 30 | A | 7 |
| 7 | **Memory bound, `Stats` and the fault sweep** | the per-worker bound, the fit to the transfers pool, the lock-free snapshot, the held-pool heap check, the systematic sweep and the store changes, `unit/syncer-allocs` | 4 | 11.5 | B | 9 |
| 8 | **Integration: the syncer's own** | the two settings; the collector in `internal/node/content` | 2 | 5 | C | RFC 8 offload plan epic 21 |
| 9 | **E2E green** | B1 to B5 in `syncer-bench`, RFC 3 §8.5's targets recorded | 4 | 10 | team | — |
| | **Total** | | **49** | **141** | | |

**Plan estimate: 49 subtasks, 141 man-days.**

RFC 3 is about 2,220 lines, which gives N = 6. Its cohesive areas are six:
- the scheduler and its registry;
- termination and retries, with the uploader;
- health;
- the fetcher;
- raw and small transfers, with staging;
- the bounds, with their snapshot.

The user deferred raw and small transfers, with staging, to their first caller (§6.1), so five
middle epics remain.

⛔ = blocker: other epics cannot finish until this one has delivered.

## 3. Synchronisation points, blockers and the split

### 3.1 Dependency graph

```mermaid
flowchart TD
  E1["E1 Interfaces ⛔"]:::blocker --> S1(["S1 = RFC 8 offload plan S1b syncer interface agreed"]):::sync
  S1 --> E2["E2 Test foundations ⛔"]:::blocker --> S2(["S2 test harness over RFC 4's in-memory store in CI"]):::sync
  R4(["RFC 4 plan R4-S2 in-memory store and fault wrapper"]):::sync --> E2
  C6(["RFC 4 plan epic 6 codec.Store"]):::sync -. "fetch checks" .-> E3 & E6
  subgraph A["Track A"]
    E3["E3 Registration, flows and the fair scheduler ⛔"]:::blocker --> E6["E6 The fetcher"]
  end
  subgraph B["Track B"]
    E4["E4 Termination, retries and the uploader ⛔"]:::blocker --> E7["E7 Memory bound, Stats and the fault sweep"]
  end
  subgraph C["Track C"]
    E5["E5 Store health"]
    E8["E8 Integration: the syncer's own"]
  end
  S2 --> E3 & E4 & E5
  E3 -. "minimal single-attempt path, dispatch, cap hook" .-> E4
  E3 -. "admission hook, minimal transfers" .-> E5
  E4 -. "outcomes that count toward health" .-> E5
  E4 -. "attempt loop" .-> E6
  E5 & E6 -. "both halves and health complete" .-> E7
  S1 -. "the Stats type" .-> E8
  E6 & E7 & E5 --> S3(["S3 syncer complete over the in-memory store"]):::sync
  S3 --> E9["E9 E2E green"]
  S3 -. "the syncer" .-> X5(["RFC 8 offload plan S5 offload components built"]):::sync
  X(["RFC 8 offload plan S7 node composition built"]):::sync -. "B5" .-> E9
  L(["RFC 4 plan epic 3: LocalStack with HTTPS, LOCALSTACK_HTTPS_ENDPOINT"]):::sync -. "B5" .-> E9
  classDef blocker stroke:#c0392b,stroke-width:3px
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

### 3.2 Synchronisation points

- **S1 — RFC 8 offload plan S1b, syncer interface agreed.** A joint review of epic 1's written
  signatures with the RFC 8 offload plan's and RFC 4 plan's authors: `Store` and `Upload` as D8
  settles them, and the `pkg/remote` names they use, `Meter` among them (D10). The test harness is
  not part of S1: it lands at S2. S1 unblocks epic 2, and epic 8, which needs only the `Stats` type.
- **S2 — test foundations in CI.** RFC 4's fault wrapper drives each per-call fault of RFC 3 §1.4
  in `unit`, and the Group A suite's frame skips by name a row it cannot run; its first rows and
  opener are epic 3's. S2 needs the RFC 4 plan's R4-S2, and unblocks epics 3, 4 and 5.
- **S3 — the syncer complete over the in-memory store.** Every RFC 3 §7 row that epics 1 and 3 to
  7 name is green in `unit`. S3 unblocks epic 9. It is also the syncer's share of RFC 8 offload plan
  S5, which gates that plan's S3, the end of its epic 16.
- **RFC 8 offload plan S7, node composition built.** External. It unblocks B5 in epic 9.
- **RFC 4 plan R4-S2 and epic 6.** External. R4-S2 (the in-memory store, `remotetest` and the fault
  wrapper) unblocks epic 2. Epic 6's `codec.Store` unblocks every fetch check of epics 3 and 6;
  upload checks need only R4-S2.
- **RFC 4 plan epic 3, LocalStack with HTTPS at `LOCALSTACK_HTTPS_ENDPOINT`.** External. It unblocks
  B5 against the emulator.

### 3.3 Blockers

- **E1 ⛔ → S1 → E2, E8.** E2 needs the agreed surface; E8 needs only the `Stats` type, and its
  tests supply their own `Stats` function.
- **RFC 4 plan R4-S2 → E2 ⛔ → S2 → E3, E4, E5.** Every check runs over RFC 4's in-memory store and
  its fault wrapper.
- **RFC 4 plan epic 6 → the fetch checks of E3 and E6.** A fetch needs `codec.Store`; until it
  lands, epic 3's scheduler checks run on uploads.
- **E3 ⛔ → E4.** Attempts run over E3's minimal path and scheduler, and the throttle limit is one
  of E3's caps.
- **E3 ⛔ → E5.** Refusal happens at E3's admission.
- **E3 ⛔ → E6.** Joining and re-homing move E3's queue entries.
- **E4 ⛔ → E5.** Health counts the outcomes E4 classifies.
- **E4 ⛔ → E6.** A fetch runs E4's attempt loop.
- **E4 ⛔ → E7.** The sweep needs both halves, and E4 is the uploader.
- **E5 → E7.** The sweep asserts the refusal rules.
- **E6 → E7.** The detached-buffer term is part of the memory bound.
- **E5, E6, E7 → S3 → E9.**
- **RFC 8 offload plan S7 → E9.** B5 runs in the node's content wiring.
- **RFC 4 plan epic 3 → E9.** B5 needs LocalStack at `LOCALSTACK_HTTPS_ENDPOINT`.

### 3.4 Splitting the work

- **Track A:** epic 3 from S2, the largest middle epic, then epic 6. It is busy until S3.
- **Track B:** epic 4 from S2. Its attempt rules are unexported functions that start at once; wiring
  them waits on epic 3's minimal path. Then epic 7, once epics 5 and 6 have landed.
- **Track C:** epic 8 from S1, which needs only the `Stats` type, while epic 2 is built; then epic 5
  from S2, starting with its state machine, and then helps Track A with epic 6's tests.
- **The team converges** at S1 (with the RFC 8 offload plan's authors), at S3, and on epic 9.

## 4. Implementation decisions

### 4.1 Directory layout

```text
pkg/syncer/                       RFC 3's contract: Syncer and Flow interfaces, Store, Probes,
                                  StoreID, ErrDrift, Stats                                    (E1)
  imports_test.go                 rule 7's import test                                        (E1)
  pool/                           the implementation: New, Config, Clock                      (E1)
    stats.go                      the lock-free snapshot                                      (E7)
    flow.go, pool.go              registry, flows, lifecycle, the halves' workers             (E3)
    attempt.go                    attempt loop, wire-byte meter, retry budget, throttle
                                  limit, floor, first byte, slow tail (unexported)           (E4)
    health.go                     next(state, event, now), probe loops, log lines             (E5)
    upload.go                     Upload                                                      (E3, E4)
    fetch.go                      Fetch, Prefetch, single flight, join, detach                (E3, E6)
    export_test.go                unexported functions handed to the package's own tests      (E3+)
    internal/sched/               classes, two-level DRR, caps, queues, waiter bound          (E3)
      model_test.go               the reference model, package sched_test, importing nothing  (E3)
    bench_test.go                 B1 to B4, behind syncer_bench                               (E9)
  syncertest/                     the Group A suite, over a remote store its caller opens     (E2)
internal/node/content/            the node's content wiring
  syncer_series.go                collector (E8); the health.Source of the conditions         (E5)
  syncer_section.go               upload_workers, fetch_workers                               (E8)
  syncer_bench_test.go            B5 over codec.Store on the S3 store, behind syncer_bench    (E9)
```

### 4.2 Decisions

**D1. v2 lives at `pkg/syncer`: the root is the contract, `pkg/syncer/pool` the implementation.**
- The user decided on new top-level paths for #5488's components, so no epic waits on #5484.
- Amended RFC 0 §1.2 (#5774) keeps a contract in a unit apart from its implementation. The root
  `pkg/syncer` holds RFC 3's contract: `Store`, `Probes`, `StoreID`, `ErrDrift`, `Stats` and the
  flow's value types, and `Syncer` and `Flow` as the interfaces RFC 3 §1.3 declares. The engine
  imports only the root (`StoreID`, the flow's interface); the node's content wiring, a composer,
  builds `pool.New` and injects it, and needs no import-test entry.
- **Prior art.** `pkg/openstate` and `pkg/vfs`, the same top-level layout (in this repository); the
  RFC 5 plan's root `pkg/transform`, a pure contract with its chain in subpackages.
- **Applied by** epic 1.

**D2. The syncer keeps no store: its tests use RFC 4's, and `syncertest` holds only the Group A
suite.**
- RFC 4's in-memory store (`pkg/remote/memory`) is verified by RFC 4's `remotetest`, and amended
  RFC 0 §1.2 ships it with its provider for consumers' tests. A second in-memory store with its own
  suite and fault wrapper would duplicate it and could drift from it unseen, so this plan builds
  none. The syncer's tests reach it through `codec.Store`, as production reaches a real store.
- Epic 2 extends RFC 4's fault wrapper with the per-call faults RFC 3 §1.4 lists that the RFC 4 plan
  does not build: a set latency and time per byte, a committed put whose response is lost, a put
  cut short part-way through its body, one chunk's bytes corrupted on a get, a call held until
  released, and a probe failed or passed per direction. It lands in RFC 4's package, with this plan
  as its first consumer (rule 12), and wraps a real store, so it is kind 3.
- `syncertest` exports RFC 3 §8.1's real-backend checks, the Group A checks (RFC 3 §7.1) and the
  lifecycle checks, as a suite parameterised by an opener. The opener returns a `remote.Store` and
  the syncer's `Store` over it, which the caller builds with `codec.Store`, so `syncertest` imports
  no codec and no store. This plan runs it over the in-memory store; RFC 8 offload plan epic 21 runs
  it over the S3 store against LocalStack behind a fault proxy (RFC 3 §8.1, §8.6). It drives
  `Syncer` and `Flow` only, so it needs no unexported code. Beside the opener, the caller passes the
  faults it can inject and the checksum modes it can select: RFC 4's fault wrapper here, the fault
  proxy in epic 21. A row needing a fault or mode the caller cannot give (a dropped response to a
  committed put, a byte flipped on the first get only, a past-the-end refusal) is skipped by name
  and reported, never passed. Epic 2 lands only its frame, and epics 3, 4 and 6 add their rows,
  the lifecycle rows and the in-memory opener among epic 3's.
- **Prior art.** The journal's conformance suite; Go's `testing/fstest.TestFS`.
- **Applied by** epics 2, 3, 4 and 6.

**D3. Time comes from a `Clock` the syncer declares: RFC 8 §2.1's `Now`, `Elapsed` and `After`,
the same three methods as the engine's `Clock`, declared beside its `Deps`.**
- RFC 3 §1.4 says time "advances only when every task is blocked". A test of the syncer alone
  meets that by running in a `testing/synctest` bubble, whose fake time moves only once every
  goroutine in it is durably blocked; the `Clock` passed to `pool.New` reads the bubble's time
  through a test adapter in `export_test.go` (epic 3's D12, the user's decision of 2026-11-26).
- Where the syncer runs composed with other components, they share `pkg/sim`'s `TestClock`,
  which moves only on `Advance`, since a bubble cannot share `pkg/sim`'s clock with them.
- **Prior art.** `pkg/sim.TestClock`, as the journal and the engine use it; `testing/synctest`, as
  `internal/adapter/core`'s tests use it on `feat/storage-v2`.
- **Applied by** epics 1, 2 and 3.

**D4. The collector, the conditions and the settings section live in the node's content wiring.**
- `pkg/metrics`, `pkg/health` and `pkg/settings` each hold contract and implementation together, so
  amended RFC 0 §1.2 (#5774) counts them as implementations, and only the composers import them.
  The syncer imports none: it reports `Stats` and `Flow.Health`, and takes its worker counts as
  plain values in `pool.Config`. Epic 8 adds the collector and the section, and epic 5 the
  conditions' `health.Source`, to `internal/node/content`, creating the package if RFC 8 offload
  plan epic 21 has not yet. Epic 21 consumes them: it registers each in the node and builds nothing
  of its own for them, and the alert rules are its (O7). Epic 21 therefore waits on epics 5 and 8,
  as §2's table says.
- The section is a `settings.Section` built with `settings.Of`, as `internal/identity/settings.go`
  is.
- The collector exports each queue gauge summed over flows. The per-flow queue gauges are exported
  by share under RFC 25 §2.5's worst-n rule by the node, which already ranks per-share figures
  that way (`shareGaugeSpec`, `internal/node/stats.go`): `Stats` reports them by flow id, and RFC 8
  offload plan epic 21 maps each flow to the share that opened it (epic 16 opens one per share).
- The collector reads a `Stats` function. The node's deadlined, single-flight fetch (RFC 25 §2.8)
  wraps that function when epic 21 registers it. That fetch, `snapshot` in
  `internal/node/stats.go`, serves only `func() engine.Stats` today, so epic 21 widens it.
- **Prior art.** The journal's series, which the node itself builds from the journal's `Stats`
  (`journalSeries`, `internal/node/stats.go`).
- **Applied by** epics 1 and 8.

**D5. The syncer opens no spans, and its configuration holds no tracer.**
- RFC 25 §6.1 gives the fetch span, and its links, to the engine.
- **Prior art.** None found.
- **Applied by** epic 1.

**D6. The fit to the transfers pool lands with its first caller.**
- RFC 24 §7.2's two rules, the reduction and the refusal, land once the node passes the syncer the
  pool's size (RFC 3 §1.3, §2.10), by §6.1's row "RFC 24's transfers size"; the user's decision of
  2026-11-26. `pkg/resources` has no `Split` yet, so no caller passes it, and epic 1's frozen
  `Config` has no field for it.
- Until then the counts are neither reduced nor refused, and a `decision:` marker at `New` says
  so. Once the fit lands, it counts the staging budget only once that lands too (§6.1's first
  row).
- **Prior art.** None found.
- **Applied by** epic 7, which carries the marker.

**D7. The constructor takes the per-worker memory inputs as numbers.**
- RFC 3 §2.2's figure needs values only RFC 2, 4 and 5 know. RFC 8 offload plan epic 21 passes
  them.
- The syncer derives from them the bound and the largest encoded block, which is the quantum's
  size (RFC 3 §2.9).
- The bound is fixed at start: RFC 8 offload plan epic 21 computes it once, from the largest `Max`
  of the namespaces served at start (at least the default 1 MiB) and `MaxDecodeLen(Max)` over every
  registered transform, and both halves use it (amended RFC 3 §2.2). A chain changed on its next
  write or a chain pin held on an older chain cannot exceed it, so nothing updates it. Every namespace
  opened after start with a larger `Max` waits for the next start under a health condition naming
  it and both figures; epic 21 owns that check, and an RFC 27 re-home inherits the wait (§6.1). Sizing at the ceiling `Max`, 16 MiB, would make each worker about 32 MiB, not about 2.
- **Prior art.** None found.
- **Applied by** epic 1.

**D8. `Upload` takes the put as a closure, and `Store` is a get and a probe.**
- The user decided it:

  ```go
  type Store interface {
      Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error]
      Health(ctx context.Context, d remote.Direction) error
  }
  // on the Flow interface
  Upload(ctx context.Context, name remote.Name, size int64, attempt func(ctx context.Context, m remote.Meter) error) error
  ```

  RFC 4's `codec.Store.NewPut(name, nonce, pin, src)` builds `attempt`. The closure holds the put's measured
  lengths and checksum across calls, drops them after `ErrCorrupt` unless they have already stored
  the block, and hands the ranges and census to the caller once a call succeeds (RFC 4 §4.3). `Small` already had this shape.
- The syncer then holds no put state at all: the former `Measure`, its lock, `Stored`, `Descriptor`
  and the mirrored value types and errors are gone from RFC 3 §1.3. Raw transfers become closures
  over RFC 4's calls too; `FetchRaw` keeps its resume and staging, driven by a `get(off)` closure.
- `Upload` returns only once every call of `attempt` it made has returned, so two tries that
  overlap after a slow-tail cancel end before the journal reference is released. The overlap
  inside the closure is the codec's to make safe (RFC 4 plan epic 6).
- RFC 8 offload plan epic 15 holds RFC 5's chain pin from Mint to Commit or Abandon, so every call
  of one `attempt` encodes under one chain, which keeps a carried measurement valid.
- Not chosen: the former `Measure`, a value the syncer allocated per `Upload` and passed to a
  `Store.Put` (this plan's D8 until the ponytail review), which made the syncer carry the codec's
  state and lock without reading it; the store caching the measurement by name, which leaks one
  entry per failed upload.
- **Prior art.** `Small`'s own closure in RFC 3 §1.3; from memory, the AWS SDKs compute a body's
  checksum once per request and reuse it across their retries.
- **Applied by** epics 1 and 4.

**D9. The syncer uses RFC 4's error set as it is.**
- It recognises each error with `errors.Is` and `errors.As` on `pkg/remote`'s values, and reads a
  denial's cause from `remote.DeniedError`. A past-the-end refusal is `remote.ErrMalformed`, which
  wraps `ErrCorrupt` and which the RFC 4 plan adds (epic 1 there; the codec returns it, epic 6
  there). RFC 3 §2.4 re-gets a chunk that failed verification once, and reports `ErrMalformed` at
  once; epic 6's fetch reads it.
- The transforms' `ErrMaterialUnavailable` and `ErrMaterialDestroyed` get no name in the syncer.
  It fails the call, retries nothing, counts nothing toward health, and returns the error as it is,
  as for a local error; the engine, which imports the transforms' contract, tells the two apart.
  That is the smaller option, and correct: the syncer's outcome is the same for both.
- **Prior art.** `ErrThrottled` already wraps `ErrTransient` in RFC 4's set.
- **Applied by** epics 1, 4 and 6.

**D10. A transfer reports its wire bytes to a `remote.Meter`.**
- RFC 3 §2.4's floor, stall and trickle rules, first-byte bound and worker-time estimate, and §2.12's
  `syncer_bytes_total`, measure encoded bytes, which only the codec sees. So the syncer passes a
  `remote.Meter` into every call of `attempt` and every `Store.Get`: `Moved(n)` per count of the
  encoded block's bytes sent or read, header and index included when the transfer carries them,
  and `Sent()` once a put's last byte has gone, from which the first-byte
  bound runs again to the acknowledgement (RFC 4 §4.3 counts a second put after `Sent()`). `FetchRaw` reads the body itself and needs none.
- `Meter` is a value type of `pkg/remote`'s contract (two func fields, no behaviour), so the codec
  needs no edge to the syncer.
- A put's `src` runs inside `attempt`, so its time now counts toward the bounds; RFC 3 §2.4 says so,
  and `src` must already read only local bytes.
- **Prior art.** None found.
- **Applied by** epics 1, 4 and 6.

### 4.3 Knowingly simple implementations

- **The slow-tail percentile** (epic 4). `ponytail:` three rings per store and direction, the
  first-byte samples, the dispatches and the grants of the last 60 s, the first two at most 300
  times the half's pool (38,400 at 128 workers): 60 s at RFC 3's ~200 ms per 4 MiB transfer with
  every worker busy, so a full pool's rate stays inside 60 s. Past that the window is shorter than
  60 s. The 90th percentile is recomputed by sorting a copy at most once a second, O(n log n) each
  time, and the dispatches and grants are counted by binary search. Upgrade to per-second buckets
  over 60 s when a CPU profile of the nightly engine soak shows the sort, or a store's rate fills
  a ring in under 60 s.
- **Probes run whatever the traffic** (epic 5). `ponytail:` about one probe every 5 s per
  `ProbeKey` per direction, some half a million requests a month for each, and a put probe writes
  an object each time (RFC 3 §2.8). Skip a direction's probe while its transfers succeed if a
  service's request bill or rate limit shows the probes (§6.1).
- **The scheduler's debt wheels cap a park at 63 rounds** (epic 3, D3). `ponytail:` when every flow
  of a class is in debt past the cap, one `Next` re-parks each flow it reaches; upgrade to a
  hierarchical wheel when a profile of `Next` shows those re-parks, with debts over 63 rounds (§6.1).

## 5. The epics in detail

### Epic 1 — Interfaces ⛔

**Epic 1 estimate: 4 subtasks, 5 man-days.**

Epic 1 delivers the surface of `pkg/syncer` and `pkg/syncer/pool` for v1.1 (D1), with stub bodies, agreed at S1.

**Owns:** RFC 3 §1.3's declarations for v1.1; §1.1's absences on the surface; §1.4's dependency
set.

**Done when:**
- the packages build with every v1.1 symbol of RFC 3 §1.3, and a field for each RFC 3 §2.12 series;
- RFC 3 §7.2's "§1.3 RFC 4's errors, as they are" row passes: its import half as the transitive
  import test, its table half once epic 4 classifies;
- the S1 review has agreed the signatures.

**Expected content:**
- `Store` (D8) and `ErrDrift`, in `pkg/remote`'s types, with O6's names; no value type or error
  of RFC 4's declared again (D9).
- `Syncer`'s constructor and configuration (D7, D6, D3), and the registry and flow calls. A
  registration with `PutProbe` or `GetProbe` false is refused, behind a `decision:` marker naming
  its first caller, so no direction can go unprobed before S25's expiry lands.
- `Flow` and its methods.
- `Stats`.
- The import test, transitive (rule 7).

### Epic 2 — Test foundations ⛔

**Epic 2 estimate: 3 subtasks, 8.5 man-days.**

Epic 2 delivers the harness every check shares (§1.4) over RFC 4's in-memory store; it builds no
store of its own (D2). It starts at S1 and RFC 4 plan R4-S2.

**Owns:** RFC 3 §1.4; RFC 3 §7.3.

**Done when:**
- RFC 4's fault wrapper drives each per-call fault in RFC 3 §1.4's list, each in a test of its own,
  at `remote.Store`; a get's fault reaches `codec.Store` in epic 6's "§4.1 verification" row;
- RFC 3 §1.4's load record (calls in flight and their peak, call order, puts per name, bytes held)
  is read from RFC 4's in-memory store, where the RFC 4 plan builds it and `remotetest` covers it;
- the Group A suite's frame skips by name a row whose fault the caller cannot give; its lifecycle
  rows and in-memory opener are epic 3's, and run once the RFC 4 plan's epic 6 lands `codec.Store`.

**Expected content:**
- The per-call faults on RFC 4's fault wrapper (D2), in RFC 4's package.
- The Group A suite's frame in `syncertest`, over an opener (D2).

### Epic 3 — Registration, flows and the fair scheduler ⛔

**Epic 3 estimate: 11 subtasks, 35 man-days.**

Epic 3 delivers the registry, flows, lifecycle and the two pools. It also delivers the scheduler
that hands out workers, checked over a minimal single-attempt `Upload`, `Fetch` and `Prefetch`,
which epics 4 and 6 complete.

**Owns:** RFC 3 §1.2; §1.3's registration, flows, `Flow.Close`, `Close` and `Unregister`; §2.1;
§2.3; §2.9; §2.10; §8.1's "Scheduler model".

**Done when:**
- RFC 3 §7.2's rows "§2.1 one limiter", "§2.3 backpressure", "§2.9 no starvation", "§2.9 fair by
  worker-time", "§2.9 waiter share", "§2.9 bounded queue", "§2.9 store level", "§2.9 lone flow",
  "§2.9 classes", "§2.9 eviction", "§2.9 waiter bound" and "§1.3 lifecycle" pass;
- "§1.3 unregister" passes for its flows, health state and counters (its probe half is epic 5's);
- RFC 3 S1, S3, S13, S17 (all but the throttle limit), S18, S20 and S22 hold in the model comparison
  after every dispatch;
- RFC 3 §8.4's "scheduler work per dispatch", "peak in flight", "fairness", "waiters" and "waiters
  displaced" counts pass;
- RFC 3 §8.2's "Scale of the scheduler" cases are reached, along with these "Timing of a call"
  cases: `ctx` cancelled while queued, and `Flow.Close` with transfers queued and running.

**Expected content:**
- The registry and flows, `Close`, and `Unregister`.
- The lifecycle rows of the Group A suite (D2).
- The two pools; the minimal single-attempt path for each half.
- Queues per flow and class, class order, and two-level deficit round robin in worker-time (RFC 3
  §2.9).
- The caps and the fair-share rule, with a hook for epic 4's throttle limit.
- The waiter bound, displacement and eviction.
- RFC 3 §2.10's fixed values, in one table that the other epics cite, without the small-call bound
  and the small-body cap, which land with `Small` (§6.1).
- The reference model, its property test, and its fuzz target in `fuzz`.
- The counters for RFC 3 §2.12's pool series.

### Epic 4 — Termination, retries and the uploader ⛔

**Epic 4 estimate: 7 subtasks, 23 man-days.**

Epic 4 delivers the rules that end every transfer of either half in bounded time with a report, and
completes `Upload`.

**Owns:** RFC 3 §1.3's `Upload`, and the "The syncer" column of its error table; §2.4; §2.5; §2.6;
§3.

**Done when:**
- RFC 3 §7.1's rows "§2.5 unknown is failure", "§3.4 partial put", "§3.3, §3.5 stability" and
  "§3.4 measuring pass" pass over `codec.Store` on the in-memory store, and join the Group A suite;
- RFC 3 §7.2's rows "§2.4 termination", "§2.4 throttling lowers concurrency", "§2.4 budget per
  store and direction", "§2.4 slow tail is not charged", "§2.4 trickle fails", "§2.4 throughput
  floor", "§2.4 throttling", "§2.4 retry budget", "§2.4 first byte, per direction", "§2.4 wire
  bytes" (its put half) and "§2.4 lone slow tail" pass, and "§1.3 RFC 4's errors, as they are"
  passes for its table;
- RFC 3 S4, S5, S6, S8 (`src`'s side, §3.5's hash recheck), S9, S17's throttle-limit clause, S19's
  error-set half, S21 and S23 hold;
- RFC 3 §8.4's "retries" count passes;
- RFC 3 §8.2's "Retries" cases are reached, all but the detached-buffer one;
- RFC 3 §8.2's upload cases of "Shape of a transfer" are reached.

**Expected content:**
- `Upload` on epic 3's path (RFC 3 §1.3, §3), calling `attempt` per try and returning only once
  every call has returned (D8).
- The attempt loop for both halves (RFC 3 §2.4, §2.5, §2.6), classifying RFC 4's errors (D9).
- The wire-byte meter passed into each try and each get (D10).
- The retry budget, with RFC 3 §2.4's `decision:` at its site.
- The throttle limit, through epic 3's cap hook.
- The floor, the stall and trickle rules, the first-byte bound, and the slow-tail retry (§4.3).
- The classification handed to epic 5.
- The counters for RFC 3 §2.12's transfer series.

### Epic 5 — Store health

**Epic 5 estimate: 5 subtasks, 13 man-days.**

Epic 5 delivers each store's put health and get health, under one re-admission backoff. An
unhealthy direction refuses work at admission.

**Owns:** RFC 3 §2.8 for v1.1, including its logging table (drift lands with its first caller);
§1.3's `Flow.Healthy` and `Flow.Health`; RFC 25 §3.9's `store_put_unhealthy` and
`store_get_unhealthy` conditions. Their alert rules (RFC 25 §7) are RFC 8 offload plan epic 21's.

**Done when:**
- RFC 3 §7.2's rows "§2.8 refusal contained", "§2.8 recovery", "§2.8 one spurious failure", "§2.8
  shared probe", "§2.8 logging", "§2.8 re-admission backoff", "§2.8 failure window", "§2.8 per
  direction" and "§1.3 destroyed material" pass, on the virtual clock;
- "§1.3 unregister"'s probe half passes: an unregistered store's probes stop;
- "§2.8 cause per direction" passes for its four causes that are not drift;
- RFC 3 S14, S15, S16, S19's health half, S26, S27 and S28 hold;
- RFC 3 §8.2's "Probes" cases are reached, along with "a store that turns unhealthy while transfers
  to it are running";
- RFC 3 §8.5's two health latencies hold on the test clock: a failed store refused within one probe
  interval plus the probe's bound when probes fail at once, and plus five bounds when they hang
  (five, seven on a shared key whose first failure was held, or nine behind an own probe, when the
  backend ignores cancellation), a
  recovered one accepting work within one probe interval once its backoff has run;
- the two conditions carry RFC 25 §3.9's cause for each direction, read from `Flow.Health`.
  `health.Condition` has no severity field (the `ponytail:` on `Evaluator`,
  `pkg/health/evaluator.go`), so §3.9's severity per cause waits on §6.1's row.

**Expected content**, as five subtasks:
1. **The step function and its one backoff** (3 man-days). A pure `next(state, event, now)` in
   `pkg/syncer/pool` (rule 1): per-direction state and cause; two consecutive probe results; the count
   *n* and the backoff, probe interval × 2^(*n*−1) up to 15 minutes, *n* rising on a re-trip within
   60 s of re-admission or on `ErrDenied` and returning to one on a successful transfer; the 30 s
   failure window. Table tests state every transition, with RFC 3 §2.8's `decision:` at its site.
2. **The probe loops** (3 man-days). One loop per `ProbeKey` and direction on the virtual clock,
   probing whatever the traffic with the probe-cost `ponytail:` at its site (§4.3); an immediate
   re-probe after a failure and after a first success while unhealthy; `Store.Health` passed
   straight through; a direction registered without a probe never probed and re-admitted once its
   backoff runs out.
3. **Transfer outcomes and refusal** (3 man-days). Epic 4's classified outcomes feed the window and
   the `ErrDenied` re-trip; the refusal at epic 3's admission; `Flow.Health` and `Flow.Healthy`.
4. **What health makes observable** (1.5 man-days). RFC 3 §2.8's two log lines, §2.12's health
   series, and the `health.Source` for the two conditions in `internal/node/content` (D4).
5. **The §7.2 rows** (2.5 man-days). The rows above, each on the virtual clock.

### Epic 6 — The fetcher

**Epic 6 estimate: 9 subtasks, 30 man-days.**

Epic 6 completes `Fetch` and `Prefetch`, and joins concurrent demand for a chunk into one fetch.

**Owns:** RFC 3 §1.3's `Fetch`, `Prefetch` and their stream rules; §4.

**Done when:**
- RFC 3 §7.1's rows "§4.1 verification", "§2.4 verification re-get" and "§4.2 yield at once" pass;
- RFC 3 §7.2's rows "§2.2 detached-buffer cap", "§4.3 single flight", "§4.4 priority", "§4.4
  abandonable", "§4.3 joining", "§1.3 stream rules", "§1.3 partial prefetch", "§2.4 fetch resume"
  and "§4.3 re-home and close" pass, and "§2.4 wire bytes" passes for its get half;
- RFC 3 S10, S11 and S12 hold;
- RFC 3 §8.4's "single flight" count passes;
- RFC 3 §8.2's fetch cases of "Shape of a transfer" and "Timing of a call" are reached, as is the
  detached-buffer case of "Retries".

**Expected content:**
- The stream rules (RFC 3 §1.3).
- The fetch resume and the re-get, citing epic 4's RFC 3 §2.4; `remote.ErrMalformed` reported at
  once (D9); the meter passed into each `Store.Get` (D10).
- Single flight, joining and re-homing (RFC 3 §4.3, §4.4).
- Detaching, and the detached-buffer term, citing epic 7's RFC 3 §2.2.
- The counters for RFC 3 §2.12's fetch series, citing epic 7.

### Epic 7 — Memory bound, `Stats` and the fault sweep

**Epic 7 estimate: 4 subtasks, 11.5 man-days.**

Epic 7 delivers the checks that span both halves.

**Owns:** RFC 3 §2.2; §2.7; §2.12; §8.3's systematic sweep. RFC 24 §7.2's fit to the transfers
pool (D6) is deferred to its first caller, the node passing the pool's size (RFC 3 §1.3; the
user's decision of 2026-11-26), by §6.1's row "RFC 24's transfers size".

**Done when:**
- the syncer's part of RFC 3 §7.2's "§2.2 memory bound" row passes, with both halves' bound taken
  from D7's fixed `MaxDecodeLen(Max)` input (the codec's part is RFC 4's, §6.1);
- RFC 3 S2 and S7 hold;
- RFC 3 §8.4's "allocations" count passes in `unit/syncer-allocs`;
- RFC 3 §8.3's sweep runs over RFC 4's fault wrapper, with §8.3's table of store changes;
- RFC 3 §2.12's two snapshot rules pass;
- the counts are neither reduced nor refused until the node passes the transfers pool's size, and
  a `decision:` marker at `New` says so (D6's fit deferred).

**Expected content:**
- The per-worker figure (D6's fit deferred).
- The lock-free snapshot behind `Stats`.
- The held-pool heap check.
- The sweep and the store-change rows.
- The `unit/syncer-allocs` option (`tier: pr`) in `test/suites.yaml`.

### Epic 8 — Integration: the syncer's own

**Epic 8 estimate: 2 subtasks, 5 man-days.**

Epic 8 delivers the syncer's settings section and its collector, in the node's content wiring
(`internal/node/content`, D4). RFC 8 offload plan epic 21 registers both in the node. The health
conditions beside them are epic 5's.

**Owns:** RFC 3 §2.10's two settings (the documentation of the memory each implies is deferred to
RFC 8 offload plan epic 21, §6's row "Epic 8's guide work"); RFC 13
Appendix B's `upload_workers` and `fetch_workers` row; RFC 25 §2.1's collector for RFC 3 §2.12.

**Done when:**
- the settings section declares its row as RFC 13 Appendix B states it, so the RFC 13 plan's D3
  check (`internal/node/appendixb_test.go`) passes once epic 21 adds the section to the node's
  table (`newTable`, `internal/node/settings.go`);
- deferred (user decision 2026-12-10; §6's row "Epic 8's guide work", owner RFC 8 offload plan
  epic 21): `docs/guide/configuration.md`'s section on the two pools, the memory each setting
  implies per worker, `Max + MaxDecodeLen(Max) + header cap` in both directions, at the default
  `Max` and at the ceiling `Max` (RFC 3 §2.10's MUST), and the test reading the guide's text;
- the collector, over a `Stats` function the test supplies, emits every RFC 3 §2.12 series as RFC
  25 §2.1 requires, each queue gauge summed over flows; the per-flow queue gauges are the node's,
  by share (D4).

**Expected content:**
- The settings section, passing the two counts into `pool.Config` (D4).
- The collector (D4).
- Deferred with the guide work (§6's row "Epic 8's guide work", owner RFC 8 offload plan epic 21):
  a `docs/guide/faq.md` line: don't change versioning, object lock or lifecycle rules on a live
  bucket, since v1.1 sees such a change only at the store's next open; until then a lifecycle rule
  can expire referenced blocks, and versioning can keep versions of deleted data that nothing
  deletes (§6.1's drift row).
- No error mapping: RFC 3 §1.3's table reads RFC 4's errors as they are (D9), and epics 4 and 5
  build it.

### Epic 9 — E2E green

**Epic 9 estimate: 4 subtasks, 10 man-days.**

Epic 9 delivers the benchmarks and records them.

**Owns:** RFC 3 §7.4; §8.1's "Benchmark" kind; §8.5; §8.6, the suites paragraph as amended here;
RFC 3 §9's first open question.

**Done when:**
- B1 to B3 run in `syncer-bench` on `codec.Store` over the in-memory store with a simulated link, and meet RFC 3
  §8.5;
- B4's count is the one epic 6 checks;
- B5 runs over `codec.Store` on the S3 store against LocalStack at `LOCALSTACK_HTTPS_ENDPOINT`, after RFC 8 offload plan S7 and RFC 4 plan
  epic 3, and against a real service where credentials are;
- B1 and B3 record each half's peak heap against RFC 3 §8.5's bound of the pool times §2.2's
  per-transfer figure, plus 10%; §8.5's two health latencies are epic 5's checks;
- results are recorded with RFC 3 §8.6's fields.

**Expected content:**
- B1 to B4, with `b.ReportAllocs()`.
- B5, in the external tests of `internal/node/content`, the node's content wiring, behind
  `syncer_bench` (§4.1), which
  `syncer-bench` runs with B1 to B4.
- `syncer-bench` (`manual`, no `known.yaml`) and the `syncer` group registered in
  `test/suites.yaml`, its tag in `lint-go`'s list, and `dt docs` run.
- Each fixed value RFC 3 §9 calls a proposal, either confirmed or with a pull request to RFC 3
  proposing a new one.

## 6. Risks and open points

**Open points.**

- **O1. The past-the-end error kind. Settled as D9**: RFC 4's `ErrMalformed`, which the RFC 4 plan
  adds.
- **O2. The least certain estimates.**
  - Epic 3: the scheduler's rules interact.
  - Epic 6: join, re-home and detach under `-race`.
  - Epic 5: the failure window and the backoff count interact with epic 4's budget.
- **O3. Code paths cite a different branch.** The code lands on `feat/storage-v2` and the plan on
  `develop`, so epic documents cite code paths on `feat/storage-v2`.
- **O4. RFC 24 was not named in Step 0.** It was not in Step 0 #4's list. It is treated as
  constraints only, because RFC 3 §2.1 and §2.10 cite it.
- **O5. B5 needs credentials.** B5 against a real service runs in a `manual` suite, where
  credentials are.
- **O6. Names RFC 3 §1.3 leaves undefined.** It uses `ProbeKey`, `StoreID` and `Stats` without
  defining them, and gives `Flow` no id, although RFC 3 §2.12 reports flows by id. Epic 1 settles
  each one: the names as RFC 3 §1.3 uses them, and an `ID` on `Flow`. Block names, chunks, ranges
  and directions are `pkg/remote`'s (D8).
- **O7. The repository has no alert rules.** None exist on `feat/storage-v2`, and no plan chooses
  their form: the RFC 1 plan's §6 row and the RFC 23 plan's §6.1 row hold theirs for an RFC 25 plan
  that is not written. RFC 8 offload plan epic 21 owns every component's alert rules, the syncer's
  `store_put_unhealthy` and `store_get_unhealthy` among them; epic 8 builds none. Epic 21 settles
  their form with its first rule (that plan's §6, point 6).
- **O8. The syncer's tests import RFC 4's codec (settled).** The fetch checks need `codec.Store`,
  which imports RFC 5's transforms, since a verified get is what they test. Amended RFC 0 §1.2
  (#5774) binds production code only, so the tests import it with no entry in rule 7.
- **O9. Epic 2 and the fetch checks wait on the RFC 4 plan.** With no store of its own, epic 2
  starts at RFC 4 plan R4-S2, and every fetch check at RFC 4 plan epic 6 (`codec.Store`, 15
  man-days on track A there). Epic 3's scheduler checks run on uploads until then.

### 6.1 Deferral ledger

What this plan knowingly does not build. Each row names the section that defers it.

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| `FetchRaw`, `UploadRaw`, `FetchVersion`; the staging budget and its spill; RFC 3 §7.2's "§1.3 raw transfer" and "§2.2 copy staging" rows, and S24; how a caller reaches the staging budget, this plan's former Q2 (header) | no caller in v1.1; amended RFC 3 §1.3 | RFC 26 plan; RFC 9 plan for relocation; RFC 27 plan for re-home | that RFC's plan starts, or its first caller lands |
| `Small`, its two fixed values in RFC 3 §2.10 (the small-call bound and the small-body cap) and RFC 3 §7.2's "§1.3 small-body cap" row (header, epic 3) | no caller in v1.1 | RFC 26 plan; RFC 9 plan for `Recheck` | as above |
| `SetDrift`, `ErrDrift`, RFC 3 §7.2's "§2.8 drift condition" row and the drift case of "§2.8 cause per direction"; until then a bucket setting changed after the store opened is seen only at its next open (RFC 4 §4.11), and a put into the drifted store may be expired or kept as a version nothing deletes (RFC 3 §2.8); the FAQ line saying so is deferred with epic 8's guide work to RFC 8 offload plan epic 21 (§6's row "Epic 8's guide work") (epic 5) | its one caller is GC's `Recheck` | RFC 9 plan | RFC 9's plan starts |
| A registration with `PutProbe` or `GetProbe` false, and RFC 3 §7.2's "§2.8 no put probe" row, S25 (epics 1, 5) | its caller is an immutable backup location | RFC 26 plan | RFC 26's plan starts |
| The pool sizing tool (RFC 3 §2.11) | no operator needs it in v1.1; the defaults of RFC 3 §2.10 hold, not reduced to the transfers pool while D6's row stands | unowned | an operator needs pool sizes past the defaults, or epic 9's T9.5 starts, since its reference-box run replaces no target without the tool's put and get curve (the RFC index, "The reference box"; epic 9's R24) |
| Building a `codec.Store` per store and registering it, computing D7's fixed bound and not opening a namespace opened after start with a larger `Max` until restart, and the health condition naming it and both figures meanwhile, `ProbeKey`, spreading connections across addresses, the CPU token, the root's syncer, registering epic 8's series and settings and epic 5's conditions, the per-flow queue gauges by share (D4), and RFC 3 §8.1's real-backend checks run over `codec.Store` on the S3 store behind a fault proxy (§1.1, D2), all in `internal/node/content`, the node's content wiring | composition | RFC 8 offload plan, epic 21 | RFC 8 offload plan epic 21 lands |
| Re-homing a share into a namespace with a larger `Max` than the process started with (RFC 27 §2.7): RFC 3 §2.2 does not open such a namespace until the next start, so the re-home waits for a restart, under the health condition RFC 8 offload plan epic 21 raises | the pools are sized once, at start (RFC 3 §2.2) | RFC 27 plan | RFC 27's plan starts |
| `codec.Store` with `NewPut` (its `attempt` dropping its chunk buffers once its `ctx` ends, RFC 3 §1.3), `remote.Chunk`, `ChunkRange`, `Meter` and `ErrMalformed`, and the in-memory store's load record (D8, D9, D10, D2) | RFC 4's contract and codec | RFC 4 plan, epics 1, 2 and 6 | the RFC 4 plan's follow-up amendment lands |
| The soak (RFC 3 §8.1): hours, nightly, against LocalStack with outages on a cycle | one soak for the composed node; `engine-soak` is a 20-minute `tier: pr` cell with no emulator | RFC 8 offload plan, epic 22 (a nightly cell or option of `engine-soak`) | RFC 8 offload plan epic 22 lands |
| The codec's part of RFC 3 §7.2's "§2.2 memory bound" row (epic 7) | the codec is RFC 4's | RFC 4 plan, epic 6 (the block codec) | RFC 4 plan epic 6 lands |
| RFC 25 §3.9's severity per cause on `store_put_unhealthy` and `store_get_unhealthy` (epic 5) | `health.Condition` carries no severity; the `ponytail:` on `pkg/health`'s `Evaluator` names RFC 25's plan as its upgrade | unowned | a plan takes RFC 25's registry, or `pkg/health` gains severity |
| RFC 0 §1.4's single-node checks (§1.4): the composition root building and stopping the syncer in order | they run on the composed node | RFC 8 offload plan, epic 21 | RFC 8 offload plan epic 21 lands |
| RFC 24's transfers size passed to the syncer (D6) | `pkg/resources` has no `Split` | unowned | a plan takes RFC 24 §7, or the root sizes its pools |
| RFC 25 §2.4's cap on entity label values: at most 64 `store` values per syncer metric, the rest summed into `_other`, and `metrics_label_capped` raised (epic 8) | one rule for every collector the node exports, which none builds yet; v1.1 registers far fewer than 64 stores | unowned | a plan takes RFC 25's registry, or a node registers more than 64 stores |
| Counting the node's series at RFC 25 §12's reference workload against §2.5's 50,000; the syncer's collector checks only its own metrics against 10,000 each (epic 8) | a count over the whole node, every component's collector registered | unowned | a plan takes RFC 25 §12, or RFC 8 offload plan epic 21 registers every collector |
| Hedged cold reads (RFC 3 §9, "Deferred") | not measured | unowned | a cold-read latency measurement asks for it |
| A bandwidth cap per direction (RFC 3 §9, "Deferred") | not measured | unowned | a measurement shows the pool cannot bound the link |
| Limiting a demand's eviction past its own full queue to flows under their waiter share, so one flow cannot fill the fetch half's waiter bound and starve other flows' background fetches (epic 3's D8) | narrows RFC 3 §4.4; the user kept §4.4 as written for v1.1 (2026-11-26) | unowned | benchmarks show other flows' background fetches starved: `waiters_full` refusals while one flow's `syncer_waiters` holds most of the bound |
| A hierarchical debt wheel in the syncer's scheduler, so one `Next` never re-parks flows whose debt passes the 63-round cap (epic 3's D3 `ponytail:`) | such debts come only from a slot held minutes past its charge, and then every flow of the class is in debt | unowned | a profile of `Next` with debts over 63 rounds shows the re-parks |
| Weighted flows (RFC 3 §2.9) | no operator needs it | unowned | an operator names a workload that needs one flow weighted |
| A fixed value of RFC 3 §2.10 becoming a setting | RFC 3 §2.10 forbids it until measured | unowned | epic 9's measurement shows a value wrong for a named workload |
| Measuring the throttle limit's halving and the trickle rule's quarter of RFC 3 §2.10, whose values neither a §7.4 benchmark nor the fault and scripted runs of epics 4, 5 and 7 measure (RFC 3 §7.2's "trickle fails" row exercises the quarter rule on a trickle far below it, not where the quarter should sit) (RFC 3 §9, open question 1; epic 9's D7) | B1 to B5 run against stores that neither throttle nor trickle under load | unowned | a benchmark against a store that throttles or trickles under load, or a fault run showing one of those values wrong |
| Running epic 9's B5 against a real service on a schedule rather than by hand (epic 9, §1.2) | CI holds no service credentials | unowned | the RFC 4 plan's §6.1 row on the nightly service row fires: per-service credentials exist as CI secrets |
| Running epic 9's benchmarks in RFC 29 §4.10's after-merge step (epic 9's D5) | a run there means something only beside a baseline, which epic 9's T9.5 records | unowned | T9.5's reference-box baseline is recorded |
| §4.3's slow-tail `ponytail:` upgrade | simple is enough until profiled | unowned | the marker's trigger |
| Skipping a direction's probe while its transfers succeed (§4.3's probe-cost `ponytail:`, RFC 3 §2.8) | one rule fewer; probes cost about half a million requests a month per key and direction | unowned | a service's request bill or rate limit shows the probes |
| Epic 8's guide work for `upload_workers` and `fetch_workers`: the `docs/guide/configuration.md` section on the two pools with D9's memory per worker, the `docs/guide/faq.md` line of R20 on bucket settings, and the test reading the guide's text | users run v1.0 only until the offload flag (user decision 2026-12-10); the sections stay out of the node's settings table, so no user can set either count | RFC 8 offload plan, epic 21 | the syncer sections join the node's settings table |
| Telling two refused prefixes under one key from a key-wide outage: the check probe of D2 runs on one member, so when it is refused too its failure counts for the whole group, and a third member is turned under the checked store's cause, or held unhealthy with its own if a shared turn left it so, while both refusals last (epic 5's D2; the `decision:` on `round` in `pkg/syncer/pool/probe.go`) | D2 promises a key is not held by one store's prefix, not by two; checking the next sound member before a failed check counts costs a probe more per round (user decision 2026-12-21) | unowned | keys sharing a probe are seen with more than one prefix refused |
| Nested fetches hold the outer worker: a `Fetch` or `Prefetch` started in another fetch's loop body waits for a worker its store may use, its ctx's end or a close, and the outer loop and any `Close` wait with it (epic 3's T3.6 `ponytail:`) | RFC 3 forbids nesting only on the same block; lending the worker back while a body runs costs a hand-off per chunk no caller needs yet | unowned | a caller nests fetches on a pool no larger than its nesting depth |

## 7. RFC coverage

| RFC section | Epic(s) |
| --- | --- |
| RFC 3 Start here, In short | — (explanatory) |
| RFC 3 §1, §1.1 | E1 |
| RFC 3 §1.2 | E3 |
| RFC 3 §1.3 | E1 (declarations, the import of RFC 4's contract); E3 (registration, flows, `Close`, `Unregister`); E4 (`Upload`, the error table); E5 (`Healthy`, `Health`, probe groups by `ProbeKey`; the key's value is RFC 8 offload plan epic 21's); E6 (`Fetch`, `Prefetch`); "What lands with its first caller", §6.1 |
| RFC 3 §1.4 | E2; E1 cites it for the dependency set |
| RFC 3 §2.1 | E3 |
| RFC 3 §2.2 | E7; E6 cites it for the detached term; staging §6.1 |
| RFC 3 §2.3 | E3 |
| RFC 3 §2.4 | E4; E6 cites it for the fetch resume and the re-get |
| RFC 3 §2.5, §2.6 | E4 |
| RFC 3 §2.7 | E7 |
| RFC 3 §2.8 | E5; drift, unprobed directions and skipping probes under traffic §6.1 |
| RFC 3 §2.9 | E3 |
| RFC 3 §2.10 | E3; E4, E5, E6 and E8 cite it for their values and settings |
| RFC 3 §2.11 | §6.1 |
| RFC 3 §2.12 | E7; E3, E4, E5 and E6 cite it for their counters; E8 exports it |
| RFC 3 §3, §3.1 to §3.5 | E4 (§3.3 is RFC 1's; E4 checks `src`'s side) |
| RFC 3 §4, §4.1 to §4.5 | E6 (§4.5's policy is RFC 8's) |
| RFC 3 §5 | — (names other owners) |
| RFC 3 §6, S1 to S28 | as each epic's **Done when** names them; S24 and S25 §6.1, rows 1 and 4 |
| RFC 3 §7.1 | E4, E6; the Group A suite (E2), run over `codec.Store` on the S3 store by RFC 8 offload plan epic 21, "§2.6 no inference" with it |
| RFC 3 §7.2 | E1, E3, E4, E5, E6, E7, by row, as each epic's **Done when** names them; deferred rows §6.1 |
| RFC 3 §7.3 | E2 |
| RFC 3 §7.4, §8.5 | E9 |
| RFC 3 §8.1 | E3 (model); E1 (structure); E7 (memory); E9 (benchmark); real backend, D2's suite (E2, E3, E4, E6), run by RFC 8 offload plan epic 21; soak, RFC 8 offload plan epic 22 |
| RFC 3 §8.2 | E3, E4, E5, E6, as each **Done when** names them |
| RFC 3 §8.3 | E7 (the sweep and the store-change rows) |
| RFC 3 §8.4 | E3, E4, E6, E7 |
| RFC 3 §8.6 | E9; amended in this pull request |
| RFC 3 §9 | E9 (open question 1); §6.1 (deferred items) |
| RFC 3 §10 | — (v1's deviations; v2 ignores v1) |
| RFC 0 §1.2, as amended | E1 (the import test) |
| RFC 8 §2.1, the clock | E1 (D3) |
| RFC 13 Appendix B, `upload_workers`, `fetch_workers` | E8 |
| RFC 24 §6.2 | — (RFC 8 offload plan epic 21 builds the token; RFC 4's codec takes it) |
| RFC 24 §7.2 | E7 (D6) |
| RFC 25 §2.1, §2.5, §2.8 | E8 |
| RFC 25 §3.9 | E5 |
| RFC 25 §7 | — (RFC 8 offload plan epic 21, O7) |
| RFC 25 §6.1 | E1 (D5) |
| RFC 4 §4.1, §4.8 | E1 (the contract imported, D9) |
| RFC 4 §4.7 | E5 (`Store.Health` passed straight through) |
| RFC 4 §3.4, §4.3; RFC 5 §2.7, §3.1 | — (`codec.Store`, RFC 4 plan epic 6; material errors returned as they are, D9) |
