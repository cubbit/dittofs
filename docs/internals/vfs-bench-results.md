# Filesystem service benchmark results (RFC 17 §8, epic 14)

**Read this first.** `benchstat` compares only two runs of one box, never across boxes. Only the
dedicated host's figures feed the keep-or-change decisions below; a developer machine's run
compares only against that same machine's earlier figures (RFC 29 §4.10, and the RFC index's
"Recording results" rule). This file holds one recorded full on the reference box: the baseline
(R19), `full-20261205T115104Z-d2a195e.bench.txt`, ten counts of every benchmark and every
scenario. It merges two jobs on one commit and one box. The contention, per-operation, read-path
and recall groups are job 113's, complete at ten counts; the stress scenarios are job 116's, run
alone because job 113 hit its three-hour lease (exit 124) after the recall group, leaving eight
of the clients scenario's ten counts and no restart. Job 113's partial scenario rows are dropped.
Both jobs blocked the device at a slightly different moment: the 4 KiB overwrite-flush probe read
p50 2.552 ms, p99 3.485 ms in job 113, and p50 2.943 ms, p99 3.275 ms in job 116. The baseline
file keeps job 113's box lines, the first printed. Every median is of its run's ten counts, and
the `±` figure beside it is the spread `benchstat` prints over those counts; none is invented.

## How a run is made

On the dedicated host, through the test queue (`ditto-run`), at the full scale, ten counts, no
race detector:

```
DITTOFS_BENCH_DIR=/var/tmp/rif-vfs-bench DITTOFS_STRESS_SCALE=full \
  ditto-run --ref develop --profile full --lease 3h --idle 30 \
  ./internal/vfs/integration/ -- -race=false -count=10 -tags=vfs_load -run '^$' -bench .
```

The scenarios alone are the same command with `-bench '^BenchmarkStress$'`; that is how job 116
was run. By hand the run is the suite's own command, which is what `ditto-run` wraps:

```
DITTOFS_BENCH_DIR=<a directory on the device under test> \
DITTOFS_STRESS_SCALE=full \
  go test -count=10 -timeout=180m -tags=vfs_load -run '^$' \
  -bench . ./internal/vfs/integration/ > bench.txt
```

`vfs-bench` is the manual suite in `test/suites.yaml`; `VFS_BENCH_COUNT=1` takes one count, and an
unset `DITTOFS_BENCH_DIR` fails it with exit 2 before measuring, since every benchmark would skip.
The package's engine tests carry no tag, so the binary holds them too, and `-run ^$` skips them. No `-race`:
the detector changes the timings the figures measure. `DITTOFS_STRESS_SCALE=small` runs the
scenarios over a hosted runner's filesystem and checks only that they still run; the figures here
come from `full` alone (RFC 17 §8, D3).

The nightly cell runs one group per test through `test/vfs/bench-data.sh` at the full scale, ten
counts each, keeping the CPU, heap, mutex and block profiles beside the figures:
`ops`, `recall`, `contention`, `admission` and `scenarios`. The manual cell runs the whole sweep,
including contention at N of 1, 4, 16 and 64; the nightly contention group runs N of 16 alone.
A later run is compared with this file by `benchstat` on the two `bench.txt` files; two runs from
two commits differ in the `commit:` line, which `-ignore commit` leaves out of the grouping.

## What each row measures

Every benchmark runs over the composition the node builds: the real journal on the device, badger
on disk, the real engine and open state, the wall clock. Every call's answer is checked, so no
figure times an error.

- **`BenchmarkContention`** — N callers at once through the service, each leg over one object:
  `writers-one-file` writes N pages of one file through an anonymous reference, call *i* page
  *i* mod N; `openers-one-file` is N SMB clients each opening one file and closing it off the
  clock, so the figure is the open's; `creates-one-directory` creates N files in one directory.
  Each run reports the call's seconds, operations per second over the run, and the p99 of one
  call. `spare-waits/op` is how often a write was refused for want of a journal spare and retried.
