# Journal performance — the optimization ledger

This document is the journal's performance-optimization log: what each round of profiling
discovered, what was implemented because of it, what was measured before and after, and what
was deliberately left unbuilt with the trigger that might reopen it. It exists so the next
optimizer — human or agent — starts from the previous round's knowledge instead of re-deriving
or re-disproving it. One **iteration** section per optimization round; the older rounds stay as
written, with a line at the top of each noting what a later round overturned.

Where the numbers live: reference benchmark runs and keep-or-change decisions live in
[`journal-bench-results.md`](journal-bench-results.md); a developer machine's figures never feed
those and this ledger says so wherever one of its own figures came from one. The 2026-11-26
round's raw artifacts (pprof profiles, bench outputs) are not in the repository; the
*conclusions* they supported are all repeated here, so this file stands alone.

## How to run a round (the measurement rules)

These came out of the 2026-11-26 round the hard way; they apply to every future round.

- **Same-hour pairs.** A change's before and after run on the same box, same hour, same bench
  directory, `-count=10 -benchtime=1x`, small scale (`DITTOFS_BENCH_SCALE=small`), no profilers.
  A day-old baseline is not a baseline: the raw twin's own medians moved ~2× between days on the
  same MacBook.
- **The raw twin is the validity gate, not just the yardstick.** A pair counts only if the twin's
  own median stays within ±25% of the same pair's before run. The twin is bimodal on some boxes
  (~1.6 vs ~4.3 GB/s within one run); when it jumps, the pair is void, not interesting.
- **Gate a row at ≥1.25× median** for normal rows, ≥1.5× for sync rows (±40% noise even
  same-hour), and expect allocs-based gates, not MB/s, where the fix's gain is churn (a pool).
