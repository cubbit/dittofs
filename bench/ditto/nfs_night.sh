#!/usr/bin/env bash
# The NFS end-to-end night on the dedicated host (RFC 20 section 6.10): DittoFS's NFS adapter
# against the kernel's NFS server, each serving one share on loopback from the host's data drive,
# one after the other, their order swapped from one date to the next. night.sh's own start brings
# each up, as for its NFS comparison, mounted over NFSv3; the kernel's server is then restarted to
# serve NFSv4.1 beside 3. On each target, every step in its own time box:
#   smallops    GETATTR and LOOKUP per second, by nfsops (bench/ditto/nfsops) with DEPTH calls in
#               flight on each connection, on one connection and on NODE_CONNS: the scripted
#               client, since a kernel mount's attribute cache answers most small calls itself
#   latency     nfsops's 4 KiB WRITE probe, its 99th percentile, while a second connection keeps
#               DEPTH writes in flight, and how many of those a second are answered: both writing
#               in order over a file each, then again at random offsets
#   throughput  fio, 1 MiB sequential read and write, direct, 4 threads, on an NFSv3 and an
#               NFSv4.1 mount, each with nconnect 1 and 4, one mount at a time, since the client
#               shares one set of connections among a server's mounts
#   untar       a tar of UNTAR small files extracted onto the NFSv4.1 mount, timed to its sync
# score.py scores the run as its one comparison, nfs-night, against the run's own 7-day medians,
# apart from night.sh's figures: tracked, never gated, a flag fails nothing.
#
#   dt run --tier nightly --place dedicated   on the dedicated host, as the nfs-night suite
#   SMOKE=yes nfs_night.sh                    one short pass of each step, a few minutes
#
# The tree it sits in is what runs: dfs and nfsops are built from its HEAD, the commit the night
# records.
# Environment: CALIBRATION, SMOKE, STOP_AFTER, LOCK, PERF_DATA, PERF_MNT, PERF_WORK, MIN_FREE_GB
# and DT_OUT as night.sh reads them, and LOCK_WAIT, the seconds it waits for the lock (default
# 600, which count in the cell's timeout). A step that fails, times out or is skipped, or a night
# without its figure, exits 1; a run that never takes the lock exits 75.
# Results: PERF_WORK/nfs/<date>/ (a smoke run: smoke-<date>-<time>/), kept 30 days.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="${REPO:-$(git -C "$HERE" rev-parse --show-toplevel)}"
WORK="${PERF_WORK:-/var/tmp/dittofs-perf}"
DATA="${PERF_DATA:-/srv/perf/data}"
MNT="${PERF_MNT:-/srv/perf/mnt}"
LOCK="${LOCK:-/var/tmp/dittofs-scenarios}"
NIGHTS="$WORK/nfs" # its runs, history and band, beside night.sh's
PORT_NFS=18549     # night.sh's DittoFS NFS port
# night.sh's NFSv3 options; NFSv4.1's are the same where they apply.
NFS3_OPTS=vers=3,tcp,mountproto=tcp,nolock,sec=sys,rsize=1048576,wsize=1048576,nosuid,nodev
NFS41_OPTS=vers=4.1,sec=sys,rsize=1048576,wsize=1048576,nosuid,nodev
# decision: DEPTH is half of RFC 20 section 6.3's cap of 64 requests in flight on a connection, the
# most one client's connection can hold, so the latency probe's second client holds half the
# request budget a client reaches; the small operations keep the same depth. Withdraw it if the
# cap moves or the node's budget comes to bind first.
DEPTH=32 NODE_CONNS=8
CALIBRATION="${CALIBRATION:-no}"
SMOKE="${SMOKE:-no}"
if test "$SMOKE" = yes; then
    : "${BOX:=300}" "${RUNTIME:=3}" "${RAMP:=1}" "${FILE_SIZE:=64m}" "${UNTAR:=2000}"
fi
test "$CALIBRATION" = no || : "${REPEATS:=3}"
: "${REPEATS:=1}" "${BOX:=900}" "${RUNTIME:=20}" "${RAMP:=5}" "${FILE_SIZE:=1g}" "${UNTAR:=10000}"
export HERE WORK DATA MNT NIGHTS RUNTIME RAMP FILE_SIZE UNTAR DEPTH NODE_CONNS

log() { echo "$(date '+%F %T') $*"; }
secret() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }
listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
# shellcheck source=unmount.sh
. "$HERE/unmount.sh"

# The steps run in time boxes as this script again, nfs_night.sh STEP TARGET, which reads the
# target's mount point from DIR and its results directory from RES.