- **`BenchmarkOps`** — one call of each operation, through the service (`via=service`) and, where
  a direct counterpart exists, the store's or the engine's own call (`via=direct`), so
  `benchstat -col /via` gives the service's overhead: `GetAttr`, `Lookup`, `Read` of 4 KiB and
  1 MiB, `Write` of 4 KiB and 1 MiB, `Open`, and one `ReadDir` page of 128 files. `Open` has no
  direct counterpart because the work is open state's. Bytes per second are the payload's rate;
  `B/op` and `allocs/op` are the call's allocations. `Open`'s `Close` runs off the timer.
- **`BenchmarkReadPath`** — 64 KiB reads of one committed 256 MiB file at each layer: the engine
  cold after a restart with the journal's files dropped from the page cache (a whole 256 MiB
  pass), the engine warm (a whole pass), the engine's and the service's reads from every
  processor at once on the one file (`-par/rand`), each alone sequential and random, the service
  as an AUTH_SYS NFSv3 caller (`service-sys`) and as the composition's admitted client
  (`service`), and NFSv3 `READ` over TCP loopback through the NFS adapter at 1, 8 and 32 calls
  outstanding, beside `NULL` at the same depths, the RPC path's floor.
- **`BenchmarkRecall`** — from a conflicting write to its acknowledgement, timed from the
  writer's first write to its retry succeeding. `acknowledged` runs on the wall clock, the grant
  holder answering with `AckRecall`; `forced` runs on a test clock, the holder never answers and
  the clock is moved to the break deadline. Both report the round's seconds and the p50 and p99
  of one round.
- **`BenchmarkStress`** — each scenario once per iteration over a fresh composition, through the
  VFS driver, checked against its model at the end; the time per op includes that check. `tree`
  builds directories four levels deep, fanout four, and writes files in each; `large` streams
  four files of half to all of 512 MiB in 1 MiB writes, synced every seeded interval and at the
  end; `small-files` makes 2,000 files of up to 4 KiB in one directory, each written, synced and
  closed; `overwrite` takes 4,096 writes of up to 256 KiB and truncates inside one file of up to
  64 MiB, some ranges never written; `churn` renames and removes over 16 directories and 2,000
  steps, moving directories with their contents; `clients` runs eight drivers at once, each in
  its own subtree and in one shared directory under prefixed names; `restart` builds the tree,
  content and churn scenarios, syncs every file, restarts cleanly, then checks every entry and
  byte. Each row reports bytes and calls per second, the live heap after the run and its peak,
  and the p50 and p99 of each kind of call the scenario made. The concurrency of a row is in its
  name (`clients=1`, or `clients=8` for the clients scenario); the `-16` suffix is
  `GOMAXPROCS=16`.

## The reference box

| Field | Value |
| --- | --- |
| Commit | `d2a195e` (`d2a195e64712befd3535649c2f45f4685c8b4d0f`) |
| CPU, memory | AMD Ryzen 7 PRO 8700GE w/ Radeon 780M Graphics; 64,926,820 kB (about 64 GB); `GOMAXPROCS=16` |
| Device and its raw figures | `/dev/md2`; 4 KiB overwrite-and-flush p50 2.552 ms, p99 3.485 ms (job 113); p50 2.943 ms, p99 3.275 ms (job 116) |
| Operating system, kernel | Linux 7.0.0-44-generic, amd64 |
| Filesystem and mount options | ext4, `rw,relatime` |
| Scale, concurrency | full; the header prints `concurrency: 1`, each row's own in its name |

No field R17 asks for is missing from the two logs. The job start time is not printed; the
baseline file's name takes job 113's start, derived from its logged 10,852 s run and its log's
completion time.

## Contention

Medians of ten counts, median ± the spread of those counts. `n` is the number of callers at
once.