- **Profiles mislead in three known ways.**
  1. A Go mutex profile attributes contention at the *holder's* `Unlock`, and `runtime.unlock`
     (the scheduler's own lock) appears as a top "mutex" frame: the 2026-11-26 round initially
     read 89% of lock delay as the capacity ledger when the true figure was 9.3% of total delay
     and 2–4% of writer time. Always `-peek` the holder and separate the scheduler's share.
  2. Time blocked inside a syscall (a flush, an I/O) is invisible to the CPU *and* the block
     profile: absence of samples is not absence of cost. Cross-check with wall-clock arithmetic
     over the row's own operation count before believing a profile.
  3. At 16–64 goroutines on ~11 cores, even a µs-scale critical section shows large "delay" from
     scheduler convoy alone. Confirm the flatness exists at **1 writer** before blaming a lock —
     a row flat at 1 writer (where nothing contends) cannot be a lock story.
- **The counted-allocation test is the allocation gate.** `pkg/journal/conformance/`
  `counted_alloc_test.go` pins the exact per-call allocations (`maxWriteAllocs`); when a change
  removes a counted allocation, the pin tightens in the same change or it guards nothing.
- **`-bench` patterns containing `/` skip top-level benchmarks** that lack sub-benches: run
  row families as separate invocations. Median tools that pool every file given to them
  misgrade: parse per row, per file.
- **On Linux, trim before a full-scale run, and read count 1 apart.** A full-scale run writes and
  deletes hundreds of GiB; on a volume mounted without `discard` the next runs then meet a device
  that, most likely, is short of erased blocks, and the journal rows fall by half while the raw 1-writer twin stays inside its
  ±25% gate, so the gate alone does not catch it (iteration 6). The `ditto-run --bench` queue
  trims and drops the page cache before each job, not before each count, so the first count of
  a job runs on a fresh device and an empty cache and is the fastest of the job: compare count 1
  with count 1, or run one count per job.
- **On the `ditto-run --bench` host, `J1_MixedDurability` and `J1_WriteSequential/1m-sync` are
  bimodal.** `J1_MixedDurability` runs at about 95 ms or about 500 ms, `1m-sync` at about 8 or
  about 22 ms, and the mode flips between jobs and within one, the same build in both (iteration
  7). Read every sample's mode in the before and the after; a split that follows the job
  boundaries is the host, not the change, until shown otherwise.
- **A durability micro-benchmark runs at steady state.** Hold each arm for tens of seconds, with
  the journal's own background syncs (the seals) running beside it: a 250 ms run measured the
  page cache's start-up backlog and reported an 8× gain that a 30 s run turned into a loss
  (iteration 7).

## Iteration 1 — 2026-11-26: page faults, seals, locks, spares

*Later rounds:* iteration 3 built the empty-`Release` `c.mu` skip listed under "Not built", for
its contention value rather than a measured gain, and removed four of the six production
allocations per write counted below.

**Context.** RFC 1's J1–J3 conformance benches (tags `journal_conformance,journal_bench`) had
just gained the large sequential row; a profiling pass on a MacBook (APFS, `F_FULLFSYNC`) put
the row at ~250 MB/s against its raw twin's ~1300–1500, J2 writer-scaling flat at ~38 MB/s from
1 to 64 writers, and J2's 16-writer p99 write at 131–172 ms.

### Discovered

- **The dominant write-path cost was the fresh-segment first write** (`H-align` in the round's
  notes): content records are 65,640 B (68 B framing + 64 KiB) written at stride 48+k·65,640, so
  **no record starts or ends on a page boundary**, and each write's tail half-page falls in
  segment space that macOS preallocated (`F_PREALLOCATE`) but never wrote — the kernel faults
  it in on the write. Measured: 526 MB/s unaligned-into-preallocated vs 9745 MB/s the same bytes
  into a zero-filled file (alignment itself is free); journal rows cross-confirm — an untimed
  pre-read of each segment lifted the large row 298 → 1757 MB/s, p99 1388 → 97 µs, and lifting
  the spare pre-roll lifted J2_1 8.0× and J2_16 6.1× (p99 167 ms worst → 9 ms). **One cause,
  three rows** (large row, J2 flat floor, 16-writer p99). On a Mac every freshly made segment is
  in this state; on Linux the maker already zero-fills spares (RFC 28 Appendix A) so the
  mechanism should not exist there — measured only on macOS, Linux is an open item below.
- **Seals are inline in the timed path but bounded at ≤20%**: 3 rolls per 512 MiB iteration, 4
  inline `F_FULLFSYNC`s, ~0.4 s of a 2.1 s iteration. The 1 s sync-bound worker never blocks the
  writer (it releases `appendMu` across its fsync; writer blocked 13.8 ms in `WriteAt` across 10
  iterations). SegmentCap shows no dose-response (512 MiB: 1.16×; 1 GiB: 1.06×) — segment size
  is not the lever.
- **The capacity ledger is not a ceiling**: `c.mu` crossed 4×/write costs 2–4% of writer time;
  the critical section is map lookups and atomics (~1 µs). Two droppable crossings exist
  (below) but none clear a gate today.
- **Spare-pool waits never happen at stock**: 16 ready spares cover every take; no block profile
  shows a pool park. J2's flat floor is the **maker's flush** (one 256 MiB make ≈ 165–205 ms)
  landing inside the timed window when a stream's first roll kicks it, with the writers' closing
  `Sync` queueing behind it (~200 ms/iteration floor; this also explains J1 64k-sync's bimodal
  17/90–192 ms).
- **The per-append record buffer was 94.6% of all allocation** (the whole-record `make` at the
  stream's encode site), but only 1 of ~9.6 allocations per write — exactly 6 of the 9.6 are
  production (buffer, `leaveDrain` defer, the capacity `Grant`, `Share.enter`'s method value,
  the file lock's entry and closure), the rest are harness.
- **Two unreproduced reds**: `TestSealRefusesAnAppendResumedFromTheRollGate` and
  `TestSoakRemovalChurnDrains` each went red once in an unprofiled parallel full pass and never
  again; neither sits on a path this round changed.

### Implemented

Each change lands on its own pull request, P2 stacked on P1a; each was measured in an isolated
worktree first and then stacked, with the narrow test cells, `-race` on segment/platform/journal
and tagged `go vet` green.

1. **P1a — segment read-ahead hint (#6472).** A windowed `F_RDADVISE` (via the platform call
   table, args pinned with `runtime.Pinner`): the stream asks for `ReadAheadWindow` (256 MiB)
   past its append position, first at the roll from the header, and again each time the
   position passes half of the last window, and a journal-owned worker (not a per-roll
   goroutine) makes the call outside every lock. At the default 256 MiB cap that is one
   whole-segment hint per roll. Linux/Windows are decisions-marked no-ops (Linux's zero-fill
   makes the pages resident). Prototype pairs: **large row 293 → 603 MB/s (2.06×), p99 1388 →
   120 µs; the 64k-nosync control *rose* 5.4×** (284 → 1545 MB/s) — the inline form regressed
   that control and the async form fixed it: `F_RDADVISE` over never-written space is
   *synchronous* (34–60 ms for 256 MiB), so it must not sit on any writer's path. The production
   form's own pairs, in #6472's description: 1.98–2.01×, p99 111–126 µs. A whole-segment hint
   **does nothing at a 1 GiB cap** (only ~60% stays resident, pages-first evicted): hence the
   window.
2. **P2 — content-record buffer pool (#6473, stacked on #6472).** A journal-wide `sync.Pool`, 9
   classes of `1<<k + 128`, content records only — **header-only records' buffers stay
   un-pooled** (the durability ledger retains them and re-decodes for re-append; a pooled buffer
   there would corrupt recovery). One inline recycle point after the payload CRC, before
   `appendMu` is retaken. The counted-allocation pin `maxWriteAllocs` goes 10 → 9 in the same
   change. **B/op −97.3% (619 → 16.8 MB), allocs exactly −8,236 with GC off** (the overshoot in
   profiled runs was per-GC-cycle allocations no longer built), MB/s +1.5% alone.
3. **The pair, stacked, is super-additive** (measured on the prototype stack of P1a and P2; it
   describes the tree once both have merged): P1a removes the page-fault stall, then the write loop is
   CPU-and-GC bound and P2's churn reduction counts — **large row 292 → 732 MB/s (2.50×), p99
   92–96 µs, control 5.9–8.1×**; ~24% above P1a alone (P2's isolated gain is the honest +1.5%).
   Quote P2's stacked gain only when stacked; #6473's own production pair is one same-hour pair,
   +15% over P1a alone. The stacked large row still sits at ≈ 55% of the raw twin (732 vs
   ~1300–1500 MB/s), unprofiled; the inline seal drains, unmasked by P1a, are the likeliest share.

### Not built, with the evidence that would reopen it

- **Empty-`Release` `c.mu` skip** (no-op holds were 21.5% of J1's lock delay) and **fold
  Claimed+Release into one settle**: both fail closed, ~0.5 and 1.5–3.5 half-days. Trigger: the
  **re-profile after P1a** (now unmasked: seals ≤20%, locks 2–4% of a 2–2.5× faster path ≈ 2–3×
  relative share) or a real >=128-writer server workload on the reference box.
- **ContentBand (P1b)** — a refill band above the RFC target so a burst of rolls kicks no make:
  J2-floor evidence (150–200 ms/iteration) justifies it; on Linux each make zeroes 256 MiB of
  real bytes (up to half the device's write bandwidth), so it is a *stronger* candidate there.
  Default 0 until the RFC 1 §6 footprint ruling. **Trigger: at P1a's throughput the stream needs
  ~5.6 rolls/s against a ~5 spares/s maker — the pool becomes the next wall exactly then.**
  More refill workers are *not* an alternative: makes are flush-bound (Mac) / bandwidth-bound
  (Linux), and more in flight makes it worse.
- **Linux `posix_fadvise(WILLNEED)` half of P1a**: mechanism probably absent (spares are
  zero-filled); measure on the reference box before believing either way.

### Dead ends — checked, do not retry without new evidence

1. **Lock-free capacity admission** (per-counter CAS): can refuse two racing writes both at the
   limit; `TestTake_AtomicNoReadThenDecide` pins that as a bug, and an RFC ruling would be
   needed regardless.
2. **Sharded `shareTally`**: the "map insert" is an update of an existing key worth ~20 ns;
   sharding breaks the exact-share-limit tests (`TestTake_ShareFigureIsExactUnderLandings`,
   the stale-figure and landing suites).
3. **Reserve-batching to cut `c.mu` crossings**: `Draw` still takes `c.mu` per write, and a
   reservation holds spares — the thing a stressed pool lacks.
4. **Pipelined sealing**: RFC 28 §2.2 requires the marker durable before a successor names the
   segment — forbidden as written; the drafted question for the RFC owner caps the payoff at
   the seal's ≤20% anyway.
5. **Syncless spare make**: RFC 28 §2.2's make ordering (allocate, sync, rename, dir-sync) is
   load-bearing — recovery re-adopting a spare checks only its size, so an unsynced spare would
   pass recovery unnoticed. RFC-owner question, drafted, not a candidate without the ruling.
6. **Whole-segment hints at large caps**: measured no-op at 1 GiB (cache evicts pages-first).
   The windowed form is the ceiling; do not "simplify" back to whole-segment.
7. **Sync contentions at the bound**: the 1 s sync-bound worker alongside aligned-rate flushing
   measured 0.95× (noise). `SyncBound` and `SegmentCap` should not be touched on this
   evidence — RFC 13's "J1 at 1 s and a longer bound" method stays available if a *new* story
   appears.
8. **Unwritten-extent write penalty**: rejected by aligned micro-benchmark, then superseded by
   the page-fault finding — the two are distinct; the fault story, not the extent story, is
   what the journal has.

**Figures caveat.** Every number in this iteration came from a MacBook/APFS developer box under
daytime load; its absolute values mean nothing outside it (the runs' own twin gate held each
pair). The mechanisms were confirmed three independent ways (micro-benchmarks, in-journal
pre-read, pre-roll diagnostic), which is what makes them transferable; the *amounts* still need
the dedicated reference host at full scale (`JOURNAL_BENCH_LARGE_BYTES=30g`) before any
constant anywhere is changed on their word.

**Where the PRs from this round said things**: #6472 and #6473 list their measured pairs in
their descriptions; the J1 rows they measure come from the bench rows that landed with the
large-sequential-write line, so a future round running after merge gets its before numbers
from `journal-bench-results.md`, not from these developer-box figures.

## Iteration 2 — 2026-11-27: the roll pays two device flushes per segment

*Later rounds:* iteration 3 corrected dead end 9's mechanism (the deferral never moved the
make). Its test of recommendation 1 did not run as intended (see iteration 3), so recommendation
1 is unsettled, neither confirmed nor withdrawn. Iteration 6 measured the lever table's sparse
spare and 512 MiB cap on Linux: as the table predicted, neither carries over.

**Context.** Measured at the merged stack, `33e01b49d` (the read-ahead hint #6472, the record
buffer pool #6473 and the opening spare #6511 all in), on the same MacBook (APFS,
`F_FULLFSYNC`), in the morning, load average 2.2–3.4. Iteration 1 had left the large row at
about 55% of its twin, unprofiled. Its two open hypotheses were (a) the two inline
`F_FULLFSYNC`s in each roll's seal, now unmasked, and (b) whatever kernel `pwrite` cost was
left. This round measured the residual and recommends what to build next. It built nothing.

**Baseline** (`bench-data.sh j1`, small scale, 10 × 1x, profilers on):

| Row | MB/s median | p99-write µs | Note |
| --- | --- | --- | --- |
| J1_LargeSequential | 724.8 | 103.6 | spare-refusals 0 in 9 of 10 runs, 1 in one |
| RawLargeSequential | 3992 | 21.1 | the journal is at **18% of its twin** |
| J1_WriteSequential/64k-nosync | 1185 | 5042 | twin 8278 |
| J1_WriteSequential/64k-sync | 5.72 | 1994 | twin 51.4 |

Isolated large-row runs in the same hour gave 678–700 MB/s (twin 3830–4070), and 595–930 later
in the morning as the machine moved. The twin is now 3–4 GB/s on this Mac, against 1.3–1.5 GB/s
yesterday. Iteration 1's "55% of the twin" is therefore yesterday's twin. Measured against
today's, the gap is larger.

### Discovered

- **Hypothesis (a) holds: two thirds of the large row's wall time is the roll, and the roll is
  two device flushes.** Scratch timers around each roll's steps, never committed, ran over 2 × 10
  iterations, with a median wall of ~767 ms per 512 MiB:

  | Where the time goes (per iteration) | ms | Share |
  | --- | --- | --- |
  | 3 rolls (2 full seals plus the first roll) | ~507 | **66%** |
  | — seal step 1, `F_FULLFSYNC` of ~256 MiB of records, ×2 | ~250 | 33% |
  | — seal step 2, `F_FULLFSYNC` of the marker, footer and trailer, ×2 | ~250 | 33% |
  | — take, drain, marker writes, successor header | ~1 | — |
  | `pwrite` syscalls (8,194 of them) | ~95 | 12% |
  | the rest of each write call (encode, CRC, locks, capacity, catalog, chasing the first hint) | ~145 | 19% |
  | the closing `Handle.Sync` | ~20 | 3% |

- **Seal step 2 costs about 4 ms on its own. In the journal it waits on the Maker.** A
  stand-alone replay of the segment and its seal (preallocated, hinted, 4,085 records of
  65,640 B, step 1, marker, footer, trailer, step 2) gives step 1 115–125 ms and step 2 3.8 ms.
  That holds whether the file is zero-filled or preallocated, and whether the writes are aligned
  or not. In the journal, step 2 takes 100–125 ms. An event timeline of the roll, the Maker's
  `make` and the hint worker shows why. The roll's take kicks the refill, the Maker's
  `F_FULLFSYNC` of the fresh spare starts within 0.1 ms of seal step 1, and **step 2 returns
  within 3–6 ms of that make's sync returning, in every roll logged**. On this volume
  `F_FULLFSYNC`s queue behind one another, so the seal pays the spare's flush.
- **A make's flush is as expensive as flushing the segment's data.** The Maker's sync of a
  freshly preallocated, never-written 256 MiB file costs **150–205 ms idle**. Measured by
  variant: `F_PREALLOCATE` 256 MiB then `F_FULLFSYNC` 154 ms; 32 MiB 24 ms; plain `fsync` 30 ms;
  a sparse file (size only) 4 ms. The cost scales with the preallocated size, at about 1.7 GB/s.
  So on macOS each 256 MiB segment costs the device two flushes of about its own size: one when
  it is made and one when it is sealed. The stream rolls every ~0.35 s, and the Maker is busy
  for most of that.
- **Moving the make off the seal removes the wait, but the flush lands on another sync.** With
  the stock deepened to two content spares (`SpareTarget: 2`, a setting), step 2 drops to 7–9 ms
  in every run and the roll from 139–148 to 65–117 ms. The large row's valid pairs (twin within
  ±25%) read **1.20×, 1.48× and 1.01×**, and a fourth pair was void (twin −33%). In the 1.01×
  pair, step 1 grew to 167 ms: the make's flush landed on step 1 instead of step 2. Whether a
  make overlaps a seal, the end sync or plain writing is a matter of timing. A deeper stock lets
  it miss the seal, but nothing makes it miss reliably. The median gain is about 1.2×, under the
  1.25× gate, and spare-refusals stay 0 at both stocks.
- **The profiles cannot see any of this, as predicted** (mislead 2). The isolated row's block
  profile shows the writer blocked only in the closing `Sync` (19 ms/iteration). The ~500 ms of
  roll per iteration is syscall time and appears in neither CPU nor block profile. The mutex
  profile puts 86 ms/iteration at the writer's file-lock `Unlock`. That is the durability worker
  waiting on a lock the writer holds across the seal's syncs (mislead 1), and it costs the
  worker, not the writer. The writer's sampled CPU is almost all `pwrite`. Journal Go code (CRC,
  capacity, locks, catalog) is ≤2% of the row's samples.
- **The lock micro-costs did not move into range.** At ≤2% of the writer's samples, the empty-
  `Release` skip and the settle fold cannot reach 1.25× on the large row. They stay parked on
  their old trigger, a >=128-writer workload on the dedicated Linux benchmark host.
- **The 64k-sync row cannot corroborate the seal at small scale.** Its synced span is 1 MiB over
  16 writers, so each writer makes one write and one sync, inside a single segment with no seal.
  The row measures the first sync after open. It is the worst ratio to its twin in J1 (0.11×),
  but nothing in this round attributes that gap. It needs the full scale's 16 MiB span before it
  can say anything about steady-state syncs. Since the J1 sync rows warm their stream before the
  timer (`jbJournalJ1`), they time steady-state syncs at either scale, not the first after open.

### Recommended (not built in this round)

1. **Ask the RFC 28 Appendix A owner about the macOS make's sync** (an RFC question, not a
   prototype). The make's `F_FULLFSYNC` over a preallocated extent is the biggest single cost
   this round found: about 150 ms of device flush per 256 MiB, about as much as the segment's
   own data costs to flush. This is not dead end 5 (syncless make). The question is whether the
   make's preallocation needs a *full* flush before the rename, or whether `fsync` (30 ms)
   followed by the directory sync meets RFC 28 §2.2's order. Evidence: the variant table above.
   Expected gain if it is allowed: about half of the roll's flush bill, so roughly 1.3–1.5× on
   the large row on macOS. That is an estimate from the timeline and has not been measured.
2. **ContentBand / a two-spare stock for a fast stream: measure it on the dedicated Linux benchmark
   host, don't build it here.** On this Mac it is a 1.0–1.5× coin flip. On Linux the Maker zero-fills the
   256 MiB with real writes, so the device bill per segment is a write of the segment plus a
   flush, which may compete harder. The trigger iteration 1 named for it ("the pool becomes the
   next wall") has fired in a different form. The pool keeps up (refusals 0), but its makes'
   flushes land on the writer's seal. Footprint +1 cap per pool, and the RFC 1 §6 ruling is
   still owed.
3. **The drafted pipelined-sealing question gains its evidence and a ceiling.** Step 1 (the
   seal's own data flush) is 33% of the wall, larger than iteration 1's bounded 20%. Pipelining
   it would only move that flush, and this volume serializes flushes, so the payoff is capped by
   the same device bill as item 1. It stays forbidden as written (dead end 4). The question
   should now carry this round's table.

### Dead ends added

9. **Deferring the refill kick from the take to after the seal**, as a stand-alone change: the
   content take is not the only kick (the capacity hold, retirement and the pool's own settle
   kick too). In the diagnostic the make still started with step 1, and with two spares in stock
   the deferral made the row worse (652 MB/s). Retry it only as part of a ContentBand design that
   owns every kick.
10. **Fixing step 2 itself**: on its own it is a 4 ms sync. Its cost is the queue it joins, not
    its bytes.

**Artifacts**: the round's profiles, event logs, stand-alone programs and probe tree are not in
the repository; the conclusions above are all they supported.

**Not checked**: the dedicated Linux benchmark host. Its pre- and post-merge runs were not read
in this round (iteration 2b reads them). The iteration-1 validation and every Linux statement
above waited on it. Untested: several streams, full scale, and J2/J3 at the
merged tip.

## Iteration 2b — 2026-11-27: on Linux at full scale the large row runs at the Maker's rate

*Later rounds:* iteration 6 found candidate 2 unavailable on the PM9A1 RAID 1 hosts, whose queue
reports `write_zeroes_max_bytes` 0. At iteration 6's tip the one-writer large row refuses no spare
at all, so the spare-bound picture below describes `7e3505d0e`, not the current code.
Iteration 7 built candidate 5, direct placement with `pwritev`, and measured it on this host:
the large row's throughput does not move, as predicted, but the rows that write into the page
cache gain up to 56% at 1 MiB records, whose copy costs far more than the 65,640 B record
measured here, and the large row's p99 falls 15–29%. The content-record pool stays, for a file
with no vectored write.

**Context.** This round read the dedicated Linux benchmark host (a Linux ext4 volume)
instead of the MacBook. It used three runs: the small pre-merge run with
pprof at `8922beb5` (`j1`/`j2`/`j3`), the full pre-merge run at `e5e487cb`, and the full
post-merge run at `7e3505d0e`, which has the read-ahead hint, the record buffer pool and the
opening spare. Both full runs use a 30 GiB large row, 1 MiB blocks and 10 × 1x. The round
looked only at structural changes in the journal's own Go code. The macOS make-sync question
from iteration 2 stays parked. Nothing was built.

### Full scale, before and after the merged stack (benchstat, n=10 each)

| Row | pre `e5e487cb` | post `7e3505d0e` | |
| --- | --- | --- | --- |
| J1_LargeSequential MiB/s | 204 ± 11% | 188 ± 8% | ~ (p=0.19): **no change** |
| — spare-refusals/iter | 104.5 | 107 | ~ (p=0.93) |
| — p99-write-waited µs | 840 | 367 | −56% |
| RawLargeSequential MiB/s (twin) | 825 | 853 | ~: the journal is at **22% of its twin** |
| J2_WriteScaling 1 / 4 / 16 / 64 MiB/s | 143 / 224 / 174 / 146 | 430 / 340 / 262 / 280 | **+201 / +52 / +51 / +92%** |
| J1_WriteSequential 64k / 256k / 1m-nosync | 4.06 / 5.70 / 4.85 GiB/s | 6.25 / 7.39 / 5.83 | +54 / +30 / +20% |
| J1_WriteSequential/64k-sync MiB/s | 31.1 | 18.8 | −40% (p=0.002), twin flat: **flag, below** |

On Linux the merged stack's wins carry over to every row that does not roll: J2 and the
unsynced rows. On the one row that rolls through many segments, they carry over to the p99 but
not to throughput. The −8% an earlier reading took from the large row is noise (p=0.19).

### Discovered

- **The large row is spare-bound, and the refusal waits are its wall time, not sub-millisecond
  pauses.** At full scale a block is 1 MiB, so one iteration is 30,720 write calls. The p99
  with waits, 367 µs, means at least 99% of calls take ≤ 367 µs each, ≤ 11 s in total. An
  iteration takes ~165 s. So **≥ 150 s (≥ 91%) sits in at most 1% of calls**: the ~107 refused
  rolls and the closing sync. That is ~1.4 s per refusal, about one make. The p99 cannot see
  107 calls out of 30,720 (0.35%), so "p99-waited ≈ p99" does not mean the waits are free.
  The arithmetic also matches as a rate: 120 segments in ~165 s is 0.73 spares/s × 256 MiB =
  **~186 MiB/s, which is the row's own rate**. On this host the stream writes each segment in
  ~0.1 s and then waits for the Maker. (Bench gap: the row reports no total wait time, so this
  comes from the bound, not from a direct reading. See candidate 3.)
- **Each fresh segment costs the device two segments of writes.** In the small pre-merge
  profiles the Maker is **59% (j1), 72% (j2) and 71% (j3) of all CPU samples**. 98.7% of
  `allocate` is the zero `pwrite`s and 1.2% is `fallocate`, and the make's own `Sync` adds
  another 16–20%. The writer's `WriteAt` is 10% of samples, including its `pwrite`s;
  `AppendRecord` is 2.6%, `memmove` 1.7%, and lock delay is 1.1 s over a 545 s profile. RFC 28
  Appendix A states the ceiling in its own decision box: *"Zero-filling every new segment would
  write each segment twice, so above half the device's bandwidth spares would run out and the
  fill would land on the write path."* At full scale that has happened. The device moves
  ~512 MiB per segment (fill plus data) in ~1.37 s, about 375 MiB/s against the twin's
  ~850. So two factors stack: **2× write amplification from the fill**, and a further ~2.3×
  from making and sealing at the same time on one device. The second factor is not attributed.
  Candidates are the fill's unwritten-extent conversions committing at the make's `fsync`, the
  seal's two syncs queueing with the make's, and two interleaved sequential streams on one volume.
- **The Linux production ceiling for sustained ingest, on the host's own numbers: about one
  Maker, ~190 MiB/s journal-wide, whatever the stream count**, for as long as the journal is
  growing (no retirement, so no recycle). J2 does not show this because a J2 iteration writes
  128 MiB, which the opening stock absorbs without a roll. Its +50–200% is real but measures
  bursts. A stock of 16 × 256 MiB absorbs about 4 GiB of burst, and anything sustained past
  that runs at the Maker's rate. Iteration 1's trigger ("the pool becomes the next wall") **has
  fired on Linux at full scale**, and "spare-pool waits never happen at stock" holds only at
  small scale and on macOS.
- **Lever 2 as framed (re-use retired segments as spares) is already built, and it writes no
  zeros.** `Retirer.recycle` (`segment/retire.go`) renames a full-sealed segment to a fresh id,
  syncs the directory, zeroes only its header slot and its 32-byte trailer, and syncs (RFC 28
  §2.2, R40/R41). Old records never verify under the new name (§2.2: "A recycled segment's old
  life never verifies"; `format/scan.go`). Ids are one-shot by design (the `Maker.last` decision),
  which is why a recycle draws a fresh id instead of re-adopting the old one. **Punching holes to
  blank a recycled segment would be a regression**: it brings back the unwritten extents that
  the Linux fill exists to avoid. The real gap is that recycling never runs here. A segment
  retires only when its content is released, and nothing releases content in the J1 rows or on
  a write-only node today, because no remote tier is wired. The bench that would exercise it,
  J8 (RFC 1 §9.6; RFC 28 Appendix A names it as the gate for the fill), does not exist.
- **Direct placement (the staging copy) is worth ≤ 2%.** Records have no footer. The layout is a
  96 B header with the payload CRC at [84,88) and the header CRC over [0,92), then for a write an
  8 B mtime and the payload, then padding to 8. The header therefore needs the payload's CRC
  before it is written. That is a read pass over the caller's buffer, which costs the same either
  way. A laptop micro-benchmark wrote 65,640 B records into resident pages: the copy alone takes 0.6 µs, copy plus `pwrite` 6.5–9.0 µs,
  and `pwritev` [header+mtime, payload] 5.2–7.0 µs, so **~1.3 µs per record**. That is ~11 ms
  of the laptop's ~767 ms iteration (~1.4%). On the host the row is spare-bound, so the gain is
  ~0. Readers need the record to be contiguous on disk, not written in one span: two iovecs
  that tear leave the same torn tail that a single non-atomic `pwrite` can leave. `unix.Pwritev`
  exists for darwin and linux in x/sys v0.50. Windows has no gather write for buffered files
  and keeps the copy. The code already marks this ceiling (`segment/stream.go`, the ponytail at
  the encode site: "only a vectored write would avoid").
- **Which iteration-2 findings hold on Linux.** *Hold:* the writer's Go code is a small share
  (≤ 3%), locks are irrelevant, and the make and the stream compete for one device. *macOS
  only:* the `F_FULLFSYNC` queueing numbers, the claim that a make's flush costs about the
  segment's own flush (on Linux a make is a full 256 MiB *write* plus its flush, which is
  worse), and the read-ahead hint's gain (a no-op on Linux by design; the Linux gains come from
  the pool and the opening spare).
- **Flag, not attributed: J1_WriteSequential/64k-sync −40% (p=0.002) with its twin flat.**
  The neighbouring sync rows are either noisy (256k-sync ±89–101%) or flat. The device's own
  4 KiB flush probe read p50 3.08 ms before and 1.39 ms after, so the host differed between the
  runs. This needs a same-hour pair on the host before anyone calls it a merged-stack cost.

### Candidates for iteration 3 (ranked)

1. **Make the large row report its spare wait (bench only, ~0.5 day).** Add the total of each
   call's waited-minus-attempt time per iteration as a metric, for example `spare-wait-ms/iter`.
   The finding above is a bound from p99 and wall time, and someone has already misread the p99
   once. The metric makes the attribution direct and gives every later candidate its gate.
   No RFC dependency.
2. **Pay the Linux fill without moving the bytes: `fallocate(FALLOC_FL_WRITE_ZEROES)` where the
   kernel offers it, falling back to today's zero writes on `EOPNOTSUPP`.** RFC 28 Appendix A
   already allows it: "or one zeroing allocation where the kernel offers one that leaves the
   extents written". The constant is in x/sys v0.50, and the host's kernel has it. The change is
   confined to `platform/alloc_linux.go`. `Allocated()`'s FIEMAP walk already checks that no
   extent is left unwritten, so it is the conformance check. Cost: ~1–1.5 days with tests.
   **Expected at full scale:** the fill's device bytes go away if the host's volume and the devices
   under it advertise write-zeroes. The row's ceiling then moves from a 512 MiB/segment cycle toward a
   256 MiB/segment one, an estimated **1.8–3× (≈ 350–550 MiB/s)**. That is an estimate from the
   arithmetic above, not a measurement. **Confirm first**, read-only: the volume's and its devices'
   `queue/write_zeroes_max_bytes` in sysfs. If it is 0, the kernel falls back or refuses and this
   candidate is dead on that host. This is our code's call
   choice, but its gain depends on the device. Say so when proposing it.
3. **J8, the steady-state row (~2–3 days).** J1 against a capacity well below the data written,
   with content released continuously, so segments retire and recycle (RFC 1 §9.6 J8; RFC 28
   Appendix A's gate). This measures the production steady state, where recycling is supposed
   to make the fill disappear, and it is what settles both the fill and the spare target. The
   full-scale large row today only measures the growth phase. Expected: refusals near 0 and
   the row near the twin, *if* recycling keeps up. If it does not, the RFC already says what
   happens next (raise the target). Dependency: the bench needs a driver that releases content
   (RFC 1 §7.1).
4. **The RFC's own gate on the fill:** J1's `Sync`-per-write row on the host with and without
   the fill. This is only worth running if candidate 2 is unavailable on the device. It
   overturns the fill only if unwritten-extent conversions cost less than the zero writes.
5. **Direct placement with `pwritev` (~2–3 days):** a simplification, not a speed lever. It
   deletes the content-record pool (P2, #6473) and its multi-MiB slabs, and gains ≤ 2% of
   wall time. Build it only if the pool's memory or code becomes a problem. If it is built, the
   counted-allocation pin stays where it is and the recovery copy path (`recovery/copy.go`)
   keeps `AppendRecord`.

Parked: ContentBand and refill pacing. They move makes out of bursts, and J2 no longer rolls
inside its window. They cannot lift a bandwidth-bound sustained stream.

**Artifacts**: the three runs' outputs, the benchstat table's inputs and the `pwritev`
micro-benchmark are not in the repository. The table was computed from the runs' raw outputs.

## Iteration 3 — 2026-11-27: the large row's budget, flush-behind, and the writer path

**Context.** Three studies on the same MacBook (APFS, `F_FULLFSYNC`) at the merged tip, which
by then also carried iteration 2b's candidate 1 (the large row's `spare-wait-ms/iter`). Scratch
timers and knobs, never committed, did the attribution. The first study closed the large row's
budget, the second prototyped flush-behind against it, and the third ranked the writer's own
per-write costs at 4 KiB and 64 KiB. Only the third built anything: the writer-path pull request
that carries this section.

### The large row's budget closes, and the roll is paying the Maker

Pooled over 47 iterations of seven same-session bases (small scale, 512 MiB per iteration,
712–725 MB/s). The timers partition the writer's wall, and the per-component medians sum to
754.9 ms against a wall of 755.3 ms.

| Component (per 512 MiB iteration) | ms | Share |
| --- | --- | --- |
| Rolls (2 seals and the opening roll) | 486 | **64%** |
| — seal step 1, `F_FULLFSYNC` of the records | 231 | 31% |
| — seal step 2, marker, footer, trailer and `F_FULLFSYNC` | 250 | 33% |
| `pwrite` of the records (8,194) | 104 | 14% |
| encode: `format.AppendRecord`, the copy plus the payload CRC32C | 73 | 10% |
| above the stream: `Handle.WriteAt` less `AppendRoll` (capacity, index, file locks) | 58 | 8% |
| the rest of `Stream.AppendRoll` | 13 | 2% |
| the closing `Handle.Sync` | 22 | 3% |
| spare parks | 0 | 0 refusals in 45 of 47 |

A 2 GiB steady state (8 seals per iteration) has the same shape, with a 216 ms spare park in 3
of 8 iterations: at volume the Maker starts to fall behind even on the Mac.

- **The roll is the Maker's preallocation commit.** An event timeline of 30 rolls: the take
  kicks the make, the make's `F_FULLFSYNC` starts 0.2 ms later and runs 232–248 ms, seal step 1
  ends at ~119 ms, and step 2 returns 3.6–4.1 ms after the make's sync does, in all 30. With the
  make's bill gone, step 2's own barrier is 8–9 ms. So each seal is ~116 ms of its own data
  flush and ~117 ms of waiting on the make.
- **Whoever syncs next pays the make's bill.** Dropping every make sync gave 1.33× at small
  scale and 1.04× at steady state, with the bill landing on the seals: the cost follows the
  preallocated extent, not the call that flushes it. A sparse spare (size only, no
  `F_PREALLOCATE`) was the only make whose bill disappeared. **The probes of a cheaper sync
  primitive did not run:** the segment files sit behind the durability layer's file wrapper,
  which did not pass the probe's sync choice through, so the plain-`fsync`, `F_BARRIERFSYNC` and
  directory-sync-only arms all ran the normal `F_FULLFSYNC` (found by a later round on the Linux
  host, where the same wrapper hid a writeback hint). Their figures (1.01×, 0.89×, 0.96×) are
  measurements of the unchanged code, and recommendation 1 stays open until a run whose
  pass-through is verified.
- **Dead end 9's mechanism, corrected.** Iteration 2's deferral suppressed only
  `Pool.Take(Content)`'s kick, and the large row never calls that: its roll's content comes
  through a capacity hold, and the kicks of `Pool.Hold` and `Hold.Take` fire within 0.1 ms of the
  take. The deferral moved nothing, and its 652 MB/s was noise (re-run: 0.99×). A real deferral,
  every make held until no roll is sealing, measured 1.28× at small scale with two spares but
  **1.08× at steady state**: a make (~230–250 ms) is longer than a segment's write phase
  (~115–130 ms), so it lands on the next seal instead.
- **No sync-bound flush lands mid-roll.** None in ~120 rolls: each seal's step 1 makes every
  record durable within ~0.35 s, so no record reaches its 1 s bound.
- **Step 1 is not size-proportional.** Its median falls as the cap grows (95, 78, 54 ms at
  256 MiB, 512 MiB, 1 GiB caps): a longer write phase gives kernel writeback time to clean the
  segment before the barrier.

Levers, against bracketing same-session bases (the twin was bimodal all session, so its ±25%
gate was unusable):

| Lever | small | 2 GiB steady | Owner |
| --- | --- | --- | --- |
| Sparse spare (`ftruncate` only) | 1.87× | **2.03×** | RFC 28 Appendix A: the make's space guarantee; ENOSPC would arrive at a record write |
| SegmentCap 1 GiB / 512 MiB | 1.40× / 1.35× | **1.98× / 1.65×** | RFC 28 §5 Q2 and RFC 1 §6 (the stock's footprint doubles) |
| Make held out of the seal window, two spares | 1.28× | 1.08× | in-code, below the gate |
| Merge the seal's two flushes | 1.00× | — | RFC 28 §2.5; do not ask |
| Seal step 1 as `F_BARRIERFSYNC` | not run: the probe's choice never reached the file | — | open |
| Deeper stock alone (`SpareTarget: 2`) | 0.96–1.02× | 0.91× | a setting |
| Faster CRC32C (interleaved arm64) | not run; ≤ 4% | | in-code, macOS only (amd64 is already interleaved) |

Every lever that clears 1.25× at steady state is RFC-owned and macOS-only. On Linux a make
zero-fills the whole cap, so neither the cap nor the sparse spare is expected to carry over; the
Linux analogue is iteration 2b's candidate 2.

### Flush-behind: refuted, and the reason transfers

The prototype: once a segment's unsynced tail passes a threshold, the sink's `Track` asks the
durability worker for an ordinary active-segment sync, at most one in flight, never blocking the
appender. It does shorten step 1: from ~109 to ~52 ms when a flush landed shortly before the
roll. But step 2 still ends 3–4 ms after the make's sync in every variant, so the roll lasts as
long as the make whatever step 1 does, and the time step 1 saves is absorbed by step 2. Each
flush-behind sync is one more `F_FULLFSYNC` (device busy time +12% to +73%), and a seal that
starts while one is in flight waits it out in the drain.

| | Result | Gate |
| --- | --- | --- |
| Large row, 512 MiB | 1.00–1.03× | ≥ 1.15× |
| Large row, 2 GiB steady | 0.94–1.04× at 32 and 128 MiB; 0.81–0.89× at 64 MiB | ≥ 1.15× |
| J1 4k-nosync, full scale (the knob fires on small records) | **0.86×, 0.83×** (two pairs, opposite order) | ≥ 0.9× |
| J1 sync rows | 0.99–1.13× (a waiter always asks first) | ≥ 0.9× |

Two further costs: RFC 1 §5.2 states the bound adds "at most one [flush] per stream per second",
and flush-behind breaks that (~60 per second at 2 GB/s with 32 MiB); and a 4 KiB threshold turned
16 tests red and hung one, each assuming that only a waiter or the bound issues a sync. If the
make ever stops being the wall and the seal becomes it, the form to try is a writeback hint, not
a durability sync: `sync_file_range(SYNC_FILE_RANGE_WRITE)` on Linux, which claims nothing
durable and leaves the §5.2 budget and its tests standing. macOS has no such primitive.

### The writer path: a quadratic scan, and what shipped

The macOS CPU profile could not attribute the writer: SIGPROF lands on syscall-heavy threads,
so a 64 KiB run put all of the writer in `pwrite` and showed no CRC32C, which costs ~5 µs per
record. Attribution came from wall-clock accumulators on the write path read by a scratch
micro-benchmark: one writer appending one file in order, no syncs, no roll.

| Slot (ns per write, probe medians) | 4k before | 4k after | 64k before | 64k after |
| --- | --- | --- | --- | --- |
| **`Durability.Durable` in the publish** | **18,270** | **63** | 1,278 | 57 |
| `pwrite` of the record | 4,300 | 3,618 | 30,570 | 29,778 |
| encode (copy and CRC32C) | 644 | 550 | 8,846 | 8,561 |
| `appendMu`, `Track`, the worker's wake, complete | 855 | 817 | 3,429 | 2,806 |
| index publish | 746 | 666 | 892 | 847 |
| `Capacity.Take` and the second tag check | 326 | 258 | 349 | 350 |
| deferred: grant release, unpin, domain unlock, exit | 314 | 224 | 312 | 279 |
| file append domain `Lock` | 119 | 59 | 364 | 60 |
| `beginCall` and the first tag check | 110 | 63 | 187 | 65 |
| **Total** | **26,162** | **6,742** | 46,801 | 43,386 |

- **`Durable` scanned the stream's ledger oldest first** for the record the write had just
  appended at its tail. The ledger holds every unsynced record, so a nosync burst made the scan
  quadratic: ~18 µs of a ~26 µs 4 KiB write. Scanning newest first gives the same answer, since
  a location names one record, and takes it to ~60 ns. Other streams' ledgers are still scanned
  whole, so a several-stream journal pays O(streams × ledger) per write; the code's `ponytail:`
  names the upgrade.
- **The pull request ships that scan and four small trims**: an empty grant release skips the
  capacity mutex (the iteration 1 item); a share binds its exit once; the drain's leave is
  deferred outside the append loop, so its closure is not heap-allocated; file-lock entries and
  their release are reused from a per-shard free list of four. `maxWriteAllocs` goes 9 → 5 and
  `maxReadAllocs` 7 → 4.
- **Measured on the Mac**, same-hour pairs: J1 4k-nosync at full scale (32,768 writes)
  **210 → 759 MB/s (3.6×)**, the scan alone 738 MB/s; the micro-benchmark's 4 KiB write
  24.2 → 6.0 µs. The gain grows with the burst (1.11× at small scale's 2,048 writes) and is nil
  on the large row (705 → 706 MB/s), which seals every 4,096 writes and is device-bound. The
  trims together save ~150–200 ns and 4 allocations per write, under every row's spread: they
  are justified by allocation rate, not MB/s. The pull request's description carries its own
  benchstat pair.
- **Overwriting a small hot file is pathological.** A micro-benchmark that overwrote a 1 MiB
  file in place spent 38% of all CPU in `index.(*retainedSet).edit` under the durability
  worker's `LiftSuperseded`, a quadratic retained set. Background work, not the writer's path,
  and not pursued; worth a look for J1's overwrite rows.
- **On macOS, `pwrite` into a segment costs 3–4× a raw one** (3.0–4.4 µs for a 4 KiB record
  against 2.0 µs into an `ftruncate`d file). That is APFS preallocation and partial pages: the
  macOS track, not in-code.

Once the scan is gone, the writer's CPU above `pwrite` is ~3 µs at 4 KiB and ~13.6 µs at
64 KiB, of which the CRC is 8.6 µs and the worker's wake 1.6 µs.

### Not built, with the evidence that would reopen it

- **No wake while the bound timer is armed (B2): rejected, and it needs the RFC 1 owner.** It
  fails `TestRearmKeepsTheBoundFromTheRecordsOwnStamp` and `TestOneTimerIsOutstandingPerStream`
  (`durability/spec_test.go`): those pins say each record's bound runs from its own stamp, and
  B2 would stamp a record at the next fire, so a record in a later segment than the fire's sync
  could wait up to two bounds. The exact version stamps the record with its arrival time, which
  the stream already reads before `appendMu` and could carry in `Written`. That changes the
  durability layer's stamp semantics, so it is RFC 1's call. Worth asking only if the wake
  (~1.6 µs, ~5% of a trimmed 64 KiB write) matters.
- **The grant's allocation and the Claimed-and-Release fold** were not prototyped: ~7 ns of mutex
  and one ~20 ns allocation, and both touch the "Claimed before Release" order in `write.go`.

### Dead ends added

11. **Waking the durability worker only for the first unstamped record (B).** Correct, and saves
    nothing: whenever the worker keeps up every record is the first unstamped one. Track's slot
    went 707 → 1,012 ns at 4 KiB.
12. **Flush-behind as a durability sync**, above: the roll waits on the make, not on step 1.
    Retry only as a writeback hint, and only once the make stops being the wall.
13. **Merging the seal's two flushes**: 1.00× at stock; the second flush's own cost is ~8 ms per
    roll. Do not send the RFC question. (Step 1 as `F_BARRIERFSYNC` was meant to be tested beside
    it, but that probe never reached the file, so it is not a dead end.)

**Not checked**: the dedicated Linux benchmark host. There `pwrite` is cheaper and the CRC is
already interleaved, so the scan's share of a write should be larger still, but no run backs it.
Several streams (J2), where the scan fix helps only the record's own stream. A CPU profile of
flush-behind's 4k-nosync regression, and three of its 4 KiB reds, which were not root-caused.

**Artifacts**: the probes, event logs and rejected diffs are not in the repository; the
conclusions above are all they supported.

## Iteration 4 — 2026-11-30: the write path's shared crossings

*Iteration 5 overturned "Not built" (e) below: stream-local admission was built, as capacity
lanes, and the tracker's ring with it.*

**Context.** Measured at `65aa93af3` on `develop`, where #6704 had already moved `Stream.Room` to
a published atomic (the issue's option a), so `Take` no longer nests the stream's append lock in
the capacity mutex. The question was whether the remaining shared crossings per write could bring
4 KiB writes at 16 writers to 1.25× on null storage. The bench is `BenchmarkWriteCostNull`
(`pkg/journal/conformance/writecost_bench_test.go`): the segment's writes, syncs and allocations
answer at once, so ns/op is the journal's Go code. Two boxes, both loaded by other work during the
round: the M5 MacBook (load 5–12 on 10 cores) and a 4-vCPU Linux arm64 VM on it, which another
process shared at times. Every pair is interleaved, n=20, benchstat; spreads of ±10–50% were
normal, so only p ≤ 0.05 counts.

### Discovered

- **The capacity mutex is no longer the serialisation point.** VM mutex profile, 4 KiB, 16 writers,
  one stream, 200,000 writes: the stream's append lock holds ~67% of the delay (the completion
  section's unlock alone 59%, the reservation 5%, the drain's leave 3%), the durability stream's
  mutex taken in `Track` 18%, the file append domain 5%, and `c.mu` 5% (`Take` 2.6%, `Grant.Wrote`
  1.5%, `Grant.Claimed` 1.0%). The issue's 89% on `c.mu` was measured before #6704.
- **`Track`'s mutex is contended by the publish, not the worker.** With the per-record wake gone
  (below) the delay at `Track`'s unlock stays at 17%: every writer's `publishPiece` asks `Durable`
  about its own record, which takes the same stream mutex, while `Track` holds it under the
  append lock.
- **Nothing scales with writers, not even across streams.** w16 on 16 streams costs what w16 on
  one stream costs (VM 4.4 against 5.3 µs per write, Mac 4.0 against 4.4), and on the VM the w16
  rows barely move between `GOMAXPROCS` 1, 2 and 4. A CPU profile at w16 on one stream runs at
  197% of 400%: half the Ps wait. Per write, a 16-writer run burns 3–4× the CPU of a one-writer run.
- **The bench was timing the ledger's growth.** 13% of the CPU at w16 on one stream was
  `growslice` of the durability ledger inside `Track`, under the append lock: each doubling copies
  every unsynced record. Compaction keeps the capacity, so a stream in steady state does not pay
  it; the bench opened a fresh journal per row and paid it every time. The bench now runs an
  untimed warm pass and a sync first.
- **The per-record wake costs one writer, not sixteen.** The worker's kick channel holds one
  token, so at 16 writers the wakes coalesce; at one writer each record's wake runs a whole worker
  pass. That is why suppressing it moves the one-writer rows and not the 16-writer ones.

### Built and kept

**(d) no wake per record while the sync timer is armed.** While a timer is outstanding, `Track`
stamps the record with the worker's newest clock reading (taken at each pass's start, at a
bound's fire and at each arm) and sends no wake. The stamp is never later than the worker's own
observation would be, so no record is synced later than before; it can be earlier than the
record's arrival, so a record may be synced sooner. A bound's sync sets the reading to its own
now, so the bound's syncs stay a bound apart, and a stream whose timer stopped wakes the worker
as before, so a record after idle time gets its whole bound. RFC 1 §5.2 states only "within a
fixed time bound after the write" and no stamp semantics, so it needs no change.
`TestRearmKeepsTheBoundFromTheRecordsOwnStamp` and `TestOneTimerIsOutstandingPerStream` hold;
the first's comment now says which reading the later record carries. Three tests on the injected
clock and the seam's crash image pin it: a record in a segment the armed timer's record is not in
is durable within a bound of its arrival; two bound syncs stay a bound apart when the fire's pass
spends time before its sync; a record after an idle stream is not synced early.

| Warm bench, n=20 | 4k w1 ns / p99 µs | 4k w16-s1 ns / p99 µs | 64k w1 ns / p99 µs | 64k w16-s1 ns / p99 µs |
| --- | --- | --- | --- | --- |
| VM before | 5.00 µs / 20.4 | 5.30 µs / 675 | 17.5 µs / 42 | 8.24 µs / 1,547 |
| VM after | **4.23 µs (−16%, p=0.046) / 9.7 (−52%, p=0.000)** | 5.44 µs / 630 (~) | 16.9 µs / 51 (~) | 7.47 µs / 1,266 (~) |
| Mac before | 4.43 µs / 21.6 | 4.38 µs / 424 | 18.7 µs / 45 | 5.27 µs / 760 |
| Mac after | 3.96 µs / 19.9 (~; p50 −10%, p=0.008) | 4.19 µs / 430 (~) | 20.3 µs / 57 (~) | 5.33 µs / 716 (~) |

The same pair on the unwarmed bench read Mac 4k w1 p99 −65% (p=0.040). The 16-writer gate of the
issue (1.25×) is not met by this or by anything below.

### Measured and reverted

- **(b) `Index.CheckWrite` before `Take`'s section.** Prototype (the call moved above `c.mu.Lock`,
  its refusal returned after the version check): every row `~` on both boxes, n=10 (Mac 4k w16-s1
  3.63 → 3.28 µs, p=0.19; VM 5.86 → 5.04 µs, p=0.35). It shortens a section that holds 5% of the
  delay. Not worth the refusal-order and double-count care a real version needs (the index counts
  its own refusal, which a version-limit refusal would then shadow).
- **The drain's leave without the append lock** (the "third `appendMu`" of the issue's option e).
  The count became an atomic and only the leave that reaches zero takes the lock to wake the seal.
  On the warm bench no row moved (VM 4k w16-s1 against the base 5.30 → 4.89 µs, p=0.076; against (d) alone nothing); on the unwarmed
  one the Mac's 64k w16-s1 read +44% ns (p=0.049) and +72% p99 (p=0.013). A crossing removed does
  not show, which also refutes the model this round started from, that each contended crossing
  costs one hand-off latency of serial time.

### Not built

- **(c) one settle per write.** `Wrote` and `Claimed` together hold 2.5% of the delay at w16; one
  fewer crossing cannot reach 1.25×, and it needs RFC 1 §6's reserved-gauge ruling and a change to
  `TestWriteAt_ReservedBytesFallsAfterRecordWritten`. Reopen only with a profile where `c.mu` is
  again a large share (a ≥ 128-writer workload, or the reference host).
- **(e) stream-local accounting.** Its admission half has the same 5% ceiling and would need RFC 1
  §6 changed; its stream half, the drain's leave, is above.
- **Two levers this round found, unbuilt:** the publish's `Durable` taking the stream mutex
  `Track` holds under the append lock (17% of the delay; a lock-free "not yet covered" answer for
  the record just appended would remove it, but a moved record's answer has to stay exact), and
  the ledger's growth, which stalls every writer of a stream for a copy of every unsynced record
  whenever a burst outgrows the capacity a previous one left.

### (f) combining append, a design note

The refuted combining writer moved each record's copy and `pwrite` into one leader, which then
copied under the inode lock alone. The option left is narrower: combine only the Go-side
sections of the append lock, never the I/O. A writer publishes its request (header, body length,
roll options) to a per-stream queue and tries the lock; the holder reserves offsets, tracker
slots, `Track` order and the drain count for every queued request in one hold, and hands each its
reservation; each writer encodes, checksums and writes its own record outside the lock as today;
completions are queued the same way and one holder runs every waiting completion, its `Track`,
pin, tracker completion and catalog entry, in one hold. Per write the stream lock is crossed once
per batch rather than three times per record, and the worker sees one `Track` batch. What it has
to keep: a roll in the middle of a batch (the leader reserves up to the segment's room and the
rest wait on the roll's gate, as parked appends do now), `Track` before the slot's completion
(R10's synced-through), the drain count covering every reserved request (R85), and the file
append domain's order, which a batch keeps because a file has one writer at a time. Before
building it, measure what this round could not: whether the serial time at 16 writers is the
sections' length or their hand-offs. The leave experiment above says removing a short crossing
does not help, so the lever may be the completion section's length (`Track`, its mutex, the
ledger) rather than the count of crossings; a batch shortens both. Prototype it behind the warm
bench at w16-s1 on the reference host before any RFC question.

**Built and refuted (2026-11-30).** The prototype, commits `acbd865a0` and `fa398b00d`, reverted
right after them, kept each writer's encode and `pwrite` outside the lock. A writer queued its
section, either a reservation or a successful completion, on a lock-free stack. The goroutine
that won the combiner role by compare-and-swap ran every queued section in one hold of
`appendMu`. It then woke each waiter on its own buffered channel and handed the role to the next
batch, or stored false and checked the queue again. The uncontended path ran from the caller's
own stack, with no allocation.

The combiner served only the plain fit. A closed or stopped stream, a seal in flight, a roll
already started, or a record that had to be split or rolled went back to the append's own loop.
Failed writes kept their own locked completion. Three tests held the combiner role to put a whole
batch in its queue: a roll in the middle of a batch, a close while requests were queued, and a
failed write inside a batch. Each failed on its assertion when its guard was removed. An
independent review found no lost wake-up, pool-reuse or invariant bug. It did find that a writer
the combiner served never takes `appendMu` itself, so the lock-order recorder stops checking that
writer's held locks.

What it did:

- **Lock delay fell, wall time did not.** The VM mutex profile at 4 KiB, w16-s1 and 200,000 writes
  showed total delay down from 9.6 s to 6.9 s. Combining the completion alone halved it, from
  7.5 s to 3.9 s. The CPU stayed at about 230–280% of 400%.
- **Medians rose and the p99 fell: writers waited for a batch instead of for the lock.** On both
  boxes, the n=20 runs alternated which build went first in each pair:

| Row (n=20) | VM ns/op | VM p50 | VM p99 | Mac ns/op | Mac p50 | Mac p99 |
| --- | --- | --- | --- | --- | --- | --- |
| 4k w1-s1 | 2.50 → 2.49 µs (~) | ~ | ~ | 1.90 → 1.94 µs (+2.1%, p=0.050) | ~ | ~ |
| 4k w16-s1 | 3.66 → 3.88 µs (~, p=0.19) | +86% (p=0.000) | **−20% (p=0.002)** | 2.75 → 2.88 µs (**+4.9%, p=0.011**) | +40% | **−21% (p=0.000)** |
| 4k w16-s16 | ~ | ~ | ~ | ~ | ~ | ~ |
| 64k w1-s1 | ~ | ~ | ~ | ~ | ~ | ~ |
| 64k w16-s1 | 5.09 → 5.37 µs (~, p=0.063) | +157% | **−36% (p=0.000)** | 3.18 → 3.61 µs (**+13.6%, p=0.000**) | +53% | ~ |
| 64k w16-s16 | ~ | ~ | ~ | ~ | ~ | ~ |

The issue's gate needs 1.25× in ns at 4 KiB, 16 writers. Neither box comes close, and the Mac
is slower. Load during the runs: the VM's own load average was 0.6–2.6 on 4 vCPUs, while its
host carried other work. The Mac was at 7.6–9.3 on 10 cores. The spreads were ±3–32%.

This confirms what the leave experiment above suggested. The append lock's hand-offs are not
the serial time at 16 writers: they can be removed, and every write still costs the same.
Whatever caps the w16 rows lies elsewhere. The Ps stay half idle, so the next places to measure
are the scheduler's park and wake, the capacity sections and the publish. **Reopen** only with a
profile where the time between the append lock's sections, measured by a trace rather than by
the mutex profile's delay, is a large share of the wall time per write. One example is the
reference host, with more cores and a cheaper `pwrite`. The prototype commits still exist in the
branch's history for that run.

**Not checked**: the reference host, where more cores and a cheaper `pwrite` change both the
queue and the Go share; a quiet box (every figure here carries other work's noise); Linux
amd64.

### Where the time goes at 16 writers: an execution trace (2026-11-30)

**Method.** `BenchmarkWriteCostNull` at 4 KiB, rows w1-s1, w16-s1 and w16-s16, at `4f859738d`.
Each row ran once with `-benchtime 50000x -trace` on the Mac (10 Ps, load 3.5–4.2) and on the
VM (4 Ps, own load 0.0–0.8, quiet host). The traced ns/op matched the untraced runs within the
usual spread, so the tracer did not distort the rows. A small `golang.org/x/exp/trace` program,
not in the repo, took the timed pass's 16 writer goroutines: the last ones the bench's `pass`
closure created. Within that pass's window it summed each writer's time in Running, Runnable
and Waiting, and keyed each wait by the stack that blocked. It also recorded who woke each
writer, the Runnable→Running latencies, and the time-weighted count of Ps and goroutines
executing. CPU profiles of 400,000 writes per row, and a `-cpu 1,2,4` sweep on the VM, cover
what the trace cannot: what the Running time is spent on.

**Writer time per write.** These are sums over all 16 writers, so they add up to 16× the wall
time per write. "Ps busy" means goroutines executing, averaged over the window.

| Row | Wall | Running | Runnable | Blocked: `c.mu` | Blocked: stream append lock | Blocked: other | Ps busy |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Mac w1-s1 | 1.72 µs | 1.61 (94%) | 0.08 | — | — | 0.01 | 1.1 of 10 |
| Mac w16-s1 | 2.13 µs | 15.8 (47%) | 10.5 (31%) | 3.38 (10%) | 3.72 (11%) | 0.45 | 7.5 of 10 |
| Mac w16-s16 | 1.82 µs | 15.1 (53%) | 10.1 (35%) | 3.18 (11%) | 0.03 | 0.17 | 8.4 of 10 |
| VM w1-s1 | 1.88 µs | 1.78 (95%) | 0.09 | — | — | 0.01 | 1.05 of 4 |
| VM w16-s1 | 2.51 µs | 8.9 (23%) | 26.2 (66%) | 1.81 (5%) | 2.36 (6%) | 0.15 | 3.6 of 4 |
| VM w16-s16 | 1.86 µs | 6.7 (23%) | 19.3 (66%) | 3.27 (11%) | 0.02 | 0.09 | 3.6 of 4 |

`c.mu` is the capacity mutex, taken at `Take` (`take.go:516`), `Grant.Wrote` and
`Grant.Claimed`. The stream append lock is `AppendRoll`'s reservation (`stream.go:781`) and
completion sections, `leaveDrain`, and the roll's `Cond.Wait`. Runnable→Running after an
unblock took p50 4–7 µs, p90 22–48 µs and p99 57–97 µs. The writers outnumber the Ps, so this is
the queue for a P, not scheduler latency.

### Discovered

- **The w16 rows are CPU-bound, and the Ps are not idle.** In the timed window the VM's 4 Ps
  run goroutines 91% of the time (3.63 of 4), and the Mac's run 7.5–8.4 of 10. Iteration 4's
  "197–280% of 400%" came from CPU profiles. Their percentage covers the whole run (open,
  spares, the warm pass and its sync, the b.N=1 round), not the timed pass. The limit is CPU
  per write: a writer's Running time per write grows from 1.6–1.8 µs at w1 to 6.7–8.9 µs on the
  VM and about 15 µs on the Mac. That is about as fast as the Ps grow, so the w16 rows stay near
  w1. The VM sweep shows the same shape: w1 costs 2.3–2.6 µs at `GOMAXPROCS` 1, 2 and 4, and
  w16-s16 costs 2.1–3.3 µs at each of them.
- **The extra CPU is contention, mostly on `c.mu`.** VM, w16-s16 against w1 (diffed profiles,
  equal write counts): 4.0 s of extra CPU in 0.8 M writes, about 5 µs per write. Of that, 45% is
  under `Take`, `Wrote` and `Claimed`, and 96% of all `sync.Mutex` lock and unlock CPU is at those
  three sites. The rest: the slow paths' `semacquire`/`semrelease` with the sema-root
  `runtime.lock2` and futex, the contended fast-path CAS, spinning, and the starvation clock's
  `nanotime`, which is costly on this VM. The journal's own code also runs 2.5× slower per write
  (1.6 → 4.1 µs), spread thinly over many functions. That spread is the signature of
  shared cache lines moving between cores, not of a hot spot. On the Mac, the same slow paths
  run through Darwin's `runtime.lock2`, which sleeps on a pthread condition variable: 40–44% of
  all CPU, plus 16–20% in the scheduler's `runqgrab` spin. Darwin inflates the cost of
  contention about 2× over Linux, so decisions go by the Linux figures.
- **Sixteen streams share `c.mu`, and that is enough to cap them.** At w16-s16 the capacity
  mutex is the only contended lock. It holds 97% of the writers' blocked time on both boxes,
  and its unlocks are 95% of all wake-ups (`Take`'s unlock alone 50%). Next come the dirty list
  in `Core.Account` (55–68 ns per write) and `Set.AddRecord` (16–76 ns). The durability worker
  ran under 1% of one P, the bench harness shares no lock, and the null storage takes no lock.
  So w16-s16 does not scale because every write crosses one journal-wide mutex three times. This
  revises iteration 4's 5% ceiling for (c) and (e). That figure was `c.mu`'s share of the
  *mutex profile's delay* at w16-s1, where the stream lock hid it. Its share of the CPU is what
  caps the row.
- **This is why removing the stream lock's hand-offs did not move ns/op.** At w16-s1 both
  locks are contended, each holding about half the blocked time. Combining the append lock's
  sections left the three `c.mu` crossings, which by the row above are enough to keep the box
  CPU-bound on their own.
- **GC is not a factor.** Mark ran during 1–3% of the window, writer assists cost at most
  51 ns per write, and there were 2 allocations per write.
- **At w16-s1 on the VM, 19% of writes were refused for want of a spare** and retried through
  `RetrySpare`'s `Gosched` (9,631 of 50,000; on the Mac 1,256). Each refusal pays a `Take` and
  a release under `c.mu`. That is 6.6% of the writers' time, which the row charges to the pool
  rather than to the write path.
- **The tracker's completion shift is quadratic when a head writer is descheduled.** At
  `GOMAXPROCS=1` with 16 writers on one stream, 58% of all CPU was `memmove` in
  `segment.(*tracker).complete` (`stream.go:197`). A writer preempted between its reservation and
  its completion holds the head slot while the others keep reserving. When it completes, each
  pop copies the whole remaining slice. The row read 2.8 µs in one run and 3.9–5.6 µs in
  others, depending on whether a preemption landed in that window. At 4 Ps it is 0.5% of the
  CPU. The `ponytail:` on `tracker` names exactly this trigger ("if the in-flight depth of a
  real journal makes the shift show in a profile"), and a server with more writers than Ps
  meets it.
- **The bench harness is cheap but not free.** `time.Now`/`time.Since` per write, together with
  `jbClock.Now`, which the journal reads in `publishPiece`, cost 4–6% of the CPU on the VM. Each
  writer's `took[w] = append(...)` stores a slice header into one shared array, so neighbouring
  writers false-share a cache line on every write. That costs well under one 2% step.

### Levers, ranked (estimates are for Linux at 4 KiB, 16 writers)

1. **Take `c.mu` off the per-write path:** stream-local admission (iteration 4's (e)), with
   `Wrote`/`Claimed` settled per stream and reconciled journal-wide in batches, or at least
   (c), one settle per write. At w16-s16 this removes up to 45% of the extra CPU. That is about
   2.3 µs of CPU per write, so on 4 Ps roughly 1.86 → 1.2–1.4 µs (−25 to −35%), if nothing else
   takes over as the contended line. (c) alone removes one of the three crossings: −8 to −12%.
   At w16-s1 the stream lock then caps the row, so pair it with a revisit of the combining
   append. It needs RFC 1 §6's ruling, as (c) and (e) already noted.
2. **A real ring in `segment.tracker`** (moving head, unrolled only on growth), as its `ponytail:`
   says. It removes the quadratic burst: on the VM at one P, about 4.4 → 2.8 µs per write, with
   no bimodal runs. It does nothing at 4 Ps in this bench. Production carries more writers than
   Ps, so it matters there. About 20 lines, no RFC question.
3. **The w16-s1 bench's spare refusals.** Give the row's pool enough spares, or measure the
   row with refusals counted separately, so the write path's cost is not mixed with the pool's.
   About −5% on the VM row; this is about measurement, not production.
4. **The clock reads per write** (`publishPiece`'s clock, `sync.Mutex`'s starvation clock,
   which fewer contended crossings also remove). 0.3 µs of CPU per write on the VM, less where
   `nanotime` is a cheap counter read.
5. **The harness's shared `took` headers:** keep each writer's samples in a local slice and
   store it once. Under 2%; bench-only.

**What a host trace should confirm.** Build on the Mac and copy to the reference host:

```bash
GOTOOLCHAIN=go1.26.10 GOOS=linux GOARCH=amd64 go test -c -tags 'journal_conformance journal_bench' \
  -o conf.amd64 ./pkg/journal/conformance
# on the host, TMPDIR on disk:
for r in w1-s1 w16-s1 w16-s16; do
  ./conf.amd64 -test.run '^$' -test.bench "BenchmarkWriteCostNull/^4k\$/^$r\$" -test.benchtime 50000x -test.trace $r.trace
  ./conf.amd64 -test.run '^$' -test.bench "BenchmarkWriteCostNull/^4k\$/^$r\$" -test.benchtime 400000x -test.cpuprofile $r.cpu
done
./conf.amd64 -test.run '^$' -test.bench 'BenchmarkWriteCostNull/^4k$/^w16' -test.benchtime 200000x -test.count 5 -test.cpu 1,2,4,8,16
```

It should confirm four things. (1) In the timed window, the goroutines executing are close to
`GOMAXPROCS`. (2) At w16-s16, `c.mu`'s three sites hold most of the blocked time and most of the
wake-ups. (3) Running time per write grows with the Ps. If it grows faster than on 4 Ps, the
row slows down as cores are added. (4) `nanotime` is cheap there, which would drop lever 4.

**Not checked:** the host itself; a quiet Mac; whether the extra CPU outside the lock calls
falls once `c.mu` stops bouncing, or belongs to other shared lines (`reserved`, the tag tallies,
the stream's state).

## Iteration 5 — 2026-11-30: the tracker's ring and the capacity lanes

*Closed 2026-12-01 on the reference host: the PR ships the ring, the lanes, the worker's
no-wake-while-armed and the catalog entries' kept capacity. With sixteen writers saturating
one stream its closed-loop p99 rises; "The accepted trade", at the end, states it.*

**Context.** Levers 1 and 2 of the trace above, built on `e8e2dde10`. The rows are
`BenchmarkWriteCostNull` at `-benchtime 50000x`, three builds interleaved n=20 with the order
alternating each round (base `e8e2dde10`, the ring alone, the ring and the lanes), on the Mac
(10 Ps) and on the VM (4 Ps). Both ran while the Mac carried other work at load 19–32, so the
VM's absolute figures are 2–4× its quiet ones and the spreads run ±10–100%: only p ≤ 0.05 counts.

### Built and kept: a real ring in `segment.tracker`

The tracker's in-flight slots are now a power-of-two ring with a moving head: a pop moves the
head and nothing else, and a growth unrolls the ring so the oldest slot lands at index 0. The
`ponytail:` that named this trigger is gone. `TestStreamTrackerAPopMovesNoOtherSlot` (a pop
leaves the waiting slot where it was; fails on the shifting slice) and
`TestStreamTrackerPrefixMatchesTheModelAcrossWrapAndGrowth` (20 seeds, the prefix against a
plain model while the slots wrap and grow wrapped; fails on a lost head offset or a broken
unroll) hold it.

The quadratic burst needs a deep in-flight queue, which 50,000 writes rarely build: at
50,000 writes, n=20, `-cpu 1,4`, no row moved on either box. At 400,000 writes it shows:

| 4k w16-s1, 400,000 writes, n=20 | ns/op `-cpu 1` | ns/op `-cpu 4` |
| --- | --- | --- |
| VM | 8.39 → **3.05 µs (−64%, p=0.000)** | 4.07 → 4.16 µs (~) |
| Mac | 8.18 → **2.96 µs (−64%, p=0.000)** | 3.55 → 3.53 µs (~) |

Single runs at `-cpu 1` on the VM read 4.7–12.6 µs before and 2.2–2.8 µs after: the bimodal
runs are gone. p50 and p99 did not move; the burst lands on whole runs, not on the tail.

### Built and kept: capacity lanes (option (e), the admission half included)

Each append stream has a lane (`capacity/lanes.go`): the room granted on the stream (the old
`grantedRoom` map), and version and index-entry credit leased from the journal-wide figures. A
plain write of a share with no limit, a seeded tag, that fits its stream's room is admitted
under the lane's own leaf lock: it spends one version and its entries from the lane, draws its
version with the counter's compare-and-swap, and moves the room. Its `Wrote`, `Claimed` and
`Release` take no capacity lock either. The capacity section refills a lane after each take it
admits (64 versions, up to 128 entries, never more than the figures leave free).

What keeps it exact:

- **The credit stays counted.** Leased versions sit in `heldVersions`, leased entries in
  `pendingEntries`, as a reservation's do, so no other admission can spend them. What a lane
  drew or its grants claimed stays counted until the lane is folded, so the figures only ever
  stand above the truth between folds: every check against them fails closed.
- **Every refusal recalls first.** Before a version or index refusal, in `Take`, `Reserve` and
  `DrawVersion`, every lane is folded and its credit recalled under the capacity mutex, then
  the check runs again. Leased credit never refuses a write the bound has room for.
- **The share's figures.** `shareTally` is a per-tag atomic now. A share with a limit keeps the
  section on every take and its landing under the mutex, where the limit reads tally and
  reserved bytes as one. A lane's landing adds the tally before it lowers the reservation, so a
  limit set while it is in flight sees the figure high, never low.
- **The index's count.** `Claimed` no longer serialises on the mutex, so a fold can leave
  nothing pending while a publish has spent the entries a pre-check counted. The section names
  the pre-check's count against the index again whenever nothing is held. An independent review
  found this as a confirmed bug in the first build (a write granted with the index full);
  `TestLane_TheSectionChecksTheBoundAfterAFoldLeftNothingPending` holds it.
- **Lock order.** The lane lock is an unranked leaf: nothing is acquired under it outside the
  capacity mutex, and only a holder of that mutex holds two lanes. RFC 1 §8.3's one-lock-per-
  domain rule needs a sentence for it, proposed in this branch.
- **`Stats` is unchanged.** `ReservedBytes` and the per-share reserved figures move per write, as
  before; nothing reported lags. `PendingEntries` folds and leaves out lane credit.

Nothing on disk moved, so durability and crash behaviour are unchanged and no crash test applies:
the capacity figures are memory, rebuilt at open.

Tests: the whole capacity suite runs with lanes on (its rig's in-section `Room` check now accepts
the lane's section), plus five lane tests, each seen failing on its assertion with its guard
removed: a covered write is admitted, landed, claimed and released while the test holds the
capacity mutex; a take on one lane recalls the versions another leased; a reservation recalls a
lane's entries; a take recalls another lane's entries; 16 writers on two lanes are granted exactly
the versions the limit leaves.

Loaded hour (Mac load 19–32), the first build (with one allocation more per write, below):

| n=20, base → ring+lanes | VM ns/op | VM p99 | Mac ns/op | Mac p99 |
| --- | --- | --- | --- | --- |
| 4k w1-s1 | ~ | ~ | ~ | ~ |
| 4k w16-s1 | ~ | ~ | ~ (3.62 → 2.77 µs, p=0.096) | ~ |
| 4k w16-s16 | **5.45 → 3.37 µs (−38%, p=0.000)** | **1,344 → 560 µs (−58%, p=0.000)** | **2.70 → 1.28 µs (−53%, p=0.001)** | **439 → 231 µs (−47%, p=0.017)** |
| 64k w1-s1 | 37.3 → 30.0 µs (−19%, p=0.046) | −33% (p=0.049) | ~ | ~ |
| 64k w16-s1 | ~ | ~ | ~ | ~ |
| 64k w16-s16 | ~ | ~ (p=0.075) | ~ | ~ |

The ring alone moved no row at 50,000 writes. The issue's gate, 1.25× in ns and p99 at 4 KiB and
16 writers, is met on 16 streams on both boxes and not on one stream: there the stream's append
lock holds the other half of the blocked time, as the trace predicted. (The combining append
was named the lever left for it here; the host's runs below keep it refuted.)

**Where the contention moved.** The VM, 4 KiB, w16-s16, one traced run of 50,000 writes each,
analysed as in the trace section above:

| Per write (sum over 16 writers) | Ring alone | Ring and lanes |
| --- | --- | --- |
| Wall | 2,143 ns | 948 ns |
| Running | 7,680 ns | 3,557 ns |
| Waiting | 3,862 ns | 821 ns |
| Waiting on `c.mu` (`Wrote`, `Claimed`, `Take`) | 1,250 + 1,234 + 973 ns | 0 (the lane lock: 1 ns) |
| Waiting on the dirty list in `Core.Account` | 266 ns | 485 ns |
| Waiting on `Set.AddRecord`'s mutex | 93 ns | 304 ns |
| Unblocks of writers | 41,730 | 2,065 |

The capacity mutex is gone from the write path, and the CPU per write halves with it, as the
trace section predicted. The two journal-wide locks left on every write, the dirty list and the
set's record ledger, are the next shared crossings; both are now the whole of the waiting. The
Ps stay busy (3.8 of 4 executing), so the row is still CPU-bound, at half the CPU.

**An allocation the first build added.** The first build carried the index's answer from the lane
into the section in a pointer that escaped, one more allocation per write on every row (2 → 3).
The counted-allocation pin is 5 per write, so it did not catch it; a separate commit passes the
answer by value. The n=20 rows above were measured with that allocation; the confirmation runs
below are of the final head.

**The final head, confirmed.** VM, base against `ea229fb0e`, n=20 interleaved, a quieter hour (VM
load 0.1–1.5, the Mac host still busy):

| Row | ns/op | p99 |
| --- | --- | --- |
| 4k w1-s1 | ~ | ~ |
| 4k w16-s1 | ~ | ~ (355 → 410 µs, p=0.11) |
| 4k w16-s16 | **2.42 → 1.18 µs (−51%, p=0.000)** | ~ (309 → 445 µs, p=0.13) |
| 64k w1-s1 | ~ | ~ |
| 64k w16-s1 | ~ | **756 → 871 µs (+15%, p=0.026)** |
| 64k w16-s16 | **4.84 → 3.65 µs (−25%, p=0.000)** | **966 → 653 µs (−32%, p=0.043)** |

allocs/op 2 → 2 on every row. The p99 at 4k w16-s16 fell 47–58% in the loaded runs and did not
move in this one. With the CPU halved the writers rarely block, and a writer that does waits for
a P behind fifteen CPU-bound ones: the trace's runnable→running p99 after an unblock rose from
149 µs to 1.3 ms while the unblocks fell twentyfold. The tail is then the run queue, and it is
measured only on boxes with more writers than Ps. The 64k w16-s1 p99 rise appears in this run
only (the loaded n=20 read ~ for it), with one row of twelve at p=0.026.

**J1 on a real file, no regression.** `BenchmarkJ1_WriteSequential` 4k-nosync and 64k-nosync,
`DITTOFS_BENCH_SCALE=small`, a bench directory on disk, base against the final head:

- VM, n=20 (with Streams1/4/16 as well): no row moved in ns. p99 fell on Streams4 64k (−42%,
  p=0.000) and Streams16 64k (−21%, p=0.049), and read +37% on Streams1 4k (p=0.007). A targeted
  rerun of that row, n=20 with the ring alone beside it, read ~ (682 → 797 µs, p=0.091; the ring
  alone 882 µs, p=0.53).
- Mac, n=30, quiet of this round's other work: 4k 27.2 → 27.0 ms (~, p=0.51), 64k ~ (p=0.59); p99
  ~ on both. An earlier n=20 run that overlapped the VM's test run read 4k +69% (p=0.046); the
  samples were trimodal (about 17, 35 and 60 ms) and the clean rerun does not reproduce it.

B/op rose 1–8% on every row (the grant carries the lane and a flag); allocs did not move.

**Kept.** Both changes: each beats noise where it was aimed and no row regresses on a rerun.

**Not checked:** the reference host (more cores and a cheaper `pwrite`; whether w16-s1 is then
the stream lock alone, and whether the run-queue tail above shows there); a quiet Mac; Linux
amd64; a profile of limited shares, which still take the section on every write (the lane's
`ponytail:` names the upgrade).

**Next levers.** At w16-s16 the dirty list in `Core.Account` and `Set.AddRecord`'s mutex are the
whole of the waiting; both are journal-wide and crossed on every write. At w16-s1 the stream's
append lock caps the row. (This named the combining append as the lever; the host's runs below
show the lock's tail is its wake chain, which batching trades for a higher median, and keep it
refuted.)

### The reference host: one stream's tail is the stream's lock, not the lane

The reference host (linux/amd64, 16 Ps, n=10 interleaved) bisected the PR's code commits from
base `0aab5054e` to the head `5d92a592a`, one step at a time: the worker's no-wake-while-armed,
then the tracker's ring, then the lanes. The lanes step alone carries the one-stream p99 rise,
while lowering its ns/op.

| p99 µs | base | + no-wake | + ring | + lanes |
| --- | --- | --- | --- | --- |
| `WriteCostNull` 64k w16-s1 | 184 | 183 | 182 | 273 (+48%, p=0.000) |
| J1 `WriteSequential` 4k-nosync | 376 | 399 | 383 | 624 (+66%) |
| J1 `Streams1` 4k-nosync | 334 | 347 | 332 | 554 (+66%) |

The no-wake step reads +4–6% on the J1 rows, inside their spread; the ring gives it back. At
4k w16-s1 the whole stack read 124 → 140 µs (+13%).

A `GOMAXPROCS` sweep of 4k w16-s1 on the same host put the rise at every count but one: +60% at
2 Ps (320 → 520 µs), +70% at 4 (106 → 180), +20% at 8 and 16, none at 1.

**The lane is not where the tail waits.** The host's execution traces of 4k w16-s1, each wait
of a writer counted from its block to its next run, by the site it blocked at (50,000 writes):

| Blocks over 100 µs | base | lanes |
| --- | --- | --- |
| `c.mu` (`Take`, `Wrote`, `Claimed`) | 38 | 0 |
| the lane's lock (`takeLane`) | — | 7 |
| `appendMu` at the reservation | 158 | 253 |
| `appendMu` at the completion | 17 | 63 |
| `appendMu` in `leaveDrain` | 21 | 102 |

Counted per write on the Mac at 50,000 writes, 4k w16-s1: 98% of takes are admitted on the
lane, the lane refills once per 65 writes, 800–900 takes per run find it dry and take the
section, and no take recalls credit (`reclaim` ran 0 times). w16-s16 refills at the same rate.
The hypotheses about the lane itself — a refill held under its lock, its mutex starving, the
fast path failing on one stream, a convoy with `appendMu` — each predicts waits at the lane's
lock or at `c.mu`, and the trace has neither.

**What moved.** With the capacity mutex off the write path, `appendMu` is the one lock every
write of the stream crosses, three times: at the reservation, at the completion, and in
`leaveDrain`. Its blocks rose 45% (16,616 → 24,058 at the three sites) and those over 100 µs
2.1× (196 → 418). Of the time in those stalls, 85–95% at each site is spent waiting for the lock, not for a P
once woken: the unfair `sync.Mutex` lets running writers take it ahead of a woken waiter, so the mean
falls while the tail grows. The leave's own crossing only drops a count a seal waits on; its
comment said it "costs nothing the completion did not already pay", which the trace refutes
under the lanes.

It is not the crossings of `c.mu` alone that kept base's tail short. Two diagnostic builds of
the head put empty `c.mu` crossings back, on the VM, n=20, 4k w16-s1 p99: in `Wrote` and
`Claimed`, 771 µs (base 600, head 768); in those and after a lane's take, 818 µs (base 572, head
737). Neither returns to base. What base still had ahead of `AppendRoll` is the whole section
under `c.mu`, not an empty crossing; that is not tested.

**Built, then reverted: the drain's leave takes no lock above zero.** `Stream.pending` is an atomic; it rises
under `appendMu` as before, and a leave drops it with no lock, taking `appendMu` only when it
empties the drain, to broadcast. A seal and the end's notifier read the count under the lock
and park in the same hold, so the broadcast, which waits for that lock, finds them parked: no
wake is lost. A drained seal's `Load` of zero is ordered after every leave's `Add`, so it sees
what each append did before leaving. One writer per stream leaves at zero every time and
crosses as before; sixteen leave above zero almost always, two crossings per write instead of
three. `TestStreamDrainLeaveAboveZeroTakesNoLock` (fails on the old leave, which waits for the
lock the test holds) and `TestStreamDrainLastLeaveWakesTheWaiter` (2,000 rounds of a waiter and
two racing leaves; fails when the last leave never broadcasts) hold it.

**Measured locally.** With sixteen writers on 10 or 4 Ps the local one-stream p99 sits at
0.5–3 ms, run-queue and scheduler noise well above the host's 124–273 µs: the Mac shows no
rise, the VM shows it on 4k w16-s1 alone. Base, the PR head and the fix, interleaved n=20 (`WriteCostNull` at
50,000 writes; J1 4k-nosync, one write burst each; the Mac and the VM ran at the same time,
so both were loaded):

| Mac, n=20 | ns/op base → head → fix | p99 base → head → fix |
| --- | --- | --- |
| 4k w16-s1 | 15.2 → 10.4 (−31%) → 12.5 µs (−18%, p=0.035) | ~ (574 → 618 → 645 µs) |
| 4k w16-s16 | 10.7 → 8.3 (−22%) → 8.8 µs (−17%, p=0.002) | 452 → 150 (−67%) → 196 µs (−57%, p=0.000) |
| 64k w16-s1, 64k w16-s16 | ~ | ~ |
| J1 `Streams1` 4k-nosync | 1.26 → 0.95 (−24%) → 1.01 s (−20%, p=0.030) | ~ |
| J1 `Streams16` 4k-nosync | ~ | ~ |

| VM, n=20 | ns/op base → head → fix | p99 base → head → fix |
| --- | --- | --- |
| 4k w16-s1 | ~ | 641 → 858 (+34%, p=0.004) → 778 µs (+21%, p=0.023) |
| 4k w16-s16 | ~ | 557 → 44 (−92%) → 39 µs (−93%, p=0.000) |
| 64k w16-s1 | 59.6 → 67.5 (~) → 78.9 µs (+32%, p=0.015) | ~ |
| 64k w16-s16 | ~ | 2,205 → 486 (−78%) → 680 µs (−69%, p=0.000) |
| J1 4k-nosync, all three | ~ | ~ |

The VM's 4k w16-s1 is the one local row that shows the host's rise. The fix takes a third of it
back, and against the head it reads ~ (858 → 778 µs, p=0.43); a second VM run of the w16-s1
rows alone, n=20, read base 600, head 768 (+28%, p=0.027) and fix 694 µs (~ against base,
p=0.36). Both boxes read 4k w1-s1 slower in ns/op on the head and the fix than on base (Mac
+78% and +54%, VM +37% and +43%, p ≤ 0.009) while its p99 did not rise, which the host's
bisection did not report.

On the Mac the fix against the head moved no row in ns/op and none in p99 but 4k w1-s1 (9.2 → 16.3 µs,
p=0.007; base 14.8 µs, ~ against it), a row whose leave always empties the drain and so
crosses the lock exactly as before. The mechanism shows in traces of 4k w16-s1 on the Mac,
three runs each: blocks in `leaveDrain` fall from 1,100–2,300 per run to 19, and the blocks at
the three `appendMu` sites from a mean of 4,500 to 3,300 (base 3,500).

Pooling the two VM runs, n=40, 4k w16-s1 p99: base 589, head 756 (+28%, p=0.000), fix 694 µs
(+18% against base, p=0.047; −8% against the head, p=0.033). The fix takes back about a third
of the rise; it does not reach base.

**The reference host, and the revert.** n=10 interleaved, the lock-free leave against the lanes
alone: at 16 Ps it lowered 4k w16-s1 p99 (142.9 → 124.5 µs, −13%, p=0.000) and ns/op (−10% at
4k, −6% at 64k), and left 64k w16-s1 p99 where it was (285 → 283 µs, ~). At `-cpu 4` it raised
the p99 it was built to lower: 4k w16-s1 179 → 211 µs (+18%), 64k 552 → 606 µs (+10%), both
p=0.000. J1 4k-nosync moved −2% (`WriteSequential`) and +3% (`Streams1`, p=0.029). It does not
beat the lanes alone on the rows it was aimed at, so it is reverted; the PR's code is the lanes
and the ring again.

**The refill is not the tail: refuted by tagging each write.** A temporary build (never
committed) tagged every timed write of `WriteCostNull` 4k and 64k w16-s1 with its admission path
(admitted on the lane, a dry lane sent to the section, a lane that fell through for another
reason), whether its section refilled the lane, and its time in each part of the write: the
domain lock, `Take`, `c.mu`'s wait and hold, `appendMu`'s wait and hold at the reservation and at
the completion, a park on a running seal, a roll, and the rest. VM, 4 vCPUs, n=6 interleaved
against base with the same instrumentation:

| VM, per run of 50,000 writes | base 4k | lanes 4k | base 64k | lanes 64k |
| --- | --- | --- | --- | --- |
| writes admitted on the lane | — | 98.3% | — | 97.8% |
| dry-lane writes (refills among them) | — | 1.6% (1.5%) | — | 1.6% (1.5%) |
| chance a refilling write is in the slowest 1% | — | 0.8% | — | 1.2% |
| dry-lane writes another writer's refill beat (share in the slowest 1%) | — | 0.12% (10%) | — | 0.04% (2%) |
| writes whose `Take` exceeds 300 µs | 114 | 52 | 148 | 66 |
| writes whose completion wait on `appendMu` exceeds 300 µs | 61 | 172 | 287 | 394 |
| writes whose unlocked part of `AppendRoll` exceeds 300 µs | 185 | 416 | 616 | 870 |
| writes whose time after `AppendRoll` (`Wrote`, publish, `Claimed`) exceeds 300 µs | 504 | 136 | 649 | 252 |

A write that refills its lane is no likelier to be in the p99 set than any other write. The
few that found the lane dry while another writer refilled it are likelier, but they are 60 writes
a run, about six of the 500 slowest; `Take` waits less on the lanes than on base. The candidate fixes the hypothesis
named — refilling ahead of a low-water mark, a single-flight refill — would change writes that
are not in the tail, and are not built. The unlocked part of `AppendRoll` includes the
`leaveDrain` crossing of `appendMu` and `Set.AddRecord`; on the VM its long values are mostly a
writer waiting for a P (sixteen writers on four). The instrumented runs did not reproduce the
VM's p99 rise itself (median of six, 4k: base 687, lanes 648 µs), so on this box the tagging
locates where time moved, not why the host's p99 rose.

**Where the host's tail moved: `appendMu`, as lock waits.** The host's traces of 64k w16-s1
(one run each, 16 Ps; p99 base 196, lanes 246, lock-free leave 245 µs), stalls over 100 µs by
site:

| Stalls over 100 µs | base | lanes | lock-free leave |
| --- | --- | --- | --- |
| `c.mu` (`Take`, `Wrote`, `Claimed`) | 66 | 1 | 0 |
| the lane's lock (`takeLane`) | — | 3 | 5 |
| `appendMu` at the reservation | 400 | 457 | 559 |
| `appendMu` at the completion | 143 | 294 | 399 |
| `appendMu` in `leaveDrain` | 51 | 153 | — |
| park on a running seal (cond wait, both sites) | 129 | 181 | 109 |

Of the lanes' `appendMu` stalls over 100 µs at the reservation and the completion, 68–76% of the time is spent waiting for the lock, not for a
P. The writers' unblocks fall from 41,551 to 22,439 (17,633 with the lock-free leave) while the
p50 from an unblock to running rises from 6.5 to 10.7 µs. The hold times did not grow (tagged on
the VM, median hold at the reservation 0.12 → 0.08 µs, at the completion 0.25 → 0.21 µs).

**The reading.** Sixteen writers on one stream form a closed
loop whose one serial section is `appendMu`. On base a writer also queued at `c.mu`, three
times a write, with a real hold each time; the lanes took that queue away, so the writers that
waited there now wait at `appendMu`, the one mutex left, and `sync.Mutex` lets a running writer
take it ahead of a woken waiter until that waiter has waited 1 ms. More waiters at an unfair
lock lowers the mean and lengthens the tail, which is what every box shows at w16-s1. The
lock-free leave fits the same reading: one crossing fewer makes each writer's loop faster, so
more of them arrive at the other two crossings at once — at 16 Ps the throughput gain wins,
at 4 the extra arrivals do. It also explains why the diagnostic builds' empty `c.mu`
crossings returned nothing: an empty crossing holds no one, so no queue forms there.

**The host's per-write tagging confirms it.** The tagging build above, on the host, base and the
lanes instrumented alike, n=6 at 16 and 4 Ps, `WriteCostNull` 4k and 64k w16-s1. On base the
slowest 1% of writes spend their time at the capacity mutex (`Take` 12–16%, `Wrote` and
`Claimed` after `AppendRoll` 40–45%) and the rest at `appendMu`. On the lanes it is all
`appendMu`: about 40% waiting at the reservation, 36% in the unlocked part of `AppendRoll`
(the drain's leave included) and 20% at the completion.

Base's tail is split between the capacity mutex and the stream's lock; the lanes' is all at the
stream's lock. As on the VM, refilling writes are not over-represented in the slowest 1%, about
60 dry-lane writes a run lose to another writer's refill, `appendMu` is not held across `Take`
or a refill, and its holds did not grow. The refill hypothesis is refuted on the host too.

**The mechanism: the same waiting, in fewer and longer parks.** The time a write spends parked
on a lock is conserved: 15.5 µs per write on base and 15.0 on the lanes at 4k, 16 Ps, and in
both builds the mean latency is 16 × ns/op, as a closed loop of sixteen writers requires. The
lanes deliver it in fewer, longer parks, and the p99 tracks the park's length:

| Mean park on a lock | base | lanes |
| --- | --- | --- |
| 4k, 16 Ps | 55 µs | 72 µs |
| 4k, 4 Ps | 53 µs | 85 µs |
| 64k, 4 Ps | 87 µs | 150 µs |

A trace of 4k w16-s1 shows why. Mean sleepers on `appendMu` rise from 3.33 to 4.76; of the
parked `Lock` calls, 22% park again after being woken on base and 38% on the lanes; the p50 from
a wake to running rises from 3.3 to 5.8 µs. `sync.Mutex` does not hand the lock to the writer it
wakes: a running writer takes it first, and the woken one parks again until it has waited 1 ms.
With the capacity mutex's queue gone, the waiting it held lands at the one queue left, and the
woken writers there lose the lock again, more often.

**A fair lock prices fairness.** A diagnostic build, never committed, gave `appendMu` a strict
FIFO hand-off. Its p99 fell below base (4k w16-s1 78 µs and 64k 168 µs at 16 Ps; 72 and 160 µs
at 4), which confirms the mechanism. It paid for it everywhere else: p50 35–84 µs, ns/op +83% at
4k and +276% at 64k, and in the paced runs below it could not sustain 70% of base's rate.
Rejected.

**Open loop: the tail is the roll and the seal, as on base.** A temporary pacing patch, never
committed, drove 4k and 64k w16-s1 with Poisson arrivals at 50%, 70% and 90% of base's
closed-loop rate and timed each write from its scheduled arrival. The pacer's own p99 lateness
was 13–29 µs, so the cells are valid.

| p99 from the schedule, base / PR / catalog fix | 50% | 90% |
| --- | --- | --- |
| 4k, 16 Ps | 7.9 / 9.1 / 8.2 ms | 11.6 / 14.4 / 13.2 ms |
| 64k, 16 Ps | — | 4.9 / 4.8 / 3.5 ms |

Every build's open-loop p99 is about 1–9 ms at 4k even at half load, while each write's own
service p99 stays at 30–260 µs: the open-loop tail is backlog that builds behind the roll and
seal stalls, the same on base. Against base, the PR reads +3–24% at 4k and equal or better at
64k.

### Built and kept: the catalog entries keep their capacity across a roll

Commits `24d9baa3c` and `a24af3bc2`. The stream's catalog entries, `s.entries`, were reset to
nil at every roll, so the completions regrew the slice under `appendMu`, copying every entry so far on each doubling: 84 regrowths per
timed pass of 200,000 writes at 4k, 784 at 64k. The durability ledger keeps its capacity and
does not regrow. The roll now keeps the array (the seal has already cloned the entries) when the
ended segment held no more than `cap >> minRecordClass` records, 65,536 at 256 MiB: about
4.7 MB, up to about 6 MB with append's growth, per stream. A segment of smaller records drops it
as before, so a stream of header-only records does not hold some 186 MB for good.

| Host, n=8, p99 µs | base | PR | PR + fix |
| --- | --- | --- | --- |
| `WriteCostNull` 4k w16-s1, 16 Ps | 128 | 139 | 126 |
| 64k w16-s1, 16 Ps | 183 | 281 | 171 |
| 4k w16-s1, `-cpu 4` | 114 | 179 | 146 |
| 64k w16-s1, `-cpu 4` | 330 | 561 | 536 |
| J1 `WriteSequential` 4k-nosync | 385 | 625 | 619 |
| J1 `Streams1` 4k-nosync | 354 | 551 | 541 |
| J1 `Streams16` 4k-nosync | 127 | 113 | 111 |

ns/op of the fix against base: −17% at 4k w16-s1 and −14% at 64k; the sixteen-stream rows stay
where the lanes put them (−55% and −41%). The fix returns the null rows at 16 Ps to base and
leaves the J1 rows where they were: J1's timed burst is half a segment, so it never rolls.

**J1's tail is the same wake chain.** The tagging build on J1 `Streams1` 4k-nosync, n=6, whose
burst has no roll, seal or spare event. The slowest 1%, mean µs, base against the PR with the
fix:

| Slowest 1%, mean µs | base | PR + fix |
| --- | --- | --- |
| `appendMu` at the completion | 263 | 513 |
| `appendMu` in the drain's leave | 77 | 164 |
| `appendMu` at the reservation | 213 | 236 |
| capacity and after `AppendRoll` | 77 | 24 |
| `pwrite` | 8 | 10 |

`appendMu` is held about 0.2 µs per crossing, so these waits are wake chains, the mechanism
above. `WriteSequential` also overlaps the spare pool's background zero-fill (about a third of
its writes overlap a 1 MiB conditioning write), equally in both builds.

### Not built

- **The drain's leave folded into the completion section.** It needs `Set.AddRecord` moved
  ahead of the completion, against the rule that the drain holds the segment Active until
  `AddRecord`, and it changes the loop as the lock-free leave did, so the sign is expected to
  be mixed.
- **A queue in front of the stream.** It rebuilds the queue the lanes removed.
- **Longer spinning on `appendMu`.** It helps the writers that barge and hurts at 4 Ps.
- **Refill ahead of a low-water mark, or a single-flight refill.** The refill is not in the tail.
- **A bounded hand-off on `appendMu`** (starvation after about 100–200 µs instead of the
  runtime's 1 ms). Estimated 2–9% of throughput. **Reopen** on a production profile showing
  the saturated one-stream shape.

### Dead ends added

- The combining append stays refuted: its prototype (iteration 4) traded p99 −20–36% for p50
  +86–157%, the same trade the fair lock makes. The one-stream tail is the lock's wake chain,
  not its count of crossings.
- The lane's refill as the one-stream tail: refuted on the VM and on the host by per-write
  tagging.
- The drain's leave without its lock: −13% p99 at 16 Ps, +10–18% at 4; reverted.

### The accepted trade

With sixteen writers saturating one stream, the closed-loop p99 rises about 50–60% (the J1
one-stream rows, and the null rows at 4 Ps), while the p50 halves and the throughput rises.
Sixteen streams run about twice as fast; one writer per file is unchanged; below saturation the
p99 does not rise materially; and the dominant open-loop tail, the backlog behind the roll and
the seal, predates this PR. Two follow-ups carry what is left: the stream append lock's queue
under saturation, and the roll and seal stall, which needs an RFC ruling on sealing before the
successor opens.

## Iteration 6 — 2026-12-10: bigger and sparse spares on Linux

*Neither lever is adopted. The sparse spare is a dead end on Linux; the 512 MiB cap is parked
with its trigger below.*

**Context.** Iteration 2's lever table measured a sparse spare (2.03×) and a 512 MiB
`SegmentCap` (1.65×) on the MacBook, and predicted that neither carries over to Linux, where a
make zero-fills the whole cap. This round tested both on Linux at full scale, on three builds of
`c09940c19`:

- **base**: the journal unchanged. The bench gained `BenchmarkJ1_LargeSequential4` and its twin
  `BenchmarkRawLargeSequential4`: the large row split across four writers, each writing a quarter
  of the span to its own file and syncing it at its end.
- **512m**: `SegmentCap = 512 << 20`.
- **sparse**: the Maker only truncates a new spare to the cap (no allocation, no zeros), and the
  pool's background conditioner is off, so no spare is ever zero-filled.

The host is the `ditto-run --bench` host (Ryzen 7 PRO 8700GE, 61 GiB, two Samsung PM9A1 512 GB
in md RAID 1, ext4 without `discard`), the whole machine to itself, without `-race`. The rows are
`J1_LargeSequential` and `J1_LargeSequential4` with their twins, 30 GiB in 1 MiB blocks,
`-benchtime=1x -count=3` per job, six jobs interleaved base, 512m, sparse, twice: n=6 per build.

### The first run was void: the device's state, not the builds

The first run (2026-12-09) had no trim between jobs. Each job writes and deletes 360 GiB, and the
volume trims only weekly. The first job's one-writer row ran 660–710 MB/s; the five after it ran
275–455 MB/s, whatever the build, while the raw one-writer twin held 725–955 MB/s, inside its gate.
The drift followed the job order, so that run's throughput comparisons (sparse +33%) are noise.
Its p99 and refusal figures agree with the second run's below (512m: four-writer refusals −61%,
p99 −11%; sparse: p99 +19% and +37%), so those survive the device's state.

The second run (2026-12-10) ran after the queue began to trim every filesystem and drop the page
cache before each job (1–15 s, up to 200 GiB trimmed). Its two base jobs agree: the one-writer
row 670–711 MB/s after count 1, the four-writer row 920–991 MB/s. Count 1 of each job is the
fastest (one-writer: 755–1,680 MB/s). Counts 2–3 settle at 670–720 MB/s in four jobs of six; in
the other two (one 512m, one sparse) count 2 stayed fast as well (874 and 1,362 MB/s). A
fresh trim and an empty page cache both precede count 1, and this round cannot separate them.

### Results (second run, benchstat, n=6)

| Metric | base | 512m | sparse |
| --- | --- | --- | --- |
| J1_LargeSequential MiB/s | 665 ± 43% | 760 ± 111% (~, p=0.18) | 948 ± 37% (~, p=0.24) |
| J1_LargeSequential4 MiB/s | 893 ± 6% | 850 ± 11% (~, p=0.49) | 930 ± 10% (~, p=0.49) |
| p99-write-µs, one writer | 523 | 514 (~, p=0.09) | 629 (**+20%**, p=0.002) |
| p99-write-µs, four writers | 593 | 543 (**−8.5%**, p=0.002) | 708 (**+19%**, p=0.002) |
| spare-refusals/iter, four writers | 18.5 | 6.5 (**−65%**, p=0.002) | 18.5 (~) |
| spare-wait-ms/iter, four writers | 3,532 | 1,701 (**−52%**, p=0.004) | 2,800 (−21%, p=0.037) |

The one-writer row's wide spreads are count 1 (above). The raw twins show no change, except the
sparse build's raw one-writer row at +3% (p=0.009), which runs no journal code. The one-writer row
refuses no spare in any build.

### Discovered

- **A sparse spare buys no throughput on Linux and costs a fifth of the p99**, at one writer and
  at four. Each write lands where the make wrote nothing, so the filesystem allocates on the write
  path, the cost RFC 28 Appendix A's fill exists to keep off it (inferred from the p99, not
  profiled). It also drops the make's space guarantee
  (ENOSPC would arrive at a record write). Its four-writer refusals do not fall: each wait is a
  fifth shorter, since a make no longer writes zeros, but the count stays at 18.5. Four writers
  rolling together exhaust the stock whatever a make costs, so the zero-fill is not what the
  four-writer row waits on.
- **A 512 MiB cap halves the rolls, and with them the four-writer refusals and wait, but not the
  throughput.** The four-writer p99 falls 8.5%; the one-writer row, which never refuses, does not
  move. The stock's footprint doubles (16 × 512 MiB), which needs RFC 28 §5 Q2 and RFC 1 §6.
- **Iteration 2b's candidate 2, `fallocate(FALLOC_FL_WRITE_ZEROES)`, is dead on this hardware.**
  The volume's queue reports `write_zeroes_max_bytes` 0, the check that candidate names.

### Not built

- **A 512 MiB `SegmentCap`.** The gain is in the four-writer tail of a row already at ~90% of its
  twin, and it costs the doubled footprint and two RFC rulings. Reopen on a production profile
  where spare refusals under several writers dominate the tail. Measure a deeper stock
  (`SpareTarget`) on Linux first: it lowers refusals without changing the cap, and iteration 2
  measured it only on macOS.

### Dead ends added

14. **A sparse spare on Linux**, with or without the conditioner: p99 +20%, no throughput, no fewer
    refusals. Retry only on a filesystem with no unwritten-extent conversion cost, and only with an
    RFC ruling on the make's space guarantee.
15. **`FALLOC_FL_WRITE_ZEROES` on the PM9A1 RAID 1 hosts**: the device does not offer it. Retry on
    hardware whose volume and devices report a non-zero `write_zeroes_max_bytes`.

**Artifacts**: the three builds, the four-writer rows and both runs' raw outputs are not in the
repository; the conclusions above are all they supported.

## Iteration 7 — 2026-12-10: one write per record, and a sync of one file's blocks

*The vectored write is built (#7993); io_uring, a linked write and sync, and a sync of one
file's blocks are dead ends.*

**Context.** Two questions. First, whether a record's header and payload can reach the file as
one operation. They already do: `AppendRecord` copies the header, a write's modification time,
the payload and the padding into one pooled buffer, and the stream writes it with one `pwrite`.
What is left to remove is the copy of the payload. Second, whether a sync of a file sharing a
segment with another can cover only its own blocks, rather than the `fdatasync` of the whole
segment that `Stream.Sync` makes.

Iteration 2b ranked the first as candidate 5, direct placement with `pwritev`, worth at most 2%
of the large row's wall time.

The journal could not answer the second question as it stands. Its durability is a prefix: a
sync covers the segment through an offset, and the marks and recovery trust that offset. A
sync of one file's blocks would either claim the other file's records durable or need that
model redesigned, so the question was asked of the device first, with raw micro-benchmarks
that run no journal code. The host is iteration 6's.

The variants:

- **1a, io_uring**: a content record written as one `IORING_OP_WRITEV` of three buffers (the
  header and modification time, the caller's payload where it lies, the padding), through a
  minimal io_uring client with a pool of rings.
- **1a, pwritev**: the same three buffers through one `pwritev`.
- **1b** (micro): a 4 KiB or 64 KiB `pwrite` and `fdatasync`, against a write linked to an
  `fsync` (`IORING_FSYNC_DATASYNC`) in one io_uring submission. 1024 synced writes per run.
- **2a and 2b** (micro): one writer streams 1 MiB blocks unsynced into a ring of eight 256 MiB
  segments, a sealer `fdatasync`s each segment the stream leaves, off the writer's path, as a
  seal does, and a second writer appends 4 KiB records into the current segment, syncing each.
  The second writer's sync is an `fdatasync` of the segment (today's), or
  `sync_file_range(WAIT_BEFORE|WRITE|WAIT_AFTER)` over its record followed by a device cache
  flush, an `fdatasync` of a clean second file (2a), or the range alone, which flushes no cache
  and is not durable (2b, the ceiling). Each arm runs 30 s, with the stream unpaced (saturated)
  or paced at 400 MB/s, about half the device.

### Results

1a, benchstat, n=9 per build, each variant against the base run in the same session:

| Row | pwritev | io_uring |
| --- | --- | --- |
| `J1_WriteSequential/1m-nosync` MiB/s | **+56%** | +56% |
| `J1_WriteSequential/256k-nosync` MiB/s | +7% | +7% |
| `J1_WriteSequential/64k-nosync` MiB/s | +4% | −6% |
| `J1_WriteSequential/4k-nosync` MiB/s | ~ | **−23%** |
| `J1_LargeSequential` MiB/s, one writer and four | ~ | ~ |
| `J1_LargeSequential` p99-write-µs, one writer | −15% | −16% |
| `J1_LargeSequential` p99-write-µs, four writers | **−29%** | −19% |
| B/op, rows of 64 KiB and up | −50% to −99% | −50% to −99% |
| allocs/op | +5% to +49% | +4% to +98% |

The sync rows of `J1_WriteSequential` show no throughput change. `J1_MixedDurability` and
`1m-sync` cannot be read (the measurement rule above): the afternoon's io_uring jobs all ran in
the slow mode of `J1_MixedDurability` and its base jobs in the fast one, which read as a −81%
regression, but the night's base jobs ran in the slow mode too.

1b: no difference. p50 about 1.3–1.4 ms and p99 about 4.6 ms in both arms, at 4 KiB and at
64 KiB (n=20).

2a and 2b, benchstat, n=8, the synced writer's write and sync:

| Stream paced at 400 MB/s | fdatasync (today) | range + flush (2a) | range alone (2b) |
| --- | --- | --- | --- |
| p50 | 4.4 ms | 3.1 ms (~, p=0.10) | 0.038 ms |
| p99 | 9.2 ms | **30 ms (+229%)** | 0.30 ms |
| p99.9 | 23 ms | **122 ms (+425%)** | 0.35 ms |
| synced writes in 30 s | 6,600 | 6,600 | 618,000 |
| a seal's p50 | 5 ms | 144 ms | 63 ms |
| the flush alone, p50 / p99 | — | 2.8 / 13 ms | — |

Saturated, 2a cut the p99 by 55% (355 to 158 ms) but the stream fell 41% (2.1 to 1.2 GiB/s),
with the stream waiting on the sealer for 26–28 s of each 30 in every arm.

### Discovered

- **The copy costs CPU, which shows only where the device is not the limit.** The page-cache
  rows gain up to 56%, and the large row's write tail shortens, but its throughput, the
  device's, does not move.
- **io_uring from Go costs more per write than the copy it saves below 64 KiB.** Reaching the
  descriptor, filling the ring and entering the kernel cost more than `pwritev`, which gets
  the same gain on large writes and loses nothing on small ones.
- **A sync's floor is the device cache flush.** The range alone takes 38 µs; the flush that
  makes it durable takes 2.8 ms at p50, most of today's 4.4 ms. A sync of one file's blocks
  cannot go below it.
- **Whole-segment syncs are cheap at steady state.** The synced writer's frequent `fdatasync`s
  keep the segment nearly clean, so each one writes little besides the flush. A range sync
  leaves the stream's pages dirty for the seal, whose p50 rises from 5 to 144 ms, and a flush
  that meets a seal waits behind it: the tail triples.
- **A 250 ms run of the same question reported p50 −88%.** It measured the first `fdatasync`
  dragging the page cache's start-up backlog, not the steady state.

### Built

- **The vectored write**, through `pwritev` (#7993): a content record is written as its pooled
  header prefix, the caller's payload and its padding, with no copy.

### Dead ends added

16. **io_uring for a record's write**: below 64 KiB it costs more than the copy it saves, and
    `pwritev` gets the whole gain. Retry only with a ring the stream owns and batches into, and
    a profile that shows the system call.
17. **A write and its sync linked in one io_uring submission**: no difference, since the flush
    is the cost. Retry only on a device whose flush is not the larger part of a synced write.
18. **A sync of one file's blocks**, `sync_file_range` with a device cache flush: no gain at
    p50, and the tail three to five times longer, at the price of a redesigned durability
    model. Retry only with evidence that the flush, not the writeback, has become cheap, and
    with an RFC ruling on per-file durability in a shared segment.

**Artifacts**: the builds, the micro-benchmarks and the raw outputs are not in the repository;
the conclusions above are all they supported.

## Iteration 8 — 2026-12-15: allocation counts on the hot calls

*Nine measured calls fell; no timing benchmark was run.*

**Context.** The counted-allocation gate pinned `WriteAt` 5, `ReadAt` 2 and `Stats` 13 on
Go 1.27.1 darwin/arm64. Counting the other hot calls on the same fixture showed clean `Sync`
at 8, `Extents` at 3 and `Reserve`+`Close` at 3; the offload-path calls, measured doing real
work, showed `Fill` of a gap at 5, `MarkOffloaded` at 12 and `Unmark` at 21. This round
profiled only allocations (`testing.AllocsPerRun(10)` after the fixture went quiet, least of
five samples; exact objects identified with `-test.memprofilerate=1`), not wall time, so the
developer-box timing caveat of earlier iterations does not apply to the counts, only to what
they say about throughput. The round was rebased onto the covered-claim grant changes in #8215; covered grants stay registered
on their lane, with their protection state recycled there so a write's grant can stay on its
stack.

### Results

| Operation | Before | After | What remains |
| --- | ---: | ---: | --- |
| Warm `WriteAt` | 5 | **4** | three fixture seam allocations and one re-created held-set leaf node |
| `ReadAt` of held bytes | 2 | **1** | the returned `[]Held` |
| `Stats` | 13 | **3** | the `Shares` map and its first bucket, plus one histogram storage |
| `Extents` | 3 | **1** | the returned `[]Extent` |
| Clean `Sync` | 8 | **3** | the `work` slice, the candidate slice and the returned marks slice |
| `Reserve` + `Close` | 3 | **1** | the returned `Reservation` |
| `Fill` of a gap | 5 | **3** | the fixture seam's three allocations per record |
| `MarkOffloaded` | 12 | **11** | fixture seam, header-only encode buffer, liveness registry |
| `Unmark` | 21 | **19** | `MarkOffloaded`'s, plus pending slices and the durability wait |

`Stats` is flat at that count: the 10^5-extent cost row still reports 3 per call, and after an
open it reports 5 per call at both 10^3 and 10^5 extents (was 6): `Durability.MarksView` hands
Stats the mark slice without cloning, while the public `SyncMarks` map and its first entry
remain.

### Implemented

- **Scoped index spans.** `Index.SpanInto(id, e, placed, missing)` appends into caller scratch
  slices; `Span` wraps it. `ReadAt` keeps a small `[]index.Placed` on the stack (returning only
  the caller-owned `held`), and `Extents` stacks both its placement scratch and its discarded
  gap scratch. `ReadAt` falls 2 → 1 and `Extents` falls 3 → 1.
- **Stats without intermediate maps.** `Core.Stats` builds `Shares` directly from the registry,
  a one-pass `Set.EachTagFigure` tag discovery, the share ledger and per-tag
  `Set.TagBytesOf`/`TagOverheadOf` reads, instead of allocating and discarding `ReservedByTag`,
  `shareFigures` and two `TagFigures` maps. `ShareStats` is now an alias of
  `datapath.ShareStats`, so `statsFrom` hands the core's fresh `Shares` map over rather than
  copying it; `TagTally.Snapshot` creates its map lazily only when a figure is non-zero, so an
  empty in-flight reservation snapshot allocates nothing; reserved per-share bytes come from
  `Capacity.ReservedOf`; each share reads its held figure before its set bytes, keeping
  `HeldBytes + UnreclaimedBytes <= UsedBytes` under a concurrent landing; and the durability
  histogram stores its bounds and counts in one allocation. `Stats` falls 13 → 3, and `MarksView`
  drops the reopened figure from 6 to 5 once sync marks exist.
- **Clean Sync trimming.** `Sync` snapshots the streams once and preallocates its `work` slice;
  the call's ids are passed to `await` separately from the heap `work` slice, so the caller's
  variadic slice no longer escapes; `RaiseMarks` checks for an actual change before cloning the
  marks slice; `latestRecord` reads its 96-byte header into the pooled record buffer instead of
  allocating. Clean `Sync` falls 8 → 3.
- **Stack grants with recycled covered-claim slots.** `TakeInto`/`DrawInto` fill a caller-owned
  `Grant`, so the grant stays on the caller's stack. A covered grant's empty handle, hold and
  protection atomics live in a lane-owned `claimSlot`, recycled through the lane's free list
  with pins and an owner-done flag keeping protectors off a recycled slot. `WriteAt` falls
  5 → 4; of the remainder, three allocations are the fixture's crash-simulating seam and one is
  the index's leaf node re-created by an overwrite of a file's only held piece.
- **Reserve/Close without a second reservation object.** `journal.Reservation` embeds its
  `capacity.Reservation`; `Core.ReserveInto` and `Capacity.ReserveInto` fill it in place, and
  `Pool.HoldInto` seats its hold in the reservation's inline storage. `Reserve`+`Close` falls
  3 → 1, the returned `*Reservation` itself.
- **Working fills, marks and unmarks.** `Index.FillGapsInto` computes only the missing extents
  into caller scratch (`heldSet.gapsInto`) instead of building the discarded `placed` output;
  `Index.MarkOffloadedOne` and `Index.UnmarkOne` return the single `Marked` directly so the
  datapath allocates no per-extent result slice; and `Core.Unmark` takes its per-file shard lock
  directly instead of returning a method value. Measured doing real work — filling a gap,
  marking an unmarked extent, clearing a marked one — they fall 5 → 3, 12 → 11 and 21 → 19.
  Fill's remaining three allocations are the fixture seam's; `MarkOffloaded` and `Unmark` carry
  the seam, the header-only encode buffer, the liveness registry and, for `Unmark`, its pending
  slices and durability wait.

The conformance allocation gate now pins `WriteAt` 4, `ReadAt` 1 and `Stats` 3, and
`TestCounted_OtherCallsAllocations` pins `Extents` 1, clean `Sync` 3, `Reserve`+`Close` 1,
`Fill` 3, `MarkOffloaded` 11 and `Unmark` 19, with matching one-added-allocation proofs; each
`Fill`, `MarkOffloaded` and `Unmark` call in the check works on its own gap or extent, so an
allocation added on the real path trips its bound. `test/suites.yaml`'s non-race leg and race
skip select carry the new test prefix.

**Not checked**: wall-clock movement on the reference host; Linux amd64 allocation counts
(only darwin/arm64 was run).

## Iteration 9 — 2026-12-18: piece checksums for warm small reads (format version 3)

**Context.** The nightly NFS run `2026-12-17-180413` (commit `34e0c723c`) showed
`rand-read-4k-t1` at 18.04 MiB/s against knfsd's 129.80 MiB/s (13.9%) and
`seq-read-4k-t1` at 19.93 against 142.11 MiB/s (14.0%), with mean fio latency
about 216 µs. The layout files are written with `--bs=1m`, so every read point
hit 1 MiB journal records, and every 4 KiB `ReadAt` read and CRC32C-verified the
whole record (a ~216 µs read in the prototype). Fresh installations also
recorded no active journal format, so they kept writing format 1 (`DJR1`) even
after formats 2 and 3 existed.

**Implemented — journal format version 3.**

- **Record layout.** `DJR2` records divide the body into 64 KiB payload pieces;
  a write's piece 0 also covers its 8-byte modification time. Each piece
  checksum is CRC32C seeded with the journal identity, then the piece index as
  eight little-endian bytes, then the covered bytes. A one-piece record keeps
  its checksum in header bytes `[84,88)` with no table, so its size is
  unchanged; a multi-piece record appends a four-byte-per-piece table after the
  body before padding, with the table's seeded CRC32C in `[84,88)`.
- **Read path.** A serving `ReadAt` verifies the checksum table and only the
  piece(s) it serves (and piece 0 for a write's modification time); a scan,
  recovery, repack copy and re-append verify the whole record. A failed served
  piece hands the whole record to `Corrupt`, while a corrupt unserved piece does
  not fail a read of an intact piece.
- **Catalog and sizing.** Catalog layout 3 carries the record layout in entry
  byte 62; stream room/split and capacity admission are version-aware; legacy
  `DJR1` records remain readable and writable. Fresh installations record the
  newest journal format as active during initialisation only; existing
  installations are not rewritten and still wait on the raise-format gate
  (#8442).
- **Benchmark.** `BenchmarkJ3_SmallRead` measures warm random 4 KiB `ReadAt`
  over 4 KiB, 64 KiB and 1 MiB records under active version 3 with a raw pread
  twin; RFC 1 §9.6's J3 row and target now include the 1 MiB-vs-64 KiB ratio.

**Measured — developer box (Apple M5, APFS, `DITTOFS_BENCH_SCALE=small`, warm
cache, 1×, noisy; not a reference-host result).** Comparing active version 1
against version 3 with the same benchmark body:

| Stored record | Format 1 | Format 3 | Change |
| --- | ---: | ---: | ---: |
| 4 KiB | ~2.8–3.6 µs/read | ~2.3–2.8 µs/read | similar |
| 64 KiB | ~18–44 µs/read | ~25–35 µs/read | similar (no intended gain) |
| 1 MiB | ~0.61–1.05 ms/read | ~19–40 µs/read | **~20–30× faster** |

A clean pair measured 626 µs → 26.8 µs per 4 KiB read from 1 MiB records
(~23×). A fixed 8-byte heap escape in `pieceSeed` briefly made each version-3
piece checksum allocate; walking the CRC table over the eight index bytes
directly removed it, leaving version 3 at the same 1 allocation per read as
version 1. The first 1 MiB-vs-64 KiB ratio on the small local row was 1.20×
against the ≤2× target.

**Not checked:** the Linux reference-host and NFS nightly reruns; existing
installations need the raise-format gate to reach format 3.

## Iteration 10 — 2026-12-21: J1 sync warm-up waits out the spare pool

**Context.** On the reference host `BenchmarkJ1_WriteSequentialStreams16/{256k,1m}-sync`
sat at 77.6% and 70.1% of their raw twins (#8540). The warm-up waited for the spare
pool's refill counts (`WaitSpares`) but not its background writes: the pool's
conditioner wrote zeros over the refilled spares and synced each piece while the
timed 16–120 ms burst ran, so the journal waited behind its own pool's writes.

**Implemented.** The J1 sync warm-ups (`jbJournalJ1` and `jbJournalOver`) call a
bounded `WaitIdle` after `WaitSpares`, as the commit-storm benchmark already does, so
the timed burst starts after the refill makes, recycles and conditioning are done.
The streamed rows still keep their first take inside the burst.

**Measured — reference host (full scale, n=10 focused rows unless noted).** Before the
change, the issue's 2026-12-18 run gave 77.6% at 256k-sync and 70.1% at 1m-sync.
Diagnostics with the conditioning active against waiting it out gave 256k-sync
170.6–185.9 ms against 94–103 ms, and 1m-sync 41.7–51.8 ms against 30.6–34.6 ms. After
the change, three focused runs gave 93.6%, 94.9% and 92.9% at 256k-sync and 107.8%,
87.1% and 89.4% at 1m-sync, with both raw twins inside the ±25% gate; the absolute
medians moved with the host's device state (raw 256k-sync 166–206 MB/s, raw 1m-sync
592–703 MB/s). In one process alternating journal and raw bursts on one setup, the
journal and raw medians were 77.7 against 77.1 ms at 256k-sync and 12.2 against
13.5 ms at 1m-sync. A writer's Sync call averaged 14.54 ms against 14.43 ms inside
`fdatasync`, so the sync path itself adds no measurable time over the raw twin.

**Open.** The fresh-journal rows still open a journal per count, and its stock
conditioning writes ~8.25 GiB before the timer; that leaves the device in a lower
write-throughput state than the raw twin's 1 MiB preparation, so the two rows can
miss the ≥95% target without the write path differing. Whether the target is restated
for this setup or the row measures both sides in the same device state is for the RFC
owner (#6685).
