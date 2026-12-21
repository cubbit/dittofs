#!/usr/bin/env bash
# The nightly performance run on a dedicated Linux host: DittoFS, built from develop, against
# Samba over SMB and against the kernel's NFS server over NFS, two comparisons in one night.
# Each target serves one share on loopback, mounted by the kernel client with the same options
# per protocol (SMB: 3.1.1, cache=none, signing on, encryption and compression off; NFS: v3,
# sec=sys, 1 MiB transfer sizes), one target after the other, never two at once. On each
# target, every step in its own time box:
#   matrix    fio: read and write, sequential and random, 4k, 64k and 1m blocks, 1, 2, 4 and 8
#             threads; buffered I/O over SMB, direct over NFS, where the client would cache
#             the data — each direct write one stable request, slower than an unstable one
#             and often reaching the 120 s cap at 4k, which is the cost of scoring the
#             servers and not the page cache; reads are time based, writes are one pass over
#             each thread's file and fsync it at its end
#   mailbox   the mailbox simulator (bench/workloads/mailbox) with 2, 8 and 16 users, scaled down.
#             SMB only: its scenarios exercise SMB session semantics, so the NFS run skips them
#   files     5,000 files of 4 KiB, 64 KiB and 1.75 MiB, created (each fsynced), then read back
#   bigwrite  one file per thread written sequentially, 30 to 100 GB, fsynced at its end, scored
#             as throughput. NFS only, where it replaces mailbox: hundreds of GB in flight, so a
#             point that would take the data's file system past 85% of its size — counting
#             everything the target keeps on it, in DittoFS's case the journal and the metadata
#             store too — is skipped and recorded
# Each target starts after an fstrim of the data's file system (a smoke run, or one within
# minutes of its deadline, skips it), and bigwrite starts it again over empty data before each
# of its points: the guard reads the same room on both NFS targets. Each comparison's two targets
# take turns going first — one order on odd days and its reversal on even ones — and on a
# calibration night both pairs swap again on every repeat. The core comparisons run first, so
# one DittoFS result directory feeds every competitor at its version. COMPARISONS names what
# runs; ROTATE=1 runs one competitor a night from that list.
#
# score.py then compares the two targets of each comparison point by point and posts one
# message, with the aggregate and both figures, through the scenarios' Slack library
# (test/scenarios/lib/slack.sh), same bot, same channel, as a reply in the day's thread, which
# never also shows in the channel. A night with a new flag or failure, or with any while no
# alert is open, opens an alert, and the first night with no flag and no failure after it
# closes it, headed so. See post.
#
#   night.sh              as root, from cron at 18:45 (setup.sh writes the cron file)
#   SMOKE=yes night.sh    one short point of each kind, a few minutes; never posts
#   dt run --tier nightly --place dedicated
#                         on the dedicated host, as the perf-night suite (test/suites.yaml)
#
# Run from cron, the checkout's working tree is not what runs. night.sh fetches develop and the branch the checkout
# is on, then hands over to the night.sh of that branch as fetched, extracted under
# /var/tmp/dittofs-perf/harness/<commit>: its scripts, the mailbox jobs and the Slack library
# all come from there, and dfs is built from develop as fetched. Both commits are recorded. A fetch
# that fails leaves the last fetched commits.
#
# Environment:
#   CALIBRATION=yes  every point three times, and no Slack post: the first week, whose spread sets
#                    each point's noise band
#   COMPARISONS      the comparison keys the night runs (default "nfs smb"): smb, nfs, nfs-v41,
#                    and ganesha/juicefs/rclone/s3fs with an optional -v41. One left out starts
#                    no target, and score.py neither scores it nor reports it missing; ROTATE=1
#                    narrows the competitor list to one a night. Any other word stops the night
#                    at its start, exit 2, before it takes the lock
#   SLACK_DIR        the bot's slack-token and slack-channel; without them nothing posts
#   LOCK             the lock the scenario runs take (default /var/tmp/dittofs-scenarios)
#   STOP_AT          the hard stop, HH:MM local time (default 05:45): steps are cut to end before it
#   STOP_AFTER       the hard stop in seconds from the start instead: perf-night sets it under dt,
#                    whose limit kills the night with no cleanup and no post
#   HARNESS          set by hand: this tree runs as it is, with dfs from develop as last fetched (a
#                    test of changes not pushed yet)
#   DT_OUT           set by dt, its cell's {out}: dt's checkout is develop's latest commit, so the
#                    tree runs as it is and dfs is built from it, with no fetch; the summary and
#                    slack.txt are copied there
#   PERF_DATA / PERF_MNT / PERF_WORK
#                    where the targets' data, the mounts and the run's state live (defaults
#                    /srv/perf/data, /srv/perf/mnt, /var/tmp/dittofs-perf)
#   FLOOR_MIBS       bigwrite's throughput floor, MiB/s (default 100): its time box is the points'
#                    bytes over it, so a smaller floor gives a slower host more room to finish
#   MIN_FREE_GB      free space each target's data needs at its start, GiB (default 80)
#   BIG_LIST         bigwrite's points, <size>[kmg]:<threads>; the compact comparisons default to
#                    30g:1 30g:4 and an explicit list is run as given everywhere. The night records
#                    an explicit list in its big_list file: when it leaves out 30g:1 or 30g:4, a
#                    competitor comparison reports its large-writes area not measured and scores the
#                    other three, while nfs-v41 is still scored on its full set, so the same list
#                    leaves its area incomplete and the night failing. A smoke run scores what
#                    it measured, so under any list it leaves no area unmeasured or incomplete.
# A step that fails or times out, a night that can't be scored, or one whose summary carries any
# failure at all or is missing the figure of a core comparison it ran (smb, nfs, nfs-v41), makes the
# exit status 1, so dt's cell fails; a competitor area the two-copy guard emptied, or, outside a
# smoke run, one an explicit BIG_LIST left out, is a note, not a missing figure. A flag is no
# failure, Slack gets it. A night whose only failure is DittoFS's SMB start refused at the mount's
# ENOTSUP, while RFC 22's negotiation is not landed, exits 3 instead (see finish), the status a
# known.yaml entry excuses whenever dt's cell runs the SMB comparison before then. A run that
# never takes the lock exits 75 instead; barring that, the cell and the summary agree.
# Results: /var/tmp/dittofs-perf/<date>/ for the scheduled night (a run by hand: <date>-<time>/,
# a smoke run: smoke-<date>-<time>/), kept 30 days.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
TREE="$(cd "$HERE/../.." && pwd)"                               # the scripts, jobs and reporting
REPO="${REPO:-$(git -C "$HERE" rev-parse --show-toplevel)}"     # the checkout git works in
# Results, the Go caches and the run's state; smb.conf names the work directory too. DATA, MNT
# and WORK take their places from PERF_DATA, PERF_MNT and PERF_WORK, so the generic names in a
# host's environment cannot redirect the run's rm -rf or mounts.
WORK="${PERF_WORK:-/var/tmp/dittofs-perf}"
DATA="${PERF_DATA:-/srv/perf/data}"               # the targets' data, emptied after each target
MNT="${PERF_MNT:-/srv/perf/mnt}"
# Ports. The API binds every address (it serves TLS — see the marker at its bind), the SMB
# adapter and Samba loopback only. smb.conf holds PORT_SAMBA; PORT_DEAD is the block store
# endpoint nothing answers. PORT_NFS is the DittoFS NFS adapter: the kernel's server holds the
# standard 2049, and the two never run at once, but a host's system nfsd could — so they differ.
# The metrics listener names no port here: its config line binds it on loopback, on one the
# kernel picks.
PORT_API=18480 PORT_DFS=18445 PORT_SAMBA=18446 PORT_DEAD=18409 PORT_NFS=18549 PORT_JFS_METRICS=18412
MOUNT_OPTS=vers=3.1.1,cache=none,sign,uid=0,gid=0,nosuid,nodev
# NFSv3 for the core, banded comparison; NFSv4.1 runs the compact competitor set, since the
# node now serves v4 READ, WRITE and COMMIT. tcp and mountproto=tcp name the transports, as
# the mount harnesses' v3 set does
# (test/nfs-mount/option-sets.sh). nolock because fio takes no locks, and with the client's
# lock manager off there is no lockd or statd on the host's side of the mounts to tangle with
# the v3 servers' own registrations in the one rpcbind they share. Serving v3 brings two wide
# listeners the night cannot bind — the kernel starts lockd whenever v2 or v3 is served, and
# mountd opens its sockets on every interface — the v3 residuals the markers below name.
NFS_OPTS=vers=3,tcp,mountproto=tcp,nolock,sec=sys,rsize=1048576,wsize=1048576,nosuid,nodev
NFS41_OPTS=vers=4.1,sec=sys,rsize=1048576,wsize=1048576,nosuid,nodev
PERF_USER="${PERF_USER:-dittofs-perf}"
LOCK="${LOCK:-/var/tmp/dittofs-scenarios}"
CALIBRATION="${CALIBRATION:-no}"
SMOKE="${SMOKE:-no}"
# Whether the operator set BIG_LIST, before the defaults below fill it: the compact comparisons
# run an explicit list instead of their 30 GiB pair. Internal; a harness re-exec inherits it.
BIG_LIST_DEFAULT="30g:1 30g:2 30g:4 100g:1 90g:4"
_handover=no
case "${0:-}" in "$WORK/harness/"*) _handover=yes ;; esac
if test -z "${BIG_LIST_SET:-}"; then
    # A pre-change starter fills and exports BIG_LIST_DEFAULT without the flag: under its
    # harness tree that default string is not read as explicit. An inherited flag is kept so a
    # harness re-exec does not mistake the filled default for an explicit list.
    if test -n "${BIG_LIST:-}" && { test "$_handover" = no || test "$BIG_LIST" != "$BIG_LIST_DEFAULT"; }; then
        BIG_LIST_SET=yes
    else
        BIG_LIST_SET=no
    fi
fi
if test "$BIG_LIST_SET" = yes && test -z "${BIG_LIST:-}"; then BIG_LIST_SET=no; fi
test "$BIG_LIST_SET" = yes || BIG_LIST_SET=no
export BIG_LIST_SET

if test "$SMOKE" = yes; then
    : "${BOX:=600}" "${FILE_SIZE:=64m}" "${RUNTIME:=5}" "${RAMP:=1}" "${BS_LIST:=64k}" "${THREADS_LIST:=2}"
    : "${USERS_LIST:=2}" "${MAILBOX:=01-logon-outlook-start 04-search-reindex}" "${VHDX_SIZE:=64m}"
    : "${MAILBOX_RUNTIME:=10}" "${FILE_SETS:=4k}" "${FILES:=200}"
    : "${BIG_LIST:=1g:1}"
fi
test "$CALIBRATION" = no || : "${REPEATS:=3}"
: "${REPEATS:=1}" "${BOX:=3600}" "${FILE_SIZE:=512m}" "${RUNTIME:=30}" "${RAMP:=5}"
: "${RW_LIST:=read randread write randwrite}" "${BS_LIST:=4k 64k 1m}" "${THREADS_LIST:=1 2 4 8}"
: "${USERS_LIST:=2 8 16}" "${VHDX_SIZE:=512m}" "${MAILBOX_RUNTIME:=60}"
: "${MAILBOX:=01-logon-outlook-start 02-mail-flow 03-folder-resort 04-search-reindex 05-ost-full-sync 06-logoff-compaction}"
: "${FILE_SETS:=4k 64k 1792k}" "${FILES:=5000}"
# bigwrite's points, each <file size per thread>:<threads>, fio-style sizes (k, m or g, binary).
# The largest needs room twice over: it must fit the journal in one go — a point's files are
# deleted only after the whole point, so with the sync paused everything it writes sits in the
# journal, which v2 does not size (the first night past the store create shows whether it holds
# the point) — and it must clear the 85% line of a 500 GB-class data disk (about 396 GiB):
# four times 90 GiB is 360 GiB.
: "${BIG_LIST:=$BIG_LIST_DEFAULT}"
export HERE PERF_USER SMOKE PORT_API PORT_DFS PORT_NFS PORT_DEAD NFS_OPTS NFS41_OPTS DATA FILE_SIZE RUNTIME RAMP \
    RW_LIST BS_LIST THREADS_LIST USERS_LIST VHDX_SIZE MAILBOX_RUNTIME MAILBOX FILE_SETS FILES BIG_LIST

