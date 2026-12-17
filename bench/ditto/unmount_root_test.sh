#!/usr/bin/env bash
# force_unmount (unmount.sh) against the kernel's own NFS server and client, as a bench teardown
# meets them: a hard NFSv3 mount of a knfsd export on 127.0.0.1, with the night's mount options,
# a writer whose dirty pages the client still holds, a reader that keeps a file open, and the
# server stopped. It passes when force_unmount returns within its bound, the mount is gone, its
# client reads as shut down, and both the writer, killed, and a sync then end within BOUND
# seconds instead of waiting on the dead server in D state.
#
# Then, with the reader still holding its file on the shut-down, detached superblock, it starts
# the server again, mounts the same export with the same options at a second mount point and
# records, on lines starting "reuse:", what that mount gets: its superblock beside the first
# one's, the client's volume and server lists, its shutdown state, and whether a write and a
# read on it work, before and after the reader lets go. Those lines fail nothing.
#
# The server, its rpcbind, its export table and both mounts live in a network and mount
# namespace of the test's own, so the host's port 2049, NFS server, rpcbind and mount table are
# never touched: the namespace mounts its own nfsd file system, and its own sysfs, where
# /sys/fs/nfs shows only the namespace's NFS clients. The host's NFS state is read before and
# after, and a change fails the test.
#
# It needs root, the kernel's NFS server and client, unshare, ip, mount, rpcbind, knfsd's tools
# and mount.nfs, an NFS client with the shutdown file, and /proc of its own PID namespace; without
# one it says which and exits 75, which dt reports as a command that ran nothing. Run by a user
# other than root, as a queued job is, it first runs itself under sudo -n with --can-sudo, which
# only checks that it is root, then again under sudo -n with no arguments for the test; when sudo
# refuses the check, it exits 75. On every exit it shuts down, kills and unmounts what it started,
# then stops its servers, and fails if anything of its own is left.
#
# A sudoers rule that lets a user run only this script names its path alone, which allows both
# commands. A rule that pins the arguments has to allow --can-sudo and no arguments: one that
# allows --can-sudo alone passes the check, and the run then fails with sudo's exit status 1.
# Either rule gives that user root through what root runs here. That is this script, unmount.sh,
# which it sources, and every directory above them, which must all be owned by root and not
# writable by the user; a user's own clone or a queued job's checkout is the user's. It is also
# every bare command the script runs, which root finds through sudo's PATH: safe under env_reset
# with a secure_path, not with a directory the user can write on that PATH.
#
# The --in-namespace part runs only as the run below starts it: in new network and mount
# namespaces, which neither PID 1 nor its parent is in, with root as that parent. It refuses when
# it cannot read those. That keeps a stray call off the caller's /run and network. It is no
# boundary against a user who can change the files above, nor against a caller already in private
# network and mount namespaces whose parent is or becomes a root process outside them, as when its
# own parent exits and a root reaper adopts it, if sudo runs the command in its own process instead
# of as its child: the part then runs in those namespaces.
#
# Usage: bench/ditto/unmount_root_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SELF="$HERE/${BASH_SOURCE[0]##*/}"
# shellcheck source=unmount.sh
. "$HERE/unmount.sh"

SECS=5     # force_unmount's bound on each forced unmount
BOUND=30   # seconds the killed writer, the sync and the reader get to end
# Two forced unmounts, each with its KILL after the grace force_unmount gives, then the lazy one.
FU_BOUND=$((2 * (SECS + UNMOUNT_KILL_AFTER) + 10))
# night.sh's NFSv3 options, hard as they are by default.
OPTS=vers=3,tcp,mountproto=tcp,nolock,sec=sys,rsize=1048576,wsize=1048576,nosuid,nodev,hard
EXIT_NOT_RUN=75
FAILURES=0

TMP="" EXPORT="" M1="" M2="" DEV1="" DEV2="" W="" H="" S="" MOUNTD="" RPCBIND="" NFSD_OURS=""
BG=()

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }
note() { echo "note: $*"; }
reuse() { echo "reuse: $*"; }
skip() { echo "SKIP: $1"; exit "$EXIT_NOT_RUN"; }

listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