| Leg, n | sec/op | ops/s | p99-µs |
| --- | --- | --- | --- |
| writers-one-file, 1 | 184.8µ ± 20% | 5.410k ± 17% | 1.081k ± 33% |
| writers-one-file, 4 | 182.0µ ± 2% | 5.494k ± 2% | 4.495k ± 8% |
| writers-one-file, 16 | 198.7µ ± 4% | 5.032k ± 4% | 27.88k ± 8% |
| writers-one-file, 64 | 220.2µ ± 1% | 4.540k ± 1% | 163.1k ± 4% |
| openers-one-file, 1 | 48.00µ ± 2% | 20.84k ± 2% | 56.86 ± 3% |
| openers-one-file, 4 | 49.81µ ± 3% | 20.08k ± 3% | 707.0 ± 5% |
| openers-one-file, 16 | 53.64µ ± 3% | 18.64k ± 2% | 4.495k ± 4% |
| openers-one-file, 64 | 54.67µ ± 3% | 18.29k ± 3% | 15.29k ± 3% |
| creates-one-directory, 1 | 3.796m ± 18% | 263.5 ± 15% | 7.031k ± 29% |
| creates-one-directory, 4 | 4.392m ± 3% | 227.6 ± 3% | 82.78k ± 25% |
| creates-one-directory, 16 | 3.877m ± 6% | 258.0 ± 6% | 363.6k ± 12% |
| creates-one-directory, 64 | 3.998m ± 3% | 250.1 ± 3% | 1.030M ± 8% |

`spare-waits/op` read 0 in every row.

## Per operation and the service's overhead

Medians of ten counts. `B/s` is the payload's rate; `B/op` and `allocs/op` are one call's.

| Operation, via | sec/op | B/s | B/op | allocs/op |
| --- | --- | --- | --- | --- |
| GetAttr, service | 14.23µ ± 1% | | 13.40Ki ± 0% | 246.0 ± 0% |
| GetAttr, direct | 1.980µ ± 1% | | 2.359Ki ± 0% | 33.00 ± 0% |
| Lookup, service | 20.19µ ± 2% | | 36.61Ki ± 0% | 317.0 ± 0% |
| Lookup, direct | 5.273µ ± 1% | | 22.88Ki ± 0% | 64.00 ± 0% |
| Read 4 KiB, service | 17.94µ ± 1% | 217.7Mi ± 1% | 14.39Ki ± 0% | 267.0 ± 0% |
| Read 4 KiB, direct | 1.810µ ± 2% | 2.107Gi ± 2% | 128.0 ± 0% | 2.000 ± 0% |
| Read 1 MiB, service | 104.5µ ± 1% | 9.343Gi ± 1% | 14.60Ki ± 1% | 267.0 ± 0% |
| Read 1 MiB, direct | 78.46µ ± 1% | 12.45Gi ± 1% | 198.0 ± 34% | 2.000 ± 0% |
| Write 4 KiB, service | 199.6µ ± 4% | 19.57Mi ± 5% | 34.63Ki ± 1% | 547.5 ± 1% |
| Write 4 KiB, direct | 167.5µ ± 81% | 23.33Mi ± 60% | 5.235Ki ± 20% | 38.50 ± 25% |
| Write 1 MiB, service | 2.346m ± 92% | 426.2Mi ± 48% | 38.11Ki ± 5% | 551.5 ± 1% |
| Write 1 MiB, direct | 3.158m ± 30% | 317.3Mi ± 33% | 6.987Ki ± 13% | 42.00 ± 5% |
| Open, service | 61.82µ ± 106% | | 76.11Ki ± 0% | 643.0 ± 0% |
| ReadDir, service | 299.7µ ± 1% | | 659.3Ki ± 0% | 4.238k ± 0% |
| ReadDir, direct | 146.1µ ± 2% | | 295.6Ki ± 0% | 2.253k ± 0% |

`spare-waits/op` read 0 on every write row.

## Read path

Medians of ten counts. `seq-pass` reads the whole 256 MiB file; the other rows read 64 KiB per
call. `depth` is how many NFSv3 calls are outstanding.