# shellcheck source=unmount.sh
. "$HERE/unmount.sh"
# shellcheck source=competitors.sh
. "$HERE/competitors.sh"
export PORT_JFS_METRICS

log() { echo "$(date '+%F %T') $*"; }
secret() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }
drop_caches() { sync && echo 3 >/proc/sys/vm/drop_caches; }
# clear_dir DIR: remove DIR, retrying briefly. An S3-backed FUSE mount answers an unlink before
# the object and its dentry are gone, so an immediate rmdir can still see entries. The step has
# already measured what it came to measure; a short bounded retry clears the directory without
# changing a figure.
clear_dir() {
    local dir=$1 i
    for i in $(seq 10); do
        rm -rf "$dir" 2>/dev/null && return 0
        sync
        sleep 1
    done
    rm -rf "$dir"
}
listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
# wait_port PORT SECONDS: waits until something listens on PORT.
wait_port() { for _ in $(seq "$2"); do listening "$1" && return; sleep 1; done; return 1; }

# kill_our_mountd: the pid recorded beside the ownership marker names a mountd of ours only
# while /proc still shows rpc.mountd as its command — the file is a day or a reboot old, and a
# pid it outlives belongs to whatever recycled it. Killed on name-check alone, never on the
# number: a TERM first, so a graceful mountd unregisters from the host's rpcbind — a KILLed
# one leaves a stale registration behind, and rpcbind's -w warm start would carry its port
# where any local user could bind it — and the KILL follows only if the TERM is not answered,
# with the name checked again first, since the pid may have been recycled while it waited.
kill_our_mountd() {
    local mp
    mp="$(cat "$WORK/knfsd-mountd.pid" 2>/dev/null || true)"
    test -n "$mp" || return 0
    is_mountd "$mp" || return 0
    kill -TERM "$mp" 2>/dev/null || true
    for _ in 1 2 3 4 5; do kill -0 "$mp" 2>/dev/null || return 0; sleep 0.2; done
    is_mountd "$mp" && kill -KILL "$mp" 2>/dev/null || true
}

# is_mountd PID: whether PID is alive and runs rpc.mountd, by its /proc command line.
is_mountd() {
    case "$(tr '\0' ' ' <"/proc/$1/cmdline" 2>/dev/null)" in
    *rpc.mountd*) return 0 ;;
    esac
    return 1
}

# mountd_serves: two fail-closed checks, independent of each other — the mountd this start
# owns must be alive by its pid (named check, never the number alone), and the host's rpcbind
# must hold a MOUNT v3 registration for a mount of the target to consult (mountd registers on
# its own startup clock, so a registration still landing is retried, not refused). Its listen
# sockets are wide by nfs-utils' nature (no bind option) and are no refusal of their own:
# serving v3 needs them, the export answers loopback alone, and the socket set sits in the
# knfsd-* tables the night records as the v3 residual.
mountd_serves() {
    local mp ok=no
    mp="$(cat "$WORK/knfsd-mountd.pid" 2>/dev/null || true)"
    case "$(tr '\0' ' ' <"/proc/$mp/cmdline" 2>/dev/null)" in
    *rpc.mountd*) ;;
    *) log "knfsd: no mountd of ours to check; refusing to run the target"; return 1 ;;
    esac
    command -v rpcinfo >/dev/null || { log "knfsd: no rpcinfo to check the mount's registration with"; return 1; }
    for _ in 1 2 3; do
        rpcinfo -t 127.0.0.1 100005 3 >/dev/null 2>&1 && { ok=yes; break; }
        sleep 1
    done
    test "$ok" = yes ||
        { log "knfsd: no MOUNT 3 registered with rpcbind at 127.0.0.1; refusing to run the target"; return 1; }
    return 0
}

# rpcbind_up: the host's rpcbind, wide on every address by its own nature (the pre-existing
# listener the packages enable and the README names as the host's own choice), which knfsd's
# mountd registers its MOUNT service with and the knfsd mount consults for both ports. The node
# registers nothing there, and its mount names both ports, so only the knfsd target needs it.
# A host without it refuses that target up front, with the fix rather than a mount error
# nobody can place. Not asserted on the loopback checks: its
# bind is the host's, not the night's.
rpcbind_up() {
    command -v rpcinfo >/dev/null || { log "rpcbind_up: no rpcinfo to check the host's rpcbind with"; return 1; }
    rpcinfo -p 127.0.0.1 >/dev/null 2>&1 || {
        log "the host's rpcbind does not answer at 127.0.0.1: an NFSv3 mount needs it (systemctl enable --now rpcbind.service rpcbind.socket)"
        return 1
    }
}

# assert_target_loopback TARGET: the whole of a target's loopback posture, run once after its
# start and again before each of its steps: a bind that widens mid-run refuses the next step
# instead of finishing the night exposed. Both adapter ports are named on a DittoFS target:
# the one measured, and the one meant to stay off — an off adapter holds no port at all, and
# the one that answers anything wider than loopback refuses the target either way. The API is
# the deliberate exception: it binds every address on purpose, since a loopback listener would
# serve plain HTTP and this run signs in over TLS (the marker at its bind names the ceiling),
# so it is not asserted here; the metrics listener beside it is loopback by its config's own
# 127.0.0.1, its port picked by the kernel.
assert_target_loopback() {
    case "$1" in
    dittofs) loopback_only "$PORT_DFS" "$PORT_NFS" || return 1 ;;
    dittofs-nfs) loopback_only "$PORT_NFS" "$PORT_DFS" || return 1 ;;
    samba) loopback_only "$PORT_SAMBA" || return 1 ;;
    # knfsd asserts its one bound port loopback — every other port it serves is NFSv3's own
    # and named off in its decision marker — and its mountd by pid and MOUNT v3 registration.
    knfsd) loopback_only 2049 && mountd_serves || return 1 ;;
    knfsd-v41) loopback_only 2049 || return 1 ;;
    dittofs-nfs-v41) loopback_only "$PORT_NFS" "$PORT_DFS" || return 1 ;;
    ganesha | ganesha-v41 | juicefs | rclone | s3fs | juicefs-v41 | rclone-v41 | s3fs-v41)
        assert_competitor_loopback "$1" || return 1 ;;
    *) log "assert_target_loopback: unknown target '$1'; refusing to run it unasserted"; return 1 ;;
    esac
}

# loopback_only PORT...: every listener on the ports must sit on loopback alone, whatever the
# transport — the servers the night measures are loopback by design, so anything wider, from
# a bind a config did not apply through an adapter that ignores it to a sidecar a version
# flag left running, refuses the target instead of exposing it while the night runs. ss must
# be there to check with: silent when it is not would be no check at all.
loopback_only() {
    local p out line
    test "$#" -gt 0 || { log "loopback_only: no port to check"; return 1; }
    command -v ss >/dev/null || { log "loopback_only: no ss to check with"; return 1; }
    for p in "$@"; do
        # The output is captured, not piped: a failing ss — inet_diag refused, a filter it
        # rejects — is a check that did not run, and silent-empty-checking is the failure
        # this function's own comment refuses.
        out="$(ss -H -ltun "sport = :$p")" || { log "loopback_only: ss failed for port $p"; return 1; }
        # -H already suppresses ss's header; awk prints only non-blank rows' fifth field, so an
        # empty out is a read that matched no row, not a blank line taken for a failed read.
        while read -r line; do
            test -n "$line" || continue
            case "$line" in
            127.* | \[::1\]:* | \[::ffff:127.*\]:*) ;;
            *) log "port $p listens on $line, wider than loopback: refusing to run the target"; return 1 ;;
            esac
        done <<<"$(echo "$out" | awk 'NF { print $5 }')"
    done
}

# The steps that run under a time box are this script again: night.sh STEP. They read the target's
# mount from DIR, its results directory from RES and its state directory from RUN.

# The install helper: the same pair writer and init recorder the compose stack sources. The
# fetched-harness run packs scripts/lib with the script (the archive call below), so the sourced
# file is the one the same commit shipped.
. "$TREE/scripts/lib/dfs-install.sh"

build() {
    local src="$WORK/build/src"
    rm -rf "$WORK/build"
    mkdir -p "$src" "$WORK/build/bin" "$WORK/go"
    git -C "$REPO" rev-parse "${DEVELOP:-origin/develop}" >"$NIGHT/commit"
    git -C "$REPO" archive "$(cat "$NIGHT/commit")" | tar -x -C "$src"
    cd "$src"
    # The protocol key seals a user's password and NT hash: dfs init makes the
    # storage key but not the protocol one, and no command makes one, so the
    # night builds its own keygen from the same checkout the way the scenarios'
    # setup compiles one (test/scenarios/setup.sh). Without it every
    # user set-password answers 503, the seal's "this node holds no key of the
    # role: protocol".
    mkdir -p cmd/benchkeygen
    cat >cmd/benchkeygen/main.go <<'KEYGEN'
package main

import (
	"os"

	"github.com/cubbit/dittofs/pkg/keyprovider"
)

// The night's own key file, written under the passphrase of the environment.
func main() {
	b, err := keyprovider.GenerateKeyFile(os.Getenv("DITTOFS_ENCRYPTION_PASSPHRASE"))
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(os.Args[1], b, 0o600); err != nil {
		panic(err)
	}
}
KEYGEN
    CGO_ENABLED=0 GOFLAGS=-buildvcs=false GOTOOLCHAIN=auto GOPATH="$WORK/go" GOMODCACHE="$WORK/go/mod" \
        GOCACHE="$WORK/go/build" go build -o "$WORK/build/bin/" ./cmd/dfs ./cmd/dfsctl ./cmd/benchkeygen
    rm -rf "$src"
}

# dfs and dfsctl, with their home, config and state in the run's directory.
dfs_env() { env HOME="$RUN" XDG_CONFIG_HOME="$RUN/config" XDG_STATE_HOME="$RUN/state" PATH="$WORK/build/bin:$PATH" "$@"; }