# build: dfs and its tools by night.sh's build, which records the commit it builds in the night's
# commit file, then nfsops from an archive of that same commit.
build() {
    local src="$WORK/build/nfsops-src"
    "$HERE/night.sh" build
    mkdir -p "$src"
    git -C "$REPO" archive "$(cat "$NIGHT/commit")" | tar -x -C "$src"
    cd "$src"
    CGO_ENABLED=0 GOFLAGS=-buildvcs=false GOTOOLCHAIN=auto GOPATH="$WORK/go" GOMODCACHE="$WORK/go/mod" \
        GOCACHE="$WORK/go/build" go build -o "$WORK/build/bin/nfsops" ./bench/ditto/nfsops
    rm -rf "$src"
}

# start TARGET: night.sh's start of TARGET, its NFSv3 mount taken away again, since the steps
# mount it their own way.
start() {
    "$HERE/night.sh" start "$1"
    umount "$DIR"
    test "$1" != knfsd || serve_v41
}

# serve_v41: the kernel's server, which night.sh's start serves NFSv3 alone, restarted as that
# start runs it, with NFSv4.1 beside 3: every version the kernel lists but 3, 4 and 4.1 turned
# off, the kernel's list read back, its port checked loopback again, and the grace period of a v4
# start waited out, so a mount's first OPEN is not held off. The export, with night.sh's options,
# becomes the root of the v4 namespace (fsid=0), so a v4.1 mount names / and no pseudo-root is
# built over the host's directories on the way to it: the export stays the one directory of the
# night's data.
#
# decision: night.sh stays as it is, its NFS comparison on NFSv3 alone; this night restarts the
# servers its start left. Withdraw it once night.sh's start serves 4.1 too.
serve_v41() {
    local v vers novers="" out
    rpc.nfsd 0
    exportfs -i -o rw,no_root_squash,no_subtree_check,secure,fsid=0 127.0.0.1:"$DATA/knfsd"
    for v in $(sed 's/[-+]//g' /proc/fs/nfsd/versions); do
        case "$v" in 3 | 4 | 4.1) ;; *) novers="$novers --no-nfs-version $v" ;; esac
    done
    # shellcheck disable=SC2086 # novers is a list of flags
    rpc.nfsd --host 127.0.0.1 --port 2049 --rdma=0 $novers --nfs-version 3 --nfs-version 4.1 --no-udp --grace-time 10 8
    vers="$(cat /proc/fs/nfsd/versions)"
    for v in $vers; do
        case "$v" in +3 | +4 | +4.1 | -*) ;; *) log "knfsd: serves ${v#+} beside 3 and 4.1 ($vers)" && return 1 ;; esac
    done
    case " $vers " in *" +3 "*" +4.1 "*) ;; *) log "knfsd: 3 or 4.1 is off ($vers)" && return 1 ;; esac
    out="$(ss -H -ltun 'sport = :2049')"
    if awk 'NF && $5 !~ /^(127\.|\[::1\]:)/ { wide = 1 } END { exit !wide }' <<<"$out"; then
        log "knfsd: 2049 listens wider than loopback: $out"
        return 1
    fi
    for _ in $(seq 30); do
        test "$(cat /proc/fs/nfsd/v4_end_grace)" != Y || return 0
        sleep 1
    done
    log "knfsd: still in its grace period"
    return 1
}

# server TARGET: the share as night.sh's start serves it, its path over NFSv3 and over NFSv4.1,
# where the kernel's export is the namespace's root, and its ports: DittoFS serves MOUNT on its
# NFS port, the kernel's mountd on the one it registered with rpcbind.
server() {
    case "$1" in
    dittofs-nfs) EXPORT=/perf EXPORT41=/perf PORT=$PORT_NFS MPORT=$PORT_NFS ;;
    knfsd) EXPORT="$DATA/knfsd" EXPORT41=/ PORT=2049 MPORT="$(rpcinfo -p 127.0.0.1 | awk '$1 == 100005 && $2 == 3 && $3 == "tcp" { print $4; exit }')" ;;
    esac
    test -n "$MPORT" || { log "$1: no MOUNT 3 registered with rpcbind"; return 1; }
}