| Row | sec/op | B/s | B/op | allocs/op |
| --- | --- | --- | --- | --- |
| engine-cold/seq-pass | 346.9m ± 2% | 738.0Mi ± 2% | | |
| engine-warm/seq-pass | 250.1m ± 0% | 1023.4Mi ± 0% | | |
| engine-par/rand | 31.70µ ± 2% | 1.925Gi ± 2% | 223.0 ± 89% | 2.000 ± 0% |
| service-par/rand | 44.97µ ± 2% | 1.357Gi ± 2% | 17.11Ki ± 1% | 285.0 ± 0% |
| engine/seq | 61.19µ ± 0% | 1021.4Mi ± 0% | 186.5 ± 31% | 2.000 ± 0% |
| service/seq | 92.40µ ± 1% | 676.4Mi ± 1% | 19.90Ki ± 1% | 355.0 ± 0% |
| service-sys/seq | 94.37µ ± 2% | 662.3Mi ± 2% | 19.98Ki ± 1% | 370.0 ± 0% |
| engine/rand | 71.49µ ± 0% | 874.2Mi ± 0% | 197.0 ± 35% | 2.000 ± 0% |
| service/rand | 103.2µ ± 1% | 605.5Mi ± 1% | 19.89Ki ± 1% | 355.0 ± 0% |
| service-sys/rand | 105.1µ ± 2% | 594.8Mi ± 2% | 19.94Ki ± 1% | 370.0 ± 0% |
| nfs3-null, depth 1 | 31.74µ ± 1% | | 1.839Ki ± 0% | 23.00 ± 0% |
| nfs3-null, depth 8 | 9.946µ ± 0% | | 1.724Ki ± 0% | 21.00 ± 0% |
| nfs3-null, depth 32 | 8.423µ ± 0% | | 1.711Ki ± 0% | 20.00 ± 0% |
| nfs3, depth 1, seq | 190.7µ ± 2% | 327.8Mi ± 2% | 22.34Ki ± 3% | 403.0 ± 0% |
| nfs3, depth 1, rand | 206.0µ ± 1% | 303.4Mi ± 1% | 22.37Ki ± 5% | 403.0 ± 0% |
| nfs3, depth 8, seq | 53.32µ ± 2% | 1.145Gi ± 2% | 19.36Ki ± 1% | 326.0 ± 0% |
| nfs3, depth 8, rand | 58.48µ ± 1% | 1.044Gi ± 1% | 19.41Ki ± 1% | 328.0 ± 0% |
| nfs3, depth 32, seq | 60.05µ ± 3% | 1.016Gi ± 2% | 18.76Ki ± 2% | 312.5 ± 0% |
| nfs3, depth 32, rand | 67.97µ ± 2% | 919.5Mi ± 2% | 19.12Ki ± 2% | 313.5 ± 0% |

## Recall

Medians of ten counts; a round is one conflicting write through its acknowledgement. The stored
workload runs 2,000 rounds per count.

| Leg | sec/op | p50-µs | p99-µs |
| --- | --- | --- | --- |
| acknowledged | 213.4µ ± 3% | 207.2 ± 3% | 335.4 ± 2% |
| forced | 183.3µ ± 1% | 175.1 ± 2% | 292.8 ± 3% |

## The scenarios at the full scale

Medians of ten counts. The time per op is one whole scenario run, its final check and, for the
restart, its stop and start included.

| Scenario | run (s/op) | B/s | calls/s | live heap | peak heap |
| --- | --- | --- | --- | --- | --- |
| tree | 43.68 ± 8% | 7.914Mi ± 7% | 449.6 ± 7% | 97.26Mi ± 0% | 188.1Mi ± 0% |
| large | 11.20 ± 25% | 158.8Mi ± 37% | 165.9 ± 37% | 95.89Mi ± 4% | 169.9Mi ± 0% |
| small-files | 37.17 ± 18% | 108.2Ki ± 15% | 216.3 ± 15% | 94.93Mi ± 0% | 183.5Mi ± 0% |
| overwrite | 17.46 ± 5% | 21.83Mi ± 5% | 235.2 ± 5% | 93.40Mi ± 3% | 178.2Mi ± 0% |
| churn | 34.98 ± 8% | 2.431Mi ± 8% | 176.2 ± 8% | 91.87Mi ± 0% | 177.5Mi ± 0% |
| clients | 204.2 ± 2% | 3.573Mi ± 2% | 251.2 ± 2% | 100.1Mi ± 0% | 209.4Mi ± 0% |
| restart | 127.7 ± 3% | 19.45Mi ± 3% | 310.4 ± 3% | 113.5Mi ± 0% | 209.1Mi ± 0% |