# state PID: the process's state letter (R, S, D, Z...), or nothing once it is gone.
state() { sed -E 's/^.*\) (.).*$/\1/' "/proc/$1/stat" 2>/dev/null; }
# running PID: whether PID has yet to exit; a zombie has.
running() { local s; s="$(state "$1")"; test -n "$s" && test "$s" != Z && test "$s" != X; }
# describe PID: its command, state and where in the kernel it waits.
describe() {
    echo "pid $1 ($(cat "/proc/$1/comm" 2>/dev/null)) state $(state "$1") in $(cat "/proc/$1/wchan" 2>/dev/null)"
    sed 's/^/    /' "/proc/$1/stack" 2>/dev/null | head -8
}

# wait_exit SECONDS PID...: waits, polling, until no PID is running; fails if one still is after
# SECONDS. The bound is the assertion: a process waiting on a dead server never ends by itself.
wait_exit() {
    local end=$((SECONDS + $1)) p busy
    shift
    while :; do
        busy=""
        for p in "$@"; do test -n "$p" && running "$p" && busy=1; done
        test -z "$busy" && return 0
        test "$SECONDS" -lt "$end" || return 1
        sleep 0.2
    done
}

# bounded SECONDS OUT CMD...: runs CMD in the background with its output in OUT, and gives its
# status if it ends within SECONDS, or 124 with CMD left running for the cleanup.
bounded() {
    local secs=$1 out=$2 pid
    shift 2
    "$@" >"$out" 2>&1 &
    pid=$!
    if wait_exit "$secs" "$pid"; then
        wait "$pid"
        return
    fi
    BG+=("$pid")
    return 124
}

# mounted_dev MNT: the major:minor of the mount on top of MNT, from the mount table, never a
# stat. The test's mount points carry no character the table escapes.
mounted_dev() { awk -v m="$1" '$5 == m { d = $3 } END { if (d == "") exit 1; print d }' /proc/self/mountinfo; }

# --- The host's side: root, the tools, the host's NFS state before and after, and the namespace.

# host_state: what of the host's NFS state the test must leave as it found it.
host_state() {
    echo "nfsd threads: $(cat /proc/fs/nfsd/threads 2>/dev/null || echo none)"
    echo "nfsd versions: $(cat /proc/fs/nfsd/versions 2>/dev/null || echo none)"
    echo "port 2049: $(listening 2049 && echo listening || echo free)"
    echo "rpcbind:"
    rpcinfo -p 127.0.0.1 2>/dev/null | sort
    echo "exports:"
    cat /var/lib/nfs/etab 2>/dev/null
    echo "NFS volumes:"
    cat /proc/fs/nfsfs/volumes 2>/dev/null
    echo "mounts under $TMP:"
    awk -v t="$TMP/" 'index($5, t) == 1 { print $5 }' /proc/self/mountinfo
}

if test "${1:-}" != --in-namespace; then
    if test "${1:-}" = --can-sudo; then
        test "$(id -u)" -eq 0
        exit
    fi
    if test "$(id -u)" -ne 0; then
        # The check runs this script itself, so sudo answers by its rule for the script, where
        # sudo -l would answer by its listpw setting.
        sudo -n "$SELF" --can-sudo >/dev/null 2>&1 ||
            skip "needs root, or sudo that runs this script without a password: it starts knfsd, exports a directory and mounts it"
        exec sudo -n "$SELF"
    fi
    for c in unshare ip mount rpcbind rpc.nfsd rpc.mountd exportfs mount.nfs rpcinfo setsid ps umount timeout; do
        command -v "$c" >/dev/null || skip "no $c on the PATH"
    done
    test -d /var/lib/nfs || skip "no /var/lib/nfs: knfsd's tools are not installed"
    # The test reads its processes' state from /proc, which must be this PID namespace's.
    { read -r PROC_PID _ </proc/self/stat; } 2>/dev/null
    test "${PROC_PID:-}" = "$$" || skip "/proc is not this PID namespace's own"
    modprobe nfsd 2>/dev/null || true
    modprobe nfs 2>/dev/null || true

    TMP="$(mktemp -d /var/tmp/unmount-root-test.XXXXXX)"
    host_state >"$TMP/host-before"
    # Private mounts, so nothing the namespace mounts reaches the host's mount table. No --fork:
    # the namespace part's parent is this run, which its guard checks.
    unshare --net --mount --propagation private -- "$SELF" --in-namespace "$TMP" &
    INNER=$!
    trap 'kill -TERM "$INNER" 2>/dev/null' INT TERM HUP
    # A wait cut short by a signal leaves the namespace's run going: wait again for its cleanup.
    while :; do
        wait "$INNER"
        rc=$?
        running "$INNER" || break
    done
    host_state >"$TMP/host-after"
    if ! changed="$(diff "$TMP/host-before" "$TMP/host-after")"; then
        echo "LEFTOVER: the host's NFS state changed:"
        echo "$changed"
        rc=1
    fi
    m="$(awk -v t="$TMP/" 'index($5, t) == 1 { print $5 }' /proc/self/mountinfo)"
    if test -n "$m"; then
        echo "LEFTOVER: host mounts under $TMP: $m"
        rc=1
    else
        rm -rf --one-file-system "$TMP"
    fi
    exit "$rc"
