# Performance comparison: DittoFS and other systems

Measured on the dedicated host `ditto0926` on 16–19 December 2026, with the nightly
harness in [`bench/ditto/`](../../bench/ditto/README.md). DittoFS is compared with the
kernel NFS server (`knfsd`), NFS-Ganesha, and the S3-backed FUSE mounts JuiceFS, rclone
and s3fs. Each comparison runs the same workloads on the same host, with the same
client mount options, over NFSv3 and NFSv4.1.

This measures **NFS speed only**. It makes no claim about durability tiers: DittoFS's
block store points at an unreachable endpoint, so its writes stay in the local journal,
while JuiceFS, rclone and s3fs write to a loopback SeaweedFS. See
[Competitor runs](../../bench/ditto/README.md#competitor-runs) for how each target is
configured.

## Headline

| Baseline | NFSv3 | NFSv4.1 |
|---|---:|---:|
| knfsd | 44% | 45% |
| JuiceFS | 61% | 64% |
| rclone | 26% | 21% |
| NFS-Ganesha | 49% | 48% |
| s3fs (3 of 4 areas) | 546% | 506% |

Within each area the score is the geometric mean of DittoFS's ratio to the baseline over
that area's points; the headline figure is the geometric mean of the per-area scores, so
each area counts equally. s3fs was run with `BIG_LIST=1g:1`, so its 30 GiB bigwrite
points were not measured and its figure covers sequential, random and small files only
(three areas). All other comparisons score all four areas, subject to the disk-guard
skips noted below.

No calibration bands are published yet: these are single measured runs with
`CALIBRATION=no` (one repeat per point), not a noise-banded trend.

## Results by area

Area figures are geometric means of the points in each area, DittoFS as a percentage of
the baseline. Values above 100% mean DittoFS is faster in that area.

### NFSv3

| Area | knfsd | JuiceFS | rclone | NFS-Ganesha | s3fs |
|---|---:|---:|---:|---:|---:|
| Sequential | 45% | 44% | 30% | 73% | 904% |
| Random | 37% | 40% | 6% | 45% | 1145% |
| Small files | 51% | 61% | 42% | 39% | 157% |
| Large sequential writes | 44% | 128% | 65% | 46% | not measured |

### NFSv4.1

| Area | knfsd | JuiceFS | rclone | NFS-Ganesha | s3fs |
|---|---:|---:|---:|---:|---:|
| Sequential | 57% | 41% | 27% | 66% | 948% |
| Random | 37% | 38% | 5% | 43% | 1107% |
| Small files | 49% | 80% | 22% | 37% | 123% |
| Large sequential writes | 39% | 131% | 70% | 51% | not measured |

The first four comparisons ran with `BIG_LIST="30g:1 30g:4"`, so their large-writes
area uses the two 30 GiB points; the 30 GiB two-thread and 100/90 GiB points were not
requested. For JuiceFS and rclone the 30 GiB four-thread point was skipped by the disk
guard on the competitor side and dropped from the figure (as the night's Slack note
records), so their large-writes area is the 30 GiB one-thread point only.

## What the numbers say

In the pairs below, numbers are DittoFS vs the baseline in MiB/s. Each comparison ran
its own DittoFS target on its own night, so the same DittoFS point differs between
columns.

- **Against the kernel NFS server:** DittoFS scores 44–45% overall. Its closest areas are
  small files on NFSv3 (51%) and sequential on NFSv4.1 (57%); most examples show the gap
  directly (1 MiB x 8 sequential read 3606 vs 8702 MiB/s on NFSv3 and 3609 vs 7756 on
  NFSv4.1; 4 KiB random read at 1 thread 18 vs 136 MiB/s on NFSv3; 4 KiB file read 33 vs
  83 MiB/s on NFSv3). DittoFS's large sequential writes are around 44% of knfsd on
  NFSv3 and 39% on NFSv4.1.
- **Against NFS-Ganesha:** DittoFS is closest to parity on sequential reads (1 MiB x 8
  read 3585 vs 4628 MiB/s on NFSv3) and sequential writes (NFSv3 1 MiB x 1 write
  198 vs 172 MiB/s), but is behind on random reads and small files.
- **Against JuiceFS:** DittoFS wins the large sequential write area (128% on NFSv3,
  131% on NFSv4.1 at 30 GiB x 1, e.g. 712 vs 556 MiB/s on NFSv3), while JuiceFS is
  much faster at creating small files (4 KiB create 0.48 vs 4.9 MiB/s on NFSv3) and
  sequential reads. The large-writes win rests on that one 30 GiB one-thread point
  (the four-thread point was dropped there) and is not settled: across the four nights
  at `3e2792142`, DittoFS's 30 GiB x 1 ranged 570–994 MiB/s over NFSv3 and 696–1081
  over NFSv4.1; with the DittoFS value from job 712 (the knfsd night), the ratio would
  be about 103% and 84%.
- **Against JuiceFS, small files:** one point carries most of that area. JuiceFS's
  1.75 MiB file read is 120 MiB/s over NFSv3 and 20 MiB/s over NFSv4.1, against
  DittoFS's 1913 and 1802 (16× and 90×). Without it, recomputed from `points.csv`, the
  small-files area is 32% and 31% instead of 61% and 80%, and the headline figure is
  52% and 50% instead of 61% and 64%; it may be a read affected by background uploads
  (see Writeback and background uploads below).
- **Against rclone:** rclone's 4 KiB random writes are dramatically faster (1.5 vs 170
  MiB/s at 8 threads on NFSv3), likely because of its FUSE writeback cache, and DittoFS
  scores 26% / 21% overall. rclone's small-file create and sequential read speeds are
  also higher; DittoFS's large sequential write at 30 GiB x 1 is closer (65% / 70%).
