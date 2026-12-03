# Epic 14: filesystem service v2 benchmarks and stress scenarios

**Sources:** [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §8 (the benchmarks paragraph, its tier table and
the Suites paragraph) and §4.5 (no copies on the data path); [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md)
§2 (R10, R11), §4.3 (tiers), §4.5 (the dedicated host), §4.6 (Metrics), §4.7 (known failures),
§4.9 (adding things), §4.10 (benchmarks and long runs) and §4.11 (test doubles); the
[RFC index](../docs/internals/rfcs/rfc-index.md)'s "Test tiers" (what must not stand in, a check
that did not run, no timed check per change, recording results), which RFC 29 §4.10 cites, and its
"What the storage RFCs need from the harness" (item 1). The issue this epic answers is #5483.
**Track:** the team.
**Owner:** rif (Radu), who owns #5483; the subtask issues of Step 6 are assigned to him.
**Epic 14 estimate: 11 subtasks, 29 man-days.**
**Depends on:** pieces 8 and 10 of RFC 17's implementation, on `develop`: the data path, grants
and recalls the runs drive. The node's wiring in `internal/node/content` (#5828, the package
#5483 calls `enginewire`), which the composition calls as the node does. RFC 8's epic 10, merged:
`engine-soak`, whose crash coverage this epic leaves where it is, and `engine-bench`, whose
on-disk composition this epic moves onto the node's wiring and shares (D2). Admission's caller cache
and its benchmark (RFC 18's plan's epic 3, #5389; #5407), which T14.7 runs in the cells. For
T14.11 alone: RFC 21's plan's S7, the node serving NFS.
**Blocks:** nothing in RFC 17's implementation. The NFS layer reuses T14.1's scenarios through a
mount; T14.11 runs them there.

---

## 1. Goal

Epic 14 puts the filesystem service under load on the stack the node ships, and measures it. It
builds RFC 17 §8's benchmarks, which nothing runs today, and the stress scenarios #5483 asks for,
written once against a small driver so that an NFS mount runs the same scenarios later. §3 numbers
each obligation the RFCs place on the epic and names the subtask that meets it.

**At the end of the epic:**

- seven scenarios (a tree, large sequential writes, many small files, overwrite and truncate,
  rename and remove churn, N clients in parallel, a restart then every file checked) run against
  one driver contract in `test/stress`, checked against a model, over a local directory in `unit`
  and over the service in `vfs-stress` on every pull request;
- the service they run over is composed as `node.New` composes it, through `internal/node/content`,
  on a real directory with an on-disk store and the wall clock, by one factory that B5, B7 and B9
  run over too;
- RFC 17 §8's per-operation, overhead, contention, admission and recall benchmarks, and the
  scenarios at the full scale, run once per change as a smoke test, nightly on the dedicated host
  with their figures in `dt history`, and by hand in `vfs-bench`, the manual tier;
- every run records throughput, the p99 of each operation and the heap, and fails only when the
  files differ from the model or a call errs, never on a figure;
- the payload allocation gate holds the service to RFC 17 §4.5 in a non-race option of `unit`;
- the first runs on the dedicated host are written up as the journal's are, with the baseline
  committed and a follow-up issue for each bottleneck found;
- once the node serves NFS, the same scenarios run through a kernel mount in an e2e option of
  their own.

### 1.1 In scope

§3's requirements, through §6's subtasks: the driver contract, the model, the path driver and the
seven scenarios; the composition and the VFS driver; the short run and its known file; RFC 17 §8's
benchmarks and the scenario benchmarks; the suite, its smoke and nightly cells and the payload
allocation gate; the first recorded runs, the baseline and the report; the mounted run.

### 1.2 Out of scope

- RFC 17 §8's cluster benchmarks: the gateway's overhead, local and over the network transport,
  and quota reservation under `k` primaries. The cluster stage owns them: the first row of the
  deferral ledger of RFC 17's implementation plan (its §6.1), which this document's pull request
  extends to name them.
- The comparison after every merge with the stored baseline. T14.10 commits the baseline; the
  step that reads it is RFC 29 §4.10's, a row this document's pull request adds to that ledger.
- RFC 17 §8's long model runs (the model of lock, write, open and unlink, 10⁴ interleavings
  nightly, and the manual long runs): a row this document's pull request adds to that ledger. The
  model itself is V7's.
- §8's fuzz targets past their seeds: that ledger's existing row.
- A protocol benchmark importing the composition's factory. The factory is a test file of
  `internal/vfs/integration`, which no adapter package can import; exporting it waits for a
  protocol benchmark that subtracts the service's figure: a row this document's pull request
  adds to that ledger (R1).
- The cached admission's own benchmark: it exists (`caller-cache-bench`, #5407). T14.7 only runs
  it in the smoke and nightly cells.
- Crash restarts of the production composition. A power loss is simulated only below the
  journal, on its crash seam, which `engine-soak` drives (RFC 8's epic 10, T10.1); this epic
  restarts cleanly (D6).
- Fixing what the runs find. Each bottleneck and each scenario that fails gets an issue, owned by
  the component it is in (D10); this epic files them and fixes none.
- The NFS layer's own benchmarks and soak (kernel mounts under `fio` and untar, `nfs-night`
  against knfsd): RFC 21's epic 16, its T16.13.
- The scenarios through an SMB mount. No RFC asks for it; the path driver serves any mount.

### 1.3 Names used here

- **Pieces 1 to 13**: the units RFC 17's implementation plan builds the service in, before epics
  were its unit. Piece 8 is the data path (`Write`, `Read`, `Commit`), piece 10 locks, grants and
  watches (`AckRecall` among them), piece 12 the test doubles (`contenttest`, `memory.New`).
- **Epic 14**: this document, the plan's first unit numbered as an epic; it takes number 14, after
  piece 13 (§9 point 2).
- **The stages of #3119**: the programme RFC 17's implementation is stage 2 of; stage 3 is the
  engine, stage 5 moves the adapters onto `vfs.Service`. **The cluster stage** is RFC 17 §9's
  cluster slice: the gateway, `Serve` and the multi-node tier.
- **S7**: RFC 21's plan's synchronisation point "the node serves NFS", when `dfs` serves NFS from
  the node.
- **RFC 21's epic 16**, E2E green: the NFS layer's end-to-end rows, benchmarks and soak; its T16.13
  is the nightly benchmark and the soak (`TestStressNFS`) in e2e's `stress` option.
- **RFC 8's epic 10**: the engine's first part's end; its T10.1 is `engine-soak`, its T10.2 is
  `engine-bench` (B5, B7 and B9, RFC 8 §15.4's benchmarks), whose composition T14.2 moves onto
  the node's wiring.
- **J1 to J3**: RFC 1 §9.6's journal benchmarks, run by `journal-bench` and `journal-bench-data`.
- **The composition**: the service composed as `node.New` composes it, by the one factory in
  `internal/vfs/integration` that the scenarios, §8's benchmarks and B5, B7 and B9 share (T14.2,
  D2).
- **The VFS driver** and **the path driver**: the two implementations of T14.1's contract, over
  `vfs.Service` (T14.2) and over a directory (T14.1).
- **The small and full scales**: the sizes the scenarios and benchmarks run at (D3).
- **The reference box**: the RFC index's one named box that carries the benchmark series; here the
  dedicated host.

## 2. How the general rules apply