fi

# Only the run above starts this part, as its child, in the namespaces its unshare makes, which
# neither PID 1 nor that run, its parent and root, is in. Anywhere else its mounts would cover the
# caller's /run and its server would start on the caller's network. A sudo that runs the command
# in its own process leaves the caller's process as the parent, hence the parent's uid. It reads
# the real uid: a parent that holds root only as its effective uid, as a setuid helper does, is
# not that run. A link or a status it cannot read refuses too.
new_ns() {
    local me p1 pp
    me="$(readlink "/proc/self/ns/$1")" p1="$(readlink "/proc/1/ns/$1")" pp="$(readlink "/proc/$PPID/ns/$1")"
    test -n "$me" && test -n "$p1" && test -n "$pp" && test "$me" != "$p1" && test "$me" != "$pp"
}
if ! new_ns net || ! new_ns mnt || test "$(awk '/^Uid:/ { print $2 }' "/proc/$PPID/status" 2>/dev/null)" != 0; then
    echo "--in-namespace runs only as the test starts it: in new network and mount namespaces, which neither PID 1 nor its parent is in, with root as that parent" >&2
    exit 2
fi

# --- In the namespace: the test itself.

start_nfsd() {
    local v novers=()
    # Every version the kernel lists beside 3 is turned off, as night.sh does.
    # shellcheck disable=SC2013 # the file is one line of blank-separated versions, split on purpose
    for v in $(sed 's/[-+]//g' /proc/fs/nfsd/versions); do
        test "$v" = 3 || novers+=(--no-nfs-version "$v")
    done
    NFSD_OURS=1
    rpc.nfsd --host 127.0.0.1 --port 2049 --rdma=0 "${novers[@]}" --nfs-version 3 --no-udp --grace-time 10 8 || return 1
    for _ in $(seq 150); do listening 2049 && return 0; sleep 0.2; done
    return 1
}

stop_nfsd() {
    for _ in $(seq 50); do
        rpc.nfsd 0 2>/dev/null
        listening 2049 || return 0
        sleep 0.2
    done
    return 1
}

# stop PID: TERM first, so a server takes its registrations out of rpcbind, then KILL.
stop() {
    test -n "$1" && kill -0 "$1" 2>/dev/null || return 0
    kill -TERM "$1" 2>/dev/null
    wait_exit 5 "$1" || kill -KILL "$1" 2>/dev/null
    wait "$1" 2>/dev/null
}

# listed DEV: whether the NFS client still lists superblock DEV, which it does until the
# superblock's last holder lets go, mounted or not. The namespace's list holds its own alone.
listed() { test -n "$1" && awk -v d="$1" '$4 == d { f = 1 } END { exit !f }' /proc/fs/nfsfs/volumes 2>/dev/null; }

