# DittoFS benchmark suite

This directory holds the **cross-system benchmark harness assets** — currently
the `fio` job files under [`workloads/`](workloads/). The harness that drives
them, `dfsbench` (`cmd/bench`), is being built incrementally; see
**issue #1602** and `.planning/2026-07-08-bench-harness-consolidation.md` for the
plan and the per-PR sequence. [`verify/`](verify/) holds a job that reads its data
back and checks it: `dt run fio-verify` runs it with the workloads, `dfsbench`
doesn't.

The goal is ONE fio-based comparison harness that measures DittoFS against real
competitors (juicefs, s3ql, rclone-mount, s3fs) over NFSv3 / NFSv4.1 / SMB3 on a
single disposable Scaleway VM, with uniform fio metrics and a real server↔S3
bandwidth number for every system.

While benchmarking, a local monitoring stack with CPU/iowait/swap/disk
dashboards is available **on the machine you benchmark from** — not inside the
disposable comparison VM: see the Local monitoring stack section in
[`docs/internals/contributing.md`](../docs/internals/contributing.md#local-monitoring-stack)
and start it with `scripts/monitoring.sh start`.

## Using `dfsbench` (local mode)

The harness runs `fio` against a mounted filesystem and prints a comparison
table; each cell's metrics are written as a JSON file under `--results` so
`--resume` re-runs skip completed cells.

`fio` must be installed and on `PATH`. The dev shell provides it — `nix develop`
(fio is in `commonBuildInputs`) — otherwise install it yourself (`brew install
fio`, `apt-get install fio`, …).

```sh
go build -o dfsbench ./cmd/bench

./dfsbench list                                   # workloads + size classes
./dfsbench run --smoke                            # self-contained tiny run (CI, no secrets)
./dfsbench run --local --target /mnt/dittofs      # fio a filesystem you mounted
./dfsbench run --local --target /mnt/juicefs \
    --workloads rand-read-4k --sizes large        # one cell
./dfsbench run --local --target /mnt/x --resume   # skip cells already recorded
./dfsbench report --results ./bench-results       # re-render the table from saved JSON
```

Size classes: `small` = 64 KiB, `medium` = 1 MiB, `large` = 1 GiB. Sequential
workloads use a 1 MiB block, so they need `medium` or larger (fio requires file
size ≥ block size). Cloud provisioning, competitor backends, protocol
re-export, and S3-byte/ctxsw metering land in follow-up PRs (see #1602).

CI runs `dfsbench run --smoke` on every pull request but a docs-only one, after
every merge and nightly, non-blocking on pull requests: the `bench-smoke` suite
of `test/suites.yaml`, which also parses the mailbox job files
(`test/harness/bin/dt run bench-smoke`). The smoke run benchmarks a temp dir on
the runner, not a DittoFS server, so its numbers are not performance data.

## Component microbenchmarks live with their code

Per-package `Benchmark*` functions (engine, journal, metadata store) run via
`go test -bench` in their home package — not here:

```sh
go test -bench=. -benchmem -run=^$ ./pkg/engine/    # the engine's calls
go test -bench=. -benchmem -run=^$ ./pkg/metadata/ # the metadata store
```

## Layout

```
bench/
  README.md          # this file
  workloads/         # fio job files, consumed by the dfsbench harness (#1602)
    mailbox/         # fio mailbox simulator, run through its own run.sh (#3001)
  ditto/             # the nightly comparisons on a dedicated host (night.sh), against knfsd over
                     # NFS and Samba over SMB; NFS-Ganesha and the S3-backed FUSE mounts can
                     # rotate in when enabled
cmd/bench/           # the dfsbench binary (under construction — #1602)
```
