# Contributing to DittoFS

DittoFS is in active development and welcomes contributions! This guide will help you get started with development.

## Table of Contents

- [Getting Started](#getting-started)
- [Development Workflow](#development-workflow)
- [Testing](#testing)
- [Benchmarking](#benchmarking)
- [Local monitoring stack](#local-monitoring-stack)
- [Common Development Tasks](#common-development-tasks)
- [Branches and releases](#branches-and-releases)
- [Areas Needing Attention](#areas-needing-attention)

## Getting Started

### Using Nix (Recommended)

The easiest way to get a complete development environment is using [Nix](https://nixos.org/):

```bash
# Clone repository
git clone https://github.com/cubbit/dittofs.git
cd dittofs

# Enter development shell (installs all dependencies automatically)
nix develop

# Or with direnv (auto-activates when entering directory)
direnv allow

# Set up pre-commit hooks (recommended)
make setup-hooks

# Build and run
go build -o dfs cmd/dfs/main.go
./dfs start
```

The flake has no dev shell for Intel Macs, which its pinned nixpkgs no longer supports: work there in dtc, the harness's Linux container ([testing.md](testing.md)).

The Nix flake provides:
- Go 1.26 with gopls, delve debugger
- golangci-lint for code quality
- NFS utilities for E2E testing (Linux)
- ACL libraries for POSIX compliance testing
- pjdfstest for POSIX compliance testing (Linux)
- pynfs for NFSv4 protocol conformance, as `pynfs-4.0` and `pynfs-4.1`

`nix flake check` builds both binaries.

The binaries also run straight from the flake, without a clone:

```bash
nix run github:cubbit/dittofs#dfs -- init
nix run github:cubbit/dittofs#dfs -- start
nix run github:cubbit/dittofs#dfsctl -- --help
```

### Manual Setup (Alternative)

If you prefer not to use Nix, install dependencies manually:

#### Prerequisites

- Go 1.26.12; format with its gofmt, since another release indents some code differently and the lint checks fail
- NFS client tools (for E2E testing)
  - Linux: `nfs-common` package
  - macOS: Built-in NFS client
- Git
- FoundationDB client library, to build with the `foundationdb` tag and to run
  `test/harness/bin/dt run lint-go`, on every OS

#### FoundationDB client

The FoundationDB metadata backend links `libfdb_c`, so it builds only with the
`foundationdb` tag; `go build ./...` and `go test ./...` leave it out and need
nothing. With the tag, `go build -tags=foundationdb ./...` fails with
`foundationdb/fdb_c.h: No such file or directory` until the client is
installed. `dt run lint-go` vets and lints with the tag, so it needs the
client on macOS too, where the Nix dev shell does not provide it: install
the macOS package from FoundationDB's releases.

On Debian or Ubuntu, install the same release CI uses, checked against the
digest CI pins (on ARM, use `aarch64` and the arm64 digest from
`.github/actions/fdb-client/action.yml`):

```bash
v=7.3.77
curl -fLO https://github.com/apple/foundationdb/releases/download/$v/foundationdb-clients_${v}-1_amd64.deb
echo "b6c263723009bddbc30b6ae8cf9854340bd35cef14152abb0da8fb5af2b91254  foundationdb-clients_${v}-1_amd64.deb" | sha256sum -c -
sudo dpkg -i foundationdb-clients_${v}-1_amd64.deb
```

On other x86_64 distributions, `test/fdb/cluster.sh client` downloads the library and
headers under `~/.cache/dittofs-fdb/` without installing anything, and
`test/fdb/cluster.sh test -tags=foundationdb ./...` runs `go test` with them on the cgo paths.
That script also starts a local cluster for the backend's tests
(`test/fdb/cluster.sh up`, then `down`); without one they skip.

### Clone and Setup

```bash
# Clone repository
git clone https://github.com/cubbit/dittofs.git
cd dittofs

# Set up pre-commit hooks (recommended)
make setup-hooks

# Install dependencies
go mod download

# Build
go build -o dfs cmd/dfs/main.go

# Initialise an installation (see docs/guide/configuration.md for the file it
# reads), then run it with debug logging
./dfs init
DITTOFS_LOGGING_LEVEL=debug ./dfs start
```

## Development Workflow

### Building

```bash
# Build the main binary
go build -o dfs cmd/dfs/main.go

# Install dependencies
go mod download
```

### Running

```bash
# Initialise the installation once: metadata store, journals, admin account.
# It reads the config file, which names the journals and both wrapping keys.
./dfs init

# Run the node with the defaults (info logging)
./dfs start

# Run with debug logging
DITTOFS_LOGGING_LEVEL=debug ./dfs start

# Sign in to the node's management API
./dfsctl login --server http://127.0.0.1:8080 --username admin
```

`dfs start` runs the management API and metrics, and serves NFS once its adapter is
enabled (`dfsctl adapter set nfs --enabled`). SMB is not ready for use yet. An
adapter's settings are records under `adapters.<protocol>`, managed through the API,
never config-file keys or `DITTOFS_ADAPTERS_*` variables; the config file holds only the
host's bootstrap (see [Configuration](../guide/configuration.md)).

### Pre-commit Hooks

DittoFS includes pre-commit hooks that automatically check formatting and run static analysis before each commit. Set them up once after cloning:

```bash
make setup-hooks
```

The hook checks `gofmt -s` on staged Go files, then runs `go vet ./...` and `golangci-lint run` (if installed) across the full repository. Use `git commit --no-verify` to skip when needed (e.g., WIP commits).

`test/harness/bin/dt hooks install --container` runs the same hooks in the dtc Linux container instead, so the machine needs no Go toolchain, and `dt hooks uninstall` goes back to `.githooks`. Both set `core.hooksPath` without keeping a custom value you had, and `make check-hooks` accepts only `.githooks`, so it fails in container mode.

On a branch stacked on another branch, set `DITTOFS_PREPUSH_BASE=origin/<branch>` for the pre-push hook and pass `dt run --base origin/<branch>`.

### Linting and Formatting

```bash
# Format code
make fmt          # or: gofmt -s -w .

# Static analysis
make vet          # or: go vet ./...

# Run linters (if golangci-lint is installed)
make lint         # or: golangci-lint run

# Check MS-FSCC / MS-FSA / MS-SMB2 citations in comments against the spec
# section maps vendored under test/spec-citations/
go run ./test/spec-citations
```

See `test/spec-citations/README.md` for what that check does and does not decide, and for how
the section maps are refreshed when a spec revision is bumped.

### Vulnerability checks

Run `make vulncheck` from the repository root to scan both Go modules with a
pinned version of [govulncheck](https://go.dev/doc/security/vuln/). Both scans
run even if one fails; the command returns nonzero for findings or scan errors.
Use `make vulncheck-main` or `make vulncheck-operator` to scan one module.

This is an opt-in check and does not change CI or Git hooks. It needs network
access to download the scanner and query the Go vulnerability database, and
can use several GiB of memory. Results depend on the active Go toolchain,
platform, build settings, and current database; tests are not included in the
scan. Check `go version` when a report identifies standard-library issues.
Both modules' `toolchain` line selects Go 1.26.12, so a report of
standard-library issues usually means an older toolchain is active.

## Testing

[docs/internals/testing.md](testing.md) is the guide: the harness, what each suite needs, how to run
and read a run, CI, and how to write a test. Before you write or change one, read its "Writing tests"
section and "Writing tests" in [CLAUDE.md](../../CLAUDE.md).

## Benchmarking

`tests.yml`'s data-path skip drops `bench-smoke` and `fio-verify` until the adapters serve the
data path. Go's `-bench`, `dfsbench`'s full runs and the `manual` tier's
`engine-bench`, `nfs-hotpath-bench`, `reconcile-bench` and `version-limit-probe-bench` are run
by hand (RFC 29 §4.3).
[`bench/README.md`](../../bench/README.md) covers how to run `dfsbench` and the components'
`go test -bench`.

To compare a change, run the same benchmark with `-count=10` (or the count the suite's plan sets)
before and after it on one machine and compare the two with `benchstat`; never against a number
from another host. Call `b.ReportAllocs()` on hot paths.

## Local monitoring stack

`scripts/monitoring.sh` is a one-command local monitoring stack for dev and bench
machines: [grafana/docker-otel-lgtm](https://github.com/grafana/docker-otel-lgtm)
plus `prom/node-exporter`, run as containers by Docker or podman. It collects
node-exporter metrics, a dev node's own Prometheus series, and its traces. A
headless OTel collector runs in the host's network namespace, scrapes the
node's loopback metrics listener (`127.0.0.1:9090` by default) and forwards the
series to the same Prometheus; the image's Tempo receives spans exported by a
node started with `DITTOFS_OTLP_ENDPOINT=http://127.0.0.1:4318`.
See [debugging.md](debugging.md#viewing-metrics-and-traces) for what to look at.
The hand-started recipe there also publishes Grafana's port 3000 and OTLP 4318,
so do not run it beside this stack.

Prerequisites: Linux and a rootful container runtime, Docker or podman 4+ (see
below); the script also needs `openssl`, `curl`, `flock`, `ip`, `sha256sum`
and `runuser` (util-linux) — under `sudo` it also resolves your own
`XDG_STATE_HOME` — and bash 4.4+ for the array handling. On netavark and on
Docker before 28.3.3 it also needs `iptables` and either root or passwordless
`sudo -n`, for the loopback guard below.

```bash
scripts/monitoring.sh start          # start; pulls images on first run (may take a few minutes)
scripts/monitoring.sh stop           # stop, keeping metric history
scripts/monitoring.sh stop --purge   # also wipe the data volume and the generated password
scripts/monitoring.sh status         # show containers, Grafana URL, OTLP endpoint and metrics target
```

Both images are pinned by digest, so there is nothing to refresh: a newer image
is a change to the script.

Dashboard JSON hot-reloads within ~10 s while the stack runs, including a new
file in the dashboards directory. A change to the Prometheus or collector
template, the provisioning file, the ports, the data directory, the checkout
the stack was started from or the script's `run` flags needs a `stop` and
`start` (a running `start` warns about the older config).

Ports can be overridden with `MONITORING_GRAFANA_PORT` (default `3000`),
`MONITORING_NODE_EXPORTER_PORT` (default `9100`),
`MONITORING_OTLP_HTTP_PORT` (default `4318`) and
`MONITORING_OTLP_GRPC_PORT` (default `4317`). The three published ports all
bind `127.0.0.1`, so they must differ; `start` refuses a collision up front.
`MONITORING_NODE_METRICS_PORT` (default `9090`) is the node's loopback
metrics listener the host-side collector scrapes. It is not published, but it
binds `127.0.0.1` like the three published ports, so it must differ from
them; `start` refuses a collision. The node exporter binds the bridge
gateway, so its port may equal any of theirs. If the host already runs a node
exporter of its own on `9100`, ours cannot bind and `start` fails saying so:
give ours another port.

**Several nodes on one stack.** `MONITORING_NODE_METRICS_TARGETS` takes a
comma-separated list of `name=host:port` entries (e.g.
`host1=10.0.0.1:9090,host2=10.0.0.2:9090`) and renders one scrape target per
entry into the collector's config, each labelled `instance: name`. The name is
what every DittoFS dashboard's `Instance` selector lists, and it defaults to
the host part when you write a bare `host:port`.
`MONITORING_NODE_EXPORTER_TARGETS` does the same for node-exporter targets,
which the `Host` selector lists. Empty, each is the one local target
named after this host, so the default stack lists exactly one instance. Name
each target after that node's host name: a node stamps its spans with
`service.instance.id` = its host name, and `Journal Traces` filters on that
value, so a name that is not the host name leaves traces out of the selector.

**The runtime is detected**, in this order; `MONITORING_RUNTIME=docker|podman`
overrides it:

1. a real Docker daemon that answers (the `podman-docker` shim is recognised
   and skipped);
2. podman, when the script runs as root: `sudo scripts/monitoring.sh start`
   needs no other setup, root's podman being rootful by definition;
3. podman through its rootful API socket, when your user can write to
   `/run/podman/podman.sock` — the script then points podman at the socket
   itself, nothing to export:

   ```bash
   sudo systemctl enable --now podman.socket
   sudo systemctl edit podman.socket        # [Socket] SocketGroup=<group>
   sudo systemctl restart podman.socket     # then log in again if the group is new to you
   scripts/monitoring.sh start
   ```

Under `sudo` the state directory is still the invoking user's (`SUDO_USER`), in
their home and written as them, so a later run without `sudo` reads the same
password file; a plain root login keeps it in root's home.

Being in the socket's group is exactly as privileged as being in the `docker`
group — root-equivalent on the host — so prefer a dedicated group over a shared
one. Neither is more than `sudo` gives: the three ways in reach the same
rootful runtime. The loopback guard is host firewall state rather than container
state, so a non-root run on a runtime that needs it also needs passwordless
`sudo -n` for `iptables`, or `MONITORING_LOOPBACK_GUARD=off` (see below).
Passwordless `iptables` is root-equivalent, like docker-group membership; grant
it only where that is acceptable. The guard record lives in the invoking user's
state directory, so run `start` and `stop` as the same user (or with `sudo`) for
a later stop to find and remove the guard.

Only a rootful runtime on this very host shows node-exporter the host, so the
script refuses, by name, everything else: rootless Docker and rootless podman
(a user namespace), Docker Desktop and a podman machine or `ssh://` connection
(a VM or another host), a Docker daemon with `userns-remap` (it denies a
container the host's network and PID namespaces), and a podman on a
non-netavark network backend. The Docker path was never SELinux-adapted — the
`label=disable` handling below is podman-only. Podman's volume lives under
`/var/lib/containers` — same advice about the disk under test, and
`MONITORING_DATA_DIR` applies equally.

**The stack guards its published loopback ports.** netavark (podman) publishes
`127.0.0.1:3000`, `4318` and `4317` with a plain DNAT rule and no
loopback-guard, so the published ports are reachable from off-loopback by
anything that can route to the host's `127.0.0.1` — other containers on the host
can reach the Grafana login page this way (verified on netavark 1.4; a physical
LAN peer additionally needs FORWARD to pass, which a podman-only host usually
allows). Docker before 28.3.3 does not reliably filter it (28.0.0–28.3.2 can
re-expose the ports after a firewalld reload); 28.3.3+ filters it. The version
check trusts that filter: a daemon started with
`DOCKER_INSECURE_NO_IPTABLES_RAW=1` has none, so set
`MONITORING_LOOPBACK_GUARD=on` there to install the script's guard anyway. The Grafana
login still requires the password, but the OTLP receivers take none at all:
anything that reaches them can push traces, metrics or logs. The script drops
`NET_RAW`/`NET_ADMIN` from the lgtm container so `route_localnet` on `dfsmon0`
cannot be turned into a bridge to the host's loopback services.

On a runtime that needs it, `start` installs a DROP rule in the `raw` table, in
its own chain (`DITTOFS-MONITORING-PODMAN` or `-DOCKER`), for the configured
Grafana and OTLP ports, and `stop` removes it. That needs root or passwordless
`sudo -n` for `iptables`; a non-root run through the docker group or the podman
socket must run with `sudo`, arrange `sudo -n iptables`, or set
`MONITORING_LOOPBACK_GUARD=off`. When the guard is needed and the capability
probe fails, a fresh `start` fails before creating anything; if installation
fails later, it tears down what it created. An already-running `start` repairs
the guard or exits non-zero with the stack still up. `status` reports whether
the guard is installed; re-run `start` to repair it after a firewall reload or
an iptables flush. The guard closes the `127.0.0.1` DNAT path only: a peer that
routes to the `dfsmon0` subnet can still reach the containers directly, so
firewall `dfsmon0` separately if that matters (`wait_for_node_target` prints the
`ufw allow in on dfsmon0` hint when a blocked scrape is the cause). The script
never deletes a rule it does not own.

With `MONITORING_LOOPBACK_GUARD=off`, add the rule yourself for every published
port, using the port values you configured:

```bash
sudo iptables -t raw -I PREROUTING -d 127.0.0.1/32 ! -i lo -p tcp -m multiport --dports 3000,4318,4317 -j DROP
```

The stack's SELinux handling (`label=disable` on all three containers, so the
host mounts are readable without relabeling) removes SELinux confinement from
the network-facing lgtm container and the host-network node exporter and
metrics sidecar too — a deliberate trade, the alternative (`:z`/`:Z`)
relabels the host.

Inside the `dfsmon0` bridge network, the stack's own endpoints — Prometheus,
Loki, Tempo, Pyroscope and OTLP — answer **unauthenticated** to any local
process that can reach the bridge subnet, not just to the password-protected
Grafana on 3000. On a single-user dev or bench box that is the same trust
boundary as the `docker` group anyway; on a shared host it is one more reason
to firewall `dfsmon0`.

The `nic` variable excludes the loopback interface, so a benchmark that talks
to a DittoFS mount on `localhost` on the same host shows flat network panels —
that traffic never crosses a counted NIC. Two runtimes cannot each
run a stack on the same host: both call their bridge `dfsmon0`, and the script
refuses the second one. A podman stack keeps its password and rendered config
under the `podman/` subdirectory of the state directory, so a Docker stack's
`stop --purge` leaves it alone. Only rootful Docker and rootful podman are
supported (on Docker 28.3.3+ Docker's own loopback guard applies and the
script adds none).

Set `MONITORING_DATA_DIR` to put the stack's metric history on a disk you
choose (bind-mounted) instead of the default named volume: by default it lives
wherever the Docker daemon puts volumes, which on a bench box is often the disk
under test, and the stack's TSDB writes will show up in the disk and iowait
panels during benchmarks. The stack's processes write the directory's contents
as root, and `stop --purge` does not delete it: it says so, and keeps the
password file, which is still the way into the Grafana database in there.
`sudo rm -rf` the directory and purge again to start over. `stop` remembers the
directory of the stack it stops, so the variable only matters to `start`.

The image's components log into the container's log (`docker logs
dittofs-monitoring-lgtm`), size-capped by the script; a `start` that fails prints
the errors from it.

**One stack per host.** Container, network and volume names are global to the
runtime's storage, while the lock and the password file are per user: any
member of the `docker` group — or of the podman socket group — can stop or
purge the stack, whoever started it, and two users cannot each run their own
copy on the same host.

Grafana is at <http://127.0.0.1:3000> and reachable only from localhost. On a
remote bench machine, forward it over SSH:

```bash
ssh -L 3000:localhost:3000 <host>
```

The OTLP receivers are loopback-only too, but a node on the same host needs no
forward: point `DITTOFS_OTLP_ENDPOINT` at `http://127.0.0.1:4318` there
directly.

Log in as `admin`. On the first start the script generates a random password,
prints it **once**, and stores it at
`${XDG_STATE_HOME:-$HOME/.local/state}/dittofs/monitoring/grafana-admin-password`
(mode 600; under `podman/` in that directory for a podman stack) for later
starts.

> **Grafana cannot force a password change at first login.** Its change prompt is
> skippable and only appears for the literal password `admin`. The script instead
> enables Grafana's password policy for the change, warns on `start` while
> the generated password still works, and keeps Grafana bound to localhost.
> Change the generated password under **Profile → Change password** at first
> login. The check is a login with the generated password, and Grafana locks
> `admin` out after five failed logins in five minutes; so once it fails — the
> password was changed — `start` does not try again for ten minutes, however
> often it runs. To reset a forgotten password (`podman exec` for a podman
> stack):
>
> ```bash
> docker exec -i -e GF_PATHS_DATA=/data/grafana/data dittofs-monitoring-lgtm \
>   /otel-lgtm/grafana/bin/grafana cli --homepath /otel-lgtm/grafana \
>   admin reset-admin-password --password-from-stdin
> ```
>
> (The new password is read from stdin, so it never appears in `ps` or shell
> history. `GF_PATHS_DATA` is not optional: without it the CLI reports success
> on a database of its own and the running Grafana keeps the old password.)
> Note the password protects the **Grafana UI only**: the metrics
> endpoints inside the stack (Prometheus, Loki, Tempo, Pyroscope) accept any
> request that can reach the container network, which means any local user. The
> OTLP receivers are published on loopback without authentication too — a local
> process can push traces, metrics or logs — so keep them on `127.0.0.1`, never `0.0.0.0`.

Nine dashboards are provisioned from
`scripts/monitoring/grafana/dashboards/` into the "DittoFS" folder — no manual
import. Each title starts with its number and a dot, so the list sorts in
reading order: `05. Server Overview`, `10. Node State`, `20. Performance`,
`30. System Limits`, `40. Engine`, `50. Journal`, `60. Journal Traces`,
`70. Metadata Store`, `80. VFS, NFS and SMB`.

`05. Server Overview` is the landing page for "is anything wrong right now?":
requests, errors, connections and latency, the offload and removal backlog,
and the faults in the selected time range. Every tile links to the dashboard
that owns its detail, and the local monitoring stack opens on it as its home
dashboard.

`30. System Limits` is the one place a value is charted against its bound:
the host's RAM, filesystem, inodes and device utilisation; the journal's
capacity, index entries, descriptors, share usage and spare levels; the
store's file descriptors, transaction entries and bytes, LSM size against
the store filesystem, its free space against the floors below which it refuses
writes and the commits they refused, and the KV failures and conflict share
its health conditions are derived from; the engine's work queue entries
against each source's reservation; and the request-path memory pools. Every DittoFS dashboard has
an `Instance` selector over the scraped DittoFS nodes (`dittofs_build_info`),
multi-select with All, and a `Node` selector for a host that runs many nodes:
where the host's metrics agent labels each node with its run, cell and pid,
it lists them as run / cell / pid, and where nothing does, as here, All is
its one choice. A per-node series names the node's cell and pid after its
instance in the legend. `10. Node State` and `20. Performance` draw one host's node-exporter
series, picked by their `Host` selector.

`50. Journal` (`50-journal.json`) follows the journal's throughput, sync,
reclaim and errors, and charts files with held extents plus the offload
backlog (oldest unoffloaded age and unoffloaded bytes by share); `60. Journal
Traces` (`60-journal-traces.json`) shows the journal's virtual-root spans,
their duration heatmap and quantiles, and a trace waterfall filtered to the
journal. NFS and SMB mounts are deliberately left out of the node-exporter
panels, by the flags our node exporter is started with rather than by the
panels: a DittoFS mount under benchmark doesn't get FSSTAT'd on every scrape
and can't hang a scrape on a stuck mount.

`80. VFS, NFS and SMB` (`80-vfs-nfs.json`; the uid `dittofs-vfs-nfs` and
filename are kept so the existing dashboard is replaced in place) shows the
filesystem service and the NFS and SMB adapters from the node's own
`dittofs_*` series: requests in flight, caches, request rate, throughput,
per-stage wire latency, per-operation service latency and per-operation
service calls. The errors and refusals row adds per-operation service errors,
the service error ratio per protocol and sign-in attempts by protocol,
mechanism and outcome. Its Protocol selector lists the adapter protocols
reported by the selected nodes (`nfs3`, `nfs4`, `smb`), and All includes all
of them; panels that do not split by protocol ignore it, as does the sign-in
panel, whose protocol label is `nfs`/`smb`. Replay hits and shortened reads
are NFS-only and chain splits are SMB-only.

`70. Metadata Store` (`70-metadata-store.json`) shows the metadata store's
process series (memory, CPU, goroutines and threads, descriptors, GC), its
list of instances by run, cell and pid, and its performance and errors.

`40. Engine` (`40-engine.json`) shows the engine's performance (reads, lock
waits, stability points, removal runs) and its errors and refusals. Its one
limit ratio, the work queue's entries over each source's reservation, is
charted on `30. System Limits`, with the journal's capacity it works under.

node-exporter binds to the gateway of a dedicated bridge (`dfsmon0`), so
it is not bound on any LAN interface — but that is a routing property, not a
firewall: a LAN peer that adds a route to the bridge subnet, and any local
container, can reach host metrics (and node-exporter's `/debug/pprof/`). On a
host where that matters, firewall `dfsmon0`. If the scrape target stays down on
a host running ufw default-deny on incoming, allow traffic from the bridge:

```bash
sudo ufw allow in on dfsmon0
```

`stop` and `start` keep metric history (data lives in the
`dittofs-monitoring-data` named volume, or in `MONITORING_DATA_DIR`). There is
no restart-after-reboot: run `start` again.

Prometheus (`9090`, which collides with DittoFS's own default metrics port) is
still not published. The stack reaches the node's metrics listener through the
host-side collector, so the node's own series land in Prometheus without
publishing either port. The OTLP/HTTP receiver is published on
`127.0.0.1:4318`, so a dev node's traces
(`DITTOFS_OTLP_ENDPOINT=http://127.0.0.1:4318`) land in this stack's Tempo.

## Common Development Tasks

### Adding a New NFS Procedure

v1's NFS handlers are deleted. RFC 20's adapter lives in `internal/adapter/nfs`:
`wire` decodes, `ops` holds the operation tables, and each operation reaches files
only through `vfs.Service`, which admits the caller and resolves its identity, so
a handler builds no auth context of its own. A new procedure is a row in its
program's `table.go` (`ops/v3`, `ops/v4`) and a handler beside it.

### Adding a New Store Backend

Business logic (permission checking, locking, quotas) lives in the filesystem service (`internal/vfs`) and the engine (`pkg/engine`), which the adapters reach through `vfs.Service` (see [Data path](architecture.md#data-path)).

**Metadata Store:**

The metadata store (`pkg/metadata`) is written once, over `kv.KV`
(`pkg/metadata/kv/kv.go`). A new backend implements `kv.KV` and passes
`pkg/metadata/kv/kvtest`'s suite, and the store over it
`pkg/metadata/metadatatest`'s. See
[IMPLEMENTING_STORES.md](implementing-stores.md#implementing-metadata-stores).

**Journal (local tier):**

The local tier is `pkg/journal`, one journal per device with a handle per
share; it is not a pluggable backend. Its conformance checks run under the
`journal_conformance` tag (`pkg/journal/conformance/`).

**Block Store (Remote):** none yet. The v1 remote tier and its conformance suite are
deleted, and the engine takes no remote store.

### Adding a new metadata error code

To add a store error code, declare it in `pkg/metadata/errors/errors.go`, before
`errCodeSentinel` and with a `String` arm, and give it a row in `storeCodes`
(`internal/vfs/errors.go`), which maps it to one of the `pkg/vfs/vfserr` sentinels. An unmapped
code answers `ErrUnavailable`, a retry. The node API answers store codes from its own table in
`internal/node/api/problems.go`; `TestProblemTableIsTotal` fails on a code without a row there.

### Adding a New Protocol Adapter

An adapter reaches files only through the `vfs.Service` the node hands it in
`adapter.Deps`, never a store directly, and keeps to protocol concerns.

1. Create a package under `pkg/adapter/`, with a constructor of the shape of
   `nfs.New(d adapter.Deps, s settings.NFS) (adapter.Adapter, error)`.
2. Implement `pkg/adapter`'s `Adapter` interface: `Start`, `Reconfigure`, `Stop`,
   `Addrs`, `Health` and `Connections`.
3. Declare its settings shape in `pkg/adapter/settings`, each field's `json` tag its
   key under `adapters.<protocol>` and its `class` tag its binding class.
4. Add its slot to the node (`internal/node/adapters.go`), which builds, starts,
   reconfigures and stops it from its settings.
5. Build the connection loop on `internal/adapter/core` rather than reimplementing
   it, and test it against `internal/adapter/adaptertest`.

## Areas Needing Attention

### High Priority

- Additional repository backend implementations (Redis, custom)
- Performance optimization and profiling
- Test coverage expansion (especially NFSv4 test coverage)
- Protocol compliance testing
- Kerberos authentication testing

### Medium Priority

- Documentation improvements
- Example applications and tutorials
- Monitoring and observability
- A distributed metadata backend for multi-node deployments (TiKV preferred)

### Future Work

- Advanced caching strategies
- Multi-region replication

## Code Guidelines

### Separation of Concerns

**Protocol handlers should ONLY handle protocol-level concerns:**
- XDR encoding/decoding
- RPC message framing
- Procedure dispatch
- Converting between wire types and internal types

**Business logic belongs in repository implementations:**
- Permission checks (`CheckAccess`)
- File creation/deletion
- Directory traversal
- Metadata updates

Example:
```go
// GOOD: Handler delegates to repository
func HandleLookup(ctx *AuthContext, dirHandle, name string) {
    // Parse XDR request
    // Call repo.Lookup(ctx, dirHandle, name)
    // Encode XDR response
}

// BAD: Handler implements permission checks
func HandleLookup(ctx *AuthContext, dirHandle, name string) {
    attr := getFile(dirHandle)
    if attr.UID != ctx.UID { /* check permissions */ }  // ❌ Wrong layer
}
```

### Error Handling

The store returns `*StoreError` values from `pkg/metadata/errors` (codes `ErrNotFound`,
`ErrNotDirectory`, `ErrAccessDenied`, …). The filesystem service maps them to the
`pkg/vfs/vfserr` sentinels (`ErrNotFound`, `ErrNotDir`, `ErrAccess`, `ErrExist`, `ErrNotEmpty`, …)
in `storeErr` (`internal/vfs/errors.go`), and each adapter maps those to its own status codes.

Log appropriately:
- `logger.Debug()`: Expected/normal errors (permission denied, file not found)
- `logger.Error()`: Unexpected errors (I/O errors, invariant violations)

## CI Workflows

The suites of [`test/suites.yaml`](../../test/suites.yaml) run in
[`tests.yml`](../../.github/workflows/tests.yml), driven by `dt`: which cells each event's tier
runs, its retries, the merge queue and the checks a merge requires are
[docs/internals/testing.md](testing.md#ci)'s.

### Combined-tree checks

`tests.yml` tests one tree per pull request: that head merged into
`develop` as `develop` stood when the matrix ran. The tree that reaches
`develop` after two such pull requests land in sequence is tested by none of
them, and `mergeable` does not cover the gap -- it reports whether the texts
conflict, so two disjoint file lists inside one Go package merge cleanly and
can still fail to compile.

`combined-tree.yml` runs on a schedule and builds those trees. It pairs open
pull requests against `develop` whose Go packages intersect, merges them into a
detached tree, and vets and tests only the shared packages. Nothing is pushed
and no pull request is touched; the result is a job summary. A pair that does
not merge cleanly is reported and skipped rather than failing the run.

The filter is package intersection, never file overlap: file overlap is exactly
the filter that waves through the class of breakage that reaches `develop`.
The exact selection rules, and the ceilings they carry, are documented at the
top of [`.github/scripts/combined-tree.sh`](../../.github/scripts/combined-tree.sh)
-- the one place they can drift out of agreement with the code that applies
them is a second prose copy here.

## Branches and releases

`develop` is the one development branch and the default. Every pull request targets it and
merges through the merge queue as a squash:

```bash
git fetch origin && git switch -c fix/my-change origin/develop
gh pr create --base develop
```

`main` holds final releases only. Each release fast-forwards `main` to `develop` and tags it
there, so final tags live on `main` and `main` stays an ancestor of `develop`. A hotfix moves
`main` off `develop` until `hotfix.sh` merges it back, and `release.sh` refuses until then. A release
candidate is tagged on `develop` alone and leaves `main` where it is:

```bash
scripts/release.sh 1.0.0-rc2       # on an up-to-date develop
```

**Versions.** v1.0, the first release of the v2 line, ships SMB and offload, because a v1.0
without them would break the workflows users run on 0.x today. It is not full parity with 0.x:
deduplication (RFC 8 §6.5) and share snapshots (milestone `v1.1`) come later. Any number of release candidates may come
before a release: `vX.Y.Z-rc1`, `vX.Y.Z-rc2` and so on, each tagged on `develop`. Until the final
`vX.Y.Z`, only release candidates are released. A release's work is its GitHub milestone (`v1.0`,
`v1.1`, …); the `v1.0-rc` milestone holds what the first release candidates shipped.

A hotfix patches the release `main` holds, the newest final release, and is made on `main`, not
through `develop`. An older line, such as v0.37 once a later release is out, is not supported:
it would need a maintenance branch (`release/X.Y`). Cut `hotfix/X.Y.Z` from `main`'s tag, add
the fix and its `## [X.Y.Z]` changelog section, push the branch, open a pull request of it into
`main`, and once someone else has approved it and its checks are green, run
`scripts/hotfix.sh`. It tags the release, fast-forwards `main`, and merges `main` back into
`develop` so the next `release.sh` finds `main` an ancestor. Pass `--ours` when the fix does not
apply to `develop`'s code; the merge is then recorded, `develop`'s tree stays as it is, and only
the hotfix's CHANGELOG.md section is added to it.

```bash
git switch -c hotfix/0.37.1 v0.37.0
# commit the fix and the CHANGELOG.md section, then
git push -u origin hotfix/0.37.1
gh pr create --base main --title "fix: hotfix 0.37.1"   # review and CI; never merged by hand
scripts/hotfix.sh --ours 0.37.1        # once it is approved and green
```

A push to `hotfix/**` runs no workflow, and the script's pushes go through the admin's ruleset
bypass, so the pull request into `main` is where the fix is reviewed and tested: `hotfix.sh`
refuses unless it is at the branch's head, approved by someone other than its author, and
green. Once `main` reaches its head, GitHub marks it merged.

"Latest" goes only to the highest version, as a safety net against a tag pushed out of order.
Docker `:latest`, the Homebrew casks, the Scoop manifests, the APT and YUM index, the S3
`latest` file and GitHub's latest release move only when the tag is the highest final
version (`vX.Y.Z`) in the repository; Docker's major and minor tags only when it is the highest
of its major or minor. Each job that publishes decides this itself, right before it does, so a
re-run of a failed job decides again. Releases run one at a time, so two tags pushed together
cannot both claim it.

A tag is released only from its branch: before anything builds or publishes, `release.yml`
refuses a final `vX.Y.Z` whose commit `main` does not hold, an rc `vX.Y.Z-rcN` whose commit
`develop` does not hold, and any tag of another form (`scripts/release-on-branch.sh`). The
check runs from the tagged commit's own `release.yml`, so a tag on a commit that predates it
is not checked. A refused final tag still counts when the next release decides "latest", so
delete it (`git push --delete origin vX.Y.Z`) before releasing again.

Long-lived feature branches are avoided. If one is ever needed, it goes through the same
rulesets as `develop`. `feat/storage-v2`, the v2 line, was merged into `develop` on 2026-11-30
and deleted.

## Submitting Changes

1. Fork the repository
2. Set up pre-commit hooks (`make setup-hooks`)
3. Create a feature branch from `develop` (`git checkout -b feature/amazing-feature origin/develop`)
4. Make your changes
5. Run tests (`go test ./...`)
6. Commit your changes — pre-commit hooks check formatting and lint automatically
7. Push to the branch (`git push origin feature/amazing-feature`)
8. Open a Pull Request against `develop`

## Getting Help

- Open an issue on GitHub for bugs or feature requests, with the Bug, Regression or Flaky test
  form; [`issue-opening.instructions.md`](../../.github/instructions/issue-opening.instructions.md)
  has the labels and the fields each one takes
- Check existing issues for similar problems
- Review the [Architecture](architecture.md) and [FAQ](../guide/faq.md) documentation

## License

By contributing to DittoFS, you agree that your contributions will be licensed under the MIT License.