start_dittofs() {
    # PROTOCOL (smb or nfs) picks the measured adapter and the data's directory: one
    # function, two personalities. The bring-up below is the port the launchers'
    # helper owns, the same shape for both protocols.
    local data="$DATA/dittofs"
    test "$1" != nfs || data="$DATA/dittofs-nfs"
    mkdir -p "$data"
    # decision: the node's identity is made at each start of this function and the passphrase is
    # the dev value, since every target's wipe rebuilds the installation: the init seals the
    # store under them, and the measured start that follows, in this same call, names the same
    # values or refuses to serve, which is what keeps the journal openable.
    DITTOFS_NODE_ID="$(cat /proc/sys/kernel/random/uuid)"
    DITTOFS_ENCRYPTION_PASSPHRASE=nightly-perf-passphrase
    export DITTOFS_NODE_ID DITTOFS_ENCRYPTION_PASSPHRASE
    # decision: the API binds every address, since a loopback listener serves plain HTTP and this
    # run signs in over TLS. The exposure is a TLS listener with the sign-in throttled, kept up for
    # the whole run though only setup_boot uses it. Name one interface here if the host ever
    # gets a user that must not reach it. The metrics listener takes a loopback port the kernel
    # picks: nothing scrapes it, its default port may be held on this shared host, and "off"
    # does not turn it off yet: the node's start binds it as an address and fails.
    # The node gets an rpcbind socket that never exists: the v3 mounts name mountport= and
    # nolock, so it needs no registration, and the host's rpcbind holds knfsd's.
    cat >"$RUN/config.yaml" <<EOF
logging: { level: info, format: text, output: stdout }
metadata:
  badger: { path: "$data/metadata/store" }
journals:
  - { path: "$data/journal" }
keys:
  storage:
    kind: local
    local: { file: "$data/state/storage.key" }
  protocol:
    kind: local
    local: { file: "$data/state/protocol.key" }
adapters:
  listen: ["127.0.0.1"]
api:
  listen: ["0.0.0.0:$PORT_API"]
  tls: { cert_file: "$data/state/api-cert.pem", key_file: "$data/state/api-key.pem" }
metrics: { listen: "127.0.0.1:0" }
sidecars: { rpcbind: { socket: "/nonexistent/rpcbind.sock" } }
EOF
    # The first start installs: it runs in a network namespace of its own (setup_boot), where the
    # API's pair is written, the init recorded by its marker runs once, and the stores, the user,
    # the share and the adapters are set up, so the measured server is the second start. The
    # admin's password travels in a file only, written under umask 077, and every CLI that needs
    # a credential reads a file.
    dfs_env unshare --net "$HERE/night.sh" setup_boot "$data" "$1" >>"$RES/dfs-setup.log" 2>&1 9<&-
    env HOME="$RUN" XDG_CONFIG_HOME="$RUN/config" XDG_STATE_HOME="$RUN/state" \
        setsid "$WORK/build/bin/dfs" start --config "$RUN/config.yaml" >>"$RES/dfs.log" 2>&1 </dev/null 9<&- &
    echo "$!" >"$RUN/pid"
    # The adapter the run measures listens on its port, the other stays off. Up to three
    # minutes: the start waits for the block store's first probe, ten attempts with backoff.
    case "$1" in
    nfs) wait_port "$PORT_NFS" 280 ;;
    *) wait_port "$PORT_DFS" 280 ;;
    esac
}

# setup_boot DATA PROTOCOL: the first start of dfs, in its own network namespace (see
# start_dittofs). The block store is S3, as a share needs one. Its endpoint (s3stub.py) answers
# only here, over TLS, so a created share can probe it; the measured server finds nothing there,
# starts with the store unhealthy, and keeps every write in its journal with the sync paused. So
# the run measures the frontend alone. No credential goes on a command line, where any user of
# the host can read it: the helper reads the admin's from its file, and so does every dfsctl call
# below. PROTOCOL (smb or nfs) picks the measured adapter; the other one is set off below, off
# its default port that another server on the host may hold.
setup_boot() {
    local data=$1 cert="$1/state/api-cert.pem" key="$1/state/api-key.pem" out store_id ns_id signed_in
    ip link set lo up
    dfs_install_pair "$cert" "$key" localhost
    mkdir -p "$data/init" "$data/state" "$data/journal"
    umask 077
    # Written once, so a rerun over the same directory keeps the password the init set while the
    # marker skips the init. A night never reuses a directory (the data is wiped before each
    # start, and the node id is new at each start); the rerun is a hand run of setup_boot, which
    # needs the same node id and passphrase exported both times.
    test -s "$data/state/admin-password" || printf '%s\n' "$(secret)" >"$data/state/admin-password"
    dfs_install_init "$data/init/dfs-initialised" "$data/state/admin-password" "$RUN/config.yaml"
    # The protocol key the config above names: the build step's keygen writes it under the
    # same passphrase and umask 077 as the storage key init makes, before the first start
    # opens it. A night never reuses a data directory, so the key is as fresh as the node id.
    "$WORK/build/bin/benchkeygen" "$data/state/protocol.key"
    # Every remote store names its material provider, whether or not it encrypts; the key
    # file is generated under the same passphrase as the store's other keys.
    "$WORK/build/bin/benchkeygen" "$data/state/materials.key"
    # A remote store's endpoint is https, so the stub serves a throwaway self-signed pair for
    # 127.0.0.1, which the store takes as its trust roots.
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=127.0.0.1 -addext subjectAltName=IP:127.0.0.1 \
        -keyout "$data/state/stub-key.pem" -out "$data/state/stub-cert.pem"
    python3 "$HERE/s3stub.py" "$PORT_DEAD" "$data/state/stub-cert.pem" "$data/state/stub-key.pem" &
    STUB=$!
    dfs start --config "$RUN/config.yaml" &
    DFS_PID=$!
    trap 'kill "$STUB" "$DFS_PID" 2>/dev/null; wait' EXIT
    for _ in $(seq 120); do
        curl --cacert "$cert" -sf "https://localhost:$PORT_API/health/ready" >/dev/null 2>&1 && break
        sleep 0.5
    done
    curl --cacert "$cert" -sf "https://localhost:$PORT_API/health/ready" >/dev/null 2>&1 || { echo "setup_boot: the API never became ready" >&2; exit 1; }
    signed_in=no
    for _ in $(seq 60); do
        if dfsctl login --server "https://localhost:$PORT_API" --username admin --password-file "$data/state/admin-password" --cacert "$cert" --context night; then
            signed_in=yes
            break
        fi
        sleep 0.5
    done
    test "$signed_in" = yes || { echo "setup_boot: the sign-in never succeeded" >&2; exit 1; }
    # dfsctl runs every provisioning command below, each credential through a file written
    # under the same umask 077 the admin's was. The node takes the store's settings, so
    # the create below succeeds; a refusal of it stops the run loudly there.
    printf '{"access_key_id":"perf","secret_access_key":"unreachable"}\n' >"$data/state/store-credential"
    # Any refusal of the store create exits 1, never 3: exit 3 belongs to the SMB mount's
    # ENOTSUP alone, so a store create regressing to its unknown_key refusal on one of its
    # remote.* keys fails the night as a new failure rather than hiding under the known one.
    # The create prints the new record as JSON, whose top-level id is the line indented two
    # spaces.
    if ! out="$(dfsctl store create --setting "remote.endpoint=https://127.0.0.1:$PORT_DEAD" \
        --setting remote.bucket=perf --setting remote.region=us-east-1 \
        --setting "remote.trust_roots=$(cat "$data/state/stub-cert.pem")" \
        --setting "remote.materials={\"key_file\":\"$data/state/materials.key\"}" \
        --credential-file "$data/state/store-credential" -o json 2>"$data/state/store-create.err")"; then
        cat "$data/state/store-create.err" >&2
        exit 1
    fi
    store_id="$(printf '%s\n' "$out" | sed -n 's/^  "id": "\([^"]*\)".*/\1/p' | head -n 1)"
    test -n "$store_id" || { echo "setup_boot: no store id in: $out" >&2; exit 1; }
    out="$(dfsctl namespace create --store "$store_id" --setting remote.prefix=perf/ --encrypts=false -o json)"
    ns_id="$(printf '%s\n' "$out" | sed -n 's/^  "id": "\([^"]*\)".*/\1/p' | head -n 1)"
    test -n "$ns_id" || { echo "setup_boot: no namespace id in: $out" >&2; exit 1; }
    dfsctl user create "$PERF_USER" --uid "$(id -u "$PERF_USER")"
    printf '%s\n' "$PASSWORD" >"$data/state/perf-user-password"
    dfsctl user set-password "$PERF_USER" --password-file "$data/state/perf-user-password"
    # decision: the v1 share had its root owned by the perf user (--owner); v2 has no flag to set
    # an owner, so the root is owned by nobody, mode 0755 — the server still grants root a
    # normal POSIX server's owner override on it, so fio as root creates its files (verified:
    # mkdir, touch and a write all land as uid 0). The perf user keeps read-write, not admin:
    # admin would make DittoFS skip the permission checks that the Samba baseline pays, which
    # skews the comparison.
    # decision: --squash none matches knfsd's no_root_squash, so fio as root sees one identity
    # on both NFS targets. The kernel's AUTH_SYS mount holds no grant — its credential names
    # no account — so the well-known Everyone principal carries the read-write grant that
    # admits it, the same admission the harness fixture gives a squash-none share it mounts
    # as root (test/harness/fixture/server.go); it is given on the NFS boot alone, since the
    # SMB mount signs in as the perf user, who holds its own grant (the Everyone grant also
    # admits anonymous SMB callers, which the SMB baseline does not pay). The flavor is sys
    # alone, what the mount uses, and the client rule is the broad one develop's launcher pin
    # asserts (0.0.0.0/0 and ::/0): a tighter loopback-only rule would fight the pin, and the
    # adapter already keeps the measured port off every other interface — it checks no
    # reserved ports, though, so any local uid can still present AUTH_SYS root to the
    # measured port, a residual the knfsd side's export does not have. The data is the
    # night's own measurements; withdraw all of it when that ever changes.
    dfsctl share create perf --path /perf --namespace "$ns_id" --client 0.0.0.0/0=read-write --client ::/0=read-write --squash none --flavor sys
    dfsctl grant set perf --user "$PERF_USER" --access read-write
    case "$2" in
    nfs) dfsctl grant set perf --principal-id 00000000-0000-0000-0000-000000000003 --access read-write ;;
    esac
    case "$2" in
    nfs)
        dfsctl adapter set smb --enabled=false --setting port="$PORT_DFS"
        dfsctl adapter set nfs --enabled --setting port="$PORT_NFS"
        ;;
    *)
        dfsctl adapter set nfs --enabled=false --setting port="$PORT_NFS"
        dfsctl adapter set smb --enabled --setting port="$PORT_DFS"
        ;;
    esac
    dfsctl adapter list >"$RES/dittofs-adapters.txt"
}

