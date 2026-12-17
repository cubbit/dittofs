# RFC 1 — journal v2: implementation plan

**Scope:** [RFC 1 — the journal](../docs/internals/rfcs/rfc-1-journal.md), together with the parts of
[RFC 28 — journal format](../docs/internals/rfcs/rfc-28-journal-format.md) it cannot work without, and the
release-1 parts of [RFC 15 — topology](../docs/internals/rfcs/rfc-15-topology.md). The test foundations
follow [RFC 29 — test harness](../docs/internals/rfcs/rfc-29-test-harness.md).
**Team:** three people. **Track A** (storage) is @viquitorreis, **track B** (model and
operations) is @didimelli, and @simonebaracchi coordinates (§3.4).
**Naming:** **v1** was the journal before this plan (`pkg/journal` until #3645 deleted it on `feat/storage-v2`, one journal per
share). **v2** is the journal RFC 1 describes (one journal per disk, shared by every share
placed on that disk).

---

## 1. Introduction

### 1.1 What we are building

v2 is a new local journal. It is not a refactor of v1 and shares no code with it. The two
differ at the root:

| | v1 (`pkg/journal` until #3645 deleted it) | v2 (this plan) |
| --- | --- | --- |
| Granularity | one journal per **share** (`<journal.path>/shares/<name>/journal`) | one journal per **device**, shared by every share on it, each share working through its own `Handle` and `ShareTag` |
| What it knows | carving, chunk sizes, eviction, cold seeding (`Hydrate`, `Commit`, `SeedCold`, …) | extents of files only. No chunks, no blocks, no remote tier ([RFC 1 §1.1](../docs/internals/rfcs/rfc-1-journal.md)) |
| Read of absent data | depends on the path | always an exact `missing` list, caller's buffer untouched |
| Eviction | journal-driven | engine-driven: `Offload` → `report` → `Release` → `Repack` |
| On-disk format | v1 segments | RFC 28: `format` file, 48-byte segment header, 96-byte record header, 16 record kinds, catalog and trailer, CRC32C |

The v2 package's dependency set is the Go standard library plus the OS file interface
(RFC 1 §1.1), which admits `golang.org/x/sys` in `internal/platform` only (epic 1, D6). An
import test enforces this, and it also forbids importing v1.

### 1.2 How the plan is organised

There are 13 epics. Epic 11 is superseded and epic 13 is new; numbers are never reused (§5):

- **Epics 1–2** fix the contract: the interfaces, and a red end-to-end suite with every
  test on a known-failure list, plus the small test components everything else needs.
- **Epics 3–9** implement the RFC. They are cut along the RFC's own seams (format, index,
  segments, durability, recovery, data path, reclamation) so that each can be built and
  unit-tested on its own.
- **Epic 10** is the start check: what a start refuses when the store is absent, and that
  it creates nothing. The initialisation step itself is the RFC 23 plan's (epic 5, T5.4).
- **Epic 11** (the engine on the RFC 16 store) is superseded: it is
  [the RFC 8 part-1 plan](rfc-8-journal-only-engine-plan.md)'s, built by rif's team, and its
  offload half and salvage are RFC 8's second part (§5, §6.1). Where a document of this
  plan says "epic 11", read "the RFC 8 engine".
- **Epic 12** turns the e2e suite green.
- **Epic 13** is the journal's exports: the `journal_` Prometheus series RFC 1 §3.9
  requires, and the adapter from the engine's tracer to the journal's.

Each epic is sized at about 10 subtasks. The detailed subtask breakdown of an epic is
written when that epic starts, under the rules of §1.5.

### 1.3 What epic 1 must deliver

Epic 1 is **interfaces only**. Its output is code that compiles and does nothing:

- **The packages it declares into**: the public package, `internal/core` and
  `internal/storage` (§4, epic 1).
- **Every exported symbol from RFC 1 §3–§4**, with its exact signature. That means
  `Init`, `Open`, `Restamp`, `Journal`, `Handle`, `Reservation`, and every method in
  §3.1–§3.11, §4.3 (`Draw`, `SetVersionLimit`), §4.4 (inspection) and §7.2 (`Repack`).
  It also means every value type (`FileID`, `Extent`, `Held`, `Version`, `ShareTag`,
  `Offer`, `Change`, `CloneSpec`, `RepackScope`, `Stats`, …) and the error
  set (`ErrNoSpace` carrying which limit refused, the stale-fill error, closed, forgotten,
  …).
- **The storage seam** (RFC 1 §1.3): `storage.FS`, `storage.File` and `WithStorage`. It
  is the one internal interface epic 1 declares, because it has two consumers before any
  implementation exists: `WithStorage` and epic 2's crash seam. Format and platform land
  with E3. The index, segments, durability, recovery and reclaim land as concrete types
  with E4–E9, each with its first caller (§1.5, rule 12).
- **How dependencies are injected**: clock, storage seam, tracer, logger, limits and
  settings. RFC 1 now takes `Open(ctx, dir, floor, expect, marks)`, and epic 1 appends variadic options
  after it (epic 7a's T7.1 adds `marks` to the programme branch's `Open`). `Open` refuses to run without a clock (`ErrNoClock`), because
  RFC 8 §2.1 rules out a silent fallback to the system clock (epic 1, D5).
- **The observability contract**: the `Stats` struct with every field of RFC 1 §3.7 and
  §3.9, a `Tracer` function type for spans built from standard-library types only, and a
  `*slog.Logger` option. There is no event callback: every condition worth an event is
  already a `Stats` field (epic 1, 1.7). The journal may not import a metrics or tracing
  library, so epic 13 adapts `Stats` to Prometheus and the tracer to OpenTelemetry.
- **Stub bodies**: every function returns `ErrNotImplemented` with zero values, or an empty
  iterator, and never panics (epic 1, D8, a review rule). This is what lets epic 2's tests
  compile and fail on their assertions. `Version`'s order and byte encoding are the one
  piece of behaviour implemented, because other components store them.

**Exit criteria:**

- `go build ./...` and `go vet ./...` pass.
- The kept tests pass: the import rule, the RFC signature compile check, typed errors
  matching their sentinels, and `Version`'s byte order (§1.5, rule 10).
- The import test passes, allowing stdlib only (plus `golang.org/x/sys` in
  `internal/platform`, epic 1 D6) and, while v1 existed, forbidding v1's `pkg/journal`.
- Every symbol carries a doc comment stating its contract in terms of the code.
  `CLAUDE.md` keeps RFC section numbers out of source comments, so the map from each
  symbol to its RFC section lives in the epic's planning file instead.
- The team has reviewed and signed off. Changing a frozen signature after that needs the
  team to agree, and the change is noted in this file.

### 1.4 What epic 2 must deliver

Epic 2 makes "done" measurable before any implementation exists, following
[RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md). It has three outputs.

**1. Shared test components that block everything else:**

- **Clock and fault implementations.** The set has one clock interface
  ([RFC index, test harness item 1](../docs/internals/rfcs/rfc-index.md)), which RFC 8 §2.1 declares in
  standard-library types (`Now`, `Elapsed`, `After`). The journal declares the subset it
  uses, so the production clock and the test clock satisfy it as they are, with no
  adapter (epic 1, D3). Epic 2 implements `TestClock` in `pkg/sim`, and the seeded fault
  schedule there too: `Fault` lands with the crash seam, its first consumer. `pkg/sim` is
  node-wide (RFC 8 §2.1) and imports nothing of the journal, so other components, open
  state first, use the same `TestClock` and `Fault` (epic 2, D5). The
  production clock (`pkg/clock`: `Clock` and `System`) lands with its first caller, the
  RFC 8's composition root.
- **Crash-simulating storage seam.** It wraps a **real** filesystem and records every
  write, allocation and truncate since each file's last sync, and every create, rename and
  unlink since the last directory sync. A simulated crash decides which of those survive:
  none, part of one, or any subset (RFC 28 §4.4). The seam can also fail or delay any
  single call, including sync, directory sync and the uncached (direct I/O) read, tear a
  write, and lose a write, a sync or a directory sync; reordering is the crash's, never a
  call's (RFC 1 §1.3). Killing the process is never used as a stand-in.
- **Reference model.** A pure in-memory model of the journal: each file's bytes, each
  extent's offloaded bit, removal markers, and what `Since` yields. The model-based test
  and the e2e assertions compare against it after every step. A failing seed is kept and
  replayed, never retried into green.
