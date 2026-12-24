# Nightly performance run on a dedicated host

`night.sh` measures DittoFS, built from `develop`, on one quiet Linux host: the core comparison
runs over NFS against the kernel's NFS server (`knfsd`), and, rotating one a night, against
NFS-Ganesha and the S3-backed FUSE mounts JuiceFS, rclone and s3fs. Over SMB it measures against
Samba once SMB has file operations. Each comparison boils down to one figure — the geometric
mean of DittoFS's performance over the baseline's, point by point — and the night's headline is
the geometric mean of the core figures. `nfs_night.sh`, a cell of its own after it, runs
RFC 20 §6.10's end-to-end benchmark over NFS against `knfsd`, scored apart
([below](#the-nfs-end-to-end-night)).

## What runs

Each target serves one share on loopback, mounted by the kernel client with one fixed option set
per protocol. The core targets run one after the other, never two together, each after an
`fstrim` of the data's file system (a smoke run, or one within minutes of its deadline,
skips it). Each comparison's two targets take turns going first — one order on odd days and
its reversal on even ones — and on a calibration night they swap again on every repeat.
`nfs` stays first among the core comparisons. A competitor runs both protocol versions and
reuses the core DittoFS result directory at each.
`COMPARISONS` picks the comparison keys a night runs (`nfs`, `nfs-v41`, `smb`, and
`ganesha`/`juicefs`/`rclone`/`s3fs` with an optional `-v41`); `ROTATE=1` narrows the
competitors to one a night. One left out is neither scored nor reported missing (the night's
`comparisons` file names what ran), though a shared DittoFS target may still start for a
companion comparison; only the core `smb` and `nfs` can be "off". Any other word stops the night at its start with exit 2.

- **SMB, DittoFS vs Samba**: SMB 3.1.1, `cache=none`, signing on, encryption and compression
  off. DittoFS is the same server as the NFS side's (a Badger metadata store and the local
  journal); Samba is its own `smbd`, from `smb.conf` here. Until RFC 22's negotiation lands,
  the node's SMB adapter offers no dialect the kernel CIFS client accepts, so this side's
  DittoFS start records the known refusal (#7230) and the comparison's figure waits; the
  3.1.1-and-signed target is the RFC's own, not a compromise. Meanwhile the `perf-night` cell
  runs with this comparison off (below).
- **NFS, DittoFS vs knfsd**: NFSv3 alone, as the comparison's history is; `nfs_night.sh`
  measures NFSv4.1, whose data operations the node now serves too
  ([below](#the-nfs-end-to-end-night)). `sec=sys`, 1 MiB read and
  write sizes, no `suid` or device files, `nolock` (fio takes no locks), DittoFS's adapter
  bound to loopback on its own port and the kernel server on its
  standard 2049. `knfsd` exports its data directory by its real path, which a v3 mount names
  (`nfs_night.sh` exports it again as the root of the v4 namespace, `fsid=0`),
  on the same data file system, so both targets hit
  the same disk. Both sides take the root NFS mount as root — `knfsd` through `no_root_squash`
  limited to loopback from reserved ports, DittoFS through the share's `--squash none` with
  the `sys` flavor and a read-write grant for the well-known Everyone principal, the
  admission the fixture gives a squash-none share mounted by AUTH_SYS root
  (`test/harness/fixture/server.go`); the adapter checks no reserved ports, so the loopback
  reach is what any local user cannot get past, a residual the knfsd side does not have.
  The run is the only thing that share ever holds; the reads as the same identity over both
  are what the comparison needs.

- **DittoFS, either protocol**: a Badger metadata store and the local journal. The block store
  is S3, since a share needs one, at an endpoint nothing answers: the server starts with it
  unhealthy, the sync to it stays paused and every write stays in the journal. So the night
  measures the frontend only.

On each target, every step in its own time box (`mailbox` is SMB's alone — its scenarios exercise
SMB session semantics — and `bigwrite` is NFS's, where it takes mailbox's place as the fourth
area):

| Step | What | Points |
|---|---|---|
| `matrix` | fio: read and write, sequential and random, 4 KiB, 64 KiB and 1 MiB blocks, 1, 2, 4 and 8 threads. Buffered I/O over SMB; over NFS direct, so the client's cache scores nothing — each direct write one stable round trip to the server, and the 4 KiB points often reach the 120 s cap. Reads run for 30 s; writes are one pass over each thread's 512 MiB file and fsync it at the end | 48 |
| `mailbox` (SMB) | The mailbox simulator (`../workloads/mailbox`) with 2, 8 and 16 users, files of 512 MiB, fixed-time scenarios of 60 s | 16 |
| `files` | 5,000 files of 4 KiB, 64 KiB and 1.75 MiB, created (each fsynced at its close), then read back | 6 |
| `bigwrite` (NFS) | One file per thread written sequentially — 30 GiB at 1, 2 and 4 threads, 100 GiB at 1, 90 GiB at 4 — fsynced at its end, scored as throughput | 5 |

`bigwrite` moves hundreds of GB per target, so a point is skipped and recorded in
`bigwrite/skipped.tsv` when it would take the data's file system past **85% of its size**. The
check counts everything the target keeps on that file system — in DittoFS's case the journal and
the metadata store beside the data, which is why the guard reads `df` rather than the step's own
files — and fio sizes are binary, so the largest point (90 GiB x 4 = 360 GiB) clears the 85% line
of a 500 GB-class disk with room to spare. On the DittoFS side the point has to fit the share's
journal in one go as well, since its files are deleted only after the point and the sync to the
block store stays paused. v2 sets no journal size, so the first night past the store create shows
whether the largest point fits. File deletion releases journal space on the journal's own
schedule, not at the delete: the nights found a deleted point's bytes still in DittoFS's data
directory when the next point's guard read `df` (`bigwrite/space.tsv`, tens of GB, where knfsd's
held nothing), so the guard skipped on DittoFS alone points knfsd ran. Each point therefore runs
on its target started afresh over empty data, on both sides: the guard reads the same room for
both, each fresh server's own footprint aside, and a point skipped on one side only is a
failure of the night. A smaller host scales the point set down the same way, by the guard.

The checkout under `/srv/perf` only starts the night. Its `night.sh` fetches `develop` and the
branch the checkout is on, extracts that branch as fetched under `/var/tmp/dittofs-perf/harness/`,
and hands over to the `night.sh` there: the scripts, the mailbox jobs and the Slack library
all come from the fetched branch, so a merged change reaches the next night with nobody updating
the host. The checkout has to stay on a branch, `develop` once this is merged. The night then
builds `dfs` from the fetched `develop`, and records both commits, the host's state and each NVMe
drive's `smart-log`. A repeat writes about 200 GB to each drive over SMB, and hundreds of GB more
over NFS: the drives' wear rating isn't a limit here — if the disks become the bottleneck, the
runs move to another host. The night takes the lock of the scenario runs, so the two never
overlap. Every step is cut to end by the hard stop, 05:45; a step that reaches its box is
killed and recorded as `timeout`.

## Competitor runs

Every competitor comparison measures the same thing: NFS speed on this host, with the S3-backed
systems' data going through a loopback S3. It makes no durability-tier claim. A competitor's
**regressions** are tracked, never flagged; a step that **fails** still fails the night and
opens the alert, as any other target's failure does. `ROTATE=1` picks
one competitor from `COMPARISONS` a night, by the day number, so each gets a night in turn
beside the core `nfs` and `nfs-v41` comparisons. `COMPARISONS` names the comparison keys
(`ganesha`, `juicefs`, `rclone`, `s3fs`, and each with a `-v41` suffix); a night's `comparisons`
file names what ran, and only the core `smb` and `nfs` comparisons can be "off".

All targets run at **NFSv3 and NFSv4.1**, DittoFS and knfsd included. The v4.1 runs use
`NFS41_OPTS`; DittoFS's `nfs` target serves both versions, and the other servers are started
with 4.1 enabled. Each version is its own results directory (`r1/<target>-v41`), so scoring
never mixes them.

A write point on an S3-backed mount acknowledges once the write is staged and uploads in the
background (`--writeback`, `--vfs-write-back 0s`), and `drop_caches`' sync does not wait for
that queue. Read points on those systems can therefore be contended by the layout's and the
write points' background uploads. The measured results are written up in
[`docs/internals/perf-comparison.md`](../../docs/internals/perf-comparison.md).

s3fs rewrites the whole object on every flush, so a direct, stable write point costs far more
object traffic than its payload; the store's cap fills with garbage long before its live data
would. SeaweedFS is therefore started with a 10 s vacuum interval plus its own 0–120 s jitter and
a low garbage threshold, so reclaimable garbage stays under the cap. The sweep shares the data
disk with the measured points, and applies to all three S3-backed comparisons, whose scores
include both the amplification and the sweep's I/O.

The competitor comparisons score the **compact set**, the same on both sides of each comparison:
the matrix at 1 and 8 threads (8 scored points), the six small-file points, and `bigwrite` at 30 GiB
with 1 and 4 threads. The full 90–100 GiB points are impossible for the S3-backed mounts, whose
write also lands in the cache and the object store on the same data disk; the guard counts both
copies. With the compact set a system's night fits beside the core comparison; the core `nfs`
comparison keeps the full set. An explicit `BIG_LIST` replaces the compact 30 GiB pair and is run
as given everywhere, including the core `nfs` comparison, so passing the full list also sends the
90–100 GiB points to compact pairs (trim it to the compact points when competitors run). A list
set by hand is recorded in the night's `big_list` file. When that list leaves out `30g:1` or
`30g:4`, a competitor comparison reports its large-writes area "not measured", a note rather than
a failure, and scores its other three areas; the post gives that figure as "on 3 of 4 areas", so
it never reads as a full night's. `nfs-v41` is still scored on its full set: the same list leaves
its large-writes area incomplete, so it has no figure and the run fails. A night that lost those
points with no explicit list recorded is incomplete for every comparison. A smoke run scores what
it measured instead: under any list it leaves no area unmeasured, and scores `nfs-v41` too.

Targets and servers:

| Comparison | DittoFS target | Baseline | How the baseline runs |
|---|---|---|---|
| `nfs` | `dittofs-nfs` | `knfsd` | the kernel's server, v3 |
| `nfs-v41` | `dittofs-nfs-v41` | `knfsd-v41` | the kernel's server, v4.1, `fsid=0` |
| `ganesha` | `dittofs-nfs` | `ganesha` | NFS-Ganesha, FSAL_VFS, its own ports 18649/18650, v3 |
| `ganesha-v41` | `dittofs-nfs-v41` | `ganesha-v41` | NFS-Ganesha over its own export, v4.1 |
| `juicefs` | `dittofs-nfs` | `juicefs` | `juicefs mount --writeback`, re-exported by knfsd, v3 |
| `juicefs-v41` | `dittofs-nfs-v41` | `juicefs-v41` | a separate cache and mount, re-exported at v4.1 |
| `rclone` | `dittofs-nfs` | `rclone` | `rclone mount --vfs-cache-mode writes`, re-exported by knfsd, v3 |
| `rclone-v41` | `dittofs-nfs-v41` | `rclone-v41` | a separate cache and mount, re-exported at v4.1 |
| `s3fs` | `dittofs-nfs` | `s3fs` | `s3fs` with its local cache, re-exported by knfsd, v3 |
| `s3fs-v41` | `dittofs-nfs-v41` | `s3fs-v41` | a separate cache and mount, re-exported at v4.1 |

The S3-backed mounts use one loopback **SeaweedFS** per target (`bench/ditto/competitors.sh`),
on ports 18333/19333/18080/18888, and plain HTTP: the traffic never leaves loopback, and DittoFS
does not join this comparison until its remote store lands. Every measured port is asserted
loopback before a step, as the core targets' are; the re-export's `rpc.mountd`, wide by nature
like the core knfsd target's, is recorded in the target's log rather than asserted.

`setup.sh competitors` installs the packages and the two pinned release binaries. The release
binaries are fetched only with a checksum: set `JUICEFS_URL`/`JUICEFS_SHA256` and
`SEAWEEDFS_URL`/`SEAWEEDFS_SHA256` (a missing pair refuses the setup). Flags the packaged
versions may spell differently are marked `VERIFY` in `competitors.sh`; the first smoke run on
a host is what confirms them.

It also changes `fusermount3`'s confinement. The distribution's profile allows FUSE mounts only
in a few places, such as the home directory, `/mnt`, `/media` and `/tmp`; rclone mounts through
that helper, so a marked block in `/etc/apparmor.d/local/fusermount3` allows the run's own
`/srv/perf/mnt/fuse-*` directories. The rule names the default mount root, so a run with a
different `PERF_MNT` needs the rule widened to match. `setup.sh remove` deletes the block.

The Ganesha v4.1 comparison needs one client setting, made by `competitors.sh` for that target
alone and put back after it: Linux 6.19+ clients ask a server for a directory delegation in a
directory GETATTR, Ganesha 6.5 answers `NFS4ERR_OP_ILLEGAL` for that optional operation, and the
failing compound makes every listing return `EREMOTEIO`. The other NFSv4.1 comparisons keep the
kernel default, so the reused DittoFS side still asks; DittoFS grants no such delegation either
way, so only that optional request differs between the two sides.

### How to test on the host

As root, from the branch checkout, outside the nightly window:

```sh
bench/ditto/setup.sh competitors
SMOKE=yes COMPARISONS="nfs nfs-v41 ganesha ganesha-v41 juicefs juicefs-v41 rclone rclone-v41 s3fs s3fs-v41" \
  ROTATE=0 HARNESS=local bench/ditto/night.sh
# all ten comparisons in one smoke night, a few minutes each
column -t /var/tmp/dittofs-perf/smoke-*/steps.tsv
cat /var/tmp/dittofs-perf/smoke-*/slack.txt
ss -ltn   # afterwards: no 2049, 18649/18650, 18333/28333, 19333/29333,
           # 18080/28080, 18888/28888, 18412; no /srv/perf/mnt/fuse-* mounts
```

Then one full run of a single competitor, with the size trimmed to keep it short:

```sh
CALIBRATION=no COMPARISONS="nfs juicefs juicefs-v41" ROTATE=0 BIG_LIST="30g:1 30g:4" \
  STOP_AFTER=14400 HARNESS=local bench/ditto/night.sh
```

Its results go to `/var/tmp/dittofs-perf/<date>-<time>/`, as every run by hand's do, so it never
takes the date's directory from the scheduled night. Pass when every step is `ok`, each named
comparison has a figure at each version, and a
`kill -9` mid-run followed by a rerun reclaims the competitor servers and mounts it owns
(a stale core NFS mount may still need one manual `umount`).

## The teardown's unmount

Every target's mount goes through `force_unmount` (`unmount.sh`): a forced unmount; for an NFS
mount it could not take, its client shut down through `/sys/fs/nfs/<major:minor>/shutdown` and a
second forced unmount; then a lazy one. `unmount_test.sh` runs in `lint-repo`. The end-to-end
check needs root and the kernel's NFS server, so it runs on bench, the benchmark host, by hand
or as a queued job:

```sh
bench/ditto/unmount_root_test.sh
ditto-run --ref <branch> --bench --script bench/ditto/unmount_root_test.sh   # the same, queued
```

Run by a user other than root, it first runs itself under `sudo -n` with `--can-sudo`, which
only checks that it is root, then again under `sudo -n` with no arguments for the test; when
sudo refuses the check, it exits 75 as not run, as it does when `/proc` is not its own PID
namespace's. A sudoers rule that lets a user run only this script names its path alone, which
allows both commands. A rule that pins the arguments has to allow `--can-sudo` and no arguments:
one that allows `--can-sudo` alone passes the check, and the run then fails with sudo's exit
status 1. Either rule gives that user root through what root runs there:

- the script, `unmount.sh`, which it sources, and every directory above them, which must all be
  owned by root and not writable by the user; a user's own clone or a queued job's checkout is
  the user's;
- every bare command the script runs, which root finds through sudo's `PATH`: safe under
  `env_reset` with a `secure_path`, not with a directory the user can write on that `PATH`.

The script's internal `--in-namespace` part runs only as the test's own run starts it: in new
network and mount namespaces, which neither PID 1 nor its parent is in, with root as that parent.
It refuses when it cannot read those. That keeps a stray call off the caller's `/run` and
network. It is no boundary against a user who can change the files above, nor against a caller
already in private network and mount namespaces whose parent is or becomes a root process outside
them, as when its own parent exits and a root reaper adopts it, if sudo runs the command in its own
process instead of as its child: the part then runs in those namespaces.

It exports a scratch directory under `/var/tmp` from knfsd on 127.0.0.1, mounts it with the
knfsd target's options, stops the server while the client holds dirty pages, and passes when
`force_unmount` takes the mount and nothing is left waiting on it. The server, its rpcbind and
both mounts run in a network and mount namespace of the test's own, which mounts its own nfsd
file system and its own sysfs (`/sys/fs/nfs` shows only the namespace's NFS clients), so the
host's port 2049, NFS server, rpcbind and mount table stay as they are. It fails if the host's
NFS state differs afterwards, or its cleanup leaves anything behind.

## The figures

A point's value on a target is the median of its repeats. Its ratio is DittoFS's performance over
its baseline's: a throughput as it is, a time or a latency inverted, so 100% means as fast as the
baseline. Each area scores the geometric mean of its points' ratios, and each comparison's figure
is the geometric mean of its four area scores (three when an explicit `BIG_LIST` leaves out a
competitor's large writes outside a smoke run, as above), so each area weighs the same whatever
its number of points.
The areas are sequential, random, small files and mailbox over SMB; sequential, random, small
files and large sequential writes over NFS.

A comparison counts only when it is complete: every step feeding it finished, and each of its
points has a value above zero on both its targets in every repeat. A night with an incomplete
comparison posts the complete figure and names the missing one; a night with no complete figure
at all says so. Either way the night fails, except that a competitor area the guard emptied, or,
outside a smoke run, one an explicit `BIG_LIST` left out, is a note. What it stores for later
nights is what it measured: a night with no complete figure stores no figure, while one with a
single complete figure stores that figure too; either way it stores every point and area it did
measure, and the later nights' medians use them: the 7-day comparisons run per entity, and a
night that lacks an entity is skipped for it. The aggregate is the geometric mean of the two
figures, so it exists only when both do. The mailbox scenarios score as follows:

| Scenario | Value |
|---|---|
| logon, folder re-sort, logoff compaction (fixed work) | wall time until the last user is done |
| mail flow, full sync (fixed time) | 99th percentile latency of all their I/O |
| search re-index (fixed time) | throughput of its mailbox reads |

The summary gives each area's score next to a few of its points, DittoFS vs the baseline, each
the median of its repeats, in MiB/s: sequential read and write with 1 MiB blocks and 8 threads;
random read and write with 4 KiB blocks and 1 and 8 threads; the small files' create and read at
each size, their files per second times the file size; SMB's mailbox's search re-index with 16
users, its mail flow and full sync with 16 users in ms as their 99th percentile latency; NFS's
large writes at 30 GiB and 90 GiB. The DittoFS write figures read with one caveat: the
journal zero-fills its new segments, so what the writes grow is a journal filling from empty.

## Calibration and flags

`CALIBRATION=yes` in the cron file runs every point three times and posts nothing; under `dt`,
the same goes in the `perf-night` suite's `env`. With both comparisons and bigwrite's hundreds of
GB per target, three repeats take most of the night's 11-hour window, so a calibration week under
`dt` also raises the suite's limit and stop beyond the normal night's (`timeout: { test: 12h }` and
a `STOP_AFTER` to match, five minutes before it) — and if the host cannot fit the three repeats in,
the week calibrates with `BIG_LIST` trimmed (exactly `30g:1 30g:4` when competitors run, so they
do not pick up unscored points), which leaves the trimmed points unflagged until a later calibration
week measures them. A calibration night cut short is
counted by its complete repeats' rule: a comparison with a missing repeat contributes no area,
figure or aggregate band for that night, though the points it did complete in every repeat still
contribute theirs, so weeks that keep losing their last repeat trim `BIG_LIST` down rather than
fish for partial bands. That is the first week. When it is set to
`no`, the night runs every point once, and `score.py` first sets the noise bands from the
calibration nights' repeats (`band.json`): one per point, one per area, one per figure and one for
the aggregate, each repeat's figures computed as a night's are. A point, an area, a figure or the
aggregate is flagged when it falls below its own 7-day median by more than its band. A point
compares with the nights that measured it; an area with nights whose points in that area are
the same, a comparison's figure likewise over all its points, and the aggregate only when both
comparisons match — a night with fewer points or more would move their medians without anything
slower. After a change to the scoring, delete `band.json`, and the next night sets it again.

Slack gets every night through the scenarios' Slack library (`test/scenarios/lib/slack.sh`): the
same bot, the same channel. The bot's token and channel are `slack-token` and `slack-channel` in
`/etc/dittofs-perf` (`SLACK_DIR`), root's, the directory 0700 and the files 0600.

- Each night posts its summary, one message, as a reply in the day's thread: the aggregate of
  the two figures, both figures with their sub-scores and points, the worst point of each, the
  flags and failures and the develop commits since the last night. The thread's parent,
  "Nightly performance, <date>" (the date in Europe/Berlin when the night posts), comes with the
  day's first reply; `slack-day` beside the nights keeps it. Every night stays in the thread:
  only the parent shows in the channel.
- A night with a new flag or failure (one the 7 nights before did not have), or with any while no
  alert is open, opens an alert: `alert-open` beside the nights. When it opens the alert with
  flags or failures already seen, its summary is marked with a warning.
- The first night with no flag and no failure after it is headed "nothing flagged or failing any
  more", and closes the alert.
- A night that exits 3 at the known failure (#7230) posts the same summary under a warning line
  naming the SMB refusal. With a flag it alerts as above; with none it leaves the alert as it
  stands, so the refusal repeating every night is no news.

Smoke runs and calibration nights never post.

## Changing what a night measures

The band and the 7-day medians compare a night with the nights before it, so they only hold while
the steps measure the same thing. After changing what a step runs (a size, a list, a scenario), take
the earlier nights out of the comparison before the next night runs: rename their directories out of
the `<date>` form with a suffix (they are still removed after 30 days), and drop their rows from
`trend.csv`. Two more effects of a change like the one that added the NFS comparison: the flags it
renames (`random` became `smb:random`) rebroadcast as new for the nights the old ones stay in the
7-day window — about a week — and an old `score` flag can hold the first aggregate flag back.
The failures do the same: the incomplete-area lines are new text the first week too. If that leaves fewer than a week of
calibration nights, keep `CALIBRATION=yes` until there are seven. For example, for a night `D`:

```sh
cd /var/tmp/dittofs-perf
mv D D-old
grep -v '^D,' trend.csv >trend.csv.new && mv trend.csv.new trend.csv
```

## The NFS end-to-end night

`nfs_night.sh` is the `nfs-night` suite, which the host's nightly `dt` run starts after
`perf-night` and `journal-bench-data`: RFC 20 §6.10's end-to-end benchmark over NFS, DittoFS's NFS
adapter against `knfsd`. It brings up the two targets of `night.sh`'s NFS comparison with
`night.sh`'s own `build` and `start`, one after the other, their order swapped from one date to
the next, then restarts the kernel's server to serve NFSv4.1 beside v3: its version list read back
(`+3`, `+4` and `+4.1` on, everything else off), its port checked loopback again and its grace
period waited out. Its export, with `night.sh`'s options, becomes the root of the v4 namespace
(`fsid=0`), so the v4.1 mount names `/` and no pseudo-root spans the host's directories on the way
to it. `night.sh` itself is unchanged. On each target, every step in its own box:

| Step | What | Points |
|---|---|---|
| `smallops` | `nfsops` (`nfsops/`), the scripted NFS client, never a kernel mount, whose attribute cache would answer most calls itself: GETATTR of the share's root and LOOKUP of one file in it for 20 s, 32 calls in flight on each connection, on one connection and on 8 | 4 |
| `latency` | `nfsops`'s 4 KiB WRITE probe, one at a time on its own connection, for 20 s while a second connection keeps 32 WRITEs in flight, half the request budget a client reaches: RFC 20 §6.3 caps a connection at 64 requests in flight, the most one client's connection can hold (a `decision:` in `nfs_night.sh`); once with every WRITE in order over a 64 MiB file, then 20 s more at random offsets of another: each time the probes' 99th percentile and the WRITEs a second answered to the second connection | 4 |
| `throughput` | fio, 1 MiB sequential read and write, direct, 4 threads for 20 s over files of 1 GiB laid out once, on an NFSv3 and an NFSv4.1 mount with `nconnect` 1 and 4, one mount at a time, since the client shares one set of connections among a server's mounts | 8 |
| `untar` | a tar of 10,000 files of 512 B to 8 KiB, 100 to a directory, made once beside the runs, extracted onto the NFSv4.1 mount with one connection and timed until a sync of the mount returns | 1 |

`nfsops` calls as AUTH_SYS root from a reserved port, which both exports admit, and fails on any
reply other than `NFS3_OK`. `score.py` scores the run as one comparison, `nfs-night`, in four
areas (small operations, throughput, latency under load and untar), as it scores a comparison of
`night.sh`'s: a time or a latency inverted, each area the geometric mean of its points, the figure
the geometric mean of the areas, with no aggregate. Its points are named, so one missing on both
targets leaves its area incomplete instead of scored on fewer points. Its runs, `band.json` and
`trend.csv` sit in `/var/tmp/dittofs-perf/nfs/`, so neither night's 7-day medians move the
other's. The figures are tracked, never gated: a flag is a line in the summary and fails nothing,
while a step that fails, times out or is skipped, or a night without its figure, exits 1. It posts
nothing; `dt` keeps its exit status, `summary.json` and `slack.txt`.

A night takes 20 to 30 minutes: the build, then 9 to 12 minutes a target, most of it fio's timed
runs and the untar. The cell's limit is 45 minutes and `STOP_AFTER`, 40 minutes, counts from the
start, the wait for the scenarios' lock included (`LOCK_WAIT`, at most 10 minutes, then `lock`
`skipped` and exit 75), so its boxes end two minutes before it, leaving the cleanup and the score
to finish inside the limit. A run killed at the limit skips its cleanup, so each run starts by
taking down what one left: its mounts, its servers and `knfsd`'s export.

`CALIBRATION=yes` runs each target three times, the order swapped on every repeat, about 1 h 20 min,
past the cell's limit. The cell's `calibration` option, `nfs-night/calibration`, runs it under `dt`
with `STOP_AFTER=6000` and a 110-minute limit, and is `manual` outside the calibration week, so no
tier runs it unasked. A calibration night has to be the date's only NFS night: a second run the same
day goes beside the first and is not read into the history the noise band is built from. So for the
calibration week, before the cell's nights flag anything, swap the two tiers in `test/suites.yaml`,
the option's to `nightly` and the cell's own to `manual` (and `TestDedicatedHost`'s list with them),
and swap them back after the seventh night: the host's nightly run then runs the calibration in the
cell's place, one cell at a time with the others, so it never meets a night on the lock. `SMOKE=yes
bench/ditto/nfs_night.sh` runs every step once, short, in a few minutes. The host needs what
`night.sh`'s NFS comparison needs, and a kernel whose `nfsd` serves 4.1.

## Results

`/var/tmp/dittofs-perf/<date>/` for the scheduled night, the one `dt` starts; a run by hand
goes to `<date>-<time>/` and a smoke run to `smoke-<date>-<time>/`. Only `<date>/` directories are
nights to the history `score.py` compares with and to the published performance pages. Each is
kept 30 days:

- `steps.tsv` and `night.log`: each step's status and time, and the night's log;
- `r<repeat>/<target>/`: fio's JSON per point, its per-second bandwidth and IOPS logs, the
  server's log and the mount;
- `points.csv`: one row per point, target and repeat (also appended to `../trend.csv`);
- `summary.json`: CTRF, with the steps as tests and the scores in `extra` — `score` is the
  aggregate of the two figures, `figures` holds each comparison's score, areas and points;
- `slack.txt`: the summary as posted, or as it would be;
- `host-before.txt`, `host-after.txt`, `nvme-*.json`: the host and its drives.

## Setting up a host

The harness's server bring-up — the config it writes, the admin password flow, the
`dfsctl` calls that create the stores, the user and the share — moved onto the v2 server's
init flow (`scripts/lib/dfs-install.sh`'s pair writer and init recorder, the bootstrap's
`adapters.listen` on loopback), which the whole night now rides. The shares the run measures
are no-root-squash vulnerabilities by design and only as wide as the loopback those adapters
listen on — the measured adapters, whose ports `loopback_only` refuses on any wider bind,
with the API the deliberate exception: it binds every address on purpose, since a loopback
listener would serve plain HTTP and the run signs in over TLS, and it lives only while a
target runs. Everything past the mounts — the steps, the scoring, the posting — is the harness's
own plumbing and runs against whatever the adapters serve.

As root, on Linux:

```sh
git clone https://github.com/cubbit/dittofs /srv/perf/dittofs
/srv/perf/dittofs/bench/ditto/setup.sh            # packages, user, directories
SMOKE=yes /srv/perf/dittofs/bench/ditto/night.sh  # a few minutes, one point of each kind
/srv/perf/dittofs/bench/ditto/setup.sh cron       # the cron file, in calibration mode
```

The smoke's knfsd steps answer one host-specific question only they can: whether this
kernel's `rpc.nfsd --host 127.0.0.1` really binds the listener to loopback. On a kernel
where it does not, `loopback_only` refuses the knfsd target every night — the safe
direction, but a dead comparison, and `ss -ltn | grep 2049` after a smoke run says which
world the host is in.

Serving NFSv3, the kernel's side of the comparison carries two wide listeners the night
cannot bind: the kernel starts `lockd` whenever v2 or v3 is served, and `rpc.mountd` — which
the MOUNT protocol needs and the night itself starts — opens its service sockets on every
interface, no bind option in its nfs-utils. The export's own ceiling is unchanged — it
answers loopback alone, from reserved ports, one scratch directory of the night's data —
and it gates every file operation, but the unauthenticated MOUNT rows are not behind it:
`EXPORT` and `DUMP` answer the export's path and its client spec to a foreign host, and
rpcbind's `DUMP` the port numbers; nothing more than that is reachable. Both servers are
asserted by what can be checked: the kernel's version list read back (`+3` on, everything
else off), `nolock` keeping the client's lock manager and statd off, and the mountd by its
pid with its MOUNT v3 registration in the host's rpcbind. The wide socket sets and the
registrations land in the knfsd target's own `knfsd-v3-listeners.txt` every night, the
recorded residual of comparing against a v3-serving kernel.

One wide listener the packages themselves leave behind: `nfs-common` enables
`rpcbind.socket`, which answers on every interface, port 111 both transports. The night
needs it now — knfsd's mountd registers its MOUNT service with it, and the knfsd mount asks
it for both ports; the node registers nothing, and its mount names both ports — and `setup.sh`
leaves it enabled, so the knfsd target refuses up front when a host had turned it off (`systemctl enable --now rpcbind.service rpcbind.socket`).
The night's own listeners are asserted; the host's is audible to the same check, so a first
night's summary (its `host-before.txt` carries the full listening table) shows the host
what stays standing on its behalf.

Two notes beside them: earlier revisions of this harness wrote the knfsd ownership
marker empty, so a busy 2049 left by a run killed under them reads as foreign and the new
code refuses it instead of reclaiming — freeing it takes stopping that leftover server
(`rpc.nfsd 0`, its `rpc.mountd` killed) or a reboot, not deleting the empty marker; and the
claim covers one boot, not the night alone in it — a system nfsd someone
re-enables between a claim and a crash still shares its boot id, which on a dedicated host
is the accepted residual rather than the rule.

The first week runs from `setup.sh cron`'s cron file, whose window is 11 hours: a 3-repeat calibration
week covers about 11 hours against dt's pinned 6-hour cell, which kills it without cleanup or
a post — the suite's limit fits the night of one repeat, not the week. A calibration week under
`dt` needs its limit raised past that, or it does not run there.

On the dedicated host, `dt` runs the night as the `perf-night` suite
(`dt run --tier nightly --place dedicated`, the long scenarios after it), from the host's own
cron rather than `setup.sh cron`'s. There the checkout is `dt`'s, at develop's latest commit, so
`night.sh` runs it as it is, with no fetch and no hand-over, and also leaves `summary.json` and
`slack.txt` in the cell's results. A step that fails or times out, a night that can't be
scored, or one whose summary carries any failure at all or is missing the figure of a core
comparison it ran, makes `night.sh` exit 1, which fails the cell; a competitor area the guard
emptied, or, outside a smoke run, one an explicit `BIG_LIST` left out, is a note, and a flag
doesn't fail. A night whose only failure is DittoFS's SMB start refused at the mount's ENOTSUP,
while RFC 22's negotiation is not landed, with both baselines measured in every area
and each point above zero in every repeat, exits 3, the state a `known.yaml` entry matching
`exited 3` excuses; any other status that would match (3, or 30 to 39) leaves as 1.
A run that never takes the lock exits 75.

Until RFC 22's negotiation and data path land, the cell runs `nfs` alone, not SMB: the SMB
comparison would measure Samba alone beside the known refusal, which
is host time for no DittoFS figure. Its nights say "the SMB comparison off" in the title, and
`known.yaml` stays empty, since no such night exits 3. The cell keeps the 6 h limit sized
for this comparison. `nfs-v41` and the competitor rotation (with `ROTATE: "1"`) are added
only in a later change, after their smoke runs and a measured night show what they take
beside the host's other cells; `nfs-v41` also needs a `CALIBRATION=yes` week before it can
flag. Once DittoFS's SMB start mounts, add `smb` too; the limit and
`STOP_AFTER` are already sized for it.

`setup.sh remove` takes it all away again, apart from the packages, unless a run holds the lock.
`setup.sh split-drive DEV --yes`
takes one drive out of the host's RAID1 mirror for the runs' data. It is a separate step, since it
leaves the OS without redundancy. The data needs a disk behind it: badger's metadata store and
the journal both live under `PERF_DATA`, and a `PERF_DATA` on tmpfs or ramfs is refused up
front — it ran out of room under bigwrite's hundreds of GB long before the disk guard could
refuse a point, and badger died with SIGBUS in its mmap (measured: 6.6 GB into a 16 GB tmpfs).