# start_knfsd: the kernel's NFS server, exporting the target's data by its real path — NFSv3
# has no v4 pseudoroot to export, so the mount names the exported directory itself — on the
# same data file system both targets use. Its versions are named on both sides of the range:
# the disabled ones derive from the kernel's own list (below), so the host's nfs.conf cannot
# turn one off behind the run's back, and 3 stays the only one served. rpc.mountd serves the
# MOUNT protocol the v3 mount goes through, and the mount consults the host's rpcbind for its
# port — both wide by nature, both the named residual of serving v3 on a dedicated host; the
# export's own ceiling answers loopback alone, from reserved ports. exportfs -i names only
# this export, so the host's own export files are never re-read — though exportfs does record
# it in etab, like any export — and its -u takes the export away again. The ownership marker
# lives in the work directory and carries
# the boot id: a claim from an earlier boot describes hardware the kernel has since replaced,
# so a busy 2049 beside it is somebody's, not ours — the claim is compared with the boot id
# before anything reclaims by it. It is written before the export, so a failure in between
# still leaves the start owning its cleanup, and it survives a run killed without one, whose
# leftovers this boot's next start reclaims instead of refusing its own port. The mountd's
# pid sits beside the marker, so both a stop and a reclaim kill the one server this start
# owns, not every mountd on the host.
start_knfsd() {
    local owned
    mkdir -p "$DATA/knfsd"
    rm -f /etc/exports.d/dittofs-night.exports # an earlier night left its export file here
    # The nfsd file system carries the kernel's export channels: rpc.nfsd mounts it when it
    # starts, but rpc.mountd and exportfs come first here, and without it they fail in ways the
    # night's own port checks cannot name.
    test -e /proc/fs/nfsd/threads || mount -t nfsd nfsd /proc/fs/nfsd
    owned="$(cat "$WORK/knfsd-owned" 2>/dev/null || true)"
    # -n: a claim of nothing beside an unreadable boot id must not read as this boot's —
    # the empty of the one compares equal to the empty of the other.
    if test -n "$owned" && test "$owned" = "$(cat /proc/sys/kernel/random/boot_id)" && listening 2049; then
        log "knfsd: reclaiming the server a killed run left"
        kill_our_mountd
        rpc.nfsd 0 2>/dev/null || true
        exportfs -u 127.0.0.1:"$DATA/knfsd" 2>/dev/null || true
        ss -K state established '( sport = :2049 )' 2>/dev/null || true
    fi
    cat /proc/sys/kernel/random/boot_id >"$WORK/knfsd-owned"
    # The claim above now names this boot, so stop's boot-id gate passes for it; but a pid still
    # in the mountd file predates this boot's mountd (written just below) — a killed run's, or a
    # previous boot's. Empty it before the exportfs whose refusal would hand the night to stop, so
    # a recycled pid is never name-killed on a claim it never belonged to.
    : >"$WORK/knfsd-mountd.pid"
    # decision: no_root_squash on purpose, matching the DittoFS side's --squash none, since fio
    # runs as root and both targets must see it as the same identity. Its ceiling is the rest of
    # the line: the export answers loopback alone, from reserved ports, one scratch directory of
    # the night's own data, and serves NFSv3 only — the banded comparison's history. The
    # separate `knfsd-v41` target serves NFSv4.1 for the compact comparison, since the node's
    # v4 table now carries READ, WRITE and COMMIT. Serving v3 brings two listeners the
    # night cannot bind itself and must not refuse to run without: the kernel starts lockd when
    # v2 or v3 is served (fs/nfsd/nfssvc.c), and rpc.mountd — which the MOUNT protocol needs,
    # with no bind option in its nfs-utils — opens its sockets on every interface. Both are
    # wide by nature. The export gates every file operation — a foreign host's MNT is refused
    # on the client match, and a local unprivileged port cannot reach the data path at all —
    # but the unauthenticated MOUNT rows are not gated by it: EXPORT and DUMP answer the
    # export's path and its 127.0.0.1 client spec to anyone, and rpcbind's DUMP the port
    # numbers. Both socket sets sit in the knfsd-* tables below as the recorded, named
    # residual of comparing against a v3-serving kernel. Withdraw this when a night's export
    # ever holds anything but its own measurements.
    exportfs -i -o rw,no_root_squash,no_subtree_check,secure 127.0.0.1:"$DATA/knfsd"
    setsid rpc.mountd --foreground --no-nfs-version 2 --no-nfs-version 4 \
        >>"$RES/mountd.log" 2>&1 </dev/null 9<&- &
    echo "$!" >"$WORK/knfsd-mountd.pid"
    # --rdma=0 pins the host's nfs.conf out of RDMA: the kernel refuses RDMA on port 0, which
    # is the complaint this prints once a night, and no rdma line in that file can leave a
    # listener of its own behind the ones the flags below name. The disabled versions are named
    # from the kernel's own list, not spelled out: a --no-nfs-version for a version the kernel's
    # nfsd does not carry at all — some 6.8 builds never knew 2 — makes rpc.nfsd refuse the
    # whole line with "Unsupported version", so every version the kernel lists beside 3 is
    # turned off and 3 stays the only one served; a version absent from the list can never be
    # on, named flags or not.
    novers=""
    case " $(sed 's/[-+]//g' /proc/fs/nfsd/versions) " in
    *" 3 "*) ;;
    *) log "knfsd: the kernel's nfsd serves no v3; refusing to run the target"; return 1 ;;
    esac
    for v in $(sed 's/[-+]//g' /proc/fs/nfsd/versions); do
        test "$v" = 3 || novers="$novers --no-nfs-version $v"
    done
    # shellcheck disable=SC2086 # novers is a list of flags, spelled one per entry above
    rpc.nfsd --host 127.0.0.1 --port 2049 --rdma=0 $novers --nfs-version 3 --no-udp --grace-time 10 8
    # The kernel's own list read back: 3 on, everything else off — the flags above asked for it,
    # but the posture is asserted, not assumed.
    vers="$(cat /proc/fs/nfsd/versions)"
    case " $vers " in
    *" +3 "*) ;;
    *) log "knfsd: the kernel's nfsd did not enable v3 ($vers); refusing to run the target"; return 1 ;;
    esac
    for v in $vers; do
        case "$v" in
        +3) ;;
        +*) log "knfsd: the kernel's nfsd serves ${v#+} beside 3 ($vers); refusing to run the target"; return 1 ;;
        esac
    done
    wait_port 2049 60
    # The v3 residual the markers above name, recorded rather than merely asserted-away: the
    # wide sockets of the serving mountd and the kernel's lockd, and the rpcbind registrations
    # they live beside, land in the run's records for every night to see (the host tables
    # themselves bracket the night only, when the servers are down).
    { date '+%F %T %Z'; echo '--- rpcinfo -p 127.0.0.1'; rpcinfo -p 127.0.0.1 2>/dev/null; echo '--- ss -H -ltunp'; ss -H -ltunp; } >"$RES/knfsd-v3-listeners.txt"
}

# start_samba: its own smbd, from the smb.conf template with this run's paths filled in. The
# generated file goes in RUN, deleted by stop along with the rest.
start_samba() {
    mkdir -p "$WORK/samba/private" "$WORK/samba/lock" "$WORK/samba/state" "$WORK/samba/cache" "$WORK/samba/run" "$DATA/samba"
    sed -e "s|@WORK@|$WORK|g" -e "s|@DATA@|$DATA|g" "$HERE/smb.conf" >"$RUN/smb.conf"
    chown "$PERF_USER:" "$DATA/samba"
    printf '%s\n%s\n' "$PASSWORD" "$PASSWORD" | smbpasswd -c "$RUN/smb.conf" -s -a "$PERF_USER" >/dev/null
    setsid smbd --foreground --no-process-group --configfile="$RUN/smb.conf" >>"$RES/smbd.out" 2>&1 </dev/null 9<&- &
    echo "$!" >"$RUN/pid"
    wait_port "$PORT_SAMBA" 60
}

# start TARGET: a fresh server for TARGET (dittofs, samba, dittofs-nfs or knfsd), its share
# mounted on DIR with the protocol's fixed options. The servers don't keep the lock's descriptor
# (9), so one that outlived the run could not hold the lock.
start() {
    local p ports="" src opts owned
    case "$1" in
    ganesha | ganesha-v41 | juicefs | rclone | s3fs | juicefs-v41 | rclone-v41 | s3fs-v41 | knfsd-v41 | knfsd | dittofs-nfs)
        # A killed predecessor's re-export or SeaweedFS on this boot is ours to clear before
        # the busy-port check, which would otherwise refuse the target for the rest of the night.
        reclaim_competitors
        ;;
    esac
    case "$1" in
    dittofs | samba) ports="$PORT_API $PORT_DFS $PORT_SAMBA $PORT_DEAD" ;;
    dittofs-nfs | dittofs-nfs-v41) ports="$PORT_API $PORT_DFS $PORT_NFS $PORT_DEAD" ;;
    # Busy 2049 is ours to reclaim when a live-boot claim says a killed run left it;
    # otherwise it is somebody else's server — a stale claim from an earlier boot included.
    knfsd) owned="$(cat "$WORK/knfsd-owned" 2>/dev/null || true)"; test -n "$owned" && test "$owned" = "$(cat /proc/sys/kernel/random/boot_id)" && ports="" || ports=2049; rpcbind_up || return 1 ;;
    ganesha | ganesha-v41) ports="$PORT_GANESHA $PORT_GANESHA_MNT" ;;
    juicefs | juicefs-v41)
        # The S3 ports are start_s3's to reclaim from our own killed run; it refuses a foreign
        # holder itself, so they are not pre-refused here.
        ports="2049 $PORT_JFS_METRICS" ;;
    rclone | s3fs | rclone-v41 | s3fs-v41) ports="2049" ;;
    knfsd-v41) ports="2049" ;;
    esac
    for p in $ports; do
        ! listening "$p" || { log "port $p is in use"; return 1; }
    done
    # The host is shared: a target needs room for its data and the journal's dead data with some to spare.
    p="$(df --output=avail -BG "$DATA" | tail -1 | tr -dc 0-9)"
    test "$p" -ge "${MIN_FREE_GB:-80}" || { log "only ${p} GiB free on $DATA"; return 1; }
    mkdir -p "$RUN" "$RES" "$DIR"
    chmod 700 "$RUN"
    case "$1" in
    dittofs | samba) src="//127.0.0.1/perf" ;;
    dittofs-nfs | dittofs-nfs-v41) src="127.0.0.1:/perf" ;;
    knfsd) src="127.0.0.1:$DATA/knfsd" ;;
    knfsd-v41) src="127.0.0.1:/" ;;
    ganesha) src="127.0.0.1:$DATA/ganesha/export" ;;
    ganesha-v41) src="127.0.0.1:/" ;;
    juicefs | rclone | s3fs) src="127.0.0.1:$MNT/fuse-$1" ;;
    juicefs-v41 | rclone-v41 | s3fs-v41) src="127.0.0.1:/" ;;
    esac
    case "$1" in
    samba)
        start_samba
        assert_target_loopback samba
        opts="$MOUNT_OPTS,port=$PORT_SAMBA"
        ;;
    dittofs)
        start_dittofs smb
        assert_target_loopback dittofs
        opts="$MOUNT_OPTS,port=$PORT_DFS"
        ;;
    dittofs-nfs)
        start_dittofs nfs
        assert_target_loopback dittofs-nfs
        # DittoFS serves the MOUNT protocol on the adapter's own port (the
        # e2e framework mounts the same way), so v3 needs both named: the
        # kernel would otherwise ask rpcbind, where the node registers no
        # NFS program.
        opts="$NFS_OPTS,port=$PORT_NFS,mountport=$PORT_NFS"
        ;;
    dittofs-nfs-v41)
        start_dittofs nfs
        assert_target_loopback dittofs-nfs
        opts="$NFS41_OPTS,port=$PORT_NFS"
        ;;
    knfsd)
        start_knfsd
        assert_target_loopback knfsd
        opts="$NFS_OPTS"
        ;;
    knfsd-v41)
        mkdir -p "$DATA/knfsd-v41"
        start_reexport knfsd-v41 "$DATA/knfsd-v41" 41 || return 1
        assert_target_loopback knfsd-v41
        opts="$NFS41_OPTS"
        ;;
    ganesha) start_ganesha ganesha 3 || return 1; opts="$NFS_OPTS,port=$PORT_GANESHA,mountport=$PORT_GANESHA_MNT" ;;
    ganesha-v41) start_ganesha ganesha-v41 41 || return 1; opts="$NFS41_OPTS,port=$PORT_GANESHA" ;;
    juicefs | rclone | s3fs)
        start_s3 "$1" || return 1
        mount_s3_fuse "$1" "$1" || return 1
        start_reexport "$1" "$MNT/fuse-$1" 3 || return 1
        opts="$NFS_OPTS"
        ;;
    juicefs-v41 | rclone-v41 | s3fs-v41)
        start_s3 "${1%-v41}" || return 1
        mount_s3_fuse "$1" "${1%-v41}" || return 1
        start_reexport "$1" "$MNT/fuse-$1" 41 || return 1
        opts="$NFS41_OPTS"
        ;;
    esac
    case "$1" in
    ganesha | ganesha-v41 | juicefs | rclone | s3fs | juicefs-v41 | rclone-v41 | s3fs-v41)
        assert_competitor_loopback "$1" || return 1
        ;;
    esac
    if test "$1" = dittofs || test "$1" = samba; then
        printf 'username=%s\npassword=%s\n' "$PERF_USER" "$PASSWORD" >"$RUN/credentials"
        opts="$opts,credentials=$RUN/credentials"
        # decision: until RFC 22's negotiation and data path land, the node's SMB adapter
        # negotiates no dialect the kernel client accepts, and the mount fails with the
        # kernel's ENOTSUP, error(95), in its message. That refusal is the known failure
        # (#7230): the start exits 3, step records it refused, the night's exit-3 gate
        # narrows around it, and known.yaml excuses the night. The check is narrower in what
        # it reads than in what it excuses: it matches any ENOTSUP of this one mount, which
        # the kernel client also returns for an option or a security mode it refuses, so a
        # mount option regressing to one would read as the dialect too. Withdraw it, or match
        # the client's dialect line in the kernel log, if this mount's options ever change
        # while the entry stands. Any other failure of the mount or start keeps its own
        # status.
        rc=0
        out="$(mount -t cifs "$src" "$DIR" -o "$opts" 2>&1)" || rc=$?
        printf '%s\n' "$out" >>"$RES/smb-mount.log"
        if test "$rc" -ne 0; then
            if test "$1" = dittofs && printf '%s' "$out" | grep -q 'error(95)'; then
                log "dittofs: the SMB adapter offers no dialect the kernel client accepts (RFC 22's negotiation is not landed); recording the known refusal"
                exit 3
            fi
            exit "$rc"
        fi
        grep " $DIR " /proc/mounts >"$RES/mount.txt"
        grep -E 'Dialect|Signing|signed|Encrypt|Compress|Security' /proc/fs/cifs/DebugData >>"$RES/mount.txt" 2>/dev/null || true
    else
        # opts holds the protocol's options with the server's port already in it.
        mount -t nfs "$src" "$DIR" -o "$opts"
        grep " $DIR " /proc/mounts >"$RES/mount.txt"
        # Both NFS targets are compared at 1 MiB transfers; a server or client that negotiated
        # less would score a different protocol, so the start refuses rather than measure it.
        grep -q 'rsize=1048576,wsize=1048576' "$RES/mount.txt" ||
            { log "$1: the mount negotiated less than 1 MiB transfers: $(cat "$RES/mount.txt")"; exit 1; }
    fi
}