cleanup() {
    local rc=$? p d m left=() still=()
    trap '' INT TERM HUP
    # Every client of the namespace's server is shut down first, so nothing below waits on it.
    # The write is the cleanup's own, not unmount.sh's: a broken force_unmount must still clean up.
    for d in "$DEV1" "$DEV2"; do
        listed "$d" && test -e "/sys/fs/nfs/$d/shutdown" && echo 1 >"/sys/fs/nfs/$d/shutdown" &&
            note "cleanup: shut down the client of $d"
    done
    for p in "$W" "$H" "$S" "${BG[@]}"; do test -n "$p" && kill -KILL "$p" 2>/dev/null; done
    if ! wait_exit "$BOUND" "$W" "$H" "$S" "${BG[@]}"; then
        # The shutdown left a process waiting: a running server lets its hard retries end.
        if test -n "$NFSD_OURS" && ! listening 2049; then
            note "cleanup: a process still waits after the shutdown; starting the server again"
            start_nfsd || true
        fi
        wait_exit 60 "$W" "$H" "$S" "${BG[@]}"
    fi
    for p in "$W" "$H" "$S" "${BG[@]}"; do
        test -n "$p" || continue
        if running "$p"; then still+=("$(describe "$p")"); else wait "$p" 2>/dev/null; fi
    done
    for m in "$M2" "$M1"; do
        if test -z "$m" || ! mounted_dev "$m" >/dev/null; then continue; fi
        timeout -k 5 10 umount -f "$m" 2>/dev/null || umount -l "$m" 2>/dev/null || true
    done
    if test -n "$NFSD_OURS"; then stop_nfsd || true; fi
    stop "$MOUNTD"
    stop "$RPCBIND"
    # A superblock goes once its last holder does; give it the bound to go.
    for _ in $(seq $((BOUND * 5))); do
        { listed "$DEV1" || listed "$DEV2"; } || break
        sleep 0.2
    done

    test ${#still[@]} -eq 0 || left+=("processes still running: ${still[*]}")
    ! listed "$DEV1" || left+=("the first superblock, $DEV1, is still in /proc/fs/nfsfs/volumes")
    ! listed "$DEV2" || left+=("the second superblock, $DEV2, is still in /proc/fs/nfsfs/volumes")
    m="$(awk -v t="$TMP/" 'index($5, t) == 1 { print $5 }' /proc/self/mountinfo)"
    test -z "$m" || left+=("mounts under $TMP: $m")
    if test -n "$NFSD_OURS"; then
        test "$(cat /proc/fs/nfsd/threads 2>/dev/null || echo 0)" = 0 || left+=("nfsd threads: $(cat /proc/fs/nfsd/threads)")
        ! listening 2049 || left+=("port 2049 still listens")
    fi
    if test ${#left[@]} -gt 0; then
        printf 'LEFTOVER: %s\n' "${left[@]}"
        exit 1
    fi
    note "cleanup: nothing of the test's is left in its namespace"
    exit "$rc"
}

TMP=$2
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# The namespace's own loopback, rpcbind socket and state, export table, NFS server and view of
# /sys/fs/nfs; the mounts are private, so the host's stay as they are.
ip link set lo up || { fail "the namespace's loopback did not come up"; exit 1; }
mount -t tmpfs tmpfs /run || { fail "no tmpfs on /run in the namespace"; exit 1; }
mount -t tmpfs tmpfs /var/lib/nfs || { fail "no tmpfs on /var/lib/nfs in the namespace"; exit 1; }
# exportfs reads the export table before it writes it, and mountd its record of clients.
: >/var/lib/nfs/etab
: >/var/lib/nfs/rmtab
mount -t nfsd nfsd /proc/fs/nfsd || { fail "the namespace's nfsd file system did not mount"; exit 1; }
mount -t sysfs sysfs /sys || { fail "the namespace's sysfs did not mount"; exit 1; }
mount -t debugfs debugfs /sys/kernel/debug 2>/dev/null || true
test "$(cat /proc/fs/nfsd/threads)" = 0 || { fail "the namespace's NFS server is not idle: $(cat /proc/fs/nfsd/threads) threads"; exit 1; }

note "kernel $(uname -r); $(mount.nfs -V 2>&1 | head -1); the namespace's nfsd versions $(cat /proc/fs/nfsd/versions)"
note "vm.dirty_expire_centisecs $(cat /proc/sys/vm/dirty_expire_centisecs), dirty_background_bytes $(cat /proc/sys/vm/dirty_background_bytes), dirty_background_ratio $(cat /proc/sys/vm/dirty_background_ratio)"

# --- The server and the first mount.

EXPORT="$TMP/export" M1="$TMP/m1" M2="$TMP/m2"
mkdir -p "$EXPORT" "$M1" "$M2" "$TMP/out"
install -d /run/rpcbind
setsid rpcbind -f >"$TMP/out/rpcbind.log" 2>&1 </dev/null &
RPCBIND=$!
for _ in $(seq 150); do rpcinfo -p 127.0.0.1 >/dev/null 2>&1 && break; sleep 0.2; done
rpcinfo -p 127.0.0.1 >/dev/null 2>&1 || { fail "the namespace's rpcbind does not answer: $(cat "$TMP/out/rpcbind.log")"; exit 1; }
# fsid: the export needs no file system UUID, whatever /var/tmp sits on.
exportfs -i -o "rw,no_root_squash,no_subtree_check,secure,fsid=$((RANDOM * 32768 + RANDOM + 1))" "127.0.0.1:$EXPORT" ||
    { fail "exportfs refused $EXPORT"; exit 1; }
setsid rpc.mountd --foreground --no-nfs-version 2 --no-nfs-version 4 >"$TMP/out/mountd.log" 2>&1 </dev/null &
MOUNTD=$!
start_nfsd || { fail "rpc.nfsd did not start listening on 127.0.0.1:2049"; exit 1; }
for _ in $(seq 150); do
    rpcinfo -p 127.0.0.1 2>/dev/null | awk '$1 == 100005 && $2 == 3 && $3 == "tcp" { f = 1 } END { exit !f }' && break
    sleep 0.2
done

bounded 30 "$TMP/out/mount1" mount -t nfs -o "$OPTS" "127.0.0.1:$EXPORT" "$M1" ||
    { fail "the first mount: $(cat "$TMP/out/mount1"); mountd: $(cat "$TMP/out/mountd.log")"; exit 1; }
DEV1="$(mounted_dev "$M1")" || { fail "the first mount is not in the mount table"; exit 1; }
test -e "/sys/fs/nfs/$DEV1/shutdown" || skip "this NFS client has no shutdown file (/sys/fs/nfs/$DEV1/shutdown)"
note "the first mount: $DEV1 at $M1"

# The reader keeps a file open; the writer writes 32 MiB from the shell's own printf, opening its
# file once as its stdout and never closing it, since any close of a file with dirty pages
# flushes them (as would a stat of it), and then becomes a sleep that keeps it open.
echo held >"$M1/held"
sleep 600 3<"$M1/held" &
H=$!
bash -c 's="$(printf "%1048576s" "")"; exec >"$1" || exit 1
    for ((i = 0; i < 32; i++)); do printf "%s" "$s" || exit 1; done
    exec sleep 600' _ "$M1/dirty" &
W=$!
for _ in $(seq 300); do
    test "$(cat "/proc/$W/comm" 2>/dev/null)" = sleep && break
    running "$W" || break
    sleep 0.2
done
test "$(cat "/proc/$W/comm" 2>/dev/null)" = sleep || { fail "the writer did not finish its writes: $(describe "$W")"; exit 1; }
note "the writer wrote $(awk '$1 == "pos:" { print $2 }' "/proc/$W/fdinfo/1") bytes; $(grep -E '^(Dirty|Writeback):' /proc/meminfo | tr -s ' ' | paste -sd, -)"
if test -r "/sys/kernel/debug/bdi/$DEV1/stats"; then
    note "$(grep -E '^Bdi(Dirty|Reclaimable|Writeback|Written)' "/sys/kernel/debug/bdi/$DEV1/stats" | tr -s ' ' | paste -sd, -)"
fi

# --- The server goes, then the teardown.

stop_nfsd || { fail "rpc.nfsd 0 left 2049 listening"; exit 1; }
start=$SECONDS
bounded "$FU_BOUND" "$TMP/out/force_unmount" force_unmount "$M1" "$SECS"
rc=$?
took=$((SECONDS - start))
sed 's/^/    /' "$TMP/out/force_unmount"
if test "$rc" -eq 0; then
    ok "force_unmount returns with the server gone, in ${took}s (bound ${FU_BOUND}s)"
else
    fail "force_unmount with the server gone: still running after ${FU_BOUND}s"
fi
if mounted_dev "$M1" >/dev/null; then
    fail "the mount is still in the mount table after force_unmount"
else
    ok "the mount is gone from the mount table"
fi
got="$(cat "/sys/fs/nfs/$DEV1/shutdown" 2>/dev/null)"
if test "$got" = 1; then
    ok "the client of the mount it could not take reads as shut down"
else
    fail "the client of $DEV1 reads '$got' in its shutdown file, want 1"
fi

# The writer's last close and a sync, as the next teardown's drop_caches, each flush the dirty
# pages to the stopped server.
kill -KILL "$W"
sync &
S=$!
if wait_exit "$BOUND" "$W" "$S"; then
    wait "$W" 2>/dev/null
    wait "$S" 2>/dev/null
    ok "the killed writer and a sync end within ${BOUND}s"
else
    for p in "$W" "$S"; do running "$p" && fail "still running after ${BOUND}s: $(describe "$p")"; done
fi
d="$(ps -eo pid=,stat=,wchan:32=,args= | awk '$2 ~ /^D/')"
test -z "$d" || note "processes in D state on the host now:"$'\n'"$d"

# --- What a later mount of the same export gets while the reader holds the first superblock.

if test "$FAILURES" -gt 0; then
    note "the reuse check does not run after a failure above"
elif ! running "$H"; then
    fail "the reader exited before the reuse check: $(describe "$H")"
else
    reuse "kernel $(uname -r)"
    reuse "the reader $H holds $(readlink "/proc/$H/fd/3") on the first superblock, $DEV1, whose shutdown file reads $(cat "/sys/fs/nfs/$DEV1/shutdown")"
    start_nfsd || { fail "rpc.nfsd did not start listening again"; exit 1; }
    reuse "volumes before the second mount:"$'\n'"$(cat /proc/fs/nfsfs/volumes)"
    reuse "servers before the second mount:"$'\n'"$(cat /proc/fs/nfsfs/servers)"
    bounded 40 "$TMP/out/mount2" timeout -k 5 30 mount -t nfs -o "$OPTS" "127.0.0.1:$EXPORT" "$M2"
    rc=$?
    reuse "the second mount, same export and options: exit $rc $(cat "$TMP/out/mount2")"
    if DEV2="$(mounted_dev "$M2")"; then
        if test "$DEV2" = "$DEV1"; then
            reuse "the second mount is the first superblock, $DEV1"
        else
            reuse "the second mount is a new superblock, $DEV2, beside the first, $DEV1"
        fi
        reuse "the second superblock's shutdown file reads $(cat "/sys/fs/nfs/$DEV2/shutdown" 2>/dev/null)"
        reuse "volumes with both:"$'\n'"$(cat /proc/fs/nfsfs/volumes)"
        reuse "servers with both:"$'\n'"$(cat /proc/fs/nfsfs/servers)"
        for when in held released; do
            if test "$when" = released; then
                kill -KILL "$H"
                if wait_exit "$BOUND" "$H"; then
                    wait "$H" 2>/dev/null
                    reuse "the reader let go; volumes now:"$'\n'"$(cat /proc/fs/nfsfs/volumes)"
                else
                    fail "the reader, killed, still runs after ${BOUND}s: $(describe "$H")"
                    break
                fi
            fi
            bounded 30 "$TMP/out/write-$when" timeout -k 5 20 dd if=/dev/zero of="$M2/probe-$when" bs=4096 count=1 conv=fsync status=none
            rc=$?
            reuse "$when: a write and fsync on the second mount: exit $rc $(cat "$TMP/out/write-$when")"
            bounded 30 "$TMP/out/read-$when" timeout -k 5 20 cat "$M2/held"
            rc=$?
            reuse "$when: a read of held on the second mount: exit $rc $(cat "$TMP/out/read-$when")"
        done
        bounded 40 "$TMP/out/umount2" timeout -k 5 30 umount "$M2"
        rc=$?
        reuse "the second mount's plain unmount: exit $rc $(cat "$TMP/out/umount2")"
    else
        reuse "the second mount is not in the mount table"
    fi
fi

test "$FAILURES" -eq 0 || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
