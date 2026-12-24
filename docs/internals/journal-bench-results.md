# Journal benchmark results (RFC 1 §9.6, J1 to J3 and Stats)

**Read this first.** `benchstat` compares only two runs of one box, never across boxes. Only the
dedicated host's figures feed the keep-or-change decisions below; a developer machine's run
compares only against that same machine's earlier figures, and a Mac's absolute values are
`F_FULLFSYNC` figures that feed no decision (RFC 29 §4.10, and the RFC index's "Recording
results" rule). The dedicated host's section holds its two first recorded fulls — the
`e5e487cbe` baseline and the `7e3505d0e` reference, the range between them carrying the three
journal changes `#6472`, `#6473` and `#6511` (`#6472` a no-op on Linux: its readahead hint
is Darwin's alone) — the scheduled fulls' trend below them, and the J1 stream-count run below
the constants; every other box's tables stay empty until its first run. The Tuesday and
Friday fulls from there are the reference the trend compares against, and the trend table
records the scheduled fulls after the first two that the keep-or-change decisions read.
Every median is of its
run's ten counts, the device's raw figures of its 64-overwrite probe; none is invented.

## How a run is made

```
DITTOFS_BENCH_DIR=<a directory on the device under test> \
  JOURNAL_BENCH_COUNT=10 test/harness/bin/dt run journal-bench
```

Run it by hand — the suite itself takes no lock (`bench-run.sh` locks only when `BENCH_LOCK`
names one), so on the host take the run lock around it, beside the 13:00 and 08:30 scheduled
runs:

```
flock -o -w 3600 /run/lock/dittofs-run.lock \
  env DITTOFS_BENCH_DIR=<a directory on the device under test, not tmpfs> \
  JOURNAL_BENCH_COUNT=10 test/harness/bin/dt run journal-bench
```

`-o` closes the lock's file descriptor in whatever the command runs, so nothing a killed
run leaves behind holds the lock (the canary takes it the same way). A full needs about
two hours at count 10: start it early enough to finish before the 18:00 scenario canary.

A run's first row sweeps the stale `journal-bench-*` directories an earlier killed run
left under the bench root: a killed test binary never reaches its cleanup, and one such
directory holds whole spares — gigabytes — that change the next run's free-space state. So
nothing the sweep does goes to waste, runs against one bench root must stay serialised (the
run lock does that wherever one is taken), because the sweep would take a concurrent run's
own directory with the stale ones.

The suite's `bench.txt` carries the
box lines the run prints (commit, memory, device, filesystem, mount options, kernel, the device's
own figure, the p50 and p99 of 64 overwrites of 4 KiB in a prefilled, synced span, each flushed as
the twins are, so a floor beside them and with 64 samples a p99 that is the maximum, then the
directory, sync bound, segment cap and writers)
and the raw twins `BenchmarkRawSequential`, `BenchmarkRawSequentialOneFile`, `BenchmarkRawRandom`,
`BenchmarkRawRandomOneFile`, `BenchmarkRawScaling`, `BenchmarkRawLargeSequential`,
`BenchmarkRawOverwriteSequential`, `BenchmarkRawOverwriteRandom`, `BenchmarkRawWriteAtP99`
and `BenchmarkRawColdPages`, which
write the same bytes through `os` with the same block size, writers and sync pattern as the row
they twin (the row's writers for J1's twins, sixteen for most and one for the one-writer rows;
n files for `RawScaling`'s J2; one writer and one sync at the file's end for
`RawLargeSequential`'s row; an overwrite twin takes
the row's halved streamed span and, for the random one, its with-replacement draw;
`RawRandomOneFile` twins J1's one-stream random rows with one shared file;
`RawWriteAtP99` twins the one-writer-per-stream and 16-writer configurations; `RawColdPages` is one
file with and without a 104-byte record head, resident and evicted). A raw file is given its
full span, zero-filled and synced, before the timer starts, as the journal's segments are
preallocated, and is flushed with `fdatasync` on Linux and `F_FULLFSYNC` on macOS, as the
journal flushes. Read each J row as a fraction of its twin of the same name. Run it twice, then
`benchstat first/bench.txt second/bench.txt`. Two runs from two commits differ in the `commit:`
line, which benchstat may treat as a configuration split; `-ignore commit` (or `-col commit`) may
pair them. That is unverified: benchstat was not available where this was written.

The suite refuses a directory on a RAM-backed filesystem (`tmpfs`, `ramfs`) and exits non-zero
before measuring: each row fails with exit 1, where an unset `DITTOFS_BENCH_DIR` stops the suite
with exit 2. The refusal fails closed, a directory whose filesystem cannot be read is refused too,
and it was checked against a real tmpfs on Linux. A RAM disk formatted with a disk filesystem
passes the check, so name the real device. The mount options are empty on macOS.

Free space: a 16-stream journal makes about 8.25 GiB of spares when it opens (16 content, 16
headroom, one per stream, and one reserve, each a 256 MiB segment), and J2, J3 and J1's
16-stream rows (sequential, random, overwrite and WriteAt p99) open one per count, so each needs
that much free on the device besides the bytes it writes. The Stats layout rows open a 1 MiB
test segment cap, about 34 MiB of spares at 16 streams. The large-file
row needs its span besides its own journal's three spares (one content spare, one headroom
segment, one reserve, about 768 MiB at one stream), and its twin prepares the span again
zero-filled. Most bench journals name no capacity maximum: they name only the streams, and
the settings' `MaxBytes` default, 80% of the device, is derived at open, so the real ceiling
on them is the smaller of free disk and 80% of the device (or the first spare stock when
that is larger). The capped journals name their maximum: `BenchmarkJ1_OverCapacity` and
`BenchmarkJ4_PinsBesideRepack` cage it in six segments, `BenchmarkJ8_RepackAmplification` in
twenty, and `BenchmarkWriteCostNull` and `BenchmarkRollStopNull` name a large maximum over
their null storage.
`BenchmarkJ1_OverCapacity` opens a six-segment cage (1.5 GiB at the format's cap, 96 MiB at
the small scale's 16 MiB cap) and needs no more than that cage on the device whatever its
span, since it releases and repacks the content it writes.

The large-file row streams 30 GiB at the full sizes, 512 MiB at the small ones. `JOURNAL_BENCH_LARGE_BYTES`
sizes it for a bigger customer-shaped file instead — `100g` for a 100 GiB one; the value is a
multiple of 1 MiB and a typo fails the run rather than running a size nobody asked for. Each
count writes the span through the journal and then prepares and writes it again zero-filled for
the twin, three times the span per count: about 900 GiB of I/O over the default ten counts for
the 30 GiB row, about 3 TiB for a `100g` override — past the suite's 290-minute timeout on a
slow device, so run overrides with `JOURNAL_BENCH_COUNT=1`.

Notes on what a row measures:

- `p99-write-µs` is the 99th percentile of one `WriteAt` call, sync excluded — the
  submission latency. On a row with a sync after each write (`-sync`), `p99-complete-µs` is
  the 99th percentile of the completion latency, the time from that write call's start
  through the return of the `Sync` that follows it; the raw twins report both the same way.
  A 16-stream row's writers each own a stream, so a writer's Sync covers its own record; on
  a one-stream row the Sync waits for the whole segment's group commit, and the completion
  figure includes it. Where the
  platform file takes a vectored write, a content record's header, payload and padding reach
  the file without copying the payload, so the submission figure excludes both sync and copy
  as RFC 1 §9.6 asks; a platform without a vectored write copies the payload inside the
  call. It drops attempts refused for want of a spare, so it can understate when a roll
  happens inside the burst. The J1 and J2 burst rows over the journal report
  `spare-refusals/iter` inside the timed window, the writes refused for want of a spare;
  the mixed case's unpaced row reports none and its paced rows report it. The large-file row reports
  the complement beside it: `p99-write-waited-µs`, the whole call from first attempt to
  success, so every spare refusal's wait is timed in. Its MB/s is the average over the whole
  stream, the cache-absorbed start included; `MB/s-after-cache` is the second half of each
  stream, from its first write through the final sync, once the device's write cache is
  full.
- `BenchmarkJ1_WriteAtP99` reports `p99-write-µs` at one writer per stream (`w1-s1`) and at the
  default sixteen writers on sixteen streams (`w16-s16`) across the block sizes, without a sync
  after each write; `BenchmarkRawWriteAtP99` gives each configuration its same-named raw twin
  (one file for `w1-s1`, sixteen for `w16-s16`). RFC 1 §9.6's 20 µs target is read on the
  one-writer rows; the 16-writer figures sit beside their raw twins with no target.
- `BenchmarkJ1_WriteColdPages` runs J1's sequential streamed burst on one stream at 4 KiB, 64 KiB
  and 1 MiB blocks with 1 and 16 writers, once over spares whose pages are resident and once after
  `posix_fadvise(POSIX_FADV_DONTNEED)` evicts them. Each half checks the cache with `mincore`
  before the timer, fails when it does not hold the state the half names, and reports
  `resident-%`. `BenchmarkRawColdPages` is its one-file raw twin at the same blocks, writers and
  page states, writing each record either as a block-aligned payload alone or with the format's
  104-byte record head before the payload into a preallocated, synced file. Both rows need the
  Linux-specific eviction and residency checks and skip elsewhere.
- `BenchmarkJ3_SyncClean` syncs one file with nothing unsynced at 10^3, 10^4 and 10^5 extents
  (64-byte extents at a 128-byte stride), one Sync per op; its mark comes from the file's newest
  record the index names, so the row shows whether finding that record grows with the file. The
  sizes are fixed rather than scaled and the row reports ns/op and allocations per Sync.
- `BenchmarkStats` reports `ns/call` for `Stats()`: one share on an empty journal and at the
  scale's extent counts (10^3 to 10^6 full, 10^3 and 10^4 small); one share across 1, 4 and 16
  streams and across 1, 4 and 16 segments (the layout rows open a test segment cap of 1 MiB and
  report the `segments` they measured); 1, 10, 100 and 1,000 shares; and a poller running beside
  a 16-writer, one-stream 64 KiB-block J1 write burst (`under-load`). Every measured row runs the
  same batch of 1,000 calls per count, so the per-batch columns compare across rows and `ns/call`
  divides it. RFC 1 §9.6's target is ≤ 1 µs at one share, flat across extents and segments;
  growth with the share count is allowed.
- `BenchmarkJ1_LargeSequential` is the customer-shaped write: one writer, one file tens of
  gigabytes long (30 GiB at the full sizes), 1 MiB blocks, one sync at the file's end (its report
  is this list's rows above: MB/s, `MB/s-after-cache`, `p99-write-µs`,
  `p99-write-waited-µs`, `spare-refusals/iter`, `spare-wait-ms/iter`, `spare-waits/iter`).
  It is the only row over more than a couple of segment caps, so it is where rolls show and
  where spare refusals sustain past the first take. Its twin is flattering beside it: the twin's prepare spends the device's write
  cache zero-filling the full file right before its timed stream, while the journal row starts
  after its spares' own writes, and the twin overwrites a file it owns where the journal appends
  new segments — read the fraction with that. On `MB/s-after-cache` the twin's single sync at
  its end also flushes whatever dirty backlog its stream left, while the journal's rolls synced
  each sealed segment as it filled, so the after-cache pair is not the whole-stream fraction's
  flattering twin.
- `BenchmarkJ1_OverCapacity` opens a one-stream journal whose `MaxBytes` is six segments — the
  format's cap at the full scale, a 16 MiB cap at the small scale so the nightly stays minutes
  long — and streams twice that capacity sequentially in 1 MiB blocks with a `Sync` after each
  accepted write. A write refused at the journal limit is answered as the engine answers it:
  the row offers the file's dirty extents, reads and reports them offloaded, releases them, and
  repacks until nothing more frees, then retries. It fails if it saw no journal-limit
  refusal. It reports `p99-write-µs` (submission),
  `p99-complete-µs` (completion), `journal-refusals/iter`, `spare-refusals/iter`,
  `reclaim-ms/iter` and Go's MB/s; it has no raw twin and is judged on its own.
- `BenchmarkJ1_SyncBound` writes one block without calling `Sync` and waits for the durability
  timer to clear `Unsynced`, while a tracer times the timer-issued sync. It reports
  `durable-wait-ms` (the `WriteAt` return to durable), `timer-sync-ms` (the timer's own sync)
  and `timer-syncs/iter`; it fails if the write was already durable at return or no sync ran.
  It has no raw twin and is judged on its own.
- `BenchmarkJ1_IdleSeal` writes past the default `IdleSealBytes` (16 MiB) into one active
  segment and stops, then waits on the real clock for the sealed-segment count to rise: one
  iteration costs the 30 s idle-seal age. It reports `idle-seal-ms` (the last write's return to
  the seal) and `sealed-segments/iter`, fails if no seal lands within three idle ages, and has
  no raw twin.
- `BenchmarkJ1_MixedDurabilityRates` runs the mixed case at set background rates, one
  sub-benchmark for each of 0, 16, 64 and 192 MB/s (`rate=0MBps` to `rate=192MBps`): one small
  writer writing 4 KiB and syncing beside one stream writing 1 MiB blocks, on one stream, for
  6 s at each rate. Each block starts one rate interval after the previous block's slot; a
  write that overruns moves the next block to its end, so a slow device writes fewer bytes
  rather than bursting to catch up. The row's MB/s is the background rate it reached, and a
  rate of 0, which runs the small writer alone, reports none. The paced
  rows warm the stream before the timer, as the sync rows do. Each reports
  `p50-sync-write-µs` and `p99-sync-write-µs`, the small writer's write and sync together,
  `small-commits/iter` (the commits timed) and `spare-refusals/iter` (writes refused for want
  of a spare). At 64 and 192 MB/s the stream fills a 256 MiB segment inside the hold, so
  those rows' Syncs include rolls. It has no raw twin and no target.
- The J1 rows with a sync on a warmed stream — the `-sync` rows of `WriteSequential`,
  `WriteRandom`, `OverwriteSequential` and `OverwriteRandom`, and the paced mixed rows — share
  the warm-up before the timer: one write and `Sync` of a file no writer uses takes the
  stream's first segment, and the pool's refill and conditioning behind that take are waited
  out, as the raw twin's own preparation runs untimed. The `-sync` rows time steady-state
  Syncs and their `spare-refusals/iter` reads 0; the paced mixed rows roll inside the hold at
  64 and 192 MB/s, so their Syncs include a roll's seal rather than steady-state Syncs alone
  and they report their `spare-refusals/iter`. RFC 1 §9.6's J1 target is judged on this
  warmed form for the sync pattern. **Recorded runs before this change timed a cold stream** — the
  first writes refused for want of a spare (87 to 884 refusals per iteration) and, on Linux, the
  refill's 256 MiB zero-fill and flush inside the burst (the overwrite rows' untimed create pass
  already took the first segment, so only the refill could land in theirs) — so a sync row of the host tables below
  is not comparable with a later one. The streamed (`-nosync`) rows keep their first take inside
  the burst, as first recorded. A fresh journal's first second is a product question of its own,
  not a row here.
- `BenchmarkJ1_OverwriteSequential` and `BenchmarkJ1_OverwriteRandom` are the rewrite rows of
  RFC 1 §9.6's "create and overwrite reported apart": a create pass writes and syncs each
  writer's span untimed, then the timed pass rewrites the same blocks, so the first write's
  cost — index insertion, extent creation — belongs to the sequential and random create rows
  and the rewrite's (index updated, prior version superseded) to these. Their streamed span is
  the create rows' halved, so create pass plus rewrite plus record headers stay inside one
  segment and the row times an overwrite, not a roll; the synced span halves nothing, since it
  sits far below one segment already. They hold their steady state at the
  harnesses' one iteration per count — in the nosync pattern a longer run's second iteration
  rewrites the first's extents while they are still unsynced, which one iteration never does
  (nothing in a run ever drains extents; only offload, release and repack do, and none runs
  here). Their raw twins are their own rows, `RawOverwriteSequential` and `RawOverwriteRandom`,
  at the same halved span and the same draws, so the like-for-like rule of RFC 1 §9.6 holds;
  `RawOverwriteSequential` runs the streamed pattern alone — its synced span never halves and a
  raw file's offsets are in order, so `RawSequential`'s sync rows are the same figure and the
  sequential overwrite sync rows read against them; the create rows' twins stay the create
  rows'. `BenchmarkJ1_OverwriteSequentialStreams16` and `BenchmarkJ1_OverwriteRandomStreams16`
  report the same overwrite rows at the default 16 streams, writers one per stream; their 16-file
  raw twins match that layout and the sequential sync rows again read against `RawSequential`.
- The create rows' random draws are a per-writer permutation, each block exactly once, so the
  random create row creates where it used to draw with replacement — about 37% of its writes
  landed on a block already written, about a quarter of its blocks a second time; the random
  overwrite rows keep drawing with replacement, any
  block many times over.
- `BenchmarkJ3_PointLookup` times a block of 100,000 `ReadAt` calls of one 64-byte extent each
  and reports `ns/lookup`, at 10^3 and 10^4 extents at the small sizes, and at one point per
  decade between them (10^3, 10^4, 10^5, 10^6) at the full sizes. It is the end-to-end upper
  bound: it includes the pread syscall and the copy into the caller's buffer, and the ReadAt
  row stays beside the index row as that upper bound.
- `BenchmarkJ3_IndexPointLookup` times the index half alone — the placement `Span` and
  change version of one 64-byte extent, from one view — over the same extent counts, at `files=1` and
  `files=1000` (the extents spread evenly over 1,000 files), and reports `ns/lookup`. It builds
  the real placement index directly — one record per extent, no journal or storage — so no
  pread or copy is timed. RFC 1's "point lookup <= 1 µs at 10^6" is judged from this row.
- Sizes are the suite's fixed bursts: 128 MiB over all writers without a sync after each write,
  16 MiB with one; J2 spreads 128 MiB over its files; every burst stays under one segment, so a
  one-iteration run never rolls — except the overwrite rows and their raw twins, which stream
  the create rows' span halved, 64 MiB, so their create pass and rewrite together stay inside
  one segment (the Notes' overwrite bullet). The mixed case streams one 256 MiB file, as RFC 1
  §9.6's J1 sets it: the stream's payload alone fills one segment, so at the full sizes it rolls
  beside the small writer mid-run and the roll's seal sync lands inside the small writer's
  window. Its paced rows stream at their set background rate for a fixed 6 s hold instead. The
  large-file row rolls throughout.
- `BenchmarkJ1_WriteSequential` runs its 16 writers on one stream, so on one segment file, while
  its twin `RawSequential` gives each writer a file of its own.
  `BenchmarkJ1_WriteSequentialStreams1`, `Streams4` and `Streams16` run the same bursts at 1, 4
  and 16 streams, the stream counts RFC 13 Appendix B's stream-count setting is settled by: the
  writers' files are chosen with the journal's own hash so writer w lands on stream w mod the
  count (16, 4 or 1 writers per segment file), each file's sync mark is checked against that
  before the timer and fails the row when it differs, and each stream takes its first segment,
  and the pool refills behind it, before the timer.
  `WriteSequential`'s streamed rows keep their first take and that refill inside the burst, as
  first recorded (its sync rows warm first, the bullet above), so `Streams1` is the one-stream
  figure the other two compare with. `RawSequentialOneFile` is
  `RawSequential` with its 16 writers sharing one file, each at its own region: the twin of the
  one-stream rows, so a filesystem's per-file cost (ext4 serialises buffered writes to one file)
  reads apart from the journal's. The 4- and 16-stream rows read against `RawSequential`.
  `BenchmarkJ1_WriteRandomStreams1`, `Streams4` and `Streams16` apply the same placement to the
  random create rows, with `RawRandomOneFile` twinning the one-stream rows and `RawRandom` the 4-
  and 16-stream rows.
- RFC 1 §9.6 judges J1's 16-writer targets on the default 16 streams; the 1- and 4-stream
  rows and the one-stream overwrite history are reported for comparison.
  `BenchmarkJ1_WriteSequential` keeps its one stream and its name so the recorded history stays
  comparable.
- The mixed-durability rows have no raw twin and no target: they are judged on their own, by
  their `p50-sync-write-µs` and `p99-sync-write-µs`, against the same box's earlier runs. The
  over-capacity, sync-bound and idle-seal rows likewise have no raw twin and are judged on
  their own metrics.
- A journal is opened with its content spares, headroom and repack reserve at full size, and rows
  wait the spare pool out after untimed setup writes and reopens before starting the timer.
  Rows recorded before this change, apart from the warmed J1 sync rows the bullet above names, may
  include pool writes in their timed region and are not directly comparable with later runs.

Do not quote a figure of this suite as the device's speed: its bursts are short and run on a
fresh journal, so they report a warm-cache rate. The large-file row's stream is long enough to
pass the cache: its MB/s averages the whole stream, cache-absorbed start included, and
`MB/s-after-cache` is the second-half rate.

To add a result: copy the box's field table (commit, CPU and memory, device and its raw figures,
operating system and kernel, filesystem and mount options, sync bound) from the `bench.txt` box
lines into the box's heading below, then each row's figures beside its raw twin, as RFC 1 §9.6
asks ("each result also records the device's raw figures, the filesystem and mount options").
The first runs on the dedicated host are recorded below, followed by the scheduled fulls'
trend.

## RFC 1 §9.6's method rows

All of RFC 1 §9.6's method rows are carried by built rows: create and overwrite are reported
apart by the overwrite rows, with the create rows drawing each block once (the Notes above);
the index sizes between 10^3 and 10^6 by J3's point per decade at the full sizes; the 256 MiB
mixed stream of RFC 1 §9.6's J1 by the mixed case, which streams it as the RFC sets it, rolls
beside the small writer included; submission and completion latency apart by
`p99-complete-µs` on the sync rows and on `BenchmarkJ1_OverCapacity`: the
one-writer-per-stream rows time each writer's own record, while the shared-stream rows
include the segment's group commit (the Notes above); the rate after the device's write
cache by `MB/s-after-cache` on the large-file row and its raw twin — J5's short
reclaim-under-load burst is not a sustained stream and reports none; and more data than
the journal holds by `BenchmarkJ1_OverCapacity`. The paced mixed-durability rows, the
cold-page write rows, the clean-Sync row, the multi-stream random and overwrite rows, the
copy-excluded `WriteAt` p99 rows, the `Stats` rows, the sync-bound row and the idle-seal row
are built in the same bench set and selected by the scheduled runs.

Of the keep-or-change decisions, all three constants now have rows that exercise them: the
segment cap by the large-file row's sustained rolls, the sync bound by
`BenchmarkJ1_SyncBound`, and the idle seal by `BenchmarkJ1_IdleSeal`. The scheduled
twice-weekly fulls accumulate the segment-cap trend, and the decisions are recorded in the
table below. The comparison is by hand for now: the runs' ten count medians and this doc
carry what each table holds.

Today's values, from `pkg/journal/internal/core/limits.go`, `config.go` and `open.go`:

| Constant | Today's value | Where |
| --- | --- | --- |
| Segment cap | 256 MiB (`SegmentCap`) | `limits.go`; the fixture overrides it per test |
| Sync bound | 1 s (`SyncBound`) | `limits.go` |
| Idle seal | 30 s age (`IdleSealAge`) once a segment holds 16 MiB (`IdleSealBytes` default); the fixture's convention is `IdleSealBytes = SegmentCap/16` | `limits.go`, `config.go`, `open.go` |

## The dedicated host

Reference box. The first recorded run is a by-hand full run of 2026-11-26 23:21 to 01:08 CET
(`full/20261126T222154Z-e5e487cbe9e5`, ten counts, medians below), a **baseline that predates
the three journal changes `#6472`, `#6473` and `#6511`** — of which `#6472` is a no-op on Linux,
its readahead hint being Darwin's alone, so what effectively changed between these two runs on
this host is `#6473`'s pooled encode buffers and `#6511`'s held opening spare: the scheduled
**full runs — Tuesdays and Fridays at 08:30, from `7e3505d0e` — are the reference the trend
compares against**, and the pair is the first same-box comparison of those changes. The small
runs (working days at 13:00) run other sizes under the same names and compare only with other
small runs. Both kinds run under the host's lock; folders under `/var/tmp/dittofs-perf/journal/`,
pruned after 31 days — this doc's tables are the durable record, the two recorded runs' full
`bench.txt` files sit beside it under `journal-bench-runs/` (they are the ~113 kB each that
survive the prune; the profiles do not), and the comparison of two runs is by hand:
`benchstat` on the host is the test-infra role's to wire, not this repo's. The J1
stream-count rows have a by-hand run of their own below the constants.

| Field | Value |
| --- | --- |
| Commit | `v0.36.0-1166-ge5e487cbe` (before `#6472` and `#6511`; the 2026-11-27 08:30 run at `7e3505d0e` is the reference going forward) |
| CPU, memory | AMD Ryzen 7 PRO 8700GE, 64 GB |
| Device and its raw figures | `/dev/md2` (ext4 on RAID), 4 KiB overwrite-flush p50 3.08 ms, p99 3.64 ms |
| Operating system, kernel | Linux 7.0.0-44-generic, amd64 |
| Filesystem and mount options | ext4, `rw,relatime` |
| Sync bound | 1 s |

The baseline run, `e5e487cbe` — medians of ten counts, journal against its raw twin (MB/s;
the fraction beside):

Spare zero-fill on against off — a by-hand A/B of 2026-11-28 in one sitting, base `7073d853e`,
ten interleaved rounds (n=30 for the sync rows), against a probe build that leaves a spare's
extents unwritten; ext4 on NVMe, whose device offers no write-zeroes. Without the fill, J1's
sequential sync rows lost 43% at 4k (9.3 to 5.3 MiB/s) and 39% at 1m (664 to 405 MiB/s), and
their p99 per write rose 8 to 24% at 64k to 1m: the unwritten-extent conversions cost more than
the zeros' writes, so the fill stays. The 64k and 256k sync rows read faster without it only
against baselines spread ±104% and ±48%. `J1_LargeSequential` gained 66% (424 to 705 MiB/s,
raw twin 932 MiB/s), all of it spare waits gone: 109.5 refusals per iteration with the fill, 0
without. The fill's cost is spare making, not the append. The run predates the two spare grades,
under which the maker only allocates and the pool's conditioning writes the zeros off the write path.

| Row | Queue depth | Raw twin | Result | RFC 1's proposed target | Measured target |
| --- | --- | --- | --- | --- | --- |
| J1 sequential, nosync, 4 KiB to 1 MiB | 16 | `RawSequential`, same name | 166 / 19010 (0.9%), 4363 / 25854 (17%), 6123 / 22358 (27%), 5209 / 22352 (23%) | ≥ 95% of the filesystem at ≥ 256 KiB | not met on one run: the trend decides whether the target or the design changes |
| J1 sequential, sync each, 4 KiB to 1 MiB | 16 | `RawSequential`, same name | 8.7 / 2.65 (3.3×), 32.7 / 54.2 (60%), 65.7 / 131.5 (50%), 75.2 / 495.1 (15%) | ≥ 95% of the filesystem at ≥ 256 KiB (the target covers both patterns) | not met on one run: 50% at 256 KiB falling to 15% at 1 MiB (the target's sizes) |
| J1 random, nosync, 4 KiB to 1 MiB | 16 | `RawRandom`, same name | 164 / 17653 (0.9%), 4630 / 23311 (20%), 5972 / 23700 (25%), 5079 / 21285 (24%) | | |
| J1 random, sync each, 4 KiB to 1 MiB | 16 | `RawRandom`, same name | 8.8 / 2.8 (3.2×), 34.5 / 49.6 (70%), 74.7 / 175.5 (43%), 409 / 696 (59%) | ≥ 90% of its IOPS at 4 KiB with a sync per write | met past the proposal: 8.8 against 2.8 MB/s at 4 KiB — the group commit serves 3.2× the raw fsync rate |
| J1 `WriteAt` p99 (median of p99-write-µs, sync rows and nosync rows apart) | 16 | | nosync: 1245 to 7553 µs; sync: 188 to 3933 µs (all J1 create rows) | ≤ 20 µs | not met on one run: the target excludes sync and copy only, so the writers' shared-stream wait counts against it; what to judge from it is the trend's first question |
| J1 mixed durability (p99 of the small writer's write and sync together) | 2 (one stream) | | 522 ms p99, beside the stream's 324 MB/s | none | none: the roll's seal sync lands in the small writer's window, as the RFC's 256 MiB stream sizes it |
| J1 overwrite sequential (halved span) | 16 | `RawOverwriteSequential` (nosync); the sync rows twin `RawSequential`'s | 276 / 16811 (1.6%), 5593 / 25460 (22%), 7592 / 23203 (33%), 5967 / 19795 (30%); sync rows: 4k 10.9 / 2.65 (4.1×), 64k 147 / 54.2 (2.7×), 256k 368 / 131.5 (2.8×), 1m 462 / 495.1 (93%) | none named: reported apart | none |
| J1 overwrite random | 16 | `RawOverwriteRandom` | nosync: 268 / 16390 (1.6%), 5492 / 31224 (18%), 7608 / 28626 (27%), 6151 / 27878 (22%); sync: 10.8 / 2.7 (4×), 141 / 56.7 (2.5×), 351 / 172.1 (2×), 582 / 686.8 (85%) | none named: reported apart | none |
| J1 large sequential, 30 GiB, one sync at its end | 1 | `RawLargeSequential` | 214 / 865 MB/s (25%; the twin flattering per the Notes), p99-write 837 µs, p99-write-waited 840 µs, 104.5 spare-refusals/iter — about one per roll of the ~120 a 30 GiB stream makes | none: the Notes' metrics | none |
| J2 write scaling, each synced at its end | 1 to 64 | `RawScaling` | 150 / 912 (16%), 235 / 970 (24%), 182 / 990 (18%), 152.7 / 811 (19%) for 1, 4, 16, 64 files | within 5% of the filesystem, flat to 64 | not met on one run: 16 to 24% through 1 to 64 files, the peak at 4 files |
| J3 `ReadAt` of one 64-byte extent, point per decade | 1 | | 2.32, 2.35, 2.46, 2.72 µs at 10^3 to 10^6 extents | ≤ 1 µs at 10^6 (index lookup) | none from this row: the upper bound includes the pread and the copy; the target is judged on `BenchmarkJ3_IndexPointLookup` |
| J3 warm 1 MiB read | 1 | | 12.0 GB/s | ≥ 2 GB/s | met, 6× over |

The first reference full — 2026-11-27 08:30, `7e3505d0e`, carrying `#6472` and `#6511`,
1h38m, same box, medians of its counts, journal against its raw twin. Its box lines: commit
`v0.36.0-1170-g7e3505d0e`, the same kernel, filesystem and mounts, device-raw 4 KiB
overwrite-flush p50 1.387 ms, p99 1.610 ms — the probe that moved under the baseline's.

| Row | Result (journal against twin) |
| --- | --- |
| J1 sequential, nosync | 171 / 18778 (0.9%), 6707 / 26337 (25%), 7935 / 23783 (33%), 6258 / 19300 (32%) |
| J1 sequential, sync each | 7.8 / 2.6 (3.0×), 19.7 / 52.2 (38%), 35.8 / 170 (21%), 376 / 656 (57%) |
| J1 random, nosync | 169 / 17299 (1.0%), 6676 / 24579 (27%), 8046 / 23318 (35%), 6306 / 20933 (30%) |
| J1 random, sync each | 8.0 / 2.8 (2.9×), 22.9 / 52.2 (44%), 33.3 / 186 (18%), 462 / 452 (102%) |
| J1 `WriteAt` p99 | nosync 773 to 7760 µs; sync 176 to 3082 µs (all J1 create rows) |
| J1 mixed durability | 518 ms p99, beside the stream's 349 MB/s |
| J1 overwrite sequential | nosync: 287.5 / 16525 (1.7%), 7194 / 21757 (33%), 9296 / 21681 (43%), 7659 / 21120 (36%); sync: 10.9 / 2.6 (4.2×), 141 / 52.2 (2.7×), 336 / 170 (2.0×), 547 / 656 (83%) |
| J1 overwrite random | nosync: 281 / 16349 (1.7%), 7180 / 28108 (26%), 9001 / 23697 (38%), 7368 / 24784 (30%); sync: 10.7 / 2.7 (3.9×), 141 / 53.8 (2.6×), 338 / 179 (1.9×), 499 / 692 (72%) |
| J1 large sequential, 30 GiB | 197 / 894 MB/s (22%), p99-write 365 µs, p99-write-waited 367 µs, 107 spare-refusals/iter — flat against the baseline's 104.5; at 0.35% of the calls, the refusals stay out of a p99's reach, so the waited figure rounds the plain one and cannot see the waits |
| J2 write scaling, 1, 4, 16, 64 files | 451 / 554 (81%), 357 / 650 (55%), 275 / 884 (31%), 294 / 897 (33%) |
| J3 `ReadAt` point lookups, 10^3 to 10^6 | 2.23, 2.28, 2.47, 2.69 µs |
| J3 warm 1 MiB read | 12.9 GB/s |

The index-only J3 row (`BenchmarkJ3_IndexPointLookup`) landed after both recorded fulls; the
point-lookup target is judged on it, and the `ReadAt` rows above stay the end-to-end upper
bound. A by-hand run of that row on the code adding it, 2026-12-17, full scale and ten counts
of one iteration each under the host's run lock (box lines: AMD Ryzen 7 PRO 8700GE, 64 GB;
Linux 7.0.0-48-generic, amd64; ext4 on `/dev/md2`, `rw,relatime`; sync bound 1 s; segment cap
256 MiB; device-raw 4 KiB overwrite-flush p50 1.378 ms, p99 1.674 ms), gives medians for the
10^3 and 10^6 sub-benchmarks of 190 / 176 ns per lookup at 10^3 extents and 466 / 476 ns at
10^6 in one file / spread over 1,000 files, one allocation a lookup: the point-lookup target
at 10^6 is met.

Read the two tables with the device's own state in each: the raw probe moved from p50 3.08 ms
(baseline) to 1.39 ms (reference), so a pair of runs cannot name a cause. What survives the
device moving under them: the large-file row's refusals stay ~one per roll in both runs (a p99 cannot
see their waits: they touch under 0.4% of the calls); the group-commit rows stay about 3× their
twins; the warm read stays 6× its target;
and J2's 1-file fraction went from 16 to 81% while the other J2 rows moved less — the shape
`#6511` (an opening spare held until the first stream rolls) predicts, but the trend over more
fulls still decides. The synced rows swing most between runs and are the last to read.

### Scheduled fulls after the reference

The host's full folders hold five fulls after the two recorded above. Each figure is the
large-file row's median of its run's ten counts against its raw twin; a run without a `done`
marker failed or timed out after its J1 rows, and only its large-file row is recorded here.
The device's own 4 KiB overwrite-flush p50 moves with the device's state and sits beside each.

| Full run | Commit | Done | Device probe p50 | J1 large MB/s | Raw twin MB/s | Fraction | Refusals/iter | Wait ms/iter | p99-waited µs |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `20261201T073546Z-854a4449dd39` | `v0.36.0-1990-g854a4449d` | yes | 2.96 ms | 475 | 773 | 61% | 0 | 0 | 522.3 |
| `20261204T073004Z-87a687a2fe2a` | `v0.36.0-2216-g87a687a2f` | yes | 1.41 ms | 306 | 854 | 36% | 0 | 0 | 523.0 |
| `20261208T073002Z-e7aceb3e31aa` | `v0.36.0-2356-ge7aceb3e3` | no: J7 failed | 2.66 ms | 374 | 791 | 47% | 0 | 0 | 525.2 |
| `20261215T073005Z-6595776c6b58` | `v0.36.0-2637-g6595776c6` | no: stopped at J6 | 1.38 ms | 852 | 867 | 98% | 1.0 | 33.1 | 403.9 |
| `20261218T073012Z-0adbf6ca2dce` | `v0.36.0-2781-g0adbf6ca2` | no: timed out after 5 h | 1.38 ms | 874 | 893 | 98% | 0.5 | 1.2 | 403.2 |

Keep-or-change decision for each constant, with the evidence. The first two fulls moved the
device's raw probe 2.2× between them and cannot decide anything; the scheduled fulls after
them accumulate the trend, read below as medians of each run's ten counts:

| Constant | Today | Decision | Evidence |
| --- | --- | --- | --- |
| Segment cap | 256 MiB | **keep** | The scheduled fulls' large-file trend above: the Dec 15 and Dec 18 fulls run 852 and 874 MB/s against raw twins of 867 and 893 (98% of the twin), with 1.0 and 0.5 spare refusals per 30 GiB stream — half to one per ~120 rolls, 0.003% of the 30,720 calls, so the waited p99 (403.9 / 403.2 µs) still rounds the plain p99 (400.4 / 400.0 µs) and `spare-wait-ms/iter` is the figure that sees the waits: 33.1 and 1.2 ms per iteration. The earlier fulls had 0 refusals but ran at 36–61% of the twin before the December seal and spare changes; no run shows the 256 MiB cap's rolls or spares holding the stream back, so a smaller cap's more frequent rolls or a larger cap's costlier spares are not indicated. |
| Sync bound | 1 s | **keep** | `BenchmarkJ1_SyncBound` on the reference host (full scale, ten counts, 2026-12-21, commit `ebfe8bc`): a 1 MiB write with no `Sync` named was unsynced at `WriteAt` return and durable 1019.5 ms later (`durable-wait-ms`), with the timer-issued sync itself taking 19.34 ms (`timer-sync-ms`), one timer sync per iteration. Kept: the row confirms the mechanism and measures the timer sync's cost; the condition that would overturn it (a writer that never calls `Sync` showing the timer flush costing real throughput, RFC 1 §5.2) is still not measured. |
| Idle seal | 30 s, 16 MiB | **keep** | `BenchmarkJ1_IdleSeal` on the reference host (full scale, ten counts, 2026-12-21, commit `ebfe8bc`): a 17 MiB active segment with no appends sealed 30028 ms after its last write (`idle-seal-ms`), one sealed segment per iteration. Kept: the row confirms the mechanism at its age; the trade that would overturn it (RFC 28 §5: recovery time at open and a trickle workload's footer writes) is still not measured. |

J1 across stream counts — a by-hand run of 2026-11-28, ten counts of
`BenchmarkJ1_WriteSequentialStreams1/4/16`, `RawSequentialOneFile` and `RawSequential` only,
the binary built at the branch's test commit (its `commit:` line reads `unknown`). Its box
lines: AMD Ryzen 7 PRO 8700GE, 62 GiB; Linux 7.0.0-44-generic, amd64; ext4 on NVMe raid1,
`rw,relatime`; sync bound 1 s; segment cap 256 MiB; 16 writers; device-raw 4 KiB
overwrite-flush p50 2.59 to 3.55 ms and p99 2.81 to 6.75 ms over the ten counts.

Medians in MiB/s, the journal's fraction of its twin beside it: the 1-stream column against
`RawSequentialOneFile`, the 4- and 16-stream columns against `RawSequential`.

| Size | 1 stream | 4 streams | 16 streams | Raw, one file | Raw, 16 files |
| --- | --- | --- | --- | --- | --- |
| 4k nosync | 1,758 (58%) | 2,613 (16%) | 2,608 (16%) | 3,009 | 16,202 |
| 64k nosync | 7,859 (78%) | 17,824 (74%) | 18,865 (78%) | 10,110 | 24,157 |
| 256k nosync | 9,937 (88%) | 17,324 (70%) | 19,094 (77%) | 11,295 | 24,871 |
| 1m nosync | 8,001 (75%) | 9,399 (40%) | 9,812 (42%) | 10,737 | 23,551 |
| 4k sync | 10.5 (4.1×) | 5.4 (2.1×) | 2.3 (91%) | 2.6 | 2.6 |
| 64k sync | 133.8 (2.6×) | 59.8 (1.2×) | 43.7 (87%) | 50.7 | 50.1 |
| 256k sync | 349.4 (2.2×) | 162.4 (97%) | 104.8 (62%) | 158.2 | 167.8 |
| 1m sync | 561.2 (1.7×) | 402.5 (96%) | not settled: ±249% over the ten counts | 328.6 | 417.6 |

Without a sync per write, one file costs ext4 itself more than half the 16-file rate (19% at
4k, 42 to 46% from 64k), and the journal holds 70 to 88% of its matching twin at 64k and
256k; at 1m, 75% on one stream but 40 to 42% on four and 16; at 4k, 16% of the 16-file twin
even at 16 streams, so the cost there is the journal's per-write path, not the file. More
streams help up to about four. With a sync per write the order turns: one stream is fastest at
every size, since each sync then batches more writes into one flush, and the rate falls as the
streams grow. The 1m sync rows swing most (±24 to ±64% elsewhere in that row) and are the last
to read. RFC 1 §9.6 judges its target on the 16-stream column.

Cold-page writes — medians of the ten counts in the 2026-12-15 full run
(`20261215T073005Z-6595776c6b58/bench.txt`, commit `v0.36.0-2637-g6595776c6`; box lines:
AMD Ryzen 7 PRO 8700GE, 64 GB; Linux 7.0.0-48-generic, amd64; ext4 on `/dev/md2`,
`rw,relatime`; sync bound 1 s; segment cap 256 MiB; full scale; device-raw 4 KiB
overwrite-flush p50 1.381 ms, p99 1.605 ms). The run carries the Linux read-ahead hint
(#6795) already, and its J1–J5 rows completed before the run stopped at J6; its
`resident-%` reads 100 on every resident row and 0 on every evicted one.

| Size | Writers | Resident MB/s (p99 µs) | Evicted MB/s (p99 µs) |
| --- | ---: | ---: | ---: |
| 4k | 1 | 1,002 (7.05) | 953 (8.42) |
| 4k | 16 | 1,932 (443) | 1,663 (521) |
| 64k | 1 | 6,447 (19.3) | 3,274 (37.8) |
| 64k | 16 | 9,104 (727) | 2,614 (5,278) |
| 1m | 1 | 9,976 (271) | 3,996 (503) |
| 1m | 16 | 13,063 (5,562) | 2,825 (18,882) |

The evicted rows are the same bursts over spares whose pages `posix_fadvise(POSIX_FADV_DONTNEED)`
dropped before the timer: at 4 KiB the journal reaches 95% (one writer) and 86% (16 writers) of
the resident rate, at 64 KiB 51% and 29%, and at 1 MiB 40% and 22%, with the 16-writer p99
rising to 5.3 ms and 18.9 ms at 64 KiB and 1 MiB for 16 writers. `BenchmarkRawColdPages` is the
one-file raw twin with and without the 104-byte record head, resident and evicted; it and the
other new rows are selected by the scheduled full and small runs that record their figures next.

The remaining §9.6 rows — the after-cache rate and the three new rows — ran by hand on the
reference host on 2026-12-21: commit `ebfe8bc`, full scale, ten counts of one iteration each,
through the host's queue under its run lock (`go test -count=10 -benchtime=1x -tags=journal_conformance,journal_bench -run '^$' -bench '^Benchmark(J1_OverCapacity|J1_SyncBound|J1_IdleSeal|J1_LargeSequential|RawLargeSequential)$' ./pkg/journal/conformance/`). Its box
lines: AMD Ryzen 7 PRO 8700GE, 64 GB; Linux 7.0.0-48-generic, amd64; ext4 on `/dev/md2`,
`rw,relatime`; sync bound 1 s; segment cap 256 MiB; device-raw 4 KiB overwrite-flush
p50 1.376 ms, p99 1.749 ms.

| Row | Result |
| --- | --- |
| J1 large sequential, 30 GiB | 804 MB/s whole stream, 827 MB/s after cache; p99-write 401 µs, p99-waited 405 µs, 1.0 spare-refusal/iter, 18.8 spare-wait-ms/iter. `RawLargeSequential`: 848 MB/s whole stream, 524 MB/s after cache, p99-write 10.7 ms |
| J1 over capacity | 465 MB/s; p99-write 168 µs, p99-complete 7.17 ms; 4.0 journal-refusals/iter, 0 spare-refusals/iter, 661 reclaim-ms/iter |
| J1 sync bound | durable-wait-ms 1019.5, timer-sync-ms 19.34, timer-syncs/iter 1 |
| J1 idle seal | idle-seal-ms 30028, sealed-segments/iter 1 |

## Davide's MacBook

A desktop run, comparable only with this machine's earlier figures. The J1 to
J3 rows were not re-run for the J9 shape comparison below.

| Field | Value |
| --- | --- |
| Commit | `v0.37.0-1176-ged69a68e6b-dirty` |
| Chip, memory | Apple M5, 24 GB |
| Filesystem (APFS), volume | `/dev/disk3s5`, darwin 27.3.0 arm64 |
| Sync bound | 1 s |

### J9 shape rows (2026-12-21)

A local development run of the J9 segments and staging-file rows on this
machine, not a gate result: the gate reads the reference host's full-scale run
in one invocation, ten counts, both shapes. The segments rows and the staging
rows ran on the same APFS volume under the same small-scale env overrides
(`DITTOFS_BENCH_SCALE=small`; `JOURNAL_BENCH_J9_FILES=200`,
`JOURNAL_BENCH_J9_OVERWRITE_BYTES=67108864`, `JOURNAL_BENCH_LARGE_BYTES=16m`,
`JOURNAL_BENCH_J6_BYTES=8m`; one count of one iteration per row), in separate
invocations; the device-raw 4 KiB overwrite-flush p50 ranged 4.0 to 7.8 ms
across them, so the figures are indicative only. The staging design is
`.planning/2026-12-21-staging-file-shape-design.md`.

| Row | Override | Segments | Staging |
| --- | --- | --- | --- |
| J9 small-file commit (4 KiB, write+sync) | 200 files | 200.6 files/s, median 4.132 ms, p99 13.157 ms | 191.4 files/s, median 4.028 ms, p99 8.330 ms |
| J9 large sequential (1 MiB blocks, one sync) | 16 MiB span | 90.99 MB/s whole, 48.15 MB/s after cache, p99-write 1056 µs | 13.18 MB/s whole, 6.672 MB/s after cache, p99-write 1388 µs |
| J9 random overwrites (64 KiB) + cold read | 64 MiB span | 3709.59 MB/s overwrite, median 0.015 ms, p99 84.33 µs; cold read median 12.40 ms, p99 12.40 ms | 318.24 MB/s overwrite, median 0.137 ms, p99 829.4 µs; cold read median 43.36 ms, p99 43.36 ms |
| J9 recovery (J6 reopen from catalogs) | 8 MiB held | reopen 722.2 ms, first read 0.298 ms | reopen 6.473 ms, 128 slices |
| J9 space amplification (J8 eviction-heavy) | small scale | `allocated-per-held` 160 on the 5 GiB spare cage, dominated by fixed spares at the small burst; not comparable | `allocated-per-held` 1.002, 4 MiB held, 64 slices |

The staging shape loses large sequential and random overwrite throughput, as
RFC 28 §2.6 predicts: it pays one file sync per slice plus one directory sync
per new slice, where the segments shape group-commits one segment sync. The
shape's recovery is file-per-slice scans, and its space amplification is near
one because an unheld slice is unlinked directly. None of these local figures
moves the gate; that awaits a full-scale run on the reference host.