# stop TARGET: unmounts it, stops its server and empties its data. Above the subcommands, since
# the bigwrite step restarts its target with it.
stop() {
    local mnt="$MNT/$1" pid owned
    case "$1" in
    dittofs-nfs-v41)
        force_unmount "$mnt"
        stop dittofs-nfs
        return
        ;;
    knfsd-v41)
        stop_reexport knfsd-v41
        rm -rf "${DATA:?}/knfsd-v41"
        STARTED=""
        return
        ;;
    ganesha | ganesha-v41 | juicefs | rclone | s3fs | juicefs-v41 | rclone-v41 | s3fs-v41)
        stop_competitor "$1" || log "$1: its teardown refused; leaving the data for the next reclaim"
        STARTED=""
        return
        ;;
    esac
    # Forced, and never lazily on a live NFS client (unmount.sh): a target cut off mid-write
    # leaves dirty pages behind, which the next drop_caches's sync would wait on with the server
    # gone.
    force_unmount "$mnt"
    pid="$(cat "$RUN/pid" 2>/dev/null || true)"
    # SIGKILL: a graceful dfs stop would wait for uploads that never happen. Anything else started
    # from this run's configuration goes too.
    test -z "$pid" || kill -KILL -- "-$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
    pkill -KILL -f -- "--config $RUN/config.yaml" 2>/dev/null || true
    pkill -KILL -f -- "--configfile=$RUN/smb.conf" 2>/dev/null || true
    # An smbd of a harness from before the config moved into the run's directory.
    pkill -KILL -f -- "--configfile=$HERE/smb.conf" 2>/dev/null || true
    for _ in $(seq 50); do
        pgrep -f -- "--config $RUN/config.yaml|--configfile=$RUN/smb.conf|--configfile=$HERE/smb.conf" >/dev/null || break
        sleep 0.2
    done
    owned="$(cat "$WORK/knfsd-owned" 2>/dev/null || true)"
    # stop gate mirrors the port check: an empty claim beside an unreadable boot id is
    # somebody's nfsd, not ours to take down.
    if test "$1" = knfsd && test -n "$owned" && test "$owned" = "$(cat /proc/sys/kernel/random/boot_id)"; then
        # Only a start that wrote this boot's claim owns the kernel's server, so a start refused on a busy
        # port never shuts down whatever held it, and a claim from an earlier boot is not
        # this hardware's. The mountd dies by the name-checked pid and the file empties with
        # it — a killed mountd's pid belongs to nobody — then the threads, retried since a
        # client still on the mount can hold an attempt off, then the export. The marker
        # stays when the port refuses to go quiet: the next start reclaims what is still
        # ours, rather than losing the claim and refusing its own port for good. The
        # lingering connections its sockets accepted stop being answered once the threads are
        # gone and wedge the client until it errors out, so our sockets go too; dst 2049 is
        # left alone, since those connections are the host's own to remote servers.
        kill_our_mountd
        : >"$WORK/knfsd-mountd.pid"
        for _ in 1 2 3 4 5; do
            rpc.nfsd 0 2>/dev/null || true
            listening 2049 || break
            sleep 1
        done
        exportfs -u 127.0.0.1:"$DATA/knfsd" 2>/dev/null || true
        ss -K state established '( sport = :2049 )' 2>/dev/null || true
        # The claim outlives a port that stays busy: the next start reclaims what is still
        # ours, instead of losing the claim and refusing its own port for good.
        listening 2049 || rm -f "$WORK/knfsd-owned" "$WORK/knfsd-mountd.pid"
    else
        # Every one of the night's own servers dies by SIGKILL, and a killed server's
        # lingering connections are never answered again: the kernel client on them wedges
        # until it errors out, and its dirty pages can hang the next target's drop_caches
        # sync. Only a start that produced a server of ours reclaims: a foreign one holding
        # the port has its connections left exactly as they are. The port is the target's
        # own listener's, so dst, the host's own outbound connections, is left alone.
        if test -n "$pid" || test -e "$RUN/pid"; then
            case "$1" in
            dittofs)    ss -K state established '( sport = :'"$PORT_DFS"' )' 2>/dev/null || true ;;
            dittofs-nfs) ss -K state established '( sport = :'"$PORT_NFS"' )' 2>/dev/null || true ;;
            samba)      ss -K state established '( sport = :'"$PORT_SAMBA"' )' 2>/dev/null || true ;;
            esac
        fi
    fi
    test "$1" != samba || cp "$WORK/samba/smbd.log" "$RES/" 2>/dev/null || true
    rm -rf "${DATA:?}/$1" "$RUN" "$WORK/samba"
    STARTED=""
}

matrix() {
    local dir="$DIR/matrix" out="$RES/matrix" rw bs t name failed=0 max=0 direct=""
    mkdir -p "$dir" "$out"
    for t in $THREADS_LIST; do test "$t" -le "$max" || max=$t; done
    # One file per thread, laid out once: the reads read them and the writes write them over.
    # shellcheck disable=SC2016 # $jobnum is fio's
    fio --name=layout --directory="$dir" --filename_format='bench.$jobnum' --size="$FILE_SIZE" --rw=write \
        --bs=1m --numjobs="$max" --ioengine=psync --end_fsync=1 --output-format=json --output="$out/layout.json"
    # NFS mounts cache file data in the client where SMB's cache=none does not, so the NFS
    # runs go direct, reads and writes alike: a buffered one scores the page cache after its
    # first pass. bigwrite keeps its buffered write with the fsync at its end, which is its
    # own spec.
    test "${MATRIX_DIRECT:-no}" = yes && direct="--direct=1"
    for rw in $RW_LIST; do
        local bs_list="$BS_LIST"
        if test "${COMPACT:-no}" = yes; then
            case "$rw" in
            randread | randwrite) bs_list=4k ;;
            *) bs_list=1m ;;
            esac
        fi
        for bs in $bs_list; do
            for t in $THREADS_LIST; do
                case "$rw" in
                read) name=seq-read ;; randread) name=rand-read ;; write) name=seq-write ;; randwrite) name=rand-write ;;
                esac
                name="$name-$bs-t$t"
                # A write ends with an fsync of its file; 120 s caps a slow one. Both kinds
                # carry the direct flag where the protocol's client would cache them:
                # ${direct:+"$direct"} expands to nothing when the target runs buffered,
                # so fio never sees an empty argument where the flag would go.
                local how=(${direct:+"$direct"} --runtime=120 --end_fsync=1)
                case "$rw" in
                *read)
                    if test -n "$direct"; then
                        how=("$direct" --time_based --runtime="$RUNTIME" --ramp_time="$RAMP")
                    else
                        how=(--time_based --runtime="$RUNTIME" --ramp_time="$RAMP")
                    fi
                    ;;
                esac
                drop_caches
                # shellcheck disable=SC2016 # $jobnum is fio's
                fio --name="$name" --directory="$dir" --filename_format='bench.$jobnum' --size="$FILE_SIZE" \
                    --rw="$rw" --bs="$bs" --numjobs="$t" --ioengine=psync "${how[@]}" --group_reporting \
                    --write_bw_log="$out/$name" --write_iops_log="$out/$name" --log_avg_msec=1000 --per_job_logs=0 \
                    --output-format=json --output="$out/$name.json" || failed=$((failed + 1))
            done
        done
    done
    clear_dir "$dir"
    test "$failed" -eq 0
}

mailbox() {
    local mb="$TREE/bench/workloads/mailbox" u s point t0 failed=0 first=yes
    export TARGET_DIR="$DIR/mailbox" RESULTS_DIR="$RES/mailbox" RUNTIME="$MAILBOX_RUNTIME"
    # The simulator's sizes and rates, scaled to VHDX_SIZE and a short RUNTIME (see its README).
    export LOGON_IO=100m SORT_READ=50m SORT_WRITE=10m COMPACT_MOVE=128m SYNC_GROW=128m MAIL_INTERVAL=5s SEND_INTERVAL=30s
    test "$SMOKE" = no || export LOGON_IO=16m SORT_READ=8m SORT_WRITE=2m COMPACT_MOVE=8m SYNC_GROW=8m
    mkdir -p "$RESULTS_DIR"
    for u in $USERS_LIST; do
        # New files for each user count: 05 grows them and 06 cuts them.
        rm -rf "$TARGET_DIR"
        mkdir -p "$TARGET_DIR"
        USERS="$u" "$mb/run.sh" "$mb/00-prepare.fio" || { failed=$((failed + 1)) && continue; }
        for s in $MAILBOX; do
            point="mailbox-${s#*-}-u$u"
            if test "$s" = 03-folder-resort; then
                # One user whatever USERS says, so it runs once.
                test "$first" = yes || continue
                point="mailbox-${s#*-}-u1"
            fi
            drop_caches
            t0="$EPOCHREALTIME"
            if USERS="$u" "$mb/run.sh" "$mb/$s.fio"; then
                # The wall time is what a fixed-work scenario scores: until its last user is done.
                awk -v p="$point" -v a="$t0" -v b="$EPOCHREALTIME" 'BEGIN { printf "%s\t%.3f\n", p, b - a }' >>"$RESULTS_DIR/wall.tsv"
            else
                failed=$((failed + 1))
            fi
        done
        first=no
    done
    rm -rf "$TARGET_DIR"
    test "$failed" -eq 0
}