- **Against s3fs:** DittoFS scores 546% / 506% over three areas, driven by the writes:
  s3fs rewrites the whole object on every flush, so its direct write points are very
  slow (for example NFSv3 1 MiB x 8 write 461 vs 1.5 MiB/s). Every sequential and
  random **read** point is faster on s3fs (NFSv3 1 MiB x 8 read 3557 vs 7086 MiB/s; 4
  KiB x 1 random read 28 vs 127), and small files are mixed (157% / 123%, with some points
  slower on DittoFS). Large sequential writes were not measured for s3fs: 30 GiB
  through s3fs re-exported by knfsd stalls in `fsync` and does not finish in its time
  box.

## Measured runs

All runs were Slurm jobs on `ditto0926` with the full host allocated (16 CPUs, 56 GiB)
under the host's run lock. The first four comparisons used `BIG_LIST="30g:1 30g:4"`;
s3fs used `BIG_LIST=1g:1`. The DittoFS checkout was `develop` at `3e2792142` for the
first four comparisons and at `366d786ef` for s3fs (215 commits later, including the
scoring fix from #8480).

| Comparison | Date | Run directory on `ditto0926` | Job |
|---|---|---|---:|
| knfsd, NFSv3 and NFSv4.1 | 2026-12-16 | `/var/tmp/dittofs-perf/2026-12-16-091556` | 712 |
| JuiceFS, NFSv3 and NFSv4.1 | 2026-12-16 | `/var/tmp/dittofs-perf/2026-12-16-143508` | 713 |
| rclone, NFSv3 and NFSv4.1 | 2026-12-17 | `/var/tmp/dittofs-perf/2026-12-17-020532` | 846 |
| NFS-Ganesha, NFSv3 and NFSv4.1 | 2026-12-17 | `/var/tmp/dittofs-perf/2026-12-17-025614` | 847 |
| s3fs, NFSv3 | 2026-12-19 | `/var/tmp/dittofs-perf/2026-12-19-003725` | 1216 |
| s3fs, NFSv4.1 | 2026-12-19 | `/var/tmp/dittofs-perf/2026-12-19-010643` | 1217 |

An earlier s3fs attempt (job 848) hung in the 30 GiB `fsync` and was cancelled; the
reruns above use `BIG_LIST=1g:1` and the compact comparison's 3-of-4-area figure.

## Caveats

- **Single runs, no calibration bands.** `CALIBRATION=no` means one repeat per point,
  and the harness has not published seven-day calibration bands for these comparisons
  yet, so small differences between nights are not meaningful.
- **Different DittoFS builds.** The s3fs run used `366d786ef`, 215 commits after
  `3e2792142` used by the other four comparisons; cross-comparison differences include
  that build gap.
- **s3fs has no large-writes figure.** Its figure is over three areas, and its title
  says "on 3 of 4 areas" in its Slack headline.
- **S3-backed systems use a loopback S3.** JuiceFS, rclone and s3fs write to a local
  SeaweedFS on the same host; DittoFS has no remote store wired and keeps writes in its
  journal. This is a frontend comparison, not a remote-object-store comparison.
- **Writeback and background uploads.** The S3-backed mounts acknowledge writes into
  their local cache and upload in the background; read points can be affected by
  background uploads, and s3fs's flush amplification adds object-store traffic.
- **Disk-guard skips.** The 30 GiB four-thread point is skipped by the disk guard on
  JuiceFS and rclone and dropped from their figures. The other bigwrite points beyond
  the 30 GiB pair were not requested in the first four runs.

## How to reproduce

Follow [`bench/ditto/README.md`](../../bench/ditto/README.md). With `HARNESS=local`,
`night.sh` builds `dfs` from `${DEVELOP:-origin/develop}`; set `DEVELOP` to the measured
commit and check the same commit out so the harness and scoring match too. The published
runs were one job per row of the table above, each with its own hard stop:

```sh
# 712: knfsd, both protocols
CALIBRATION=no ROTATE=0 HARNESS=local DEVELOP=3e2792142 COMPARISONS="nfs nfs-v41" \
  BIG_LIST="30g:1 30g:4" STOP_AFTER=10200 bench/ditto/night.sh

# 713: JuiceFS, both protocols
CALIBRATION=no ROTATE=0 HARNESS=local DEVELOP=3e2792142 COMPARISONS="juicefs juicefs-v41" \
  BIG_LIST="30g:1 30g:4" STOP_AFTER=6600 bench/ditto/night.sh

# 846: rclone, both protocols
CALIBRATION=no ROTATE=0 HARNESS=local DEVELOP=3e2792142 COMPARISONS="rclone rclone-v41" \
  BIG_LIST="30g:1 30g:4" STOP_AFTER=5400 bench/ditto/night.sh

# 847: NFS-Ganesha, both protocols
CALIBRATION=no ROTATE=0 HARNESS=local DEVELOP=3e2792142 COMPARISONS="ganesha ganesha-v41" \
  BIG_LIST="30g:1 30g:4" STOP_AFTER=5400 bench/ditto/night.sh

# 1216: s3fs, NFSv3
CALIBRATION=no ROTATE=0 HARNESS=local DEVELOP=366d786ef COMPARISONS="s3fs" \
  BIG_LIST="1g:1" STOP_AFTER=3000 bench/ditto/night.sh

# 1217: s3fs, NFSv4.1
CALIBRATION=no ROTATE=0 HARNESS=local DEVELOP=366d786ef COMPARISONS="s3fs-v41" \
  BIG_LIST="1g:1" STOP_AFTER=3000 bench/ditto/night.sh
```
