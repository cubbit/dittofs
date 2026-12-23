# fsfuzz — differential file-system fuzzing against a reference server

The tool [DESIGN.md](DESIGN.md) describes. It runs random 12-step plans of file system calls
as several users, on a reference server's share and on DittoFS's, and compares every errno
and every output. Each round starts from a tree of directories and files with content,
listed in the plan's `# tree` lines, and its steps draw their paths from a fixed pool that
also holds names nothing created yet.

The protocol is separate from the tool. `--proto smb` runs domain users over cifs against a
Samba reference; `--dut ref` compares that reference against a second reference server, which
is the fixture's and comparer's control. The DittoFS SMB cell is reported not run until the
node serves SMB. `--proto nfs` exports a local filesystem through knfsd and mounts it beside
the reference (or DittoFS); NFSv3 and NFSv4.0/4.1/4.2 are supported by the fixture. Generator
6 draws the NFS version per epoch, generator 9 adds 4.2 and its v4.2-only operations,
generator 10 widens the NFS value domains and adds operations, and the nightly suite runs both the NFS reference
control and the DittoFS cell on `--gen 6`, whose v4 epochs draw NFS 4.0/4.1 on a v3 base.

Linux only, as root. SMB needs `docker` (or `podman`), `mount.cifs` and `keyutils`, with
`kinit` for `--auth krb5`. NFS needs the kernel NFS server (`nfs-kernel-server`/`exportfs`),
`nfs-common` and `rpcbind`. The NFS fixture starts `rpc.statd` when the host has none and
leaves it running, as a host service; it stops only the nfsd and mountd it started.
It must see the host PID namespace: the nfsd kernel threads it records live in `/proc`.
The NFS mounts use `nosymfollow`, which needs kernel 5.10 and libmount 2.38 or later; the SMB
mount does not, so a symlink target is always relative and has no `..` (DESIGN §6.10). A second
`fixture up` on a live fixture removes that fixture's `env.json`; run `fixture down` first.
`fixture down` needs the same `--proto` as the `up`: each protocol has its own state directory.
On NFS, a second `fixture up` on this boot reclaims a server with a this-boot claim whose recorded nfsd threads are still alive, and stops it; run `fixture down` first if a run is still using it.
An NFS `env.json` written before generator 2 lacks the `--dut dfs` server fields a remount
needs; bring the fixture up again after upgrading.

```sh
go build -o /var/tmp/fsfuzz-bin ./test/fsfuzz/cmd/fsfuzz   # as yourself, not root

/var/tmp/fsfuzz-bin fixture up --proto smb --dut ref   # DC + Samba member + two cifs mounts
/var/tmp/fsfuzz-bin plan --proto smb --round 42        # print test 42 without running it
/var/tmp/fsfuzz-bin run --proto smb --from 1 --count 200           # run tests 1..200
/var/tmp/fsfuzz-bin run --proto smb|nfs --plan fsfuzz-reports/round-42/minimized.plan
/var/tmp/fsfuzz-bin fixture down --proto smb               # --proto nfs for an NFS fixture
```