files() {
    local set bs dir out="$RES/files" jobs=4 failed=0
    mkdir -p "$out"
    for set in $FILE_SETS; do
        bs="$set"
        test "$set" != 1792k || bs=256k
        dir="$DIR/files-$set"
        mkdir -p "$dir"
        drop_caches
        # shellcheck disable=SC2016 # $jobnum and $filenum are fio's
        fio --name="files-$set-create" --directory="$dir" --filename_format='f.$jobnum.$filenum' \
            --rw=write --bs="$bs" --filesize="$set" --nrfiles=$((FILES / jobs)) --numjobs="$jobs" \
            --openfiles=1 --file_service_type=sequential --create_on_open=1 --fsync_on_close=1 --ioengine=psync \
            --group_reporting --output-format=json --output="$out/files-$set-create.json" || failed=$((failed + 1))
        drop_caches
        # shellcheck disable=SC2016
        fio --name="files-$set-read" --directory="$dir" --filename_format='f.$jobnum.$filenum' \
            --rw=read --bs="$bs" --filesize="$set" --nrfiles=$((FILES / jobs)) --numjobs="$jobs" \
            --openfiles=1 --file_service_type=sequential --ioengine=psync \
            --group_reporting --output-format=json --output="$out/files-$set-read.json" || failed=$((failed + 1))
        clear_dir "$dir"
    done
    test "$failed" -eq 0
}

# big_list: the bigwrite points a compact pair runs. It defaults to the 30 GiB points the score
# and the shared DittoFS directory need; an explicit BIG_LIST is run as given.
big_list() {
    if test "${BIG_LIST_SET:-}" != yes; then
        echo "30g:1 30g:4"
    else
        echo "$BIG_LIST_FULL"
    fi
}

# tobytes SIZE: an fio-style size (1k, 512m, 30g, 100g) in bytes.
tobytes() {
    local n="${1%[kKmMgG]}" u="${1: -1}"
    case "$u" in
    k | K) echo $((n * 1024)) ;;
    m | M) echo $((n * 1024 * 1024)) ;;
    g | G) echo $((n * 1024 * 1024 * 1024)) ;;
    *) echo "$1" ;;
    esac
}

# bigwrite: one file per thread, written once, sequentially, then fsynced. The score is
# throughput. Each point runs on its target started afresh over empty data. A point that would
# take the data's file system past 85% of its size is skipped and named in skipped.tsv: the df
# counts everything the target keeps on it, in DittoFS's case the journal and the metadata store
# beside the data, since they share the file system. Each point records the target's own
# footprint once its files are deleted (space.tsv): DittoFS's journal releases deleted bytes by
# its own schedule, which a df on the shared file system cannot separate.
bigwrite() {
    local dir="$DIR/bigwrite" out="$RES/bigwrite" target="${DIR##*/}" point size t name used total failed=0 copies=1 i
    mkdir -p "$out"
    for point in $BIG_LIST; do
        # The point feeds arithmetic and a file name, so it is checked first: anything but
        # <size with one k/m/g unit>:<threads, 1-99> fails the step instead of being evaluated.
        if ! [[ $point =~ ^[1-9][0-9]{0,5}[kmgKMG]:[1-9][0-9]{0,1}$ ]]; then
            log "bigwrite: bad point '$point' (want <size>[kmg]:<threads>)"
            failed=$((failed + 1))
            continue
        fi
        size="${point%%:*}"
        t="${point##*:}"
        # The point's name feeds fio, the box sum and the scoring alike, so its unit is
        # canonical: a capital one would name a point nothing else can find.
        size="${size,,}"
        name="bigwrite-$size-t$t"
        # decision: every point starts on a fresh server over empty data, on both targets.
        # DittoFS's journal still holds a deleted point's bytes when the next point's guard
        # reads df (space.tsv: tens of GB on DittoFS, nothing on knfsd), so without the restart
        # the guard skips on DittoFS alone points knfsd runs: a difference the bench makes, not
        # the servers. Restarted, both read the same room, each fresh server's own footprint
        # aside, and a point skipped on one side only is a finding again; knfsd restarts too, so
        # the two sides keep one flow. The start runs as its own process, as the start step runs
        # it, so its posture check still refuses the target; a start that fails ends the step.
        stop "$target"
        if ! "$HERE/night.sh" start "$target"; then
            log "bigwrite: $target did not start again before $name; its points from here on are not run"
            failed=$((failed + 1))
            break
        fi
        mkdir -p "$dir"
        used="$(df -B1 --output=used "$DATA" 2>/dev/null | tail -1 | tr -dc 0-9)"
        total="$(df -B1 --output=size "$DATA" 2>/dev/null | tail -1 | tr -dc 0-9)"
        # Either df read failing proves nothing about the point ahead: a used that read as
        # nothing would under-count and clear a point that should skip, so both numbers are
        # numbers or the step fails.
        [[ $used =~ ^[0-9]+$ ]] || { log "bigwrite: used for $DATA is '$used', not a number"; failed=$((failed + 1)); break; }
        test "$total" -gt 0 || { log "bigwrite: no size for $DATA in df"; failed=$((failed + 1)); break; }
        copies=1
        case "$target" in *juicefs* | *rclone* | *s3fs*) copies=2 ;; esac
        if test $((used + copies * t * $(tobytes "$size"))) -gt $((total * 85 / 100)); then
            printf '%s\tskipped: over 85%% of the disk\n' "$name" >>"$out/skipped.tsv"
            log "bigwrite: $name skipped, not to fill the disk past 85%"
            continue
        fi
        drop_caches
        # shellcheck disable=SC2016 # $jobnum is fio's
        fio --name="$name" --directory="$dir" --filename_format='big.$jobnum' --size="$size" \
            --rw=write --bs=1m --numjobs="$t" --ioengine=psync --end_fsync=1 --group_reporting \
            --output-format=json --output="$out/$name.json" || failed=$((failed + 1))
        # The files go before the footprint is read, so space.tsv shows what the target still
        # holds of a point it was told to delete; the next restart, or the target's stop, frees
        # the rest. Name them from fio's own numbering rather than a big.* glob: a glob needs a
        # directory listing, and a server that cannot list then leaves the data behind while the
        # delete reads as success.
        for ((i = 0; i < t; i++)); do rm -f "$dir/big.$i"; done
        local du_dirs=("${DATA:?}/$target")
        case "$target" in
        *juicefs* | *rclone* | *s3fs*)
            du_dirs=("${DATA:?}/${target%-v41}")
            test "$target" = "${target%-v41}" || du_dirs+=("${DATA:?}/$target")
            ;;
        esac
        if test "$target" = dittofs-nfs-v41; then du_dirs=("${DATA:?}/dittofs-nfs"); fi
        awk -v OFS='\t' -v n="$name" -v s="$(date +%F\ %T)" \
            -v du="$(du -smc "${du_dirs[@]}" 2>/dev/null | tail -1 | cut -f1)" \
            'BEGIN { print n, s, du }' >>"$out/space.tsv"
    done
    rmdir "$dir" 2>/dev/null || true
    test "$failed" -eq 0
}

# post NIGHT: posts NIGHT's summary by the rules above, in the thread of the day that slack-day,
# beside the nights, keeps. score.py's NIGHT/alert says new, same or clear; alert-open, beside the
# nights, stays from a night with a new flag or failure, or with any while no alert is open, to the
# next night with neither. known, which finish writes for a night that exits 3 with no flag,
# leaves alert-open as it stands. Every night replies in the day's thread alone.
post() {
    local work text open="" ts
    work="$(cd "$1/.." && pwd)"
    text="$(cat "$1/slack.txt")"
    case "$(cat "$1/alert" 2>/dev/null)" in
    new)
        open=yes
        ;;
    same)
        # score.py marks a title only for a new flag, so an alert this opens gets its mark here.
        if test ! -e "$work/alert-open"; then
            case "$text" in :x:* | :warning:*) ;; *) text=":warning: $text" ;; esac
        fi
        open=yes
        ;;
    known) ;;
    clear)
        if test -e "$work/alert-open"; then
            open=no
            text=":white_check_mark: *Nightly performance: nothing flagged or failing any more*
$text"
        fi
        ;;
    esac
    test -n "${SLACK_DIR:-}" || return 0
    # shellcheck source-path=SCRIPTDIR source=../../test/scenarios/lib/slack.sh
    . "$TREE/test/scenarios/lib/slack.sh"
    ts="$(slack "$text" "$(slack_day "$work/slack-day" "Nightly performance")")"
    # The alert state moves only with a post that went out, so the next night decides on what the
    # channel saw.
    test -n "$ts" || return 0
    case "$open" in
    yes) touch "$work/alert-open" ;;
    no) rm -f "$work/alert-open" ;;
    esac
}

case "${1:-}" in
build | start | stop | setup_boot | matrix | mailbox | files | bigwrite | post) "$@"; exit ;;
"") ;;
*) echo "usage: night.sh" >&2; exit 2 ;;
esac

# The comparisons the night runs, checked before anything else a night does: a word that
# names none stops it here rather than measuring less than asked. The list is rewritten
# space-separated, the form the comparison loop matches each comparison's name in.
: "${COMPARISONS:=nfs smb}"
read -ra _cmps <<<"$COMPARISONS"
test "${#_cmps[@]}" -gt 0 || { echo "night.sh: COMPARISONS='$COMPARISONS' names no comparison" >&2; exit 2; }
_uniq=()
for _c in "${_cmps[@]}"; do
    case " ${_uniq[*]} " in *" $_c "*) ;; *) _uniq+=("$_c") ;; esac
done
_cmps=("${_uniq[@]}")
# ROTATE=1 runs one competitor a night from the named ones, both protocol versions, beside the
# core comparisons: every system gets a night in turn without exceeding one night's room.
case "${ROTATE:-0}" in
0 | 1) ;;
*) echo "night.sh: ROTATE='$ROTATE' is not 0 or 1" >&2; exit 2 ;;
esac
if test "${ROTATE:-0}" = 1; then
    _base=()
    _day=$(($(date +%s) / 86400))
    for _c in "${_cmps[@]}"; do
        case "$_c" in
        ganesha | juicefs | rclone | s3fs) _base+=("$_c") ;;
        esac
    done
    if test "${#_base[@]}" -gt 0; then
        _pick="${_base[$((_day % ${#_base[@]}))]}"
        _keep=()
        for _c in "${_cmps[@]}"; do
            case "$_c" in
            ganesha | juicefs | rclone | s3fs | ganesha-v41 | juicefs-v41 | rclone-v41 | s3fs-v41) ;;
            *) _keep+=("$_c") ;;
            esac
        done
        _cmps=("${_keep[@]}" "$_pick" "$_pick-v41")
    fi
fi
for _c in "${_cmps[@]}"; do
    case "$_c" in
    smb | nfs | nfs-v41 | ganesha | ganesha-v41 | juicefs | juicefs-v41 | rclone | rclone-v41 | s3fs | s3fs-v41) ;;
    *) echo "night.sh: COMPARISONS='$COMPARISONS': '$_c' is no comparison" >&2; exit 2 ;;
    esac
done
COMPARISONS="${_cmps[*]}"

test "$(id -u)" -eq 0 || { echo "night.sh: run it as root" >&2; exit 2; }
# After the subcommand dispatch, so a post, a step child or a test running one (the Slack
# library's own test posts a night through it) never trips what only a night itself needs:
# badger's metadata store and the journal both live under DATA, and a tmpfs or ramfs there
# runs out of room under bigwrite's hundreds of GB long before the guard could refuse a
# point (measured: fallocate fails with no space and badger dies with SIGBUS in its mmap,
# 6.6 GB into a shared 16 GB tmpfs). The default is a disk; an override has to be one, and
# to exist — a missing directory would otherwise surface later as a space check nobody can
# place.
test -d "$DATA" || { echo "PERF_DATA=$DATA does not exist" >&2; exit 1; }
case "$(stat -f -c %T "$DATA")" in
tmpfs | ramfs) echo "PERF_DATA=$DATA is a $(stat -f -c %T "$DATA"): badger and the journal need a disk" >&2; exit 1 ;;
esac
if test -n "${DT_OUT:-}"; then
    HARNESS="$(git -C "$REPO" rev-parse HEAD)" DEVELOP=HEAD
    export HARNESS DEVELOP