# mount_as VERSION NCONNECT: the share on DIR over NFSv3 or NFSv4.1 (3 or 41) with NCONNECT
# connections, refused unless /proc/mounts shows that version, that count and 1 MiB transfers:
# anything else would measure another mount. A mount a killed step left goes first.
mount_as() {
    local src opts line vers="${1/41/4.1}"
    case "$1" in
    3) src=$EXPORT opts="$NFS3_OPTS,port=$PORT,mountport=$MPORT" ;;
    41) src=$EXPORT41 opts="$NFS41_OPTS,port=$PORT" ;;
    esac
    test "$2" = 1 || opts="$opts,nconnect=$2"
    umount -f "$DIR" 2>/dev/null || true
    mount -t nfs "127.0.0.1:$src" "$DIR" -o "$opts"
    line="$(grep " $DIR " /proc/mounts | tail -1)"
    echo "$line" >>"$RES/mounts.txt"
    case "$line" in *",vers=$vers,"*"rsize=1048576,wsize=1048576"*) ;; *) log "mounted as: $line" && return 1 ;; esac
    test "$2" = 1 || case "$line" in *",nconnect=$2,"*) ;; *) log "mounted as: $line" && return 1 ;; esac
}

nfsops() {
    "$WORK/build/bin/nfsops" -nfs "127.0.0.1:$PORT" -mount "127.0.0.1:$MPORT" -export "$EXPORT" \
        -depth "$DEPTH" -for "${RUNTIME}s" "$@"
}

smallops() {
    local op failed=0
    server "$1"
    mkdir -p "$RES/smallops"
    for op in getattr lookup; do
        nfsops -op "$op" -conns 1 >"$RES/smallops/$op-conn.json" || failed=1
        nfsops -op "$op" -conns "$NODE_CONNS" >"$RES/smallops/$op-node.json" || failed=1
    done
    return "$failed"
}

latency() {
    local failed=0
    server "$1"
    mkdir -p "$RES/latency"
    nfsops -op write >"$RES/latency/write-p99.json" || failed=1
    nfsops -op write -random >"$RES/latency/write-random-p99.json" || failed=1
    return "$failed"
}

# throughput: each mount's reads and writes, time based, over 4 files laid out on the first, so
# the direct writes overwrite rather than allocate, as the reads read what is there.
throughput() {
    local v n rw name out="$RES/throughput" failed=0
    server "$1"
    mkdir -p "$out"
    for v in 3 41; do
        for n in 1 4; do
            if ! mount_as "$v" "$n"; then
                failed=1
                umount "$DIR" 2>/dev/null || true
                continue
            fi
            if test ! -d "$DIR/seq"; then
                # shellcheck disable=SC2016 # $jobnum is fio's
                mkdir "$DIR/seq" && fio --name=layout --directory="$DIR/seq" --filename_format='bench.$jobnum' --size="$FILE_SIZE" \
                    --rw=write --bs=1m --numjobs=4 --ioengine=psync --end_fsync=1 \
                    --output-format=json --output="$RES/layout.json" || failed=1
            fi
            for rw in read write; do
                name="v$v-$rw-n$n"
                sync && echo 3 >/proc/sys/vm/drop_caches
                # shellcheck disable=SC2016
                fio --name="$name" --directory="$DIR/seq" --filename_format='bench.$jobnum' --size="$FILE_SIZE" \
                    --rw="$rw" --bs=1m --numjobs=4 --ioengine=psync --direct=1 --time_based --runtime="$RUNTIME" \
                    --ramp_time="$RAMP" --group_reporting --output-format=json --output="$out/$name.json" || failed=1
            done
            umount "$DIR" || failed=1
        done
    done
    return "$failed"
}

# untar: a tar of UNTAR files of 512 B to 8 KiB, 100 to a directory, made once beside the runs,
# extracted onto the NFSv4.1 mount with one connection, the files' metadata as tar sets it, and
# timed until a sync of the mount returns.
#
# decision: UNTAR is 10,000 files, a quarter of RFC 21's 40,000-file tree. On the dedicated host
# each file waits on flushes of the data drive, the kernel's export being sync, and neither
# server untarred 40,000 in its 900 s box: fewer than 44 files a second. At 15 a second 10,000
# still fit the box, and both targets' untars fit STOP_AFTER after the other steps.
untar() {
    local tar="$NIGHTS/untar-$UNTAR.tar" t0
    server "$1"
    mkdir -p "$RES/untar"
    if test ! -s "$tar"; then
        python3 - "$tar.tmp" "$UNTAR" <<'TREE'
import io, random, sys, tarfile
path, n = sys.argv[1], int(sys.argv[2])
rnd, sizes = random.Random(0), (512, 2048, 4096, 8192)
with tarfile.open(path, "w") as tar:
    for i in range(n):
        data = rnd.randbytes(sizes[i % len(sizes)])
        info = tarfile.TarInfo(f"d{i // 2000:02d}/d{i // 100 % 20:02d}/f{i:05d}")
        info.size, info.mode, info.mtime = len(data), 0o644, 1700000000
        tar.addfile(info, io.BytesIO(data))
TREE
        mv "$tar.tmp" "$tar"
    fi
    mount_as 41 1
    mkdir "$DIR/untar"
    t0="$EPOCHREALTIME"
    tar -xf "$tar" -C "$DIR/untar"
    sync -f "$DIR/untar"
    awk -v a="$t0" -v b="$EPOCHREALTIME" 'BEGIN { printf "untar-wall\t%.3f\n", b - a }' >"$RES/untar/wall.tsv"
    umount "$DIR"
}