Nightly, `dt` runs `fs-fuzz/samba` on a random block of rounds, `fs-fuzz/knfsd` as the NFS
reference control, and `fs-fuzz/nfs` with DittoFS as the NFS DUT; both NFS cells pass
`--gen 6`, whose v4 epochs draw NFS 4.0/4.1 on a v3 base; a gen-10 run also exercises v4.2
and the widened domains, and its default NFS rounds need a 4.2-capable host (`--gen 8`
avoids it). The random cells' log names
the range and commit; dt's log records the commit for every cell, and a failure report names
it too. A failure names its round and the report directory. Replaying needs the fixture up
first (`fixture up --proto smb --dut ref`), then at that commit
`fsfuzz run --proto smb --dut ref --gen <report's gen> --from <round> --count 1`, or from the
report's `minimized.plan` when the report has one (`original.plan` is always there). An
interrupted NFS `run` stops the fixture, so bring it up again before replaying. For the NFS
cells, `rounds.txt` carries their own range, commit and replay line. Replay the reference
control with `fixture up --proto nfs --vers 3 --dut ref`, then
`fsfuzz run --proto nfs --dut ref --gen <report's gen> --from <round> --count 1` (or
`--plan <report>/original.plan`), then `fixture down --proto nfs`. For the DittoFS cell the
faithful route is `dt`: check out the logged commit, replace the cell's `n=200` with `n=1`
and its random `from=` assignment with the failing round from its report in the `fs-fuzz/nfs`
command, then run `dt run fs-fuzz/nfs/3`; the local edit makes that report's commit
`-dirty`. `dt` provides the fixture's DittoFS share (`squash: none`, users 20001-20003 and
gids 21000, 21002, 21003), namespaced client and reference knfsd. By hand, run the following inside a client network namespace (dt's namespace and mount are
removed with its fixture): start `rpcbind` and `rpc.statd` there, run `mount -t nfsd nfsd
/proc/fs/nfsd`, and bring up the share. Run `fixture up --proto nfs --vers 3 --dut dfs
--dut-server S --dut-port P --dut-export /export`, taking S and P from dt's `[dt] fixture:
NFS serves /export at S:P` line or the share's `dfs`; then `fsfuzz run --proto nfs --dut dfs
--known test/fsfuzz/known-nfs.yaml --gen <report's gen> --from <round> --count 1` or `--plan
<report>/original.plan`; then `fixture down --proto nfs`, all inside that namespace. The NFS
blocks are sized for hosted runners; use a small `n` for a local run, since a full block can
exceed the cell timeout. A timeout returns before the command list's `fixture down`; when dt
runs as a user, fsfuzz's signal handler tears the fixture down, but when dt runs as root the
fixture can be left behind. The DittoFS base cell is skipped by the scheduled workflow until
the node serves SMB; run by hand, it reports not run instead. A cancelled or timed-out NFS
`fixture up` or `run` stops the fixture's kernel nfsd and removes its exports before exiting
on SIGINT/SIGTERM; a later NFS `fixture up` (with any state directory under the same parent)
reclaims a this-boot server a killed run left. An SMB timed-out run still stops before
`fixture down`, so on a host you keep, run
`/var/tmp/fsfuzz-bin fixture down --proto smb` by hand before the next one. A fixture started
before a change to `ref.sh` keeps its old reference image, so rounds silently skip the options
that change added: run `fixture down` and `fixture up` again, since `fixture up` rebuilds it.

`fixture up --proto smb --dut dfs` is the DittoFS SMB side. It writes `env.json` with the
reason dt reports the rounds not run, until the node serves SMB. For NFS, `fixture up --proto
nfs --vers 3 --dut dfs` takes `--dut-server`, `--dut-port` and `--dut-export` from the dt
fixture. The nightly `fs-fuzz/nfs` cell runs inside dt's namespaced client and mounts the nfsd
filesystem again there first (`mount -t nfsd nfsd /proc/fs/nfsd`), so the reference exports on
the client's own network stack rather than the host's.

Build both as yourself: the rest runs as root, and root running `go build` would leave root's
files in your Go caches. The workers run the fuzzer under the domain users' uids, so it goes
where they can run it. `dt`'s `fs-fuzz` suite has `dt` build both into `{bin}` and copies the
fuzzer out to the same place.

`fixture up` takes `--auth ntlm|krb5` and `--profile sd|posix`; `run` reads them back from
the fixture's state (`/var/tmp/fsfuzz`, or `/var/tmp/fsfuzz-nfs` for `--proto nfs`,
unless `--state`; its parent must already exist, and be owned by root or by you). `run --junit FILE` also writes one
JUnit test case per round, which is how `dt` reports each round (DESIGN.md §12.3).

Generator 10, the default, adds the widened NFS domains (large offsets, sparse tree files,
non-UTF-8 and multi-byte names, a directory case variant and a 5000-entry wide directory) and
`access`, `pathconf`, `readdirplus`, `opendir`, `getdents` and `rdirplus` on top of generator
9, which adds NFSv4.2 (`vers=4.2` drawn per epoch) and draws the v4.2-only operations
(`fallocate`, xattrs, `ficlone_range`) only under it. Generator 8 adds the server-side `squash`
modes (`none`, `root`, `all`) and limits `squash=all` rounds to `open`/`sticky` roots;
generator 7 added the NFS client options (`retrans`, `actimeo`, `acreg`, `acdir`), generator
6 the NFS version (`vers=4.0` or `4.1` drawn per epoch, `3` stays the default and the
required `--vers 3` fixture base), and generator 5 `symlink`, `readlink` and `mknod` to the
NFS plans
(generator 4 did the same for SMB, gated on its mount options). Generator 2 and later also
draw the client's mount options from the round's seed — generator 3 adds an older SMB dialect
(`vers=2.1`, `3.0` or `3.02`; `3.1.1` stays the default), and generator 4 the
`mfsymlinks`/`sfu` encodings under which SMB plans draw `symlink`, `readlink` and `mknod` —
and prints them in the plan header (`mount-options=...`); both shares mount with the same set,
and the set changes once per `MountEpoch` rounds so a run does not remount every round. A
squashed NFS round (`squash=root|all`) on a DittoFS DUT needs the cell's `{squash}` helper
through `--dut-squash-cmd`; `--dut ref` switches both exports itself. Replay a squashed report
inside a `dt` cell that supplies `{squash}`, or inspect the plan without a live run; changing
`--gen` produces a different plan, not a replay of the same round. A fixture's saved
`env.json` keeps the cell's `{squash}` path, which stops working after the cell ends; pass the
flag again for a new cell. At the end of an uninterrupted run the coverage of every option value the run's generator can
draw is written to `fsfuzz-reports/mount-options.txt`, and its path is printed. The same file records the
median and p90 timings of same-set rounds, option-set changes and the remount hook.
A round's JUnit `time` is its original run only, not any stability replay or minimisation.

Test N is always the same plan for a generator version (`--gen`, default the newest). A
diverging round is replayed three times; a stable one is minimised, and its report —
original and minimised plan, both sides' trace, the replay command — goes to
`fsfuzz-reports/round-N/`. An issue for a divergence quotes the report's summary line and
pastes the minimised plan whole, or `original.plan` when minimisation did not run: the plan is
the reproducer (DESIGN.md §12.4). Exit status: 0 nothing new, 1 a new divergence, 75 rounds not run (a failed probe
included; `dt` grades 75 as not run), 2 the command could not start.

- `known-smb.yaml` — accepted SMB divergences, one per signature, each with its reason and an
  issue, or a `spec` citing the rule for a by-design difference (DESIGN.md §12.2).
- `known-nfs.yaml` — accepted NFS divergences, in the same format; the nightly `fs-fuzz/nfs`
  cell passes it explicitly to `run`.
- `corpus/` — minimised plans of fixed bugs, replayed with `run --plan`.

| Package | What |
|---|---|
| `sd/` | the fuzzer's own security descriptor codec and SDDL with symbolic trustees |
| `fuzz/` | plans, protocols, domains, generator, worker, runner, comparison, minimiser, reports |
| `fixture/smb/` | the SMB topology: AD-DC container, Samba member (`ref.sh`), cifs mounts |
| `cmd/fsfuzz/` | the command |