elif test -z "${HARNESS:-}"; then
    branch="$(git -C "$REPO" symbolic-ref --short HEAD)" || { echo "night.sh: $REPO is on no branch" >&2; exit 2; }
    git -C "$REPO" fetch -q origin develop "$branch" || echo "night.sh: the fetch failed, running what was fetched last" >&2
    HARNESS="$(git -C "$REPO" rev-parse "origin/$branch")" DEVELOP="$(git -C "$REPO" rev-parse origin/develop)"
    tree="$WORK/harness/$HARNESS"
    if test ! -d "$tree"; then
        mkdir -p "$tree.$$"
        git -C "$REPO" archive "$HARNESS" bench scripts/lib test/scenarios/lib | tar -x -C "$tree.$$"
        mv -T "$tree.$$" "$tree" 2>/dev/null || rm -rf "$tree.$$"
    fi
    touch "$tree"
    export REPO HARNESS DEVELOP
    exec "$tree/bench/ditto/night.sh" "$@"
fi
test -d "$LOCK" || { echo "night.sh: no lock directory $LOCK" >&2; exit 2; }
DEADLINE="$(date -d "${STOP_AT:-05:45}" +%s)"
test "$DEADLINE" -gt "$(date +%s)" || DEADLINE="$(date -d "tomorrow ${STOP_AT:-05:45}" +%s)"
test -z "${STOP_AFTER:-}" || DEADLINE=$(($(date +%s) + STOP_AFTER))
RESERVE=600 # what the hard stop leaves for the cleanup and the summary
START_BOX=420 # a target's start, and each bigwrite point's restart of it
# night_dir prints the run's results directory. A night's results are in <date>/, the history
# score.py compares with and the published nights are read from, and only the scheduled night,
# the one dt starts, takes it: a run by hand that started first the same day would push that
# day's night out of both. A run by hand goes to <date>-<time>/, as does a second scheduled run
# of a day; a smoke run, to smoke-<date>-<time>/.
night_dir() {
    local stamp day
    stamp="$(date +%F-%H%M%S)"
    day="${stamp%-*}"
    if test "$SMOKE" != no; then
        echo "$WORK/smoke-$stamp"
    elif test -n "${DT_OUT:-}" && test ! -e "$WORK/$day"; then
        echo "$WORK/$day"
    else
        echo "$WORK/$stamp"
    fi
}
NIGHT="$(night_dir)"
mkdir -p "$NIGHT"
export NIGHT RUN="$WORK/run" CALIBRATION
date +%s >"$NIGHT/started"
echo "$HARNESS" >"$NIGHT/harness"
echo "$COMPARISONS" >"$NIGHT/comparisons"
# An explicit BIG_LIST, so score.py can tell the points an operator left out from points a
# night lost.
test "$BIG_LIST_SET" = no || echo "$BIG_LIST" >"$NIGHT/big_list"
echo "night.sh: $NIGHT"
exec >>"$NIGHT/night.log" 2>&1
log "start: harness $HARNESS, comparisons $COMPARISONS, calibration $CALIBRATION, smoke $SMOKE, $REPEATS repeat(s), matrix files $FILE_SIZE, hard stop $(date -d "@$DEADLINE" '+%F %T')"
printf 'step\ttarget\trepeat\tstatus\tseconds\n' >"$NIGHT/steps.tsv"

# step NAME TARGET REPEAT BOX [ARGS]: runs night.sh NAME [ARGS] in a time box cut to end before the
# hard stop, and records it in steps.tsv: ok, fail, timeout (killed at the box), refused
# (DittoFS's SMB start exited 3 at the mount's ENOTSUP, its one known refusal), skipped (no
# time) or posture (refused before it ran, by its target's loopback check).
step() {
    local name="$1" target="$2" repeat="$3" box="$4" left status=ok rc=0 t0="$EPOCHREALTIME"
    shift 4
    left=$((DEADLINE - RESERVE - $(date +%s)))
    if test "$left" -lt 60; then
        status=skipped
    else
        test "$box" -le "$left" || box="$left"
        log "$name $target r$repeat: box ${box}s"
        timeout --kill-after=30 "$box" "$HERE/night.sh" "$name" "$@" || rc=$?
        case "$rc $name $target" in "0 "*) ;; "3 start dittofs") status=refused ;; "124 "* | "137 "*) status=timeout ;; *) status=fail ;; esac
    fi
    awk -v OFS='\t' -v n="$name" -v t="$target" -v r="$repeat" -v s="$status" -v a="$t0" -v b="$EPOCHREALTIME" \
        'BEGIN { print n, t, r, s, sprintf("%.1f", b - a) }' >>"$NIGHT/steps.tsv"
    log "$name $target r$repeat: $status"
    test "$status" = ok
}

host_state() {
    {
        date '+%F %T %Z'
        uname -srm
        echo "load $(cut -d' ' -f1-3 /proc/loadavg), $(nproc) cpus, $(who | wc -l) logged in"
        free -h | sed -n 2p
        df -h "$DATA" "$WORK" | tail -n +2
        fio --version
        smbd --version
        go version
        test ! -x "$WORK/build/bin/dfs" || "$WORK/build/bin/dfs" version
        grep -A1 '^md' /proc/mdstat || true
        ps -eo pcpu,rss,user,comm --sort=-pcpu | head -6
        # The listening table has become part of the night's record: the posture the run
        # asserts of its own servers is audible beside whatever the host itself leaves on.
        ss -H -ltunp 2>/dev/null || true
    } >"$NIGHT/host-$1.txt" 2>&1
    local d
    for d in /dev/nvme[0-9]; do
        if test -e "$d" && command -v nvme >/dev/null; then
            nvme smart-log "$d" -o json >"$NIGHT/nvme-$1-${d##*/}.json" 2>/dev/null || true
        fi
    done
}

# finish: stops what runs, scores the night and posts it. Only a run that took the lock stops the
# server or removes the build and the run's state: until it does, they are the lock holder's.
finish() {
    local rc=$?
    set +e
    # decision: a status the known entry's "exited 3" would match, 3 or 30 to 39, leaves as 1: only
    # the refusal below exits 3.
    case "$rc" in 3 | 3?) rc=1 ;; esac
    if test -n "$LOCKED"; then
        test -z "$STARTED" || stop "$STARTED"
        test -z "$STATE" || host_state after
        rm -rf "$WORK/build" "$RUN"
    fi
    if ! python3 "$HERE/score.py" "$NIGHT" "$REPO" >"$NIGHT/slack.txt"; then
        echo ":x: Nightly performance: scoring failed, see $NIGHT/night.log" >"$NIGHT/slack.txt"
        # A failure that repeats the last posted night's is not new: it replies in the open alert's
        # thread. Only a night that posts keeps the marker, so a smoke run cannot hide a failure.
        if test -e "$WORK/scoring-failed"; then echo same; else echo new; fi >"$NIGHT/alert"
        test "$CALIBRATION" = yes || test "$SMOKE" = yes || touch "$WORK/scoring-failed"
        test "$rc" -ne 0 || rc=1
    else
        test "$CALIBRATION" = yes || test "$SMOKE" = yes || rm -f "$WORK/scoring-failed"
    fi
    if test "$SMOKE" = no && test -s "$NIGHT/points.csv"; then
        test -s "$WORK/trend.csv" || head -1 "$NIGHT/points.csv" >"$WORK/trend.csv"
        tail -n +2 "$NIGHT/points.csv" >>"$WORK/trend.csv"
    fi
    # A failed or timed-out step fails the night, and so does a night missing the figure of a
    # core comparison it ran or carrying any failure at all in its summary: the cell and the
    # summary never disagree. The summary's figures are the comparisons the night ran, so a
    # comparison COMPARISONS left out is never a missing figure.
    # decision: only a core figure (smb, nfs, nfs-v41) is required here. A competitor's failed
    # step or incomplete area still reaches the summary's failures; only an area its baseline's
    # disk guard emptied, or, outside a smoke run, one an explicit BIG_LIST left out, is a note.
    # Require competitor figures here too if one ever enters the aggregate or the bands.
    if test "$rc" -eq 0 && { awk -F'\t' 'NR > 1 && ($4 == "fail" || $4 == "timeout") { f = 1 } END { exit !f }' "$NIGHT/steps.tsv" ||
        ! python3 -c 'import json, sys; e = json.load(open(sys.argv[1]))["results"]["extra"]; f = e["figures"]; core = [f[c]["score"] for c in ("smb", "nfs", "nfs-v41") if c in f]; sys.exit(not f or any(x is None for x in core) or bool(e.get("failures")))' "$NIGHT/summary.json"; }; then
        rc=1
        # decision: the night exits 3 only when its summary lists at least one failure, every one
        # of them DittoFS's SMB start refused at the mount's ENOTSUP while RFC 22's negotiation
        # is not landed (#7230), or an area that start left incomplete, and both baselines were
        # measured in every area, each above zero in every repeat. DittoFS's NFS start is never
        # refused: any failure of it exits 1, as does a store create refused on either start, so
        # a night with no NFS figure is never graded known. An empty failure list
        # never takes exit 3: a night whose guard emptied an area is a different finding, and a
        # comparison whose baseline has holes score.py's areas would not name. Any other
        # failure (a baseline step, a fio error, a figure missed for another reason) keeps
        # exiting 1, so the known entry excuses nothing but its refusal.
        if python3 -B -c 'import csv, json, re, sys
night, repeats = sys.argv[1], [str(r + 1) for r in range(int(sys.argv[2]))]
sys.path.insert(0, sys.argv[3])
from score import COMPARISONS
failures = json.load(open(night + "/summary.json"))["results"]["extra"]["failures"]
rows = list(csv.DictReader(open(night + "/points.csv")))
samba = {(p["point"], p["repeat"]): p for p in rows if p["target"] == "samba"}
knfsd = {(p["point"], p["repeat"]): p for p in rows if p["target"] == "knfsd"}
sys.exit(not (failures
              and all(re.fullmatch(r"(.+: incomplete, )?start dittofs r\d+: refused", f) for f in failures)
              and {p["area"] for p in samba.values()} == set(COMPARISONS["smb"]["areas"])
              and all(float(samba.get((n, r), {"value": 0})["value"]) > 0 for n, _ in samba for r in repeats)
              and {p["area"] for p in knfsd.values()} == set(COMPARISONS["nfs"]["areas"])
              and all(float(knfsd.get((n, r), {"value": 0})["value"]) > 0 for n, _ in knfsd for r in repeats)))' \
            "$NIGHT" "$REPEATS" "$HERE"; then
            rc=3
        fi
    fi
    # decision: a night that exits 3, DittoFS's SMB start refused at the known failure and
    # both baselines measured in every area, is the failure the perf-night cell excuses
    # (#7230). Its post is score.py's whole summary, the NFS comparison's areas, flags and
    # failures with it, under a warning line that names the refusal. The alert stays
    # score.py's when the night carries a flag, so an NFS regression opens or extends the
    # alert as on any night; with no flag it is known, which leaves the alert as it stands,
    # since the refusal itself is no news while the entry stands.
    if test "$rc" -eq 3; then
        { echo ":warning: Nightly performance: DittoFS's SMB start refused at the known failure (#7230) — the node's SMB adapter negotiates no dialect the kernel client accepts until RFC 22 lands; the SMB comparison has no DittoFS figure tonight"
          cat "$NIGHT/slack.txt"; } >"$NIGHT/slack.known" && mv "$NIGHT/slack.known" "$NIGHT/slack.txt"
        python3 -c 'import json, sys; sys.exit(bool(json.load(open(sys.argv[1]))["results"]["extra"]["flags"]))' "$NIGHT/summary.json" &&
            echo known >"$NIGHT/alert"
    fi
    test "$CALIBRATION" = yes || test "$SMOKE" = yes || "$HERE/night.sh" post "$NIGHT"
    test -z "${DT_OUT:-}" || cp "$NIGHT/summary.json" "$NIGHT/slack.txt" "$DT_OUT/"
    log "end ($rc): $(head -1 "$NIGHT/slack.txt")"
    exit "$rc"
}
STARTED="" STATE="" LOCKED=""
trap finish EXIT