Per-call medians, in µs as `benchstat` scales them (`k` is ×10³, `m` is ×10⁻³); a dash is a call
the scenario did not make.

| Scenario | create p50 | create p99 | mkdir p50 | mkdir p99 | write p50 | write p99 | sync p50 | sync p99 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| tree | 4.207k ± 4% | 31.01k ± 20% | 4.082k ± 8% | 26.52k ± 48% | 73.28 ± 1% | 7.501k ± 23% | 2.974k ± 4% | 26.56k ± 9% |
| large | 4.911k ± 25% | 10.86k ± 37% | 7.644k ± 64% | 7.644k ± 64% | 244.1 ± 1% | 732.5 ± 5% | 63.31k ± 28% | 813.3k ± 43% |
| small-files | 5.750k ± 5% | 47.88k ± 36% | 7.066k ± 21% | 7.066k ± 21% | 174.2 ± 5% | 18.80k ± 76% | 3.138k ± 1% | 27.62k ± 18% |
| overwrite | 6.872k ± 78% | 6.872k ± 78% | — | — | 253.8 ± 3% | 21.35k ± 8% | 7.857k ± 39% | 7.857k ± 39% |
| churn | 4.511k ± 5% | 63.20k ± 95% | 3.986k ± 12% | 7.269k ± 47% | 73.86 ± 1% | 400.0 ± 318% | 2.972k ± 3% | 21.23k ± 31% |
| clients | 34.14k ± 4% | 452.3k ± 7% | 16.83k ± 33% | 898.3k ± 12% | 77.81 ± 1% | 36.22k ± 11% | 6.920k ± 0% | 47.74k ± 33% |
| restart | 4.920k ± 6% | 26.67k ± 8% | 4.263k ± 8% | 28.67k ± 206% | 95.22 ± 0% | 12.28k ± 17% | 3.058k ± 1% | 36.41k ± 12% |

| Scenario | close p50 | close p99 | truncate p50 | truncate p99 | remove p50 | remove p99 | rename p50 | rename p99 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| tree | 85.00m ± 65% | 320.0m ± 3% | — | — | — | — | — | — |
| large | 150.0m ± 1% | 200.0m ± 25% | — | — | — | — | — | — |
| small-files | 160.0m ± 6% | 350.0m ± 6% | — | — | — | — | — | — |
| overwrite | 140.0m ± 50% | 140.0m ± 50% | 10.41k ± 3% | 33.39k ± 8% | — | — | — | — |
| churn | 160.0m ± 6% | 330.0m ± 3% | — | — | 15.60k ± 5% | 59.52k ± 154% | 10.01k ± 6% | 192.0k ± 74% |
| clients | 100.0m ± 10% | 320.0m ± 3% | — | — | 41.12k ± 4% | 415.7k ± 9% | 75.62k ± 2% | 456.8k ± 3% |
| restart | 150.0m ± 40% | 325.0m ± 2% | 10.23k ± 6% | 32.21k ± 34% | 15.61k ± 3% | 38.06k ± 15% | 11.00k ± 3% | 34.72k ± 18% |

## J1 to J3 beside the same box

The journal's benchmark results name this same box as their dedicated host: AMD Ryzen 7 PRO
8700GE, 64 GB, `/dev/md2`, ext4 on RAID, Linux 7.0.0-44-generic, `rw,relatime`. The figures below
are that document's reference full, `7e3505d0e`, ten counts on 2026-11-27; its baseline
`e5e487cbe` is in the same document. They are a different commit and a different suite, and the
journal document's own device probe read p50 1.387 ms there against 2.552 to 2.943 ms in these
runs, so the journal's and the service's rows are read side by side for context, not subtracted.
Sizes are 4 KiB to 1 MiB; the journal row reads against its raw twin, as that document sets out.