# stop TARGET: unmounts it, stops its server as night.sh's stop does and empties its data. The
# kernel's server goes only on this boot's claim of it, which night.sh's start writes; its export
# goes whatever the claim, since a run killed at its timeout skips this and leaves it.
stop() {
    local pid owned mp
    force_unmount "$MNT/$1"
    case "$1" in
    dittofs-nfs)
        # SIGKILL, as night.sh's: a graceful stop would wait for uploads that never happen.
        pid="$(cat "$RUN/pid" 2>/dev/null || true)"
        test -z "$pid" || kill -KILL -- "-$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
        pkill -KILL -f -- "--config $RUN/config.yaml" 2>/dev/null || true
        for _ in $(seq 50); do
            pgrep -f -- "--config $RUN/config.yaml" >/dev/null || break
            sleep 0.2
        done
        test -z "$pid" || ss -K state established "( sport = :$PORT_NFS )" >/dev/null 2>&1 || true
        ;;
    knfsd)
        owned="$(cat "$WORK/knfsd-owned" 2>/dev/null || true)"
        if test -n "$owned" && test "$owned" = "$(cat /proc/sys/kernel/random/boot_id)"; then
            mp="$(cat "$WORK/knfsd-mountd.pid" 2>/dev/null || true)"
            if test -n "$mp" && grep -qa rpc.mountd "/proc/$mp/cmdline" 2>/dev/null; then
                kill -TERM "$mp" 2>/dev/null || true
            fi
            : >"$WORK/knfsd-mountd.pid"
            for _ in 1 2 3 4 5; do
                rpc.nfsd 0 2>/dev/null || true
                listening 2049 || break
                sleep 1
            done
            ss -K state established '( sport = :2049 )' >/dev/null 2>&1 || true
            listening 2049 || rm -f "$WORK/knfsd-owned" "$WORK/knfsd-mountd.pid"
        fi
        exportfs -u 127.0.0.1:"$DATA/knfsd" 2>/dev/null || true
        ;;
    esac
    rm -rf "${DATA:?}/$1" "$RUN"
    STARTED=""
}

case "${1:-}" in
build | start | smallops | latency | throughput | untar) "$@"; exit ;;
"") ;;
*) echo "usage: nfs_night.sh" >&2; exit 2 ;;
esac

test "$(id -u)" -eq 0 || { echo "nfs_night.sh: run it as root" >&2; exit 2; }
test -d "$LOCK" || { echo "nfs_night.sh: no lock directory $LOCK" >&2; exit 2; }
# The hard stop counts from the start, the lock's wait included, so a run never outlasts its cell.
DEADLINE=$(($(date +%s) + ${STOP_AFTER:-2400}))
RESERVE=120 # what the hard stop leaves for the cleanup and the summary
NIGHT="$NIGHTS/$(date +%F)"
test "$SMOKE" = no || NIGHT="$NIGHTS/smoke-$(date +%F-%H%M%S)"
test ! -e "$NIGHT" || NIGHT="$NIGHTS/$(date +%F-%H%M%S)"
mkdir -p "$NIGHT"
# night.sh's build and start read these: the night's directory, the run's state and this tree's
# HEAD, under the same work, data and mount directories.
export NIGHT RUN="$NIGHTS/run" REPO DEVELOP=HEAD PERF_WORK="$WORK" PERF_DATA="$DATA" PERF_MNT="$MNT"
date +%s >"$NIGHT/started"
git -C "$REPO" rev-parse HEAD >"$NIGHT/harness"
echo nfs-night >"$NIGHT/comparisons"
echo "nfs_night.sh: $NIGHT"
exec >>"$NIGHT/night.log" 2>&1
log "start: calibration $CALIBRATION, smoke $SMOKE, $REPEATS repeat(s), hard stop $(date -d "@$DEADLINE" '+%F %T')"
printf 'step\ttarget\trepeat\tstatus\tseconds\n' >"$NIGHT/steps.tsv"