- **Known failures, graded by `dt`.** RFC 29 §4.7's `known.yaml`, which `dt` already
  reads and grades, so epic 2 writes no reader of its own (epic 2, D1). A listed test that
  fails is graded as expected. **A listed test that passes fails the run**
  ([RFC index, harness requirement 6](../docs/internals/rfcs/rfc-index.md)), so a test that turns green
  forces its entry out of the list. An entry also names the failure it expects, once
  `dt` can match one ([#3391](https://github.com/cubbit/dittofs/issues/3391), an
  optional `message:` in RFC 29 §4.7), so a test failing for a new reason is graded new
  rather than known (epic 2, D4).
- **Profiling harness.** A helper wrapped around each test and benchmark that snapshots
  goroutines, open file descriptors and heap before and after. It fails on leaked
  goroutines or descriptors and on heap growth past a threshold, and writes pprof profiles
  as artefacts when it fails. The allocations-per-operation assertion of the RFC 1 §9.7
  counted checks lands with its first hot path, in epics 4 and 8, since a threshold cannot
  be set against a stub. The allocation and heap assertions are skipped under
  `-race`, which changes both, and run in a separate non-race job. The heap threshold is
  calibrated per test with slack, not one global number, so that it does not flake.

**2. The red end-to-end suite, at two levels:**

- **Component e2e (conformance).** These drive the public v2 interface on a real
  filesystem in a temporary directory, through the storage seam, on virtual time. They
  cover every named check of RFC 1 §9.4 (Groups A–D), RFC 1 §9.2's edge cases, and
  RFC 28 §4.1–§4.2's format and recovery checks. A check that needs `internal/format` or
  `internal/platform` lands with epic 3, which creates those packages, not here: the
  platform checks of RFC 28 Appendix A, the run of storage-agnostic tests on the
  operating system's storage, and any test that builds on-disk bytes with the encoders
  (§5, epic 3). Epic 2's format checks write their bytes by hand from RFC 28 §2.
- **System tests, as a catalogue only.** They cover what only the composed system shows:
  one journal per disk serving several shares, restart, device loss, a full disk, and the
  start check that refuses v1 state. No `dfs` can run v2 before the RFC 8 engine is composed by the node, and there
  is no configuration key to select it, so a system test written now could only fail at
  start, never on its own assertion. Epic 2 therefore writes no system scaffolding: the
  existing `e2e` suite and its framework already start a real `dfs` and mount NFS and SMB,
  and the fixtures specific to the journal land with the first test that uses them (epic
  2, D11). Epic 2 keeps the catalogue, split by the tier each row runs at: the filesystem
  service's integration tier (`vfs.Filesystem` over the real engine, no kernel client) or a
  real `dfs` with kernel clients (epic 2, §7). **Epic 10 writes the start-check
  refusals**, which need no engine, and **RFC 8's second part writes the rest**, listed as known
  failures. Epic 12 turns them green.

The scenario catalogue the suite must cover is in §5, epic 2, and in full in the epic's
file.

**3. A traceability matrix.** It maps every RFC 1 §9.4 row and every RFC 28 §4.2 row to
the test that implements it, and every other suite test (edge cases, model, counted,
damage and clock checks) to its row of RFC 1 §9.1, §9.2 and §9.7, RFC 28 §4.1 and §4.4,
RFC 0 §1.4 or RFC 8 §15 (epic 2, D3). A Go test fails CI when a row has no test, or a test
no row; `dt` fails it when a test was expected to run and did not. A check that did not
run is a failure ([RFC index, test tiers](../docs/internals/rfcs/rfc-index.md)).

**Exit criteria:**

- The whole suite compiles against epic 1's stubs and runs in CI.
- Every test fails without a build error, a panic or a skip. Until `Open` works, every
  test fails in the fixture, not on its own assertion (epic 2, D4).
- Every test is on the known-failure list, so the run is green.
- The matrix has no unmapped rows.
- The seam, clock, model and profiler each have their own unit tests. These are green from
  day one, because they do not depend on v2.

### 1.5 General rules for each epic

> **Instruction for whoever expands an epic into its detailed description and subtasks,
> human or AI:** copy this section so that the resulting epic is self-contained and does
> not depend on this file. 
> Every subtask must state how it meets each rule that applies to it. 
> A rule that does not apply is named with the reason.

1. **Independent unit tests.** Each epic carries its own unit tests. It may use another
   epic's pure in-memory implementation (E4's index, E3's codecs), the implementation of
   an epic it depends on once that has landed (E8 on E5's segments and E6's `Sync`), and the test components from epic 2. Epic 1 declares no internal interface
   to fake (rule 12). Every double is one of
   [RFC 29 §4.11](../docs/internals/rfcs/rfc-29-test-harness.md#4.11%20Test%20doubles)'s three kinds.
2. **Fuzz tests where relevant.** Use Go native fuzzing (`testing.F`) on every parser of
   bytes the journal did not just write: records, segment headers, seal markers, catalogs,
   trailers, the `format` file. Also fuzz-drive operation sequences against the reference
   model. The property is that any input is either accepted as valid or rejected: never a
   panic, and never an extent the bytes do not contain.
3. **Metrics, and tracing where relevant.** Every counter and gauge RFC 1 §3.7 and §3.9
   assigns to the epic's area is maintained, and exposed through `Stats` (served from
   maintained counters, never a walk). Spans go through epic 1's standard-library
   `Tracer` and logs through the injected `*slog.Logger`, never a metrics or tracing
   library. Operations worth a span:
   open and recovery, sync, offload pass, repack pass, fill, and a refused reservation.
4. **Profiling.** Tests and benchmarks run under epic 2's profiling harness and fail on
   goroutine, descriptor or memory leaks and on anomalous resource growth. Hot paths
   (`WriteAt`, `ReadAt`, `Stats`, `report`, index lookup and insert) carry
   allocations-per-op assertions and the counted checks of RFC 1 §9.7. Allocation and
   heap assertions run outside `-race` only, because `-race` changes both.
5. **Public interface and internals.** Tests cover the epic's internal package API and the
   public v2 interface behaviour it enables, including concurrency under `-race`. Per the
   project rules, test at the layer that **consumes** a value, not the one that produces
   it. A regression test is validated by reverting the fix and watching it fail **on its
   assertion**.
6. **Known failures shrink.** Every e2e test an epic turns green is removed from the
   known-failure list in the same change. The runner fails if a listed test passes.
7. **v2 ignores v1.** No import of, copy from, or behavioural dependence on
   v1's journal (`pkg/journal` until #3645 deleted it). The import test enforced it. v1 code is neither ported nor
   bridged: it is deleted with the rest of v1 at the cutover (stage 7 of #3119). v2
   checks only whether v1 state exists, to refuse it at start (epic 10's R10 for the pre-journal local layout; the RFC 23 plan's T3.9 for the v1 `controlplane.db`), and never reads
   v1's format.
8. **Real storage for storage properties.** No in-memory filesystem stands in for a check
   about durability, torn tails, unlink durability or corruption (RFC 1 §9.5). In-memory
   stand-ins are allowed only for pure logic (index, codecs).
9. **Code comment conventions** (`CLAUDE.md`). No epic, issue or plan IDs in source
   comments. Use `ponytail:` for knowingly-simple implementations and `decision:` for
   deliberate behaviour. Where the RFC already carries a ponytail or decision note, its
   marker goes at the code site that implements it.
10. **A test must be able to fail.** Every test is code maintained for the life of the
    project. Keep a test only if a plausible change would make it fail and nothing else
    would catch that change: not the compiler, not the PR diff, not a later epic's tests.
    A test that checks two `errors.New` values differ, that the standard library's
    `errors.As` works, or that a stub returns zero does not qualify. A test that a
    little-endian `Version.Bytes` would fail does. Review rules that no test can check
    (for example, stubs never panic) stay review rules.
11. **A symbol is exported only if RFC 1 §3 uses it.** Everything exported is frozen at
    S1, so a helper exported for convenience becomes a contract. Helpers the internal
    packages need (`Less`, `IsZero`, `End`, `Overlaps`, `Seq`, the proposed constants)
    stay in `internal/core`.
12. **Each subtask creates only what it declares.** No empty package and no stub without
    a caller. A package, an option or a test helper lands with its first consumer.

---

## 2. Epics at a glance

| # | Epic | Content | Subtasks | Man-days | Owner | Blocks |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | **Interfaces** ⛔ | Public package, exported symbols, signatures, storage seam, `Stats`, `Tracer`, errors, stubs | 9 | 9.5 | team | **everything** |
| 2 | **E2E suite + test foundations** ⛔ | Test clock and fault schedule, crash-simulating seam, reference model, profiler, red conformance suite graded by `dt` from `known.yaml`, system scenario catalogue, traceability matrix | 17 | 91 | team | **all testing** in 3–12 |
| 3 | **On-disk format and platform layer** ⛔ | RFC 28 codecs, golden vectors, CRC32C, `format` file replace, per-OS sync, allocation, direct I/O and CoW checks; declares `internal/format` and `internal/platform`; the conformance tests that need them | 12 | 31 | A | 5, 7a |
| 4 | **Placement index and versions** ⛔ | Per-file B-tree, held, retained and marker sets, precedence, sequence and version counters, version limit, floor buckets, extent bound, drop ranges, per-segment bytes | 12 | 38.5 | B | 7a, 8, 9a |
| 5 | **Segments, streams and accounting** ⛔ | Segment lifecycle, spare pool, append streams, seal, catalog and free tail, recycle and unlink, descriptor cache, storage guard, footprint accounting | 11 | 34.75 | A | 6, 7a, 8 |
| 6 | **Durability and loss** | `Sync`, group commit, the sync-bound timer, failed-sync windows (re-append or fail), loss records, the loss ring and generation, the read-time corruption rule | 9 | 42 | A | 7a (loss records), 8 (Sync, corruption on read), 9a (corruption on repack), 9b (corruption on offer), 13 |
| 7a | **Recovery and identity: reopening a journal** | `Open` with recovery after a clean exit or a crash (E8 delivers a minimal `Init` and `Open` of a directory with no segment), sync marks, rebuild by catalog and by scan, torn vs corrupt, the unproven tail and its re-append, emptying the segments the open ends, counters, spare re-adoption, offloaded bits, losses and forgets at open, tag conflicts, `Inspector.File` and `All` over the assembled index | 15 | 53.5 | A | 9a, 10 |
| 7b | **Recovery and identity: the rest** | `Restamp`, `RebuildFormat`, `AcknowledgeUnreadable` and `Acknowledge`, unread records held at open, the journal half of the reconcile, `Verify`, recovery benchmarks, retained extents from hold records | planned after S4 | planned after S4 | A | 9b (holds) |
| 8 | **Data path and capacity** ⛔ | a minimal `Init` and `Open` for S3, `Journal`, `Share`, `Handle`, `Close`, `WriteAt`, `ReadAt`, `Fill`, removals, `Since` and `Settle`, `Draw`, `Reserve`, limits, headroom, named refusals, lock domains, `Stats` | 15 | 60.75 | B | 9a, 9b, 13 |
| 9a | **Reclamation and tags** | Liveness of records and segments, auto-retire, the journal's unread set, `Repack` (also scoped to a share), `Inspector.Segments`, `Forget`, `Strand` | 12 | 43.5 | B | 7a (T9.1) |
| 9b | **Offload, release and holds** | `Offload`, `OffloadMany`, pins, `report`, `MarkOffloaded`, `Unmark` and the stale rule, `Release`, snapshot holds | planned after S4 | planned after S4 | B | 13 |
| 10 | **The start check** | A start over an absent store creates nothing and says what it found: not initialised, store lost, unidentifiable journal, v1 state; a node with no journal device is refused ([epic 10](rfc-1-journal-epic10.md)) | 4 | 7.75 | A | 12 |
| 11 | **The engine on the RFC 16 store** | superseded: [the RFC 8 part-1 plan](rfc-8-journal-only-engine-plan.md)'s; offload half and salvage are RFC 8's second part | 0 | 0 | rif's team | |
| 12 | **E2E green** 🔀 | Re-triage `known.yaml`, burn down what 7a and 9a leave, counted checks outside `-race`, the model on many seeds, a soak and J1–J3 without offload, tier registration, profiling baselines ([epic 12](rfc-1-journal-epic12.md)) | 8 | 23 | team | release |
| 13 | **The journal's exports** | The `journal_` collector over the journal's full `Stats`, the tracer and logger wiring, and `Stats` served without a walk ([epic 13](rfc-1-journal-epic13.md)) | 4 | 14.75 | B | 12 |
| | **Total** | | **128** | **450** | | |

**Plan estimate: 128 subtasks, 450 man-days, not counting epics 7b and 9b.**

Epics 7 and 9 are each split in two. Epics 7a and 9a are what a share needs to restart, after a
clean exit or a crash, and to get space back without a remote tier; they are what the
journal-only engine of [the RFC 8 part 1 plan](rfc-8-journal-only-engine-plan.md) calls.
Their documents are [epic 7a](rfc-1-journal-epic7a.md) and [epic 9a](rfc-1-journal-epic9a.md).
Epics 7b and 9b are the rest: offload, release, snapshot holds, `Restamp`, `Verify` and the
reconcile. §5 keeps each epic's whole scope; each document's §1.2 names what it leaves to its
"b" half.

⛔ = blocker: other epics cannot finish until this one has delivered.
🔀 = synchronisation point: the team converges, and the work that follows depends on
everything before it.

---

## 3. Synchronisation points, blockers and the split

### 3.1 Dependency graph

```text
                 ┌──────────── E1 Interfaces ────────────┐   S1: interfaces frozen
                 ▼                                       ▼
           E2 test foundations + red e2e suite  ──────────────   S2: red suite in CI
        ┌────────┴──────────┐
        ▼                   ▼
   A: E3 format        B: E4 index
        │                   │
        ▼                   │
   A: E5 segments ──────────┤        S3: walking skeleton (E5 streams, pool, seal, roll + E6 T6.1–T6.4, T6.7 + E8 WriteAt/ReadAt, minimal Open)
        │   ╲               ▼
        │    ╲─────► B: E8 data path & capacity
        ▼                   │
   A: E6 durability ───────►│ (Sync; E6's corruption rule also ──► E8 ReadAt)
        │                   ▼
   A: E7a reopen ◄────►B: E9a repack / retire / tags     (T9.1 → T7.6, T7.1 → T9.3; after T7.13 → E9a crash tests)
        │                   │
        ▼                   │
   A: E10 start check       │        S4: core complete (E3–E6, E7a, E8, E9a)
        └─────────┬─────────┘
                  │   ◄──────────── S4a: engine interface agreed with rif (#3119 stage 2)
                  ▼
       RFC 8 engine (E11 superseded)     S5: wired
                  │
                  ▼
            E12 e2e green     E13 exports (beside E12)

   E7b, E9b: after S4, beside RFC 8 part 2; E9b's holds wait for E7b
```

### 3.2 Synchronisation points

- **S1. Interfaces frozen** (end of E1). The team reviews every signature and the storage
  seam.
  Nothing in E3–E9 starts before this point.
- **S2. Red suite in CI** (end of E2). The conformance suite compiles, runs, fails, and is
  all listed as known failures. The system scenario catalogue is written. The seam, clock,
  model and profiler are green. Implementation epics start here.
- **S3. Walking skeleton** (mid E5 / mid E6 / mid E8). E5's append streams with the spare
  pool, the seal, the roll and the end event (its T5.1, T5.2, T5.4a, T5.4b, T5.5, T5.6, T5.7
  and T5.10), E6's T6.1 to T6.4, T6.7 and T6.9, and E8's `WriteAt`, `ReadAt` and a minimal `Init`
  and `Open` of a directory with no segment, with `Share` for their handles (its T8.1, T8.2, T8.3
  and T8.15), on top of E4's index.
  The skeleton therefore includes durability tracking (`Sync`, group commit and the sync
  bound), the retained-extent drop on sync, failed-window resolution, and the read-time
  corruption rule, so `WriteAt` and `ReadAt` are built against the durability they ship with
  rather than against stand-ins. E6's subtasks need E5's seal, headroom and end event, which is
  why S3 waits for E5's pool, seal and roll; S3 is a checkpoint, not a deadline, and a simpler
  dependency graph is worth the later date. The first conformance tests turn green through the
  minimal `Open` and leave the known-failure list, and the entries still red move from failing
  in the fixture to failing on a stub (epic 2, D4). **E8's integration tests are blocked on
  this point.**
- **S4. Core complete** (E3–E6, E7a, E8 and E9a done). All component conformance tests are
  green except the rows epics 7b and 9b own, which stay listed against those epics. Only
  those and the system e2e tests remain on the known-failure list. RFC 8's second part cannot finish before this point.
- **S4a. Engine interface agreed** (with rif, stage 2 of #3119). **Closed, not as
  written.** No interface negotiation happened: the engine interface exists as
  `engine.Deps` on `feat/storage-v2` (`pkg/engine`, composed by
  `internal/node/content`), and stage 3's first part is planned and under way as the
  [RFC 8 part-1 plan](rfc-8-journal-only-engine-plan.md), built by rif's team. The engine
  wiring, version-limit raise and store contracts this gate was to unblock are that plan's.
  What it never settled — who writes the system scenarios at the filesystem service's
  integration tier, and the shape of the `Content` conformance check — is still open, and
  moves to RFC 8's second part (§5, epic 11).
- **S5. Wired** (the engine composed over the store, RFC 8). The engine runs on v2 and the RFC 16
  store: as of 2026-11-17 the journal-only half of it does run on `feat/storage-v2`
  (RFC 8 part 1), and [#3120](https://github.com/cubbit/dittofs/pull/3120)'s store has
  landed, so that external dependency is gone. The offload half of the engine and the
  system e2e rows wait on the RFC 8 part-2 plan, which no document owns yet. **The
  protocol rows keep their external dependency:** a `dfs` serving NFS or SMB on v2 needs
  the filesystem service, `vfs.Filesystem` (#3119 stage 2, RFC 17), and the adapters moved
  onto it. The write-verifier row is `vfs.Filesystem` behaviour (RFC 17 §5.8). The rows
  that need no kernel client (several shares per journal, capacity, cold reads,
  lifecycle) run at the filesystem service's integration tier once the part-2 engine and
  stage 2's `vfs.New` exist (epic 2, §7). E12 then burns down the known-failure list.

### 3.3 Blockers

- **E1 and E2** block everything. Keep them short and do them together.
- **E3** blocks E5 (segments are made of E3's records) and E7a (recovery parses E3's
  bytes).
- **E4** blocks E7a (rebuild fills the index), E8 and E9a. It is pure in-memory code with no
  storage dependency, so it can start at S2.
- **E5** blocks E6, E7a and E8's integration tests.
- **E6's T6.1 to T6.4, T6.7 and T6.9** block S3: E8's `WriteAt` needs `Sync`, the ledger epic 5's
  `Append` fills, the retained-extent drop, the failed-window resolution and the `index.HeldDelta` its mutators return, and its `ReadAt`
  the corruption rule. They need E5's seal (T5.7), headroom (T5.6) and end event (T5.10), so
  those block S3 too.
- **E6** blocks E7a: recovery appends E6's loss records.
- **E6's read-time corruption rule** blocks E8's `ReadAt` failure path, E9a's repack verification and
  E9b's offer verification, which call it outside recovery. E7a calls the same handler from
  recovery. It lives in E6, not E7a, so that E8 needs nothing from a later milestone.
- **E8** blocks E9a and E9b: offload needs written content, and `report`, `Release` and
  `Repack` need the data path's locking and capacity.
- **E7a and E9a** cross twice, with no cycle: E7a's T7.6 fills E9a's liveness tracker (T9.1),
  and E7a's T7.1 builds the bound on a failed read that E9a's unread set (T9.3) reuses. E9a's
  crash tests also reopen through E7a's `Open` once it empties what it ends (after T7.13).
  Track B builds T9.1 first after S3.
- **The unread set** (RFC 28 §3.3) is E9a's T9.3, built beside repack, its first caller. The
  other callers (`ReadAt`'s `ErrUnreadable`, `Offered`, `Sync` and `Since` of an unread file,
  the open's held unread records) adopt it in their own epics: E8, E9b and E7b.
- **The re-append of an ended segment's records** (RFC 1 §3.1: `MarksRecorded` and the seal that
  bounds the hold) is in no epic's document yet. E6, which owns failed windows, is the natural
  owner; E9a builds only the hold on the ended segment (its D20). To be decided before E6's
  breakdown is next revised.
- **E9a** blocks E9b: offers, marks and `Release` run on its liveness tracker.
- **E7b** blocks E9b's snapshot holds: an E7a open refuses a journal holding a hold record.
- **E10** is the check the node's start runs before it opens the store; the initialisation
  step it relies on is the RFC 23 plan's epic 5.
- **S4a is closed, and E11 is superseded** (§5, epic 11): the engine wiring, version-limit
  raise and store contracts belong to the RFC 8 part-1 plan, already under way; the offload
  half and the system rows belong to its second part, which no plan owns yet; the exporters
  are epic 13.
- **E12 has no system rows**: they are RFC 8's second part's, and wait on it and on #3119
  stage 2.
- **#3119 stage 2 (external)**, the filesystem service, blocks the integration-tier system
  scenarios; it and the adapters moved onto it block the protocol scenarios.
- **#3120 has landed**: the RFC 16 store is on `feat/storage-v2`, so the initialisation
  step (RFC 23's epic 5) and the engine's store work no longer wait on it.
- **The init command** is the RFC 23 plan's epic 5 (T5.4). Epic 10's T10.4 uses its `install.Run`
  for the test harness once it lands, and `nodetest`'s own initialisation until then.
- **E10's T10.3 waits on the RFC 23 plan's T3.9** (`dfs start`) and the RFC 13 plan's epic 1
  (`pkg/bootstrap`): `start.go` reads `pkg/config` today.
- **E10's T10.2 and E13's T13.3 change `internal/node/arch_test.go`** (RFC 23 epic 1's R9, a MUST): `Preflight` joins the
  exports and `Tracer` joins `configFields`. The RFC 23 owner agrees both.
- **E13**'s T13.1 changes `engine.JournalStats`, agreed with RFC 8's owner on the PR: one field replaces the six figures it copies.

### 3.4 Splitting the work

The split follows the RFC's natural divide: **track A owns the bytes on disk, track B owns
the state in memory and the operations on it.** Each track has a run of work with no
cross-track dependency.

- **Track A, storage:** @viquitorreis.
- **Track B, model and operations:** @didimelli.
- **Coordination:** @simonebaracchi keeps the plan and the epic files current and runs the
  reviews at each synchronisation point.

A subtask may move to the other track when one runs ahead; the epic file records its
owner (for example, epic 1's 1.4 is on track B).

| Phase | Track A — storage | Track B — model and operations | Joint |
| --- | --- | --- | --- |
| 0 | E1: skeleton and import test, observability, storage seam | E1: value types, errors, lifecycle, public API (`Journal`, `Handle`, ops) | review → **S1** |
| 1 | E2: test clock and fault schedule, crash-simulating seam, profiler, `raw` | E2: reference model, fixture and `dt` registration, conformance test bodies, traceability matrix | → **S2** |
| 2 | E3, then E5's stream, pool, seal, roll and end event, then E6's T6.1 to T6.4, T6.7 and T6.9 | E4, then E8's storage-independent parts (share registry, capacity counters, version counter), then `WriteAt`, `ReadAt` and the minimal `Init` and `Open` | → **S3** |
| 3 | E6's remaining subtasks (re-append, read-only state and probe, counted checks), then E7a | E8 remainder, then E9a, its T9.1 first | → **S4**; S4a with rif |
| 4 | E10: the start check; then E7b | E13: the journal's exports; then E9b | |
| 5 | E12: re-triage, tiers, profiling baselines | E12: model, soak, J1–J3 | → **S5** |
| 6 | E12 burn-down of recovery, format and durability failures | E12 burn-down of data-path and reclamation failures | release |

If track B finishes E9a early, it takes E7b's `Verify` (RFC 1 §4.4),
which reads only the index and the segments.

---

## 4. Directory layout

E1 confirms or amends this layout. It is listed here so that every epic knows where its
code lives. Each package is created with its first symbol by the epic named on its line,
never as a placeholder (§1.5, rule 12).

```text
pkg/journal/                package journal — public API (RFC 1 §3)
  doc.go  journal.go  handle.go  reservation.go
  types.go  errors.go  stats.go  trace.go  inspect.go
  options.go                      injection points; Clock is aliased from internal/core
  imports_test.go                 stdlib only (x/sys in internal/platform), no v1 import
  rfc_signatures_test.go          RFC 1 calls as written; a drifted signature stops the build
  errors_test.go                  every typed error Is its own sentinel
  internal/format/                RFC 28 §2 codecs, CRC32C, golden vectors       (E3)
  internal/platform/              per-OS sync/alloc/direct I/O/CoW probes        (E3)
  internal/core/                  value types, Clock, Settings, private limits   (E1)
  internal/storage/               the storage seam interface (RFC 1 §1.3)        (E1)
  internal/index/                 placement index, versions, drop ranges         (E4)
  internal/segment/               segments, streams, spares, descriptors, guard  (E5)
  internal/durability/            sync, group commit, failed windows, losses     (E6)
  internal/recovery/              open/rebuild/scan/verify                       (E7a, E7b)
  internal/reclaim/               repack, retirement                             (E9a, E9b)
  conformance/                    component e2e: RFC 1 §9.4, RFC 28 §4.2         (E2)
  journaltest/                    crash seam, reference model, profiler, fixtures (E2)
pkg/sim/                          TestClock, Fault, Schedule; node-wide (RFC 8 §2.1) (E2)
pkg/clock/                        Clock + System, with its first caller (RFC 8's composition root)
                                  (not created: on feat/storage-v2 the clock the
                                  composition passes serves engine and journal both,
                                  both taking it as an argument)
test/journal/known.yaml           known failures, graded by dt (RFC 29 §4.7)     (E2)
test/journal/trace.yaml           RFC row → test or owner, checked by trace_test.go (E2)
test/e2e/journal_*_test.go        system e2e with kernel clients        (after RFC 8's second part)
```

The package was named `journalv2` while v1 existed; #3645 deleted v1 and renamed it
`journal`. Metric and span names, log fields and attribute keys always said `journal`. v1 and v2 never share a binary, so no version
label is needed either (epic 1, D1).

### 4.1 Code sketch

This sketch is illustrative: signatures come from RFC 1 §3 or from `pkg/journal` on
`feat/storage-v2`, and the epic documents decide the final names.

The composition root — on `feat/storage-v2` it is `internal/node/content`,
which the node and the engine's test fixture both call — opens one journal per device at
start, then attaches a handle per share. `pkg/clock` never landed (the sketch's clock
argument is served by the clock the composition takes); the `marks` argument is still
planned (epic 7a T7.1).

```go
func openDevice(ctx context.Context, dev Device, shares []ShareRecord) (*journal.Journal, map[ShareID]*journal.Handle, error) {
    // The floor is the largest VersionFloor and VersionLimit over the device's shares (RFC 8's engine).
    floor := maxFloor(shares)
    j, err := journal.Open(ctx, dev.Dir, floor, dev.JournalID, // marks []SyncMark: planned, epic 7a T7.1
        journal.WithClock(clock.System{}),      // required: no clock is ErrNoClock (epic 1, D5)
        journal.WithSettings(dev.Settings),     // MaxBytes, Streams, ExtentLimit, HeadroomRecords, ...
        journal.WithDescriptorBudget(budget),   // one budget shared by every journal of the node
        journal.WithTracer(otelTracer),         // adapted to OpenTelemetry by epic 13
        journal.WithLogger(log.With("journal", dev.Name)),
    )
    if err != nil {
        return nil, nil, err // ErrNoJournal, IdentityError, ErrUnidentified: the start check (epic 10)
    }
    handles := map[ShareID]*journal.Handle{}
    for _, s := range shares {
        // Each share attaches with the larger of its own floor and limit (RFC 1 §4.3).
        h, err := j.Share(s.Tag, s.Limit, max(s.VersionFloor, s.VersionLimit))
        if err != nil {
            j.Close()
            return nil, nil, err
        }
        handles[s.ID] = h
    }
    // Raise every share's durable limit first, then SetVersionLimit with the smallest (RFC 8's engine).
    return j, handles, j.SetVersionLimit(raiseLimits(ctx, shares, j.Stats().NextVersion))
}
```

A device is created once, by the initialisation step (the RFC 23 plan's epic 5). `Init` needs no clock.

```go
id, err := journal.Init(ctx, dev.Dir, installID)
// The caller records id as dev.JournalID, the expect of every later Open.
```

The write path. `WriteAt` appends its record and returns; `Sync` is the durable ack, and
one sync covers every writer waiting on the stream (RFC 1 §5.2, group commit, epic 6).

```go
v, err := h.WriteAt(ctx, id, off, p, mtime) // capacity checked before any byte (RFC 1 §6)
// A stable write is the engine's Write, then its Commit, which calls Sync and
// waits for what RFC 8 §5.1 lists (RFC 8 §4.1).
err = h.Sync(ctx, id) // a SyncError names the files a failed window lost (RFC 1 §5.3)
```

A read returns the exact missing extents. How the engine resolves and fills them is RFC 8 §7.1
and §7.3's (RFC 1 §3.2, §3.4; epic 8).

```go
n, missing, held, asOf, err := h.ReadAt(ctx, id, off, p)
// per missing extent the engine decides; a fill it makes: h.Fill(ctx, id, m.Off, buf, asOf, v)
```

The offload pass, then eviction (RFC 1 §3.3, §3.5, §7.2; epics 9a and 9b). `report` is
called only after the metadata commit (RFC 8's engine).

```go
err := h.Offload(ctx, id, through, limit, widen,
    func(ctx context.Context, o journal.Offer, report func([]journal.Extent) error) error {
        extents, err := e.carver.Upload(ctx, o.Offered, o.Dirty) // syncer and remote tier
        if err != nil {
            return err // nothing reported, the extents stay dirty
        }
        if err := e.store.CommitContent(ctx, o.ID, extents); err != nil {
            return err
        }
        return report(extents) // marks offloaded only what committed
    })
// Eviction under pressure: release offloaded extents, then reclaim their segments.
_ = h.Release(ctx, id, cold)
freed, err := j.Repack(ctx, budget, journal.RepackScope{})
```

Shutdown and removal follow RFC 16 §2.3.2: a removed share's handle closes, then the
journal forgets it; the journal closes last.

```go
h.Close()
j.Forget(ctx, removedTag)
j.Close() // joins background work (RFC 1 §8.7)
```

---

## 5. The epics in detail

Each paragraph below gives the epic's content, its RFC sources, and candidate subtasks. A
detailed breakdown also copies §1.5, following the instruction there.

### Epic 1 — Interfaces ⛔ (9 subtasks, team)

**Epic 1 estimate: 9 subtasks, 9.5 man-days.**

Epic 1 creates the packages of §4 marked E1 and declares, with doc comments and stub
bodies, every symbol and signature of RFC 1 §3–§4 and §7.2. Of the internal interfaces it
declares only the storage seam, which has callers before any implementation (`WithStorage`
and epic 2's crash seam). Format and platform land with E3, and the index, segments,
durability, recovery and reclaim land as concrete types with E4–E9, each with its first
caller. **No behaviour is implemented**, except `Version`'s order
and encoding. It follows §1.5's rules 10–12: only tests that can fail, only symbols RFC 1
§3 uses, and only packages with a first symbol.

Candidate subtasks:

1. Package skeleton and the import test.
2. Value types and the version type: 128-bit, epoch plus counter, epoch held at zero. Its
   byte form is big-endian, epoch then counter, byte for byte the metadata store's
   `entity.JournalVersion`, so that `bytes.Compare` orders as `Compare` does.
3. Error set, with `ErrNoSpace` naming the refusing limit (share, journal, index,
   headroom, version, spare) and the missing amount.
4. `Init`, `Open` and `Restamp`, the options, and the journal's `Clock`. `Open` requires
   a clock.
5. `Journal`, `Handle` and `Reservation` methods.
6. `Offer`, `Change`, `CloneSpec`, `RepackScope` and the snapshot-hold signatures.
7. `Stats`, its per-share breakdown, the counters, `LossEvent`, the `Tracer` and the
   logger option, and the inspection and verify API (RFC 1 §4.4).
8. The storage seam (`storage.FS`, `storage.File`) and `WithStorage`.
9. Joint review and freeze.

Subtasks and estimates:

- T1.1 Package skeleton and the import test (go/build, other-platform files, test imports) — 1 man-day.
- T1.2 Value types, `Version` order and big-endian `Bytes`, `TestVersionBytesOrder` — 0.5 man-days.
- T1.3 Error set, typed errors, `Limit` taxonomy, `ENOSPC` rule, sentinel test — 1 man-day.
- T1.4 `Init`, `Open`, `Restamp`, options, `Clock`, `Settings`, private limits, signature test — 1 man-day.
- T1.5 `Journal`, `Handle` and `Reservation` methods with per-call contracts (refusals, version, headroom, durability, lock domain) — 2 man-days.
- T1.6 Offload, release, repack and holds API, `Offer` and `RepackScope` — 1 man-day.
- T1.7 `Stats`, `Counters`, `Histogram`, `Tracer`, logger option, inspection API, §3.7/§3.9 field map — 1.5 man-days.
- T1.8 Storage seam (`storage.FS`, `storage.File`) and `WithStorage` — 0.5 man-days.
- T1.9 Symbol-to-RFC map, joint review and freeze (S1) — 1 man-day.

### Epic 2 — E2E suite and test foundations ⛔ (17 subtasks, team)

**Epic 2 estimate: 17 subtasks, 91 man-days.**

Epic 2 delivers §1.4; its breakdown is
[rfc-1-journal-epic2.md](rfc-1-journal-epic2.md), which supersedes this section where they
differ. The suite must cover **as many use cases as can be named**. The scenario
catalogue below is the minimum. Each family becomes one or more subtasks. Each
test is named after its RFC row where it has one, and every test is listed as a known
failure.

**Foundations:**

- the test clock in `pkg/sim`;
- the crash-simulating seam, with `Fault` and the seeded fault schedule;
- the reference model and the seeded model-based test (RFC 1 §9.1);
- the fixture, and the suite's registration with `dt` and its `known.yaml`;
- the profiler;
- `raw`, RFC 28's bytes written by hand;
- the traceability map and its check.

**Scenario catalogue (component level):**

- **RFC 1 §9.4 Group A, silent data loss** (36 checks):
  - no zero-fill;
  - a write during offload;
  - an offer stopping at `through`, and a lost stamp still offered;
  - fill safety and fill setting the offloaded bit;
  - a read's `asOf` against a change still in flight;
  - release refusal;
  - partial release keeps the record whole;
  - repack copies only the live part, including across a crash;
  - an unlink or repack while a read is in flight;
  - removals survive to `Since`, and no resurrection;
  - removal records carried forward and dropped by version;
  - failed-sync windows;
  - losses identified by exact record, and a synced loss masking what it superseded;
  - re-append keeps its numbers;
  - offered bytes and repack sources are verified;
  - retained extents survive repack;
  - no pin on a segment under repack.
- **Group B, wedging and unbounded use** (30 checks):
  - reservations, reserve-ahead, handle close;
  - a journal that cannot write turns read-only instead of draining its spares;
  - named refusals, share limits, repack at capacity;
  - descriptor bound, coalescing, index bound;
  - headroom is allocated, and the below-half rule;
  - pinned-segment bounds;
  - floor buckets;
  - `O(log n)` index bounds;
  - versions never repeat;
  - freed means freed;
  - reclamation is not starved, and removals do not wait on offload;
  - no deadlock;
  - background work is joined at close;
  - per-extent drop, share-aimed repack, segment accounting.
- **Group C, recovery** (19 checks):
  - reseed after repack;
  - release across a restart, and a lost release record;
  - fill beats an older write, and a stale fill;
  - incremental report;
  - epoch half must be zero;
  - monotonicity in shuffled segment order;
  - an attached share raises the counter;
  - unclaimed tags are the caller's to name;
  - a cancelled call changes nothing or completes;
  - restamp;
  - forget leaves nothing to settle;
  - stranded tag reported, then salvaged;
  - clone target survives a crash;
  - header-only records are re-appended outside a read-only journal;
  - a loss survives a restart.
- **Group D, observability** (11 checks): wedge visible, accounting follows the cap,
  generation never repeats, `Stats` is cheap and keeps its inequalities, backlog age,
  clean bytes count as occupancy, every metric is reachable, loss events, per-segment held
  bytes, verification reports without repairing.
- **RFC 1 §9.2 edge cases**: zero-length and near-max-offset writes, three-way splits, a
  write straddling a segment, a record exactly filling a segment, truncate down and up,
  partially offloaded release, and the other listed cases.
- **RFC 28 §4.1–§4.2, format and recovery**:
  - golden byte vectors for every structure;
  - a bit flip in every region;
- torn tail vs corruption, zero slots, scan resync;
  - catalog equals scan;
  - a foreign segment is not attached;
  - `format` at 55 or 57 bytes, or version 2;
  - unknown kinds 17 and 128;
  - an interrupted `Init`, `format.tmp` replace and spare creation;
  - an interrupted recycle;
  - unproven-tail re-verification with direct I/O;
  - idle seal;
  - mtime replay;
  - an older format opening on a newer binary, and the reverse refusal.
- **Model-based**: random sequences of write, fill, offload, release, truncate,
  deallocate, delete, settle, repack, crash and reopen, at least two files on two streams
  and two shares on one journal (RFC 1 §9.3).
- **Clock**: a step of the wall clock fires and delays no timer, driven on the test clock
  (the journal's half of RFC 8 §15's "one clock"). The 5%-fast leg is not the journal's:
  it cannot fail on a component with no wait on another clock's timeout, and runs at the
  node (RFC 8's second part; RFC 0 §1.4).

**Scenario catalogue (system level; written as tests in RFC 8's second part, the start-check refusals
in epic 10).** Several shares, capacity, cold reads and lifecycle run at the filesystem
service's integration tier, the rest on a real `dfs` with kernel clients; the split and
each tier's dependencies are in the epic's file, §7:

- **Single node, several shares, one journal per device** (RFC 15 §2.2 and §2.4,
  RFC 8 §2.3):
  - N devices give N independent journals;
  - shares on one device keep their own limits, so one share at its limit leaves the
    other writing;
  - corruption or loss of one device affects only its shares;
  - start is refused with `storage` but no journal devices.
- **Durability through the protocols**:
  - NFS COMMIT and SMB flush survive a host crash (simulated at the seam or in a VM);
  - an unflushed write survives process death;
  - unflushed data is lost by at most the sync bound on power loss;
  - a failed sync changes the NFS write verifier, so the client resends.
- **Cold reads**: evict, restart, read. Bytes come back from the remote tier and are never
  zeros. A read of a truly lost extent fails, never returning zeros (RFC 0 I1).
- **Reference workloads** ([RFC index](../docs/internals/rfcs/rfc-index.md)):
  - an FSLogix-style 30 GB container, with random overwrites behind one long-lived SMB
    handle;
  - a sign-in storm of concurrent cold opens;
  - sign-out compaction, a single large truncate;
  - read-mostly ingestion of about 7,000 small files.
- **Capacity**:
  - a journal filled past its maximum, giving retry-later with no data loss;
  - a full underlying filesystem, giving `ENOSPC` that is distinct from the journal's own
    refusal;
  - the descriptor bound under `ulimit -n`.
- **Lifecycle**:
  - share create, remove and re-create on the same device: no resurrection, and a new tag;
  - share removal forgets its tag;
  - restart with a removed share pending;
  - a disk moved to another installation, or a journal directory swapped: refused by
    `expect` and the installation ID.
- **Initialisation** (epic 10's start check; the step's own crash rows are the RFC 23 plan's
  epic 5, T5.4):
  - normal start, and each refusal of the start check with its message: not initialised,
    store lost, journal unidentifiable, no journal device;
  - a refused start writes nothing: the store directory and the devices are byte-identical
    afterwards;
  - a crash between the store's `Init` and the `J‖journal` write (the step runs the store
    first): a start refuses the device as not recorded, never as the store lost, and once a
    re-run of the step records it, the next start serves.
- **Other sources**, kept to what the crash seam cannot cover at component level (it
  already covers fsyncgate-style failed fsyncs, a crash at every sync point and reordered
  writes; the scenarios that need special hosts are parked in §6):
  - `SIGKILL` vs power loss, kept distinct;
  - a long soak with capacity below the data written.

Subtasks and estimates. A subtask over 5 man-days is split into rows with a letter suffix, so the 29 rows below make the epic 2 document's 17 subtasks: T2.5a, T2.5b and T2.13a are its 2.5a, 2.5b and 2.13a, T2.13b–T2.13f are its 2.13b, and each other lettered set is the one subtask of that number:

- T2.1 Crash-simulating seam: per-file unsynced log, lost/torn/reordered crash, durable image, stale reads — 4 man-days.
- T2.2 `Fault`, seeded `Schedule`, holds, `TestClock` with `Advance` and `SetRate` — 3 man-days.
- T2.3 Profiling harness: goroutines, descriptors, heap, profiles on failure, non-flaky calibration — 2 man-days.
- T2.4 Reference model with post-crash acceptable states, `Compare`, model fuzz target — 4 man-days.
- T2.5a Fixture (`journalv2test.New`), segment-cap setting, suite registration, `known.yaml` — 2 man-days.
- T2.5b RFC 1 Group D (11 checks) and the two clock checks — 4.5 man-days.
- T2.6 Model-based test: seeds, shrinking, corpus replay, planted divergence — 3 man-days.
- T2.7a Group A part 1, first 7 checks (no zero-fill through partial release) — 3 man-days.
- T2.7b Group A part 1, last 7 checks (release in segment through no pin under repack) — 3 man-days.
- T2.8a Group A part 2, repack and removal family (10 checks) — 4 man-days.
- T2.8b Group A part 2, sync-window and loss family (10 checks) — 4 man-days.
- T2.8c Counted checks: syncs per write and mixed durability, driven by holds — 1.5 man-days.
- T2.9a Group B part 1, capacity and refusals (8 checks) — 3 man-days.
- T2.9b Group B part 1, headroom, versions, buckets, accounting (7 checks) — 3 man-days.
- T2.10a Group B part 2, descriptors, coalescing, index bound, pins, windows (7 checks) — 3 man-days.
- T2.10b Group B part 2, starvation, no deadlock, background join, per-extent drop, aimed repack (6 checks) — 3 man-days.
- T2.11a Group C, first 9 checks (reseed after repack through attached share) — 3.5 man-days.
- T2.11b Group C, last 8 checks (unclaimed tags through loss survives restart) — 3.5 man-days.
- T2.12a Edge cases: extent shape (9 cases) — 3 man-days.
- T2.12b Edge cases: lifecycle (7 cases) — 2.5 man-days.
- T2.12c Edge cases: capacity, storage and opening (9 cases) — 3 man-days.
- T2.13a `journalv2test/raw` encoders, checked field by field against RFC 28 §2 — 2.5 man-days.
- T2.13b RFC 28 Group A (9 checks) and Group B (1 check) — 4 man-days.
- T2.13c RFC 28 Group C, first 13 rows — 4.5 man-days.
- T2.13d RFC 28 Group C, last 9 rows and the refusal halves of 3 split rows — 4.5 man-days.
- T2.13e Systematic injection: bit flip per region, lost writes at every sync point, torn at every byte, reordered — 4 man-days.
- T2.13f Edits from outside, one test per row of RFC 28 §4.4's table — 2 man-days.
- T2.14 Traceability: `trace.yaml` over every row, `trace_test.go` with its three plants — 2 man-days.
- T2.15 Review of every conformance test against its row, and S2 — 2 man-days.

### Epic 3 — On-disk format and platform layer ⛔ (12 subtasks, A)

**Epic 3 estimate: 12 subtasks, 31 man-days.**

Epic 3 implements RFC 28 §2 and Appendix A as pure, separately testable layers. It also
declares `internal/format` and `internal/platform`, which epic 1 leaves to it (§1.5,
rule 12), and places epic 1's D6 `decision:` marker (`golang.org/x/sys` in
`internal/platform` only) at the platform package.

- **Codecs.** Encode and decode for:
  - the `format` file (56 bytes, `DJF1`);
  - the segment header (48 bytes, `DJH1`, unseeded CRC);
  - the seal marker (32 bytes, `DJS1`);
  - the record header (96 bytes, `DJR1`), with its 16 kinds, 8-byte alignment and the
    `write` mtime prefix;
  - the catalog entry (72 bytes) and the trailer (32 bytes, `DJT1`).
- **CRC32C**, seeded and unseeded.
- **The slot scanner**, with resynchronisation on 8-byte boundaries.
- **The `format` file's atomic replace** (`format.tmp`, fsync, rename, directory fsync).
- **The platform layer:**
  - preallocate plus zero-fill;
  - `fdatasync` on files and `fsync` on the directory on Linux;
  - `F_FULLFSYNC` on macOS;
  - the Windows directory flush;
  - direct-I/O reads (`O_DIRECT`, `F_NOCACHE`, `FILE_FLAG_NO_BUFFERING`);
  - refusing `nobarrier`, CoW-without-`+C` and a non-subvolume Btrfs directory;
  - thin-provisioning detection.

This epic carries the main fuzz targets, one per parser, and golden vectors checked into
`testdata`. Metrics: the scanner returns the `scan_resyncs` contribution, and epic 7
folds it into `Stats`; `torn_tails` is epic 7's, decided at recovery (epic 3's P8).

**Conformance tests that land here.** These need `internal/format` or `internal/platform`,
so they cannot compile before this epic creates the packages, and they move here from
epic 2 (§1.5, rule 12). Those that need journal behaviour from later epics land listed as
known failures:

- **Platform** (RFC 28 Appendix A), in `conformance/platform`, on epic 2's device
  fixtures:
  - refuse a `nobarrier` mount (ext4 and Btrfs);
  - refuse CoW without `+C`, and a Btrfs directory that is not a subvolume's root;
  - report a thin-provisioned device as a `Warn` log line;
  - `F_FULLFSYNC` on macOS, on the file and the directory, run as a CI matrix leg where
    available;
  - RFC 28 §4.2's directory flush on NTFS, on real storage with a power cut.
- **The storage-agnostic leg:** the conformance tests that need no crash and no fault run
  once more on `platform.OS`, so the seam is never the only storage under test.
- **The in-memory journal's rows:** the storage-agnostic leg's tests that call only the
  narrow interfaces the engine consumes (RFC 8 §2) and never reopen, minus the capacity
  refusals (a refused reservation, a share's limit, the index bound and the headroom), which
  need a device. Epic 2's `conformance.Run(t, open)` runs this set; `open` returns those
  interfaces, declared where the suite lives, and the engine's in-memory journal passes it.
- **Planted records:** RFC 1 §9.4 Group C's "a file is its share's", which plants a record
  of a file under a second tag through the encoders.

Candidate subtasks: one per structure (6), scanner, `format` replace, platform per OS, CoW
and barrier probes, and the conformance tests above.

Subtasks, numbered and named as their issues and the epic 3 document have them. The epic's man-days come from an earlier breakdown that grouped the work differently, so no subtask carries a figure of its own:

- T3.1 Format file codec and plain CRC32C (#3469)
- T3.2 Segment header codec and segment file names (#3470)
- T3.3 Seal marker codec and seeded CRC32C (#3471)
- T3.4 Record codec, kinds, bodies and whole-payload verification (#3472)
- T3.5 Catalog entry, trailer and footer reader (#3473)
- T3.6 Slot scanner with resynchronisation (#3474)
- T3.7 Platform, Linux: files, sync and directory sync (#3475)
- T3.8 Platform, Linux: allocation (#3476)
- T3.9 Platform, macOS: F_FULLFSYNC and F_PREALLOCATE (#3477)
- T3.10 Platform, Windows: share-delete, FlushFileBuffers, directory flush, allocation (#3478)
- T3.11 Probes, Linux: mount options, copy-on-write and Btrfs subvolume (#3479)
- T3.12 Probes: Windows cache-flush policy and NTFS compression (#3480)

### Epic 4 — Placement index and versions ⛔ (12 subtasks, B)

**Epic 4 estimate: 12 subtasks, 38.5 man-days.**

Epic 4 implements RFC 1 §4 and the version rules of §3.4 and §4.3. It is pure in-memory
code.

- **Index structure:**
  - an outer hash map from `FileID` to a per-file B-tree keyed on start offset;
  - held extents (disjoint), retained extents (may overlap) and removal markers;
  - each held write's `Over`, the runs it superseded with their versions, kept after the
    superseded write leaves the index until a `Settle` at or above the write's version (RFC 1 §3.10; epic 4's R50);
  - split, narrow and remove in `O(log n)`;
  - span queries returning held extents and exact gaps in `O(log n + k)`.
- **Ordering:**
  - precedence by (version, sequence);
  - one sequence counter and one version counter per journal;
  - the version limit (`SetVersionLimit`, `Draw`, issue only below the mark);
  - the per-file change version;
  - the 4,096 floor buckets.
- **Bounds and reclamation bookkeeping:**
  - `ExtentLimit`, including the one-eighth allowance for removal splits;
  - held and retained bytes per segment in `O(1)`;
  - the per-(file, segment) drop ranges (at most eight, merging the smallest gap).
- **Instrumentation:**
  - comparison counters for the RFC 1 §9.7 "index cost" and "report cost" checks;
  - a bytes-per-entry check (≤ 56 at 10⁶ entries).

Fuzz: operation sequences against the reference model. Candidate subtasks: B-tree, file
index, span query, retained set, markers, precedence, counters and limit, floor buckets,
extent bound, drop ranges, per-segment accounting.

Subtasks, numbered and named as their issues and the epic 4 document have them. The epic's man-days come from an earlier breakdown that grouped the work differently, so no subtask carries a figure of its own:

- T4.1 Ordered B-tree container (#3365)
- T4.2 Held-extent set for one file (#3366)
- T4.3 File index map and lock domain (#3367)
- T4.4 Precedence and counters (#3368)
- T4.5 Removal markers, `Since` and `Settle` (#3369)
- T4.6 Retained-extent set (#3370)
- T4.7 Change version and floor buckets (#3371)
- T4.8 Extent bound (#3372)
- T4.9 Per-segment held and retained bytes (#3373)
- T4.10 Drop ranges (#3374)
- T4.11 Order-independent rebuild builder (#3375)
- T4.12 Inspection read-out, memory check, model fuzz (#3376)

### Epic 5 — Segments, streams and accounting ⛔ (11 subtasks, A)

**Epic 5 estimate: 11 subtasks, 34.75 man-days.**

Epic 5 implements RFC 28 §2.2 and §2.4 (writing side), and RFC 1 §6's segment allocation,
§7.1's auto-retire mechanism, §7.3, §7.4 and §8.5. Its breakdown is
[rfc-1-journal-epic5.md](rfc-1-journal-epic5.md), which lists the RFC 28 rules it owns
and supersedes this section where they differ.

- **Segments:**
  - fixed cap, allocated whole;
  - ids rising above every id on disk;
  - several append streams;
  - writes split at the cap.
- **Spare pool:**
  - `.spare.tmp`, then rename, then directory sync;
  - pool target;
  - headroom and repack-reserve spares kept apart;
  - an immediate `spare` refusal and `spare_refusals`.
- **Seal and catalog:**
  - a seal waits for every append reserved below its marker; one that fails ends the segment instead;
  - seal marker, footer and trailer, written durably and at most once;
  - an early seal truncates the free tail, a full seal keeps the cap;
  - idle seal.
- **Retirement:**
  - recycle (close, rename to a fresh id, directory sync, zero the slots and sync);
  - unlink, with descriptors closed first;
  - ending a segment after any failed append, fresh or recycled.
- **Accounting:** `UsedBytes` at the cap until unlink. Retirement is idempotent and
  subtracts exactly once. A double retire logs at `Warn` and is counted.
- **Descriptors:** a per-process bounded cache that reopens on miss, with
  `segment_reopens`.
- **Storage guard:** a shared/exclusive guard per segment that is not reader-preferring.

**S3 needs the stream, the pool, the seal, the roll and the end event:** epic 6's subtasks
before S3 need the seal's sync, the headroom and the hand-off of a failed segment.

### Epic 6 — Durability and loss (9 subtasks, A)

**Epic 6 estimate: 9 subtasks, 42 man-days.**

Epic 6 implements RFC 1 §5 and §3.8.

- **Sync:**
  - `Sync(ids…)` with group commit, one sync covering every waiter on the stream (the
    counted check is at most one sync per four writes);
  - one sync behaviour for every share (RFC 1 §5.2): a 1 s timer per stream, on the virtual
    clock, and no sync policy to set, so epic 1's `SyncPolicy`, `SetSyncPolicy` and `Share`'s
    policy argument are removed;
  - no `Sync` waits on a directory sync: every segment records go to is a spare whose
    entry is durable before it is taken (RFC 28 §2.2; epic 5's D6);
  - the §5.1 ordering rules: this epic publishes which records are durable, and epics 5 and 9
    assert the rules on it before an unlink or a drop;
- **Failed-sync windows:**
  - while the journal runs, never append to, or seal, a failed segment (recovery at the
    next open treats it as RFC 28 §2.2 and §3.3 say, epic 7);
  - re-append with the original numbers, only from an in-memory copy or a re-read that
    verifies against the checksum kept at write time;
  - header-only records are re-appended, except in a read-only journal, where they are
    undone with the window (RFC 1 §5.4);
  - or fail the window, with unsynced loss records;
  - a superseded record is kept until its superseding write syncs (retained);
  - each failed window is reported once per file, and does not wedge the file;
- **Read-only** (RFC 1 §5.4), its own subtask:
  - entered when a call fails with `EROFS`, or when a sync or append fails in the spare
    a stream took to leave a failed segment before any sync in it succeeded;
  - sticky until reopen: appending calls fail at once with `ErrJournalReadOnly` and take
    no spare, `ReadAt` keeps serving, and `report` stays in memory; the open window is
    failed with no loss record appended, raising the loss generation, and its header-only
    records are undone in memory, every `Sync` waiting on one failing with
    `ErrJournalReadOnly`, as §5.4 specifies (a loss record's drop is the one undo that
    stands);
  - the failed records' sequence numbers kept per directory in the process, for the
    next open to drop (epic 7);
  - every 30 s, a probe runs open's Appendix A checks and, only if they pass, makes one
    spare, kept for the reopen; `journal_read_only` names a failed check.
- **Corruption on read** (RFC 28 §3.3), since epics 8 and 9 call it outside recovery, and epic 7 inside it: a record
  that does not verify has its extents dropped, never served or replaced by zeros, and is
  a loss event telling an offloaded extent from a dirty one, unless another copy with its
  sequence number verifies; then the bad copy is damage reported with its segment, and no
  loss record is appended. A segment holding unreadable records is reported in
  `DamagedSegments` (RFC 1 §3.7). Pending: the loss named for a header that does not
  verify (#3449), a read failing with `EIO` (#3440; #3511 keeps such a record held and
  reports its segment apart).
- **Loss handling:**
  - loss records, synced vs unsynced, with their precedence;
  - the loss event ring with sequence numbers;
  - the loss generation, monotonic per directory within a process and raised before the
    failing `Sync` returns.
- **Metrics:** `syncs`, `sync_failures`, `sync_reappended_bytes`, the `SyncDuration`
  histogram, `LastSyncError`, the read-only state and `journal_read_only`.
- **Span:** `sync`.
- **Counted check:** the mixed-durability check.

### Epic 7a and 7b — Recovery and identity (A)

**Epic 7a estimate: 15 subtasks, 53.5 man-days.**

Epic 7a is broken down in [rfc-1-journal-epic7a.md](rfc-1-journal-epic7a.md). Epic 7b is not broken down and is estimated under its own heading below.

Split in two. [Epic 7a](rfc-1-journal-epic7a.md) reopens a journal after a clean exit or a
crash, and is the `Open` the journal-only engine calls; epic 7b is the rest, as epic 7a's §1.2
names. The scope below is the whole epic.

Epic 7 implements RFC 28 §3 and RFC 1's `Init`, `Open` and `Restamp`. Epic 8 delivers a minimal
`Init` and an `Open` of a directory with no segment before S3 (its T8.15); epic 7 extends `Open`
with recovery and owns the rules below that need a segment on disk.

- **Identity and attach rules** (the ones that need no segment on disk, `Init`'s refusal of a
  non-empty directory, the platform refusals and `Open`'s `expect` checks among them, are epic
  8's T8.15; epic 7 keeps them working once `Open` recovers):
  - `Open` ignores a `format.tmp` (RFC 28 §2.1);
  - open fails on a `format` file that does not verify or whose version it does not
    recognise, a segment whose version it does not recognise or that is newer than its
    `format` file, and a verifying header of a kind its format version does not define, in
    any range; none is upgraded, repaired or skipped (RFC 28 §2.1–§2.3). A footer of an
    unrecognised version is only "no footer" (RFC 28 §2.5);
  - a directory holding a segment but no `format` file fails with `ErrUnidentified`
    (RFC 28 §3.4);
  - `Init` and `Restamp` sync the directory after writing the `format` file, before they
    return (RFC 28 §2.1);
  - `Open` never creates, and checks `expect`;
  - `expect` = 0 fails with a diagnosis naming the identity and installation ID;
  - `Restamp` rewrites only the matching identity;
  - an orphan is unlinked only if the journal is certain it wrote it, and only after the
    age gate; a name it could not have produced is never unlinked, any other file it does
    not recognise is left alone, and a `.spare.tmp` is unlinked (RFC 28 §2.1, §2.2,
    §3.4);
  - foreign segments are reported and left alone;
  - a segment whose header does not verify has its records attached on their own
    checksums; unless a successor names it, it is treated as one that could have been
    open at a crash, and its header counts as damage (`DamagedSegments`) only where
    something proves it synced, otherwise as torn (RFC 28 §3.1).
- **Rebuild:**
  - by catalog or by scan, giving **identical** indexes, consulting nothing outside the
    journal, not requiring a clean exit, and always scanning the active segments
    (RFC 28 §2.4, §3.1);
  - a record wholly covered by a release, a removal or a synced loss that outranks it, or
    of a forgotten tag, is not held, and recovery neither verifies nor reports its payload
    (RFC 28 §2.3);
  - no second durable index or log of the catalog (RFC 28 §2.1, §2.4);
  - in any segment order, concurrently;
  - markers start unsettled, and the floor buckets rebuilt at the highest version on disk
    or in the floor (RFC 28 §3.1);
  - each held write's `Over` rebuilt from the records it superseded, so `Since` after a
    reopen yields the runs it yielded before the crash (RFC 1 §3.10). Acceptance and test:
    RFC 1 §9.4's "`Since` yields `Over` after the superseded write left the index" in its
    reopen half, red in `known.yaml` until here, and catalog and scan rebuilds giving the
    same `Over`;
  - retained extents rebuilt from hold, unhold, stamp and offloaded records;
  - loss records re-entered in the ring as "found at open";
  - forget records applied;
  - records a read-only journal failed earlier in this process dropped, each with an
    unsynced loss record and no new event (RFC 1 §5.4).
- **Tail handling:**
  - torn tail vs corruption (RFC 28 §2.2, §3.3): a torn tail exists only in a segment that
    could have been open at a crash (a stream's newest, or one no successor names), after
    its last verifying record; neither it, nor a torn slot (a bad record before a later
    verifying one, not proven synced), nor a zero slot stepped over is reported as
    damage. A verifying seal marker proves every record before it synced, so a bad record
    or zero slot before one is corruption. A bad record in any other segment, a bad
    record or zeros below a later verifying record's synced-through offset, and a missing
    or bad seal marker in a segment named as a predecessor are corruption. A bad seal
    marker no successor names is part of the torn tail. Pending: zeros at a stream's tail
    with no later record (#3405);
  - a torn tail truncated at its start, made durable and sealed, unless its sync fails in
    this open (then its segment is a failed one, never sealed; RFC 28 §3.1); a torn slot
    before a verifying record, a torn header, or a failed append's slot found again ends
    the segment instead: truncated the same way, never sealed (RFC 28 §3.1, §3.3);
  - the unproven tail is fsynced, re-read with direct I/O, and re-appended from the repack
    reserve on failure; if its sync fails, its segment is a failed one (RFC 28 §3.1);
  - then, before the journal serves, each segment recovery ended is emptied in RFC 28
    §3.3's order: loss records synced first, live records and their loss records
    re-appended whole under their numbers into a sealed spare (if its sync fails, once
    more into another spare; a write or sync failing there too, the second refusal in a
    row, or no spare to be had, fails the open and leaves the ended segment in place), a
    record whose copy already verifies skipped, then the segment unlinked and the
    directory synced.
- **Corruption** (RFC 28 §3.3), the recovery half: torn vs corrupt, a refusal confined by
  the catalog or by resynchronising in a scan, and corruption found while rebuilding. The
  rule itself, a record that does not verify being dropped, never served or replaced by
  zeros, and told as a loss event, is epic 6's, which this epic calls.
- **Offload state:** rebuilt from offloaded and unmark records only. The stale rule drops
  content older than the reported range.
- **Counters:** the next sequence and version exceed everything on disk and the floor.
  Over-bound indexes still open.
- **Spares** (RFC 28 §3.1): a segment is re-adopted as a spare, never as an orphan, only
  under a name this journal produces, with no header naming another journal (checked
  first, so a foreign segment is never zeroed) and no record header verifying anywhere in
  it, no seal marker verifying and no successor naming it. Its size, and its allocation
  where the platform reports it, are checked, and one that fails is unlinked and made
  again; its header and trailer slots, if not zeros, are zeroed and synced before a stream
  takes it. Open syncs the directory once before any re-adopted spare is taken, and fails
  if that sync fails (RFC 28 §2.2, §3.1).
- **Tag conflicts:** a `FileID` rebuilt under two tags is refused through either tag and
  named in `TagConflicts` until one of the tags is forgotten (RFC 1 §3).
- **Inspection and verify** (RFC 1 §4.4): read out the index, per-segment accounting, and
  a report-only verification. Repair is a separate, explicit action.

Metrics: `Recovery` (catalog vs scan count and duration), `RejectedSegments`,
`DamagedSegments`, `corrupt_extents{outcome}`, `stale_extents`, `torn_tails`, and the
scanner's `scan_resyncs` folded into `Stats`. Span: `open`, with child
spans per phase. Also the J6, J7 and J9 benchmark harnesses (RFC 28 §4.3), recorded but
not gated.

### Epic 7b — Recovery and identity: the rest

**Epic 7b estimate: planned after S4.**

Its scope is in epic 7a and 7b's section above, less what epic 7a's document takes.

### Epic 8 — Data path and capacity ⛔ (15 subtasks, B)

**Epic 8 estimate: 15 subtasks, 60.75 man-days.**

Epic 8 assembles epics 4–6 into the public API's core (RFC 1 §3–§3.2, §3.4, §3.6, §3.7,
§3.10, §6, §8).

- **A minimal `Init` and `Open`** for S3: `Init` of an empty directory (refusing a non-empty one,
  a `format.tmp` aside, and what epic 3's Appendix A probes reject), and `Open` of one that holds
  a `format` file and no segment (refusing `expect` zero, another identity, and a directory with
  neither a `format` file nor a segment), so the conformance suite runs on the public API from
  S3.

- **Journal and handles:**
  - `Share`, which raises the counter above the share's floor;
  - `Handle.Close`, which waits for in-flight calls;
  - **a file is its share's** (RFC 1 §3): a call that appends a record of an untagged
    file claims it for the handle's tag, and the check and the claim are one step under
    the file append domain with the file index held for the write. A call naming a file
    under another tag is refused with `ErrOtherShare`, naming both tags, and serves,
    appends, changes and offers nothing of it. A read claims nothing. A file keeps its
    tag while any record of it remains, even after its index entry is dropped.
- **Core operations:**
  - `WriteAt`: the version is assigned inside the file append, and an extent is published
    only after its record is written;
  - `ReadAt`: an exact `missing` list, an untouched buffer, `held` versions, `asOf`; a
    payload that fails its check is never served (RFC 28 §2.3), and the record header a
    read finds is checked against the catalog entry that sent it there (RFC 28 §2.4); a
    record that fails either is handled by epic 6's corruption rule (RFC 28 §3.3);
  - `Fill`: the absence check is atomic with the write, it refuses when older than the
    file or its bucket, and it sets the offloaded bit. It is **not** a write path, so it
    has a separate entry point;
  - `asOf`: a write holds its file's append domain from drawing its version until the
    index has it, and a read takes its `asOf` under that domain, no later than it
    resolves its extents (RFC 1 §8.4), so a `Fill` from that read is refused over a
    change it did not see;
  - `Truncate`, `Deallocate`, `Delete`, `CloneTarget`, with markers;
  - `Since` and `Settle`, with a write's modification time read from its record when
    `Since` yields it (RFC 28 §2.3, §2.4), and its `Over` (RFC 1 §3.10; epic 8's R112);
  - `Extents`, `Files`, `DirtyFiles` (O(dirty files), no walk).
- **Capacity:**
  - atomic reservation against the share limit and the journal maximum;
  - `Reserve` and `Reservation`, covering pieces, footer entries, index entries, versions
    and spares;
  - headroom and the below-half rule;
  - the repack reserve;
  - immediate, named, I/O-free refusals.
- **Concurrency:**
  - the file append domain: writes to one `FileID` are serialised (RFC 28 §2.2), from the
    version draw until the index has the extent, over epic 5's append streams;
  - the five lock domains and their total order, with a lock-order recorder in tests;
  - no I/O under the file index;
  - shutdown.
- **`Stats` aggregation:** served from counters, keeping the documented inequalities, with
  the per-share breakdown.

Metrics: `written_bytes`, `filled_bytes`, `fill_refused`, `reservation_refused`,
`headroom_draws`, `index_refusals`, `TagConflicts`. Spans: `fill`, `reserve_refused`.

### Epic 9a and 9b — Offload, reclamation, holds and tags (B)

**Epic 9a estimate: 12 subtasks, 43.5 man-days.**

Epic 9a is broken down in [rfc-1-journal-epic9a.md](rfc-1-journal-epic9a.md). Epic 9b is not broken down and is estimated under its own heading below.

Split in two. [Epic 9a](rfc-1-journal-epic9a.md) is retirement, `Repack`, `Forget` and
`Strand`, which the journal-only engine calls; epic 9b is offload, `Release` and snapshot
holds, as epic 9a's §1.2 names. The scope below is the whole epic.

Epic 9 implements RFC 1 §3.3, §3.5, §3.11, §7.1–§7.2, and the tag lifecycle of §3.

- **Offload:**
  - `Offload` and `OffloadMany`;
  - a frozen `Offered` reader that verifies whole payloads before returning any byte;
  - `limit` with artificial ends;
  - `widen` neighbours;
  - `report` marking block by block in O(k log n);
  - partial success honoured;
  - unoffered reports rejected;
  - a removal during an offer does not interrupt it;
  - pin bounds (64 per offer, 256 journal-wide);
  - no pin on a segment under repack.
- **Marking and release:**
  - `MarkOffloaded` and `Unmark`, with the below-half rule;
  - `Release`, all-or-nothing, with release records;
  - auto-retire of segments that are no longer held, once their records are durable.
- **Repack:**
  - selection by live payload, within scope;
  - verify the whole source;
  - copy only the live parts, coalesced;
  - copies get a new sequence number, carried header-only records keep theirs;
  - a segment holding unreadable records is not selected while it backs held extents it
    cannot produce (RFC 28 §3.3);
  - a failed segment is a repack candidate only once its window is resolved, and is
    unlinked, never recycled, after repack carries forward what was synced into it
    before the failure (RFC 28 §2.2, RFC 1 §5.3);
  - drop decisions per extent by version, decided after the pass's copies;
  - ordering: copy, then sync, then repoint, then unlink;
  - a removal record whose retention counted a segment is kept until that segment's
    unlink is durable (RFC 28 §2.2);
  - copies draw on the reserve;
  - divisible and not starved;
  - `freed` reported only once durable.
- **Snapshot holds:**
  - `Hold`, `Unhold`, `Stamp`, `Held`;
  - retained-extent lifetimes;
  - `Superseded` in offers.
- **Tags:**
  - `Forget` (one durable header-only record, refused while a handle is open, idempotent),
    which also releases the files the tag claimed and clears its `TagConflicts` entries;
  - `Strand` (in-memory, excluded from serve, evict and offer).

Metrics: `offered_bytes`, `marked_bytes`, `released_bytes`, `freed_bytes`,
`repacked_bytes`, `PinnedSegments`, `DropRanges`. Spans: `offload_pass`, `repack_pass`.

Run once this epic lands, because each calls `Offload` or `Release`: J4, J5 and J8 (RFC 1 §9.6), the
`Offload` and `Release` steps of epic 12's model alphabet and of its soak's load, and the pin
bounds (64 per offer, 256 journal-wide), settled by measurement.

### Epic 9b — Offload, release and holds

**Epic 9b estimate: planned after S4.**

Its scope is in epic 9a and 9b's section above, less what epic 9a's document takes.

### Epic 10 — The start check (4 subtasks, 7.75 man-days, A)

**Epic 10 estimate: 4 subtasks, 7.75 man-days.**

Broken down in [rfc-1-journal-epic10.md](rfc-1-journal-epic10.md). The initialisation step
(`journal.Init`, `RecordJournal`, the re-run after an interruption) is the RFC 23 plan's epic 5,
T5.4, which runs the store's `Init` first, so no device ever names an installation without a store
and the earlier "wipe of devices left by an interrupted step" is retired. `dfs start` is that
plan's epic 3, T3.9, whose R3 refuses only a v1 `controlplane.db`; epic 10 refuses a pre-journal (v1) local
layout under a device, beside the store directory or under v1's default root, and makes `kvstore.Init` refuse a v1 Badger store; `controlplane.db` stays T3.9's. `RecordJournal` and the `JournalID` lookup
exist in the store; the step is their caller.

#### No upgrade from v1

Every storage-v2 installation is fresh. There is no migration from v1: existing installations stay
on v1 releases. If there is demand, a migration tool is written later as its own piece of work,
with its own RFC, spanning the metadata store (RFC 6, 7, 16), the remote tier (RFC 4, 5), GC and
backups (RFC 9, 26) and configuration (RFC 13, 15), not only the journal.

### Epic 11 — The engine on the RFC 16 store (superseded)

**Epic 11 estimate: 0 subtasks, 0 man-days.**

Not broken down, and not built by this plan. The engine, the composition root, the version fence and
the store contracts are [the RFC 8 part-1 plan](rfc-8-journal-only-engine-plan.md)'s, built by rif's
team. The offload wiring, salvage, the system e2e rows and the `Content` conformance run are RFC 8's
second part (§6.1). The number is kept so older documents still read: wherever one of this plan's
documents says "epic 11", it means that engine work. The journal's exports are epic 13.

### Epic 12 — E2E green 🔀 (8 subtasks, 23 man-days, team)

**Epic 12 estimate: 8 subtasks, 23 man-days.**

Broken down in [rfc-1-journal-epic12.md](rfc-1-journal-epic12.md). State: `test/journal/known.yaml`
holds 185 entries at `9efa0702f`, after 7a's reopen landed, and `test/engine/known.yaml` another 26. 114 of the journal's fail on a 7b or 9b call and stay listed with a recorded decision. 53 are other rows the reopen no longer masks, which T12.1 classifies by test name: most are 9a's, 7a's or 7b's. J4, J5, J8, the model's `Offload` and `Release` steps and the
soak's offload load are epic 9b's (§5, epic 9).

### Epic 13 — The journal's exports (4 subtasks, 14.75 man-days, B)

**Epic 13 estimate: 4 subtasks, 14.75 man-days.**

Broken down in [rfc-1-journal-epic13.md](rfc-1-journal-epic13.md). What RFC 1 §3.9 and §3.7 require and
nothing else builds: the `journal_` series over the journal's full `Stats`, the adapter from the
engine's tracer to the journal's, and `Stats` served without a walk or a write lock, which means none of the twelve locks it shares with writes.

---

## 6. Risks and open points

- **Stage 3 of #3119 split (E11 superseded).** The engine is rebuilt on the RFC 16 store
  behind `engine.Deps` — there is no bridge into the v1 engine — but stage 3's first part,
  the journal-only engine, is the [RFC 8 part-1 plan](rfc-8-journal-only-engine-plan.md)'s,
  built by rif's team, and not this plan's epic 11. The offload half of the old E11 is
  RFC 8's second part, not yet planned; until it is, no epic of this plan owns it (§5,
  epic 11; §6.1).
- **The system scenarios wait on the part-2 plan and on stage 2.** Under route B, NFS and
  SMB reach v2 only through `vfs.Filesystem` and the adapters moved onto it, and the rows
  about offload (cold reads, eviction under pressure) also need the part-2 engine, so
  nothing turns a protocol scenario green before both exist (S5).
- **E10 and the engine depended on #3120.** The metadata RFC 1 assumes (installation ID,
  share tags, the durable version limit, the derived version floor, `Applied`) comes from
  RFC 16's store, which [#3120](https://github.com/cubbit/dittofs/pull/3120) implements.
  It has landed on `feat/storage-v2`, so nothing waits on it any more (§3.3).
- **There is no upgrade from v1.** Storage v2 serves new installations only. A migration
  tool, if demand calls for one, needs its own RFC (E10, "No upgrade from v1").
- **Scenarios that need a host we don't have.** `errors=remount-ro` on ext4, XFS
  speculative preallocation (accounting follows the cap) and disk hot-removal mid-write
  need special hosts, and nothing in this plan provisions them. They stay out of the
  system e2e suite until one exists.
- **An RFC 28 format change still open.** #3405 (proof that a tail slot was written)
  changes the bytes, so it is settled before epic 3 freezes the format.
- **Background scrub**: declined on a single node, so content is verified only when it
  is read (RFC 28 §5); whether a replica scrubs is RFC 10 §16's.
- **Segments vs staging files** (RFC 28 §2.6) is gated by benchmark J9. This plan assumes
  segments. A J9 result that overturns that reopens epics 3, 5 and 7 — reachable only once a
  staging-file design is measured, the deferral §6.1's row tracks.
- **Cluster-only items** (RFC 10 replication, a non-zero epoch, the `generation` field,
  extension kinds 128+) are out of scope. The format reserves them, and the tests assert
  that they are refused.
- **Salvage** depends on RFC 5's master key and RFC 26's recovery import. Where those are
  missing, RFC 8's second part implements the export path and its failure condition, and
  records what is stubbed.
- **Proposed constants** (256 MiB segment cap, 1 s sync bound, 64/256 pin bounds,
  65,536 headroom records, 4,096 floor buckets, 30 s / 16 MiB idle seal) are implemented
  as named constants with their RFC `decision:` notes, to be settled by measurement: the
  segment cap, sync bound and idle seal in epic 12's T12.7, the pin bounds in epic 9b, and
  the rest left as proposed until a benchmark moves them.

### 6.1 Deferral ledger

What this plan knowingly does not build. Each row indexes the section that defers it.

| Deferred | Why | Owner | Trigger |
| --- | --- | --- | --- |
| A migration tool from v1 (E10, "No upgrade from v1"; §6) | storage v2 serves new installations only; a migration spans the metadata store, the remote tier, GC, backups and configuration, not only the journal | unowned (its own RFC, none yet) | demand for one |
| System scenarios that need a special host: `errors=remount-ro` on ext4, XFS speculative preallocation, disk hot-removal mid-write (§6) | nothing in this plan provisions such hosts | unowned | a host that provides them exists |
| Background scrub (§6) | declined on a single node: content is verified only when read (RFC 28 §5) | RFC 10 §16, for a replica | replication |
| Cluster-only items: RFC 10 replication, a non-zero epoch, the `generation` field, extension kinds 128+ (§6) | out of scope; the format reserves them and the tests assert they are refused | RFC 10 | the cluster stage |
| The open's emptying of a segment the open leaves unsealed or failed that holds failed-list records past the open reserve (RFC 1 §6, the open reserve) | the emptying takes sealed segments only; an unsealed one stays whole with its failed records, which needs the open to seal it before it copies | unowned | a read-only reopen past the reserve whose failed records sit in a segment the open does not seal |
| Salvage: the export, its sealing and the recovery import (§6) | RFC 5's master key and RFC 26's recovery import may not exist; RFC 8's second part builds the export path and its failure condition and records what is stubbed | RFC 8's second part, RFC 5, RFC 26 | when each lands |
| The old E11's offload half: the engine wiring of `Offload`/`report`, `Fill` and `Release`+`Repack`, and the system e2e rows (§5, epic 11) | stage 3's first part took only the journal-only engine, and RFC 8 part 1 leaves these out by design; its T9.2 owns the engine's `Content` run in part 1 | RFC 8, its second part (no plan yet) | that plan is written, once 9b has landed |
| The journal's alert rules (RFC 1 §3.9: any `data_loss`, a growing `OldestDirty`, `RemovalMarkers` growing) (§5, epic 13) | the repository has no alert rules; the series they read ship in epic 13; RFC 25 has no plan | unowned (no plan lists them) | an alert-rule plan exists |
| API and `dfsctl` journal stats, per device and per share (§5, epic 13) | RFC 1 requires metrics, not an API; no RFC specifies the route and the RFC 23 plan has no journal-stats item | unowned (no plan lists it) | RFC 23 adds a journal resource |
| Journal configuration keys: share-to-device placement, per-share limit, `ExtentLimit`, `DescriptorLimit`, `headroom_records` (§5, epic 11) | the node passes no journal settings: `content` opens journals on the defaults until `Apply` forwards them; the RFC 13 plan names only `salvage.path` | unowned (RFC 13's plan and RFC 8's `Apply` do not list them) | the node first applies configured journal settings |
| Fuzzing beyond the seed corpus (RFC 1 §9.1) (§5, epic 3) | RFC 29 defines no fuzz tier; the seed corpora run in every `go test` | unowned (RFC 29 lists no fuzz suite) | RFC 29 adds a fuzz tier |
| The daily run of J1 to J3 (RFC 1 §9.1): the benchmarks are registered `manual` (§5, epic 12) | no machine is provisioned as a reference runner; the engine's benchmarks are `manual` for the same reason | unowned (RFC 29 §4.10's manual suites do not include them) | a reference runner exists |
| The staging-file shape of J9 (RFC 28 §2.6, §4.3; §5, epic 7b, whose T7.21 runs the segments shape only) | nothing builds a staging-file design that provides everything RFC 28 §2.6 lists | unowned (no plan lists one) | a staging-file design is proposed for measurement |
| Hold and unhold records' narrow liveness rule (RFC 1 §7.2: live while the hold they record is, not the journal's life; tracked by #7314) | T9.17 landed the records, always pinned for now; the narrowing needs the index to say which cut a record still decides | epic 9b, whose closer lands it first | before any snapshot workload or soak grades the branch's retention |