| Journal row | Result on the same box |
| --- | --- |
| J1 sequential, nosync | 171 / 18778 (0.9%), 6707 / 26337 (25%), 7935 / 23783 (33%), 6258 / 19300 (32%) MiB/s |
| J1 sequential, sync each | 7.8 / 2.6 (3.0×), 19.7 / 52.2 (38%), 35.8 / 170 (21%), 376 / 656 (57%) MiB/s |
| J1 random, nosync | 169 / 17299 (1.0%), 6676 / 24579 (27%), 8046 / 23318 (35%), 6306 / 20933 (30%) MiB/s |
| J1 random, sync each | 8.0 / 2.8 (2.9×), 22.9 / 52.2 (44%), 33.3 / 186 (18%), 462 / 452 (102%) MiB/s |
| J1 `WriteAt` p99 | nosync 773 to 7760 µs; sync 176 to 3082 µs |
| J1 mixed durability | 518 ms p99, beside the stream's 349 MB/s |
| J1 overwrite sequential | nosync 287.5 / 16525 (1.7%), 7194 / 21757 (33%), 9296 / 21681 (43%), 7659 / 21120 (36%); sync 10.9 / 2.6 (4.2×), 141 / 52.2 (2.7×), 336 / 170 (2.0×), 547 / 656 (83%) MiB/s |
| J1 overwrite random | nosync 281 / 16349 (1.7%), 7180 / 28108 (26%), 9001 / 23697 (38%), 7368 / 24784 (30%); sync 10.7 / 2.7 (3.9×), 141 / 53.8 (2.6×), 338 / 179 (1.9×), 499 / 692 (72%) MiB/s |
| J1 large sequential, 30 GiB | 197 / 894 MB/s (22%), p99-write 365 µs, p99-write-waited 367 µs, 107 spare-refusals/iter |
| J2 write scaling, 1, 4, 16, 64 files | 451 / 554 (81%), 357 / 650 (55%), 275 / 884 (31%), 294 / 897 (33%) MiB/s |
| J3 `ReadAt` point lookups, 10³ to 10⁶ | 2.23, 2.28, 2.47, 2.69 µs |
| J3 warm 1 MiB read | 12.9 GB/s |

## The rule for later runs

A later run is compared with this baseline by `benchstat`. A figure more than 10% worse than the
last recorded figure for the same benchmark, row and box gets a recorded decision — keep it as a
finding or accept it — before that run becomes the baseline; the baseline is replaced only through
a pull request with the commit and the box beside it (R19; RFC index "Recording results"). A run
on another box is compared only with that box's own earlier runs.

## Bottlenecks

Each row below is among the five slowest or most variable in the baseline. The figures say what
is slow. The CPU, heap, mutex and block profiles of the five rows, one run each at `-count=10` on
the dedicated box on 6 December (commit `cec874d6`), say why; each finding below is a follow-up
issue against the component the profiles name.

1. **`Stress/clients/clients=8` — 204.2 s ± 2% a run, 251.2 calls/s.** The shared root is where
   the calls queue: create p99 452.3 ms, mkdir p99 898.3 ms, remove p99 415.7 ms and rename p99
   456.8 ms, against write p99 36.22 ms and close p99 0.32 ms. Eight drivers in one root serialise
   on the directory and its admission; the figure does not say which. Peak heap is the table's
   largest, 209.4 MiB. Rerun alone: `-bench '^BenchmarkStress$/^clients$'`.
2. **`Contention/leg=creates-one-directory` — 3.8 to 4.4 ms a call, about 250 creates/s, flat
   from 1 to 64 callers.** More callers buy no throughput, and p99 rises from 7.0 ms at n=1 to
   1.03 s at n=64: the creates are serialised on one directory, and the queue is the latency.
   `openers-one-file` at n=64 costs 54.67 µs a call, so the file side does not show it. Rerun
   alone: `-bench '^BenchmarkContention$/^leg=creates-one-directory'`.