# Results and fetched trees older than 30 days go (the tree in use was touched as it started).
find "$WORK" -mindepth 1 -maxdepth 1 -type d \( -name '20??-??-??*' -o -name 'smoke-*' \) -mtime +30 -exec rm -rf {} +
find "$WORK/harness" -mindepth 1 -maxdepth 1 -type d -mtime +30 -exec rm -rf {} + 2>/dev/null || true

exec 9<"$LOCK"
if ! flock -w "${LOCK_WAIT:-1800}" 9; then
    printf 'lock\t-\t-\tskipped\t0\n' >>"$NIGHT/steps.tsv"
    log "not run: $LOCK stayed locked"
    exit 75
fi
LOCKED=yes
reclaim_competitors
step build - - 900 || true
host_state before
STATE=yes

DAY=$(($(date +%s) / 86400))
# bigwrite's time box: its own, since one box for all steps sized it for reads. The bytes it
# writes are the points' sum, so at a floor throughput — a target slower than this is a finding,
# not a reason to cut the step short —
FLOOR_MIBS="${FLOOR_MIBS:-100}"
# the box is their sum over the floor, with slack for the drop_caches syncs and the deletes, and
# a start's box for each point's restart.
# Any positive whole floor goes: a slow host may raise its box with a smaller one.
[[ $FLOOR_MIBS =~ ^[1-9][0-9]*$ ]] || { log "FLOOR_MIBS='$FLOOR_MIBS' is not a floor in MiB/s; using 100"; FLOOR_MIBS=100; }
BIGWRITE_BOX=900
if test "$SMOKE" = no; then
    _sum=0 _points=0
    for _point in $BIG_LIST; do
        if [[ $_point =~ ^[1-9][0-9]{0,5}[kmgKMG]:[1-9][0-9]{0,1}$ ]]; then
            _size="${_point%%:*}"
            _sum=$((_sum + ${_point##*:} * $(tobytes "${_size,,}") / 1048576))
            _points=$((_points + 1))
        else
            # bigwrite itself fails this entry; the box says so here too, so a night whose
            # numbers disagree has the reason in its log.
            log "bigwrite: bad point '$_point' left out of the box sum (want <size>[kmg]:<threads>)"
        fi
    done
    BIGWRITE_BOX=$((_sum / FLOOR_MIBS + 900 + _points * START_BOX))
fi
export BIGWRITE_BOX
BIG_LIST_FULL="${BIG_LIST_FULL:-$BIG_LIST}"
COMPACT_BIG_LIST="$(big_list)"
THREADS_LIST_FULL="${THREADS_LIST_FULL:-$THREADS_LIST}"
BS_LIST_FULL="${BS_LIST_FULL:-$BS_LIST}"
RW_LIST_FULL="${RW_LIST_FULL:-$RW_LIST}"
FILE_SETS_FULL="${FILE_SETS_FULL:-$FILE_SETS}"
if test -x "$WORK/build/bin/dfs"; then
    for repeat in $(seq "$REPEATS"); do
        # Within each comparison the targets take turns going first; the core comparisons keep
        # `nfs` first so a deadline cut lands on the compact or competitor work.
        read -ra pairs <<<"$COMPARISONS"
        # The core comparisons run first, so their DittoFS result directory is the one every
        # competitor at that version scores against.
        _core=() _other=()
        for _p in "${pairs[@]}"; do
            case "$_p" in
            smb | nfs | nfs-v41) _core+=("$_p") ;;
            *) _other+=("$_p") ;;
            esac
        done
        # `nfs` stays first: a deadline cut must land on the compact or competitor work, not
        # on the banded v3 figure.
        _core_sorted=()
        for _p in nfs smb nfs-v41; do
            case " ${_core[*]} " in *" $_p "*) _core_sorted+=("$_p") ;; esac
        done
        pairs=("${_core_sorted[@]}" "${_other[@]}")
        for pair in "${pairs[@]}"; do
            # Every comparison runs with its own DittoFS target and its own step set. A
            # competitor scores the compact set at both versions, so a night of one system
            # fits beside the full NFS comparison; the core NFS comparison keeps the full one.
            case "$pair" in
            smb) order=(dittofs samba); steps="matrix mailbox files"; COMPACT=no ;;
            nfs) order=(dittofs-nfs knfsd); steps="matrix files bigwrite"; COMPACT=no ;;
            nfs-v41) order=(dittofs-nfs-v41 knfsd-v41); steps="matrix files bigwrite"; COMPACT=yes ;;
            ganesha) order=(dittofs-nfs ganesha); steps="matrix files bigwrite"; COMPACT=yes ;;
            ganesha-v41) order=(dittofs-nfs-v41 ganesha-v41); steps="matrix files bigwrite"; COMPACT=yes ;;
            juicefs) order=(dittofs-nfs juicefs); steps="matrix files bigwrite"; COMPACT=yes ;;
            juicefs-v41) order=(dittofs-nfs-v41 juicefs-v41); steps="matrix files bigwrite"; COMPACT=yes ;;
            rclone) order=(dittofs-nfs rclone); steps="matrix files bigwrite"; COMPACT=yes ;;
            rclone-v41) order=(dittofs-nfs-v41 rclone-v41); steps="matrix files bigwrite"; COMPACT=yes ;;
            s3fs) order=(dittofs-nfs s3fs); steps="matrix files bigwrite"; COMPACT=yes ;;
            s3fs-v41) order=(dittofs-nfs-v41 s3fs-v41); steps="matrix files bigwrite"; COMPACT=yes ;;
            esac
            # Within a comparison the two targets take turns going first.
            test $(((DAY + repeat) % 2)) -eq 1 || order=("${order[1]}" "${order[0]}")
            # A smoke run keeps the operator's lists: its tiny sizes are what make the
            # points runnable in minutes, and a compact set cannot name them.
            test "$SMOKE" = no || COMPACT=no
            export COMPACT
            if test "$COMPACT" = yes; then
                # Compact pairs default to the points the core NFS run holds too, so the shared
                # DittoFS directory has them; an explicit BIG_LIST is run as given on both sides.
                export BIG_LIST="$COMPACT_BIG_LIST" THREADS_LIST="1 8" BS_LIST="4k 1m" \
                    RW_LIST="read randread write randwrite" FILE_SETS="4k 64k 1792k"
            else
                # The core NFS comparison keeps 1 and 8 threads: a competitor reuses its
                # result directory, and the compact set needs both.
                if test "$pair" = nfs && test "$SMOKE" = no; then
                    for _th in 1 8; do
                        case " $THREADS_LIST_FULL " in *" $_th "*) ;; *) THREADS_LIST_FULL="$THREADS_LIST_FULL $_th" ;; esac
                    done
                    export THREADS_LIST="$THREADS_LIST_FULL"
                    # A competitor reuses this directory: add any compact points the list lacks.
                    for _bp in $COMPACT_BIG_LIST; do
                        case " $BIG_LIST_FULL " in *" $_bp "*) ;; *) BIG_LIST_FULL="$BIG_LIST_FULL $_bp" ;; esac
                    done
                    case " $BS_LIST_FULL " in *" 4k "*) ;; *) BS_LIST_FULL="$BS_LIST_FULL 4k" ;; esac
                    case " $BS_LIST_FULL " in *" 1m "*) ;; *) BS_LIST_FULL="$BS_LIST_FULL 1m" ;; esac
                    for _rw in read randread write randwrite; do
                        case " $RW_LIST_FULL " in *" $_rw "*) ;; *) RW_LIST_FULL="$RW_LIST_FULL $_rw" ;; esac
                    done
                    for _fs in 4k 64k 1792k; do
                        case " $FILE_SETS_FULL " in *" $_fs "*) ;; *) FILE_SETS_FULL="$FILE_SETS_FULL $_fs" ;; esac
                    done
                else
                    export THREADS_LIST="$THREADS_LIST_FULL"
                fi
                export BIG_LIST="$BIG_LIST_FULL" BS_LIST="$BS_LIST_FULL" RW_LIST="$RW_LIST_FULL" FILE_SETS="$FILE_SETS_FULL"
            fi
            if test "$SMOKE" = no; then
                _sum=0 _points=0
                for _point in $BIG_LIST; do
                    [[ $_point =~ ^[1-9][0-9]{0,5}[kmgKMG]:[1-9][0-9]{0,1}$ ]] || continue
                    _sum=$((_sum + ${_point##*:} * $(tobytes "${_point%%:*}") / 1048576))
                    _points=$((_points + 1))
                done
                BIGWRITE_BOX=$((_sum / FLOOR_MIBS + 900 + _points * START_BOX))
                export BIGWRITE_BOX
            fi
            for target in "${order[@]}"; do
                # One DittoFS run feeds every comparison at its version: the core comparison
                # measured it first, and a competitor scores that same result directory.
                case "$target" in
                dittofs-nfs | dittofs-nfs-v41)
                    if test -d "$NIGHT/r$repeat/$target"; then
                        log "$target: reusing this repeat's DittoFS run for $pair"
                        continue
                    fi
                    ;;
                esac
                # The trim runs only while it and a step's worth of night fit: a trim this near
                # the deadline spends its 300 s and the reserve's cleanup window with it.
                test "$SMOKE" = yes || test $((DEADLINE - RESERVE - $(date +%s))) -lt 360 || timeout 300 fstrim -v "$DATA" || true
                # The NFS client caches file data where SMB's cache=none does not, so the NFS
                # matrix runs go direct, reads and writes alike: they score the servers, not
                # the page cache.
                MATRIX_DIRECT=no
                test "$pair" = smb || export MATRIX_DIRECT=yes
                export DIR="$MNT/$target" RES="$NIGHT/r$repeat/$target" PASSWORD
                PASSWORD="$(secret)"
                rm -rf "${DATA:?}/$target" "$RUN"
                # The v4.1 personality stores in the same data directory as the v3 one.
                test "$target" != dittofs-nfs-v41 || rm -rf "${DATA:?}/dittofs-nfs"
                STARTED="$target"
                if step start "$target" "$repeat" "$START_BOX" "$target"; then
                    for s in $steps; do
                        # The posture holds for a step or refuses it: a bind that widens
                        # mid-run never finishes a night exposed.
                        assert_target_loopback "$target" || { log "$target: loopback posture broken; stopping its steps"; printf '%s\t%s\t%s\tposture\t0\n' "$s" "$target" "$repeat" >>"$NIGHT/steps.tsv"; break; }
                        box="$BOX"
                        test "$s" != bigwrite || box="$BIGWRITE_BOX"
                        step "$s" "$target" "$repeat" "$box" || true
                    done
                fi
                stop "$target"
            done
        done
    done
fi