# step NAME TARGET REPEAT BOX: runs nfs_night.sh NAME TARGET in a time box cut to end before the
# hard stop, and records it in steps.tsv as night.sh's step does: ok, fail, timeout or skipped.
step() {
    local name="$1" target="$2" repeat="$3" box="$4" left status=ok rc=0 t0="$EPOCHREALTIME"
    left=$((DEADLINE - RESERVE - $(date +%s)))
    if test "$left" -lt 60; then
        status=skipped
    else
        test "$box" -le "$left" || box="$left"
        log "$name $target r$repeat: box ${box}s"
        timeout --kill-after=30 "$box" "$HERE/nfs_night.sh" "$name" "$target" || rc=$?
        case "$rc" in 0) ;; 124 | 137) status="timeout" ;; *) status=fail ;; esac
    fi
    awk -v OFS='\t' -v n="$name" -v t="$target" -v r="$repeat" -v s="$status" -v a="$t0" -v b="$EPOCHREALTIME" \
        'BEGIN { print n, t, r, s, sprintf("%.1f", b - a) }' >>"$NIGHT/steps.tsv"
    log "$name $target r$repeat: $status"
    test "$status" = ok
}

# finish: stops what runs, scores the night and exits 1 for a failure in its summary, which lists
# every step not ok, or for a night without its figure. Only a run that took the lock stops
# servers or removes the build and the run's state: until it does, they are the lock holder's.
finish() {
    local rc=$?
    set +e
    if test -n "$LOCKED"; then
        test -z "$STARTED" || stop "$STARTED"
        rm -rf "$WORK/build" "$RUN"
    fi
    if python3 "$HERE/score.py" "$NIGHT" "$REPO" >"$NIGHT/slack.txt"; then
        if test "$SMOKE" = no && test -s "$NIGHT/points.csv"; then
            test -s "$NIGHTS/trend.csv" || head -1 "$NIGHT/points.csv" >"$NIGHTS/trend.csv"
            tail -n +2 "$NIGHT/points.csv" >>"$NIGHTS/trend.csv"
        fi
        test "$rc" -ne 0 || python3 -c 'import json, sys; e = json.load(open(sys.argv[1]))["results"]["extra"]; sys.exit(not e["figures"] or any(f["score"] is None for f in e["figures"].values()) or bool(e["failures"]))' "$NIGHT/summary.json" || rc=1
    else
        echo ":x: NFS end-to-end night: scoring failed, see $NIGHT/night.log" >"$NIGHT/slack.txt"
        test "$rc" -ne 0 || rc=1
    fi
    test -z "${DT_OUT:-}" || cp "$NIGHT/summary.json" "$NIGHT/slack.txt" "$DT_OUT/"
    log "end ($rc): $(head -1 "$NIGHT/slack.txt")"
    exit "$rc"
}
STARTED="" LOCKED=""
trap finish EXIT

find "$NIGHTS" -mindepth 1 -maxdepth 1 -type d \( -name '20??-??-??*' -o -name 'smoke-*' \) -mtime +30 -exec rm -rf {} +

exec 9<"$LOCK"
if ! flock -w "${LOCK_WAIT:-600}" 9; then
    printf 'lock\t-\t-\tskipped\t0\n' >>"$NIGHT/steps.tsv"
    log "not run: $LOCK stayed locked"
    exit 75
fi
LOCKED=yes
# What a run killed at its timeout left, which skipped its trap: its mounts, its servers and the
# kernel's export.
stop dittofs-nfs
stop knfsd
step build - - 900 || true
STEPS="smallops latency throughput untar"
DAY=$(($(date +%s) / 86400))
if test -x "$WORK/build/bin/nfsops"; then
    for repeat in $(seq "$REPEATS"); do
        # The targets take turns going first, from one date to the next and, calibrating, from
        # one repeat to the next.
        order=(dittofs-nfs knfsd)
        test $(((DAY + repeat) % 2)) -eq 1 || order=(knfsd dittofs-nfs)
        for target in "${order[@]}"; do
            export DIR="$MNT/$target" RES="$NIGHT/r$repeat/$target" PASSWORD
            PASSWORD="$(secret)"
            rm -rf "${DATA:?}/$target" "$RUN"
            STARTED="$target"
            if step start "$target" "$repeat" 420; then
                for s in $STEPS; do
                    step "$s" "$target" "$repeat" "$BOX" || true
                done
            fi
            stop "$target"
        done
    done
fi