3. **`Stress/large` — 11.20 s ± 25% a run, 158.8 MiB/s ± 37%.** One writer streams 1 MiB writes
   with a sync every seeded interval: write p50 244.1 µs but sync p50 63.31k µs and p99 813.3k µs
   ± 43%, so the sync, not the write, is the run and the spread. The 256 MiB file rolls the
   journal; the profiles decide whether the sync's wait is the journal's seal or the device.
   Rerun alone: `-bench '^BenchmarkStress$/^large$'`.
4. **`Ops/op=Write/size=1MiB/via=service` — 2.346 ms ± 92%, 426.2 MiB/s ± 48%.** The widest spread
   of the write rows, and slower than the same 4 KiB call's rate; the direct engine call is
   3.158 ms ± 30% at 317.3 MiB/s. `spare-waits/op` reads 0, so the variance is inside the call,
   not a refused spare. Rerun alone:
   `-bench '^BenchmarkOps$/^op=Write$/^size=1MiB$/^via=service$'`.
5. **`Ops/op=Open/via=service` — 61.82 µs ± 106%, 643 allocations and 76.11 KiB a call.** The most
   variable row in the baseline; its work is open state's admission and grant, and each timed
   loop closes the open off the clock, so the close cannot explain it. Rerun alone:
   `-bench '^BenchmarkOps$/^op=Open$/^via=service$'`.

### What the profiles say

Taken with the rows above, at full scale, ten counts each:

- **`Stress/clients/clients=8`.** The CPU is the metadata read path: the Badger skiplist's
  `Iterator.Key` is 11.3% of samples and its `Value`/`UniIterator.Value` another 11%, under
  `metadata.withDeltas` (20.7% cumulative) and `applyDelta`. The heap shows why it costs so much:
  `badger/y.SafeCopy` is 45.7% and `metadata/kv/codec.NewReader` 33.7% of the bytes allocated —
  each read copies the stored value and then decodes it. The block profile puts the queue on the
  shared root: `lockorder.(*Locks).Take` holds 3.01 h of the 29.04 h blocked, most of it under
  `Rename` and `Create`, with the journal's `durability.run` goroutine 8.84 h (30%); the rest is
  wait, not work, with the CPU only 43.6% busy over the run.
- **`Contention/leg=creates-one-directory`.** The creates serialise on `Locks.Take` /
  `table.acquire`, 1104.7 s of 4719.8 s blocked (23.4%), and the journal's `durability.run`
  another 26.7%; the CPU is 21% busy and 26% of its samples are syscalls. The flat throughput
  from 1 to 64 callers is the directory lock, not the file work.
- **`Stress/large`.** 56% of CPU samples are syscalls and 5.8% crc32, and the block profile puts
  35.3% of blocked time in `journal/internal/durability.(*Durability).run`: the sync, not the
  write, is the run, as the figures said. Part of the measured CPU is the benchmark's own
  `test/stress.Fill.Bytes` (15.3% cumulative), so a rerun that pre-generates its data would
  separate box from test.
- **`Ops/op=Write/size=1MiB/via=service`.** 65.5% of CPU samples are syscalls, 12.9% crc32, and
  the block profile puts 35.9% of blocked time in the journal's durability goroutine: the call
  waits on the device, and the wide spread is that wait, not a refused spare.
- **`Ops/op=Open/via=service`.** Every open allocates a fresh `blake3.newHasher` (42.7% of heap
  bytes) and a copy of the metadata it reads (`badger/y.SafeCopy`, `Txn.Get`), with
  `vfs.(*Filesystem).check` 20.5% of the heap cumulative and `runtime.mallocgc` 19% of CPU. The
  allocations, not open state's own work, are the row's cost.

The profiles themselves are kept with the run on the dedicated box, under
`/home/radu-fericean/t1410profiles/<row>/` (`.cpu`, `.heap`, `.mutex`, `.block`), beside the
go-test text that carries the figures.