RFC 17's implementation plan predates the numbered general rules (§9 point 2). Its own rules for
every piece are the decisions D1 to D8 of [its §2](rfc-17-vfs-plan.md#2-decisions-to-settle), cited
here by number and title; the twelve rules every later plan adapts are cited from
[the template in `rfc-to-epic-plan`](../.claude/skills/rfc-to-epic-plan/SKILL.md#15-general-rules-for-each-epic),
with [`CLAUDE.md`](../CLAUDE.md) where it holds the rule. Neither is copied. This document's own
decisions are D1 to D12 of §4; the plan's are written "plan D1".

| Rule | Subtasks | How |
| --- | --- | --- |
| plan D1, Route B: the filesystem is built over the new store | T14.2 | the composition is built over `*kvstore.Store` on badger on disk; nothing of `pkg/metadata`'s old service exists on `develop` |
| plan D2, single node only | all | one node, no gateway; the cluster benchmarks are the cluster stage's (§1.2) |
| plan D3, the engine through `Content` | T14.2, T14.7 | the composition hands the real `*engine.Engine` as `Content`; the allocation gate uses `contenttest.Memory`, the in-memory `Content` its suite holds |
| plan D4, identity through a minimal real resolver | T14.2 | as `develop` now has it: `Deps.Identity` carries RFC 18's resolver, and the composition passes the real identity server over its store, `identitymem` (D2) |
| plan D5, packages as RFC 17 §2.4 lays them out | T14.1, T14.2 | the runs live in `internal/vfs/integration`, the test-only package B5, B7 and B9 already live in, outside §2.4's product layout, behind their own tag; the scenarios in `test/stress`, outside the product tree |
| plan D6, tests in §8's tiers, cheapest first | all | the model checks over a local directory in `unit`, the short run over the composition on every pull request, the long runs nightly and by hand; this epic adds the benchmark suite plan D6 says none runs |
| plan D7, the RFC moves with the code | T14.2, T14.6, T14.7 | each subtask that registers a suite edits RFC 17 §8's Suites paragraph in the same change (R20); T14.7 carries D7's wording of the data path's allocation bound |
| plan D8, what #3526 settled | T14.2, T14.6, T14.7 | every call the drivers and benchmarks make carries a `vfs.Call` |
| rule 1, independent unit tests ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | each subtask lands its tests: `test/stress`'s over the path driver on `t.TempDir()`; `internal/vfs/integration`'s over the composition, on `sim.TestClock` (kind 1) for the forced recall; the allocation gate's over `internal/vfs`'s fixture with `contenttest.Memory` (kind 2) |
| rule 2, fuzz tests where relevant | none | no parser: the scenarios are seeded sequences of client calls, and a failing seed is its own replay (D12) |
| rule 3, observability follows RFC 25 | T14.2 | no new metric, condition or span: the runs read none. The composition hands the service a metrics registry, as the node does |
| rule 4, profiling | all | every run is under `prof.Watch`, which fails on a goroutine, descriptor or heap left behind; the nightly cell keeps CPU, heap, mutex and block profiles for the report; the per-operation benchmarks report allocations, and the payload path has its gate (R3) |
| rule 5, public interface and internals ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | everything is driven and read back through `vfs.Service`, the layer adapters consume; no test reads the service's internals. The runs go without `-race`, which changes the timing they measure; `test/stress`'s own tests run in `unit` under it |
| rule 6, known failures shrink ([`CLAUDE.md`, "By kind"](../CLAUDE.md#by-kind)) | T14.2 to T14.5 | `vfs-stress` keeps `test/vfs/stress-known.yaml`; a scenario red at landing gets an entry naming its issue, and the change that turns it green removes it (R21) |
| rule 7, v2 ignores v1 | none | v1 is deleted on `develop` (#3645): there is nothing to import, and no comparison with v1 is made |
| rule 8, real dependencies for properties of those dependencies | all | the composition: the real journal on a real directory, badger on disk, real open state, the wall clock; the path driver over a real filesystem. The in-memory store and `Content` appear only in the allocation gate, where the property is the service's own (D8) |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T14.2, T14.5, T14.7, T14.9 | `decision:` markers at the composition (D2), the restart (D6) and the allocation gate (D7); `ponytail:` markers at the VFS driver's client (D5) and the full scale (D3); no epic, subtask or requirement ids in any comment |
| rule 10, a test must be able to fail | all | each test below names the change it catches; a benchmark fails on an erring call or a model mismatch, never on a figure (R16) |
| rule 11, a symbol is exported only if the RFC's interface uses it | T14.1, T14.2 | `test/stress` exports the driver contract because the NFS layer's run imports it (D1); `content.EngineDefaults` because the node and the composition both read it (T14.2). Neither is in a product package's surface |
| rule 12, each subtask creates only what it declares | all | a package lands with its first test, a suite with its first run, a cell's test group with its benchmarks |

## 3. Requirements and invariants

Every obligation RFC 17, RFC 29 and the RFC index place on this epic, numbered so that subtasks
and tests can cite them. Where #5483 asks for something no RFC requires, it is a decision of §4,
not a row here. Numbers are stable: a row added later takes the next free number in its group's
table, and a withdrawn one keeps its row.

**What §8's benchmarks measure**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | §8's benchmarks of service calls are driven by one factory, the composition's, so that a protocol benchmark built the same way measures the adapter's own cost as the difference. This epic meets it in construction: every service benchmark, the scenarios and B5, B7 and B9 run over that one factory. The factory is a test file no adapter package can import, so a protocol benchmark calling it waits on the ledger row that exports it (§1.2). D8 names the admission benchmark, whose comparison has no protocol counterpart | invariant | RFC 17 §8 (Benchmarks) | T14.2, T14.6, T14.7, T14.8, T14.9 |
| R2 | Per operation, nanoseconds and allocations per call: `GetAttr`, `Lookup`, `Read` and `Write` of 4 KiB and of 1 MiB, `Open`, and one `ReadDir` page | test row | RFC 17 §8 (Benchmarks) | T14.6 |
| R3 | `Read` fills the caller's buffer and `Write` takes the caller's: the service adds no copy of its own and no allocation on the data path, which D7 reads as none that grows with the payload | MUST NOT | RFC 17 §4.5; §8 (Benchmarks, "0 allocations on the data path") | T14.7 |
| R4 | The service's overhead against the direct store or engine call doing the same work, per operation | test row | RFC 17 §8 (Benchmarks) | T14.6 |
| R5 | Contention: N writers on one file, N openers on one file, and N creates in one directory, which the lock order and fold admission serialise | test row | RFC 17 §8 (Benchmarks) | T14.8 |
| R6 | A cached and an uncached admission, so the cache's key is shown to cost less than the checks it saves | test row | RFC 17 §8 (Benchmarks) | T14.7 |
| R7 | Recall latency: from a conflicting write to its acknowledgement; and, on the fake clock, from a conflicting write to a forced break at the break deadline | test row | RFC 17 §8 (Benchmarks) | T14.7 |

**Tiers and cells**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R8 | Per change, each benchmark runs for one iteration, as a smoke test | invariant | RFC 17 §8 (tier table); RFC 29 §4.10 | T14.6, T14.7, T14.8, T14.9 |
| R9 | Nightly, on the dedicated host, the benchmarks run and their figures are tracked: recorded for `dt history`, never grading the run | invariant | RFC 17 §8 (tier table); RFC 29 §4.5, §4.6 (Metrics), §4.10 | T14.6, T14.7, T14.8, T14.9 |
| R10 | The contention sweeps run in the manual tier | invariant | RFC 17 §8 (tier table); RFC 29 §4.3 | T14.8 |
| R11 | The nightly figures are read by `go-bench`: the cell is `format: exit` with a `tests` list, each test's `go test -bench` lines go to `{out}/{test}.txt`, at one GOMAXPROCS with no `-cpu` list and no benchmark name in two packages; a test with no benchmark lines is not run, and a `--- FAIL` line fails its test | invariant | RFC 29 §4.6 (Metrics) | T14.6 |
| R12 | The smoke and nightly runs are options of the benchmarks' suite, not suites of their own, and the component gets its group | invariant | RFC 29 §4.9 | T14.2, T14.6 |
| R13 | The allocation gate skips under `-race` and `-short` and runs in a non-race option of `unit` | invariant | RFC 29 §4.10 | T14.7 |
| R14 | The short stress run fits the pull-request tier's budget (p90 at most 20 minutes for the tier) and the nightly cell the nightly tier's (at most 4 hours), neither narrowed by `paths`; the short run is named in the plan job's select in `tests.yml`, so CI runs it | bound | RFC 29 §4.3; CLAUDE.md "By kind" | T14.2, T14.6, T14.9 |
| R15 | Not run is never passed: a run whose device directory is unset fails before it runs, and a cell that writes no benchmark lines, or a suite that runs no test, is not run | invariant | RFC 29 §2 (R10); RFC index "Test tiers" (a check that did not run is a failure) | T14.2, T14.6 |

**Results**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R16 | Performance is tracked, not gated: no figure fails a run, and no timed check runs per change | invariant | RFC 29 §4.10; RFC index "Test tiers" (no timed check per change) | T14.2, T14.6, T14.9 |
| R17 | Every result is recorded in absolute numbers, with the commit, the box (CPU, memory, device and the device's own raw figures), the operating system and filesystem with its mount options, and each row's concurrency; results from another box are compared only with themselves | invariant | RFC 29 §4.10; RFC index "Test tiers" (Recording results) | T14.6, T14.10 |
| R18 | The manual runs write the format the nightly cell reads, `go test -bench` lines that `benchstat` compares, so runs compare over time | invariant | RFC 29 §4.6 (Metrics), §4.10 (manual suites) | T14.6 |
| R19 | A stored baseline, which RFC 17 §8 has `benchstat` compare each merge's run with: measured on the reference box, and replaced only through a pull request with the commit and the box beside it. The step that reads it is RFC 29 §4.10's (§1.2) | invariant | RFC 17 §8 (tier table); RFC 29 §4.10; RFC index "Test tiers" (Recording results) | T14.10 |

**Suites and known failures**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R20 | RFC 17 §8's Suites paragraph names the suites, the group and the options that run §8's benchmarks and the stress run, and says which planned checks still have none; `dt docs --check` holds the names to the registry | MUST | RFC 29 §2 (R11), §4.9; RFC 17 §8 (Suites) | T14.2, T14.6, T14.7 |
| R21 | The short run's red tests are known failures: its suite names a `known:` file, each entry has a reason and a fix, a planned entry names its issue, a known failure that passes fails the run, and a skip that is no expected skip is not run | invariant | RFC 29 §4.7; CLAUDE.md "By kind" | T14.2, T14.3, T14.4, T14.5 |

**What may stand in**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | The figures and the scenarios' checks come from the service composed as production composes it, on a real directory with an on-disk store; never only from a harness that constructs it differently, or over an in-memory backend | MUST NOT | RFC index "Test tiers" (What must not stand in) | T14.2, T14.6 |
| R23 | No cache sits between a check and what it checks: after a restart the VFS driver resolves every path again, and the mounted run checks through a fresh mount | MUST | RFC index "Test tiers" (What must not stand in, its last bullet) | T14.5, T14.11 |
| R24 | The runs use only the doubles RFC 29 §4.11 allows: the real components beneath the service; the in-memory `Content` only as the verified kind its suite holds; the drivers, and the client that answers a recall, are the client side and answer nothing in place of a dependency; the forced recall's clock is an input | MUST NOT | RFC 29 §4.11; RFC 17 §8 (`Content` conformance) | T14.2, T14.7 |
| R25 | A failing seeded scenario keeps and replays its seed: its failure names the seed, a flag replays it, and it is never retried into green or quarantined | invariant | RFC index "What the storage RFCs need from the harness" (item 1) | T14.1, T14.4 |

R12, R14, R16, R17 and R19 are checked by their subtasks' acceptance criteria, not by a test that
can fail. R15 and R20 are held by the harness itself: `dt` grades a run with no results not run,
and `dt docs --check` fails a name the registry lacks.

**Key words and rows mapped elsewhere.** RFC 17 §8's cluster items (the gateway, quota under `k`
primaries) and its long model runs are §1.2's. Its integration tier's 10⁴ interleavings need a
model no piece has built yet (V7's). Its `Null` is for the adapters' gate and RFC 21's pipeline
benchmark, which this epic drives nowhere. The RFC index's rule that a proposed target is replaced
by measurement does not apply: RFC 17 §8 proposes no figure. Its rule that a regression past 10%
needs a recorded decision applies to the series after T14.10's first baseline, and the report
states it (D10).

## 4. Decisions this epic takes

- **D1, the driver contract: paths, standard library only, in `test/stress`.** #5483 names the
  operations: mkdir, create, write, read, rename, remove, readdir, fsync. The contract is those,
  plus what its own scenarios need: open (a file is written through a handle, as a client holds
  one, not reopened per call), truncate (overwrite and truncate), stat (the model's check) and
  close. A driver is addressed by slash-separated paths below its root, and a file through a
  `File` it returned. `ReadAt` follows `os.File.ReadAt`: a read that reaches the end of the file
  answers the bytes it read, fewer than asked, and `io.EOF`; the VFS driver turns `Read`'s `eof`
  answer into that, and `Check` relies on it. The package imports the standard library only (the
  heap figures come from `runtime`'s memory statistics), never `pkg/vfs`, so a mounted path
  implements it with `os` and nothing else, and it lives outside the product tree, where the NFS
  layer's e2e run imports it. Settled now because T14.11 and the NFS layer pin it: a change later
  is a change to every driver. No marker: the package doc states it. **Decided** on #7312, by
  both reviewers: this option, (a). Rejected: the same package in
  `pkg/vfs/vfstest/stress`, which puts a test package in RFC 17 §2.4's layout; a handle-based
  contract, closer to the service and further from a mount. Prior art: `fsx` (one file's reads,
  writes and truncates checked against an in-memory copy) and `fsstress` (random namespace calls),
  both run against a mount (from memory); v1's NFSv4 stress tests in `test/e2e`, deleted with v1
  (#4334), which called `os` on a mount.
- **D2, the composition is the node's data plane, through `internal/node/content`.** #5483 asks
  for the stack as `node.New` composes it; the RFC index forbids a differently built harness as
  the only path (R22). The composition calls what `node.New` calls, in its order: `kvstore` over
  badger on disk, `content.Compose` (open state and the engine's dependencies, the journal opened
  by `journal.Open` with the store's sync marks), `engine.New`, `Apply` with the node's engine
  defaults, `vfs.New` with a metrics registry and the clock, `content.Start` with the share bound
  by `content.Binding`, then the filesystem's `Start`; and in reverse, `Drain`, `Stop`,
  `content.Stop`. It differs where the node's other parts are not under test, and says so in a
  `decision:` marker at its constructor: the installation's and the share's records are made by
  `kvstoretest.NewFS`, `journal.Init` and `RecordJournal`, not by `dfs init` and the API; the
  identity server is `identitymem`'s, the real one with no secrets; no reconcile, adapters, API or
  sidecars run. The marker is withdrawn if `node.New` gains a data-plane row the composition
  lacks. The node's engine defaults move into `content` as `EngineDefaults`, so the two read one
  value. The factory lives in `internal/vfs/integration`, behind its own tag, and `engine-bench`'s
  `composeBench` moves onto it in T14.2: `content.Params.Journal` takes `benchJournalSettings`,
  and `kvstoretest.NewFS`'s opener already takes the `txnRecord` wrapper, so B5, B7 and B9 run the
  node's wiring too, and no third composition exists. A `_test.go` factory cannot be shared across
  packages, so every run that uses it lives in that package. **Decided** on #7312, by both
  reviewers: this option, (a), with rif's change to put the factory in
  `internal/vfs/integration` and move `composeBench` onto it. Rejected: the whole node through
  `nodetest`, whose reconcile and API would be in every figure and whose service only
  `internal/node/export_test.go` reaches; `engine-bench`'s composition as it stands, which opens
  the journal through code of its own and is what #5483 moves off. Prior art: `engine-bench`'s
  composition (RFC 8's epic 10, its D12); `internal/node/nodetest`, which runs the whole node on a
  test clock.
- **D3, two scales, chosen by `DITTOFS_STRESS_SCALE`.** The small scale runs on a hosted runner,
  under `t.TempDir()`, with the journal at two streams and 1 MiB segments and
  `journaltest.SuitableMount()`, as `nodetest` opens it (sixteen streams of 256 MiB would hold
  8.25 GiB of spares, more than a runner's disk, and the mount probe would refuse a `/tmp` on
  tmpfs); it is the short run's and the smoke's, which check the model, not figures. The full
  scale runs on `DITTOFS_BENCH_DIR`, a directory on the device under test, with the journal's
  defaults and its mount probe, as production opens it; it is the nightly cell's and the manual
  suite's, and the figures come from it alone (R22). Nothing offloads on `develop`, so everything a full run writes
  stays in the journal: the full sizes are set below the dedicated host's data drive, with a
  `ponytail:` marker naming that ceiling and raising them once the offload part composes. Prior
  art: the journal's `DITTOFS_BENCH_SCALE` (small and full).
- **D4, what a run records, and what it asserts.** Each scenario run records the bytes and
  operations per second, the p50 and p99 of each operation kind, the live heap after the run and
  the peak heap during it, and its seed. A test logs them; a benchmark reports them with
  `b.ReportMetric`, so `go-bench` and `benchstat` read them. Nothing asserts on them (R16): a run
  fails when a file or an entry differs from the model, when a call errs, or when a benchmark
  cannot run. A timing wrapper around a driver does the recording; it passes every call through
  and answers none, so it is no double. Prior art: B5's and B7's `p99-µs` metrics in
  `internal/vfs/integration`; `kvstoretest`'s benchmark's `writes/op`; J1 to J3.
- **D5, the VFS driver is an NFSv3-shaped client.** It writes through anonymous references, makes
  `Sync` a `Commit` of the whole file, keeps a path-to-handle cache that its own renames and
  removes update, and builds one `vfs.Call` per client, each a user granted read and write on the
  share. Opens, grants and recalls are left to the benchmarks that measure them (T14.6 to T14.8);
  the connected, sessioned client holding a grant that the recall needs is T14.7's, not this
  driver's.
  A `ponytail:` marker says so, and names the upgrade: an NFSv4.1-shaped profile with opens when a
  scenario must load open state. Prior art: `engine-bench`'s B5 to B9, which write through
  anonymous references; the Linux NFSv3 client's dentry cache (from memory).
- **D6, the restart is clean, after every file is synced.** The restart scenario syncs every
  file, then drains and stops the service, stops the engine and open state, closes the store, and
  builds everything again over the same directories, and the driver resolves every path again
  (R23). The check then asks only what RFC 8 promises for synced writes. What a crash does stays
  `engine-soak`'s, which simulates it below the journal; the production composition has no crash
  seam, and a process kill would test the kill, not the service. A `decision:` marker at the
  scenario names this and the evidence that would overturn it: a bug a clean restart cannot
  reach and the soak's seam cannot either. Prior art: `nodetest.Restart`; `engine-soak`.
- **D7, "0 allocations on the data path" means none that grows with the payload.** RFC 17 §4.5
  names the data path as the payload's: `Read` fills the caller's buffer, `Write` takes the
  caller's. Every call also admits its caller and reads the store, both of which allocate per
  call, so a literal zero for the whole call would forbid the store's own reads. The gate asserts that
  a `Write` and a `Read` of 1 MiB allocate as many objects as of 4 KiB, and bytes within a fixed
  allowance of them, over an overwrite of an existing range of `contenttest.Memory`, which stores
  in place; a copy of the payload breaks it at once. The per-operation benchmarks report the
  absolute allocations, tracked. A `decision:` marker at the gate names the reading and that it
  is withdrawn if RFC 17 §8 is amended otherwise. T14.7's pull request amends RFC 17 §8 to say
  so; until it merges, R3 cites this decision as the reading of §8. **Decided** on #7312, by both
  reviewers: this option, (a). Rejected: a literal zero per `Read` and `Write` over
  the in-memory dependencies, a burn-down of every allocation admission and the store's reads
  make, whose size cannot be known in advance; allocations reported with no gate. Prior art: the
  journal's `TestReadOfALargeRecordAllocatesFlat` in `unit/journal-index`; the adapters' gates in
  `unit/adapter-allocs`, which assert exact counts per call.
- **D8, where each benchmark runs.** Every benchmark that times a service call runs over the
  composition on the device, through one factory (R1): the per-operation, overhead and contention
  benchmarks and the scenarios on the wall clock; recall on the wall clock for its acknowledged
  leg, and on a `sim.TestClock` for its forced leg, a clock the composition takes as the engine's
  fixture already runs the real journal on one. Two checks run elsewhere, each for its reason. The
  allocation gate runs over `internal/vfs`'s own fixture, since it needs a `Content` that
  allocates nothing per byte to show the service's own allocations (`contenttest.Memory`, kind 2).
  The cached-against-uncached admission benchmark stays over admission's own fixture, where it
  already is (#5407): what it compares, a cache hit against a resolution, has no protocol
  counterpart to subtract. Prior art: the engine fixture, the real journal on a test clock;
  `caller-cache-bench`.
- **D9, the suites.** `vfs-stress`: `format: go-json`, `tier: pr`, `known:
  test/vfs/stress-known.yaml`, the tag `vfs_load` on `internal/vfs/integration`, which builds none
  of the package's `engine_conformance` files, no `-race`, blocking, in the plan job's select:
  CLAUDE.md's shape for a Go suite that may hold red tests. `vfs-bench`: `tier: manual`, `format:
  exit`, ten counts into `{out}/bench.txt`, with two options: `smoke` (`tier: pr`,
  `-benchtime=1x`, the small scale, `DITTOFS_BENCH_DIR` the cell's `{out}`, `blocking: { pr:
  false }`, in the select) and `nightly` (`tier: nightly`, `needs: [linux, host:dedicated]`,
  `metrics: go-bench`, one test per benchmark group run by `test/vfs/bench-data.sh`, which keeps
  the profiles beside the figures). The group `vfs` holds `vfs-stress`, as `engine` holds its
  pull-request suites and not `engine-bench`. `unit` gains the option `vfs-allocs`. Options
  rather than suites because RFC 29 §4.9 makes a variant an option (R12), though
  `journal-bench-data` is a suite of its own. Prior art: `engine-soak` (pr, go-json, known);
  `engine-bench` (manual, exit); `settings-scan-smoke` (pr, non-blocking); `journal-bench-data`
  (nightly, dedicated host, `go-bench`).
- **D10, the report is the journal's shape, and the runs file issues.**
  `docs/internals/vfs-bench-results.md` records how a run is made, the reference box, every
  figure per benchmark and per scenario beside J1 to J3 on the same box (the layer below), and
  each bottleneck with the profile that shows it and its follow-up issue, labelled for the
  component it is in. The recorded `bench.txt` files sit under `docs/internals/vfs-bench-runs/`,
  the first of them the baseline (R19). It states the RFC index's rule for later runs: a figure
  more than 10% worse than the last recorded one gets a recorded decision before it becomes the
  baseline. Prior art: `docs/internals/journal-bench-results.md` and its runs directory (#6607).
- **D11, the mounted run is this epic's, after S7, in an e2e option of its own.** T14.11 runs the
  scenarios through the path driver on kernel NFS mounts made by e2e's framework, as
  `TestStressScenarios`, in a new e2e option, `stress-scenarios` (`-tags=e2e,stress -run
  ^TestStressScenarios`, nightly, its own timeout); N clients are N mounts; the restart restarts
  `dfs` and checks through a fresh mount (R23). The `stress` option narrows to `^TestStressNFS`,
  the name RFC 21's epic 16 gives its soak (its D5), so each cell has its own budget and neither
  epic waits on the other's timing; the narrowing needs that epic's owner to agree (§9 point 8).
  **Decided** on #7312, by both reviewers: this option, (a), with rif's own e2e
  option in place of a share of the soak's 30-minute cell. Rejected: the run in RFC 21's epic 16,
  which would split the scenarios, their model and the `Restarter` across two owners. Prior art:
  RFC 21's epic 16, its D5; v1's deleted `nfsv4_stress_test.go`.
- **D12, seeds and content.** Each scenario takes a seed that fixes its calls and its content;
  the short run replays a fixed list, a flag (`-stress.seed`) replays one, and a failure names its
  seed (R25). File content is a mix of seeded random bytes, a repeated pattern and runs of zeros,
  some written and some left as holes, so a bug that shows only for repeated or all-zero content
  shows. Prior art: `engine-soak`'s `-soak.seed`; `journal-model`'s seeds; the RFC index's rule
  that fixtures include repeated and all-zero content.

## 5. Target tree

```text
test/stress/                         package stress: the contract the NFS layer reuses (D1)
  driver.go              T14.1  Driver, File, Entry; Restarter (T14.5)
  model.go               T14.1  the expected tree, seeded content (D12), Check
  record.go              T14.1  Recorder and the timing wrapper (D4)
  dir.go                 T14.1  Dir, the path driver over os
  scale.go               T14.1  Scale, the small scale; the full scale (T14.9)
  scenario.go            T14.1  Scenario, Run, Scenarios; the tree scenario
  content.go             T14.3  large sequential writes, many small files, overwrite and truncate
  churn.go clients.go    T14.4  rename and remove churn; N clients in parallel
  restart.go             T14.5  a restart, then every file checked
  stress_test.go         T14.1, T14.3 to T14.5  every scenario over Dir on t.TempDir()
internal/vfs/integration/            test-only; the new files behind the tag vfs_load
  nodecompose_test.go    T14.2  the factory (D2), built under vfs_load or engine_bench; its
                                restart (T14.5); its clock (T14.7)
  benchcompose_test.go   T14.2  composeBench moved onto the factory, for B5, B7 and B9
  vfsdriver_test.go      T14.2  the VFS driver (D5)
  stress_test.go         T14.2  TestStress: every scenario at the small scale
  ops_bench_test.go      T14.6  per-operation and overhead benchmarks
  recall_bench_test.go   T14.7  recall latency, acknowledged and forced, and its client
  contention_bench_test.go T14.8  contention, swept over N
  stress_bench_test.go   T14.9  BenchmarkStress: every scenario at the full scale
internal/vfs/allocs_test.go        T14.7  the payload allocation gate (D7)
internal/node/content/content.go   T14.2  EngineDefaults, moved from internal/node
test/vfs/stress-known.yaml         T14.2  vfs-stress's known failures
test/vfs/bench-data.sh             T14.6  the nightly cell's groups, with profiles and the box
test/suites.yaml                   T14.2  vfs-stress, group vfs, the tag in lint-go's vet line;
                                   T14.6  vfs-bench and its smoke and nightly options;
                                   T14.7  unit/vfs-allocs; T14.7 to T14.9 the nightly groups;
                                   T14.11  e2e/stress-scenarios, and e2e/stress narrowed
.github/workflows/tests.yml        T14.2, T14.6  the select names vfs-stress and vfs-bench/smoke
docs/internals/rfcs/rfc-17-vfs.md  T14.2, T14.6, T14.7  §8's Suites paragraph; §8's data path (D7)
docs/internals/testing.md          T14.2, T14.6, T14.7  regenerated by dt docs
docs/internals/vfs-bench-results.md, vfs-bench-runs/   T14.10  the report and its runs
test/e2e/stress_scenarios_test.go  T14.11  TestStressScenarios, tags e2e and stress
```

## 6. Subtasks

### T14.1 The driver contract, the model and the path driver

**Subtask T14.1 estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R25. Consumed by T14.2 to T14.5, T14.9 and T14.11.
- **Deliverables:** package `test/stress` (D1), with this contract:

  ```go
  type Driver interface {
  	Mkdir(ctx context.Context, path string) error
  	Create(ctx context.Context, path string) (File, error) // fs.ErrExist if it exists
  	Open(ctx context.Context, path string) (File, error)   // fs.ErrNotExist if it does not
  	Rename(ctx context.Context, from, to string) error     // replaces a file at to
  	Remove(ctx context.Context, path string) error         // a file, or an empty directory
  	ReadDir(ctx context.Context, path string) ([]Entry, error)
  	Stat(ctx context.Context, path string) (Entry, error)
  }
  type File interface {
  	WriteAt(ctx context.Context, p []byte, off int64) error
  	ReadAt(ctx context.Context, p []byte, off int64) (int, error) // n < len(p) and io.EOF at the end
  	Truncate(ctx context.Context, size int64) error
  	Sync(ctx context.Context) error
  	Close(ctx context.Context) error
  }
  type Entry struct {
  	Name string
  	Dir  bool
  	Size int64
  }
  ```

  `Model`, the expected tree, updated by each call a scenario makes and answers, file content as
  seeded segments, patterns and zeros (D12); `Check(ctx, Driver, *Model)`, which walks both and
  reports the first path, entry or offset that differs. `Recorder` and `Timed(Driver, *Recorder)
  Driver` (D4). `Dir(root string) Driver` over `os`. `Scale` and the small scale (D3).
  `Scenario`, `Run` (the drivers, the model, the seed, the scale, the recorder) and `Scenarios()`,
  holding the first scenario, a tree: directories some levels deep, files written in each.
- **Acceptance criteria:**
  - the tree scenario over `Dir` on `t.TempDir()` passes `Check`;
  - the same seed gives the same calls and the same content, run after run;
  - a failure names the scenario and its seed (R25);
  - the package imports the standard library only (D1).
- **Tests:** in `test/stress`, which `unit` runs under `-race`: `Check` over a directory changed
  by hand after the scenario, one case each for a file a byte short, a byte changed at a seeded
  offset, an entry missing, an entry extra and a file that is a directory (catches a check that
  compares sizes or names only); the tree scenario run twice under one seed into two directories,
  compared call by call (catches a scenario that reads the clock or ranges over a map); the
  recorder's p99 over hand-made durations of known rank (catches an off-by-one rank). The path
  driver is checked against the real filesystem it wraps; no double.
- **Rules:** as §2.

### T14.2 The composition, the VFS driver and the short run

**Subtask T14.2 estimate: 5 man-days.**

- **Track:** the team. **Depends on:** T14.1.
- **Covers:** R1, R12, R14, R15, R16, R20, R21, R22, R24.
- **Deliverables:**
  - `internal/node/content`: `EngineDefaults`, the node's `engineDefaults` moved there; the node's
    apply reads it. Consumed by the node and by the composition.
  - `internal/vfs/integration/nodecompose_test.go`: the factory of D2 over a directory it is
    given, at a scale (D3); a user per client, granted read and write. Built under `vfs_load` or
    `engine_bench`, with names apart from the package's `engine_conformance` files, which B5, B7
    and B9 build beside it. Consumed by every run of this epic and by B5, B7 and B9.
  - `benchcompose_test.go`: `composeBench` moved onto the factory, `benchJournalSettings` passed
    through `content.Params.Journal` and the `txnRecord` wrapper through `kvstoretest.NewFS`'s
    opener; its own `openJournal` and `openstate.New` deleted.
  - `vfsdriver_test.go`: the VFS driver of D5, the service's `vfs.ErrNotFound` and `vfs.ErrExist`
    answered as `fs.ErrNotExist` and `fs.ErrExist`, and `Read`'s `eof` as `io.EOF` (D1). Consumed
    by `TestStress` and T14.9.
  - `stress_test.go`: `TestStress`, each scenario of `stress.Scenarios()` at the small scale over
    a fresh composition under `t.TempDir()`, under `prof.Watch`, for each seed of a fixed list or
    the one `-stress.seed` names, logging D4's figures.
  - `test/suites.yaml`: `vfs-stress` (D9), `go test -tags=vfs_load -run ^TestStress
    ./internal/vfs/integration/`; the group `vfs`; the tag in lint-go's `go vet -tags=` line.
    `test/vfs/stress-known.yaml`, its header, and an entry, with its issue, for any scenario red
    when it lands. The plan job's select in `.github/workflows/tests.yml` names `vfs-stress`.
    RFC 17 §8's Suites paragraph names `vfs-stress` and the group; `dt docs` run.
- **Acceptance criteria:**
  - the composition calls `content.Compose`, `content.Start` and `content.Stop`, applies
    `content.EngineDefaults`, and holds the journal on a directory and the store on badger on
    disk (R22);
  - B5, B7 and B9 build and run over the factory, with no composition of their own left (R1);
  - `TestStress/tree` passes, or is a known failure with its issue (R21);
  - `dt plan --tier pr` lists `vfs-stress`, and its time from `dt plan --tier pr --estimate` fits
    the tier (R14);
  - no figure is asserted (R16).
- **Tests:** at `vfs.Service`, where adapters consume it: `TestStress/tree`, every entry and byte
  read back as the model has it (catches a driver or a service that loses a create or a write);
  `prof.Watch` over each run, which fails when a stop leaves the engine's or open state's
  goroutines or the journal's descriptors behind (catches a stop out of the node's order, as a
  composition whose `content.Stop` is dropped shows). B5, B7 and B9 keep their count checks,
  which `engine-bench` runs once by hand at one count after the move (catches a factory that
  drops the transaction record or the journal's spares). The node's own tests cover the defaults'
  move. No double: the identity server is the real one, with no secrets (R24).
- **Rules:** 6, 8 and 9 as §2.

### T14.3 Large sequential writes, many small files, overwrite and truncate

**Subtask T14.3 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** T14.1, T14.2.
- **Covers:** R21. Consumed by T14.5, T14.9 and T14.11.
- **Deliverables:** in `test/stress/content.go`, three scenarios: one writer streaming large
  files in large writes with a sync at a seeded interval and at the end; many small files, each
  created, written, synced and closed; random overwrites inside a large file, with truncates
  down and up between them, and some ranges never written. Each runs in `test/stress`'s tests over
  `Dir` and in `TestStress` over the composition; a red one gets its known entry and issue.
- **Acceptance criteria:**
  - each passes `Check` over `Dir` and over the composition, or is a known failure with its
    issue;
  - the small scale keeps the short run within its budget (R14).
- **Tests:** each scenario over `Dir`, where the real filesystem is the oracle the model must
  agree with (catches a model that keeps the tail a truncate down removed, or reads a truncate
  up's gap as anything but zeros); over the composition (catches a service that loses a write,
  extends a file wrongly or leaves stale bytes past a truncate). A mutant run by hand: the VFS
  driver's `Truncate` sending the old size, which the run over the composition must fail.
- **Rules:** as §2.

### T14.4 Rename and remove churn, and N clients in parallel

**Subtask T14.4 estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** T14.1, T14.2.
- **Covers:** R21, R25. Consumed by T14.5, T14.9 and T14.11.
- **Deliverables:** in `test/stress`, `churn.go`: renames within and across directories, a
  rename over an existing file, removes, and creates under names just removed; `clients.go`: N
  drivers at once, each in a subtree of its own and all in one shared directory under names
  carrying their client's prefix, so the expected tree does not depend on the interleaving; the
  model's updates made safe for N callers. The VFS driver gains a call per client (D5).
- **Acceptance criteria:**
  - both pass `Check` over `Dir` and over the composition, or are known failures with their
    issues;
  - a failing interleaving names its seed and the client it failed in (R25).
- **Tests:** both over `Dir` and over the composition. `test/stress`'s run of N clients under
  `-race` in `unit` (catches a race in the model or the recorder). Churn over the composition
  (catches a service that leaves an entry behind a rename or serves a removed name). A mutant run
  by hand: the VFS driver not updating its handle cache on a rename, which churn must fail.
- **Rules:** as §2.

### T14.5 A restart, then every file checked

**Subtask T14.5 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** T14.3, T14.4.
- **Covers:** R21, R23. Consumed by T14.9 and T14.11.
- **Deliverables:** `Restarter`, a driver whose server can be restarted under it; `restart.go`,
  the scenario of D6: a tree built by the tree, content and churn scenarios, every file synced,
  a restart, then `Check`. Over `Dir`, which restarts nothing, it checks the model alone. The
  composition's restart (D6), after which the VFS driver resolves every path again (R23), with
  the `decision:` marker of D6.
- **Acceptance criteria:**
  - after the restart every entry and every byte reads back as the model has it, or the scenario
    is a known failure with its issue;
  - the first process leaves no goroutine, descriptor or heap behind (rule 4).
- **Tests:** `TestStress/restart` (catches a synced file or an entry lost across a clean restart,
  and an engine that recovers a share's journal wrongly); `prof.Watch` across the restart
  (catches the first process's engine or open state still running). A mutant run by hand: a
  rename over an existing file whose replacement the restart undoes, so the name still lists but
  resolves to the old file; a driver reading through a handle cached before the restart reads
  the new one and passes, and the check that resolves again must fail (R23).
- **Rules:** 6 and 9 as §2.

### T14.6 Per-operation and overhead benchmarks, with the suite and its cells

**Subtask T14.6 estimate: 3 man-days.**

- **Track:** the team. **Depends on:** T14.2.
- **Covers:** R1, R2, R4, R8, R9, R11, R12, R14, R15, R16, R17, R18, R20, R22.
- **Deliverables:**
  - `internal/vfs/integration/ops_bench_test.go`, behind `vfs_load`: `BenchmarkOps`, one
    sub-benchmark per operation of R2, each with `b.ReportAllocs`, over T14.2's factory at
    `DITTOFS_BENCH_DIR` (R1); for each operation with a direct counterpart (`GetAttr`, `Lookup`, `Read`, `Write`,
    `ReadDir`), the pair `via=service` and `via=direct`, the store's or the engine's own call, so
    `benchstat -col /via` gives the overhead (R4). Every call's error is checked, so no figure
    times an error path. The box lines are printed once per run through `benchdir` (R17).
  - `test/suites.yaml`: `vfs-bench` and its `smoke` and `nightly` options (D9), over
    `./internal/vfs/integration/` with `-tags=vfs_load`, which builds none of B5, B7 and B9, the
    manual cell refusing an unset `DITTOFS_BENCH_DIR` with exit 2 (R15); `test/vfs/bench-data.sh`, which runs
    one group per test into `{out}/{test}.txt` with its profiles and the box in `meta.txt`, as
    `test/journal/bench-data.sh` does, with the group `ops`. The select names `vfs-bench/smoke`.
    RFC 17 §8's Suites paragraph names `vfs-bench` and its options; `dt docs` run.
- **Acceptance criteria:**
  - the smoke runs every benchmark once on a hosted runner (R8), and the nightly option's `ops`
    group writes figures `dt history` shows (R9, R11);
  - the manual cell's `bench.txt` reads in `benchstat` (R18), with the box and concurrency lines
    (R17);
  - the nightly cell's time, from `dt plan --tier nightly --estimate`, fits the tier with the
    host's other cells (R14);
  - unset, the device directory ends the manual run with exit 2 (R15).
- **Tests:** the smoke itself, at the layer adapters consume: each benchmark checks its calls'
  answers, the bytes a `Read` returns among them (catches a benchmark that times an error or a
  short read). Run by hand: the manual cell without `DITTOFS_BENCH_DIR` exits 2.
- **Rules:** 4 and 8 as §2.

### T14.7 Recall latency, admission in the cells, and the payload allocation gate

**Subtask T14.7 estimate: 4 man-days.**

- **Track:** the team. **Depends on:** T14.6.
- **Covers:** R1, R3, R6, R7, R8, R9, R13, R20, R24.
- **Deliverables:**
  - `internal/vfs/allocs_test.go`: the gate of D7, `TestAllocsOfThePayloadPath`, over the
    package's fixture, skipping under `raceEnabled` and `testing.Short()`, with its `decision:`
    marker. `raceEnabled` is the package's own, from `race_race_test.go` and
    `race_norace_test.go` (`//go:build race` and `!race`), which `internal/vfs` already holds
    (#3606, read by `opens_test.go`), so no file pair is added. `unit`'s option `vfs-allocs`
    runs `-run=^TestAllocs ./internal/vfs/`, as `carver-allocs`, `transform-allocs` and
    `remote-allocs` select theirs (R13).
  - `internal/vfs/integration/recall_bench_test.go`, behind `vfs_load`: `BenchmarkRecall`, over
    T14.2's factory (R1, D8), which now takes a clock, the wall clock unless given one, and the
    client that holds the grant. Client A is connected with callbacks, given a session and holds
    a delegation from an `Open` with `Want`, as `TestAMissedRecallRevokesTheGrant` in
    `internal/vfs/locks_test.go` sets one up; D5's driver builds none of that. `acknowledged`:
    client B's conflicting write is answered `ErrDelay` with `DelayRecall`; the service delivers
    the recall in the background (`deliver` in `internal/vfs/sink.go`), and A answers it with
    `AckRecall` from a goroutine of its own; B's retry waits on that `AckRecall` returning, an
    event, never a backoff, so the figure is not a retry interval (CLAUDE.md, "Synchronise on
    events"); timed from B's first write to its acknowledged retry. `forced`, over a composition
    on a `sim.TestClock`, where the engine's own timers wait on that clock too: A never answers;
    the test clock is moved to the break deadline; timed from that move to B's acknowledged
    write. Each reports its p50 and p99. A's answering client is the client side, answering for
    no dependency (R24).
  - The cells: the smoke and the nightly option's groups `recall` and `admission` run these and
    `BenchmarkAdmissionCallers`, in `./internal/vfs/` (R6, R8, R9).
  - RFC 17 §8: the Suites paragraph names `unit/vfs-allocs`, and §8's data-path bound reads as
    D7 decided.
- **Acceptance criteria:**
  - the gate passes in `unit/vfs-allocs` and skips under `-race` and `-short` (R13);
  - each recall round ends with B's write acknowledged and A's grant gone, in both legs, and no
    round waits on a timer of its own;
  - the smoke runs `BenchmarkRecall` and `BenchmarkAdmissionCallers` once each.
- **Tests:** the gate, at the service's `Write` and `Read`, which adapters call (catches a copy of
  the payload into a buffer of the service's own, R3); a mutant run by hand, a `Write` copying `p`
  before the engine call, which it must fail. The recall rounds' end-state checks (catch a
  benchmark that times a write refused for another reason, or a recall never delivered, which
  fails at its bound instead of timing nothing). The doubles: `contenttest.Memory` (kind 2) in the
  gate, `sim.TestClock` (kind 1) in the forced leg.
- **Rules:** 9 and 10 as §2.

### T14.8 Contention, and its sweep

**Subtask T14.8 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T14.6.
- **Covers:** R1, R5, R8, R9, R10.
- **Deliverables:** `internal/vfs/integration/contention_bench_test.go`, behind `vfs_load`:
  `BenchmarkContention`, over T14.2's factory, with `writers-one-file`, `openers-one-file` and `creates-one-directory`, each at N of
  1, 4, 16 and 64, reporting operations per second and the p99 of one call. The nightly group
  `contention` runs N of 16; the manual cell runs the sweep (R10).
- **Acceptance criteria:**
  - every call succeeds, and each run ends with the file at the size its writes give, every open
    closed, and the directory holding every create;
  - the nightly group writes its figures (R9).
- **Tests:** the end-state checks above (catch a benchmark timing refusals or creates that
  collide); a mutant run by hand, every writer writing one offset, which the size check must
  fail.
- **Rules:** as §2.

### T14.9 The scenarios as benchmarks, at the full scale

**Subtask T14.9 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T14.5, T14.6.
- **Covers:** R1, R8, R9, R14, R16.
- **Deliverables:** `internal/vfs/integration/stress_bench_test.go`, behind `vfs_load`:
  `BenchmarkStress`, one sub-benchmark per scenario, one run per iteration over a fresh
  composition at `DITTOFS_BENCH_DIR`, `Check` at
  its end, D4's figures reported; the full scale in `test/stress/scale.go`, with D3's `ponytail:`
  marker; the nightly group `scenarios`.
- **Acceptance criteria:**
  - every scenario runs at the full scale on the dedicated host and passes its check;
  - the nightly cell, with this group, still fits the tier (R14);
  - a mismatch fails the benchmark with `b.Fatalf`; no figure does (R16).
- **Tests:** the check at each run's end (catches a full-scale run that passes while losing data);
  the smoke, at the small scale (catches a scenario benchmark that no longer runs).
- **Rules:** 9 as §2.

### T14.10 The first runs on the dedicated host, and the report

**Subtask T14.10 estimate: 3 man-days.**

- **Track:** the team. **Depends on:** T14.7, T14.8, T14.9.
- **Covers:** R17, R19.
- **Deliverables:** `vfs-bench` run by hand on the dedicated host at ten counts, beside a week of
  the nightly option's runs; the slowest benchmarks and scenarios profiled (CPU, heap, mutex and
  block); `docs/internals/vfs-bench-results.md` (D10); the recorded runs under
  `docs/internals/vfs-bench-runs/`, the first the baseline (R19); a follow-up issue for each
  bottleneck worth fixing, labelled for its component.
- **Acceptance criteria:**
  - the report gives the box, every figure from its ten counts, and each bottleneck with its
    profile and its issue (R17);
  - the baseline file states its commit and its box (R19);
  - the report states how a later run that is more than 10% worse is recorded (D10).
- **Tests:** none of its own: a report. `dt docs --check` passes.
- **Rules:** none applies: no code.

### T14.11 The scenarios through an NFS mount

**Subtask T14.11 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** T14.5, and RFC 21's plan's S7 with e2e's mounts served.
- **Covers:** R23.
- **Deliverables:** `test/e2e/stress_scenarios_test.go`, behind `e2e` and `stress`:
  `TestStressScenarios`, every scenario through `stress.Dir` over NFSv4.1 and NFSv3 kernel mounts
  that e2e's framework makes against its server, N clients as N mounts, the restart restarting
  `dfs` and checking through a fresh mount (D11), figures logged. In `test/suites.yaml`, e2e's
  option `stress-scenarios` (`-tags=e2e,stress -run ^TestStressScenarios`, nightly, a timeout
  sized from its first runs), and `stress` narrowed to `-run ^TestStressNFS`, once RFC 21's
  epic 16 owner agrees (§9 point 8). The new option lands after S7, when its mounts are served,
  so it joins no data-path skip in `tests.yml`; RFC 17 §8's Suites paragraph names it.
- **Acceptance criteria:**
  - every scenario passes its check through both mounts;
  - the check after the restart reads through a mount made after it (R23);
  - `dt plan --tier nightly` lists `e2e/stress-scenarios` as a cell of its own, and `e2e/stress`
    selects only `TestStressNFS` tests.
- **Tests:** the scenarios' checks, at the kernel client, where only a mount shows what the client
  caches (catches what the NFS layer loses that the service does not); the check after the
  restart, through a fresh mount (catches a server that lost a synced file across its restart,
  which a mount from before it could still serve from the client's page cache, R23).
- **Rules:** 5 as §2: the layer consumed is the kernel client's.

## 7. Order of work

```mermaid
flowchart TD
  T1["T14.1 Driver contract, model, path driver"] --> T2["T14.2 Composition, VFS driver, short run"]
  T1 --> T3["T14.3 Content scenarios"]
  T2 --> T3
  T1 --> T4["T14.4 Churn and N clients"]
  T2 --> T4
  T3 --> T5["T14.5 Restart, then the check"]
  T4 --> T5
  T5 --> C1(["after T14.5: the catalogue runs at the pull-request tier"]):::sync
  T2 --> T6["T14.6 Per-operation and overhead benchmarks, the cells"]
  T6 --> T7["T14.7 Recall, admission, allocation gate"]
  T6 --> T8["T14.8 Contention"]
  T5 --> T9["T14.9 Scenario benchmarks"]
  T6 --> T9
  T7 --> T10["T14.10 First runs, the report"]
  T8 --> T10
  T9 --> T10
  T10 --> C2(["after T14.10: baseline and report recorded"]):::sync
  S7(["S7 the node serves NFS"]):::sync --> T11["T14.11 Scenarios through an NFS mount"]
  T5 --> T11
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T14.1 and T14.2 go first: every other subtask builds on the contract or the composition. The
scenarios follow as one path, since each of T14.3 to T14.5 is built on by more than one later
subtask and they carry the most risk, the first real load on the stack. T14.6 then registers the
cells T14.7 to T14.9 add to. T14.11 is last only because S7 is outside this epic; it can start the
day S7 holds, once T14.5 has landed.

Checkpoints: after T14.2, the stack as the node builds it runs a scenario on every pull request;
after T14.5, the whole catalogue does, and the NFS layer can import it; after T14.9, every
benchmark runs in the smoke, nightly and manual cells; after T14.10, the baseline and the report
are recorded.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T14.1, T14.2 | 7.5 | none | the driver contract and the stack it runs on, B5, B7 and B9 moved onto it, with the tree scenario at the pull-request tier |
| 2 | T14.3, T14.4, T14.5 | 6.5 | PR 1 | the rest of the catalogue and the restart: the short run complete, the contract the NFS layer imports settled |
| 3 | T14.6, T14.7, T14.8 | 8.5 | PR 1 | RFC 17 §8's benchmarks, their suite and cells, and the allocation gate |
| 4 | T14.9 | 1.5 | PR 2, PR 3 | the scenarios at the full scale, in the cells PR 3 registered |
| 5 | T14.10 | 3 | PR 4 | the first runs, the baseline and the report, from `develop`'s runs of PR 4 |
| 6 | T14.11 | 2 | PR 2; RFC 21's plan's S7 | the scenarios through a mount |

A suggestion only: one pull request per subtask works as well. PRs 2 and 3 are independent of each
other and can be open at once.

## 9. Open points

1. **The four design questions are decided.** On #7312 both reviewers chose (a) on
   each: the driver contract (D1), the composition with rif's change to share one factory with
   B5, B7 and B9 (D2), the data path's allocation bound (D7), and the mounted run, in an e2e option
   of its own (D11). Each decision records its answer and the options it rejected. *Settled.*
2. **RFC 17's implementation plan predates the skill's layout, and three rules were applied by
   their intent.** It has pieces, not epics, so this epic takes the next number after piece 13,
   14, rather than 1: an epic 1 would read as piece 1, the contract, and as the interfaces epic
   every later plan's epic 1 is; its file is `rfc-17-vfs-epic14.md` and its subtasks `T14.<n>`.
   It has no §1.5, so §2 cites the plan's D1 to D8 and the template's twelve rules, and its one
   link to the plan goes to the plan's §2, not §1.5. It has no epic estimate lines, so there is
   no plan figure to compare with. This document's pull request adds piece 14 to the plan's §3,
   pointing here.
3. **The ledger row for §8's benchmarks leaves the ledger instead of naming this epic as its
   owner.** CLAUDE.md's "Deferral ledgers" bars a plan's own epic as a row's owner, since what
   the plan builds is not a row. The pull request removes the row, says under the ledger that it
   left when epic 14 took it, extends the first row with the cluster benchmarks, and adds three
   rows for what epic 14 leaves: the after-merge comparison step, the long model runs, and
   exporting the composition's factory for a protocol benchmark (R1).
4. **The ledger row for caching step 4's caller looks stale.** Admission's caller cache exists
   (`internal/vfs/callers.go`, RFC 18's plan's epic 3, #5389) and so does its benchmark (#5407),
   while the row still says it is unbuilt and unowned. This pull request only changes the row's
   Trigger, which pointed at the benchmarks row it removes ("next row"), to name
   `BenchmarkAdmissionCallers`; the row itself should leave the ledger, moved to RFC 18's plan, in
   a change of its own. *Pending: no PR yet.*
5. **#5483 says `enginewire`.** That package became `internal/node/content` (#5828); this document
   uses the new name.
6. **The dedicated host.** The nightly option's data directory needs the host's administrator to
   confirm it, as `journal-bench-data`'s did, and the nightly tier's 4 hours already hold
   `perf-night` and `journal-bench-data`: T14.6 and T14.9 size the cell from
   `dt plan --tier nightly --estimate`, and drop the scenario group to a smaller full scale if it
   does not fit.
7. **The full scale is bounded by the journal's capacity.** Nothing offloads on `develop`, so a
   full run's data must fit the host's data drive (D3); a run past it waits for the offload part.
8. **e2e's `stress` option narrows to RFC 21's soak.** T14.11 runs in an option of its own,
   `stress-scenarios`, rather than in the 30-minute cell RFC 21's epic 16 gives its 20-minute
   soak (its D5), and narrows `stress` to `-run ^TestStressNFS`, the name that epic gives its soak.
   The narrowing needs that epic's owner to agree before T14.11 lands. *Pending: no PR yet.*
9. **What the forced recall's figure means.** The test clock jumps to the deadline, so the figure
   is the wall time the service and open state take to revoke and admit the write once the
   deadline passes, not the deadline itself. T14.7 says so in the benchmark's doc comment.
10. **The estimates.** They follow merged work of the same kind: RFC 8's epic 10, whose soak
    (T10.1, 5.5) and B5, B7 and B9 with their composition (T10.2, 5, #4253) are the nearest; the
    journal's epic 12, J1 to J3 with their raw twins (T12.7, 3.5, #5185) and their nightly cell
    (#5192); and the journal's first recorded run and report (#6607, three days open). Review on
    #7312 raised two: T14.2 to 5, for moving `composeBench` onto the shared factory, and T14.7 to
    4, for the connected client with a grant and the forced leg over a real journal on a test
    clock, both as rif, who builds them, estimated. The least certain are T14.10, whose length
    follows what the runs find, T14.4, the concurrent model, and T14.2, the first composition
    through `content` outside the node and its fixture.
11. **The review passes.** The adversarial, correctness and simplification passes of the Design
    principles were run one after another by the writer, not by independent agents. The two
    approving reviews on #7312 then read the names, citations and checks independently, and the
    user decided the questions there. *Settled.*
12. **Owner.** rif (Radu) owns epic 14, as he owns #5483; the subtask issues Step 6 creates are
    assigned to him.
13. **After this document merges.** Each of the three ledger rows it adds (the after-merge
    comparison, the long model runs, exporting the factory) gets a `deferred` issue, as
    `issues.md` 6.6 and CLAUDE.md's "Deferral ledgers" say; then the epic issue and its subtask
    issues, through Step 6, assigned to rif. Nothing is filed before the merge.
