#!/usr/bin/env bash
# The nightly performance run on a dedicated Linux host: DittoFS, built from develop, against a
# Samba baseline. Each serves one share over SMB on loopback, mounted by the kernel client with the
# same options (SMB 3.1.1, cache=none, signing on, encryption and compression off), one target after
# the other, never both at once. On each target, every step with its own time box:
#   matrix   fio: read and write, sequential and random, 4k, 64k and 1m blocks, 1, 2, 4 and 8
#            threads; buffered I/O; reads are time based, writes are one pass over each thread's
#            file and fsync it at its end
#   mailbox  the mailbox simulator (bench/workloads/mailbox) with 2, 8 and 16 users, scaled down
#   files    5,000 files of 4 KiB, 64 KiB and 1.75 MiB, created (each fsynced), then read back
# Each target starts after an fstrim of the data's file system, and the two take turns going first:
# one order on odd repeats, the other on even ones, swapped from one date to the next.
# score.py then compares the two targets point by point and writes the summary. Slack gets it
# through the scenarios' Slack library (test/scenarios/lib/slack.sh), same bot, same channel, as a
# reply in the day's thread: a night with a new flag or failure, or with any while no alert is open,
# shows in the channel too, and so does the first night with no flag and no failure after it; any
# other night stays in the thread. See post.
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
# A step that fails or times out, or a night that can't be scored, makes the exit status 1, so dt's
# cell fails; a flag is no failure, Slack gets it. A night whose only failure is DittoFS's start
# stopping at its share's mount, refused at the SMB negotiate, exits 3 instead, which known.yaml
# excuses (see finish).
# Results: /var/tmp/dittofs-perf/<date>/ (a smoke run: smoke-<date>-<time>/), kept 30 days.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
TREE="$(cd "$HERE/../.." && pwd)"                               # the scripts, jobs and reporting
REPO="${REPO:-$(git -C "$HERE" rev-parse --show-toplevel)}"     # the checkout git works in
WORK=/var/tmp/dittofs-perf      # results, the Go caches and the run's state; smb.conf names it too
DATA=/srv/perf/data             # the targets' data, emptied after each target
MNT=/srv/perf/mnt
# Ports. The API binds every address (it serves TLS), the SMB adapter and Samba loopback only. smb.conf holds PORT_SAMBA;
# PORT_DEAD is the block store endpoint nothing answers.
PORT_API=18480 PORT_DFS=18445 PORT_SAMBA=18446 PORT_DEAD=18409
MOUNT_OPTS=vers=3.1.1,cache=none,sign,uid=0,gid=0
PERF_USER="${PERF_USER:-dittofs-perf}"
LOCK="${LOCK:-/var/tmp/dittofs-scenarios}"
CALIBRATION="${CALIBRATION:-no}"
SMOKE="${SMOKE:-no}"

if test "$SMOKE" = yes; then
    : "${BOX:=600}" "${FILE_SIZE:=64m}" "${RUNTIME:=5}" "${RAMP:=1}" "${BS_LIST:=64k}" "${THREADS_LIST:=2}"
    : "${USERS_LIST:=2}" "${MAILBOX:=01-logon-outlook-start 04-search-reindex}" "${VHDX_SIZE:=64m}"
    : "${MAILBOX_RUNTIME:=10}" "${FILE_SETS:=4k}" "${FILES:=200}"
fi
test "$CALIBRATION" = no || : "${REPEATS:=3}"
: "${REPEATS:=1}" "${BOX:=3600}" "${FILE_SIZE:=512m}" "${RUNTIME:=30}" "${RAMP:=5}"
: "${RW_LIST:=read randread write randwrite}" "${BS_LIST:=4k 64k 1m}" "${THREADS_LIST:=1 2 4 8}"
: "${USERS_LIST:=2 8 16}" "${VHDX_SIZE:=512m}" "${MAILBOX_RUNTIME:=60}"
: "${MAILBOX:=01-logon-outlook-start 02-mail-flow 03-folder-resort 04-search-reindex 05-ost-full-sync 06-logoff-compaction}"
: "${FILE_SETS:=4k 64k 1792k}" "${FILES:=5000}"
export HERE PERF_USER SMOKE PORT_API PORT_DFS PORT_DEAD FILE_SIZE RUNTIME RAMP RW_LIST BS_LIST THREADS_LIST \
    USERS_LIST VHDX_SIZE MAILBOX_RUNTIME MAILBOX FILE_SETS FILES

log() { echo "$(date '+%F %T') $*"; }
secret() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }
drop_caches() { sync && echo 3 >/proc/sys/vm/drop_caches; }
listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
# wait_port PORT SECONDS: waits until something listens on PORT.
wait_port() { for _ in $(seq "$2"); do listening "$1" && return; sleep 1; done; return 1; }

# The install helper: the same pair writer and init recorder the compose stack sources. The
# fetched-harness run packs scripts/lib with the script (the archive call below), so the sourced
# file is the one the same commit shipped.
. "$TREE/scripts/lib/dfs-install.sh"

# The steps that run under a time box are this script again: night.sh STEP. They read the target's
# mount from DIR, its results directory from RES and its state directory from RUN.

build() {
    local src="$WORK/build/src"
    rm -rf "$WORK/build"
    mkdir -p "$src" "$WORK/build/bin" "$WORK/go"
    git -C "$REPO" rev-parse "${DEVELOP:-origin/develop}" >"$NIGHT/commit"
    git -C "$REPO" archive "$(cat "$NIGHT/commit")" | tar -x -C "$src"
    # night-keygen writes a new key file at the path it is given, wrapped under the passphrase in
    # DITTOFS_ENCRYPTION_PASSPHRASE, and keeps a file already there: dfs init makes the storage key
    # but not the protocol key, and no command makes one. It joins the extracted tree, so it builds
    # against the same go.mod as dfs.
    mkdir -p "$src/cmd/night-keygen"
    cat >"$src/cmd/night-keygen/main.go" <<'KEYGEN'
package main

import (
	"fmt"
	"os"

	"github.com/cubbit/dittofs/pkg/keyprovider"
)

func main() {
	if _, err := keyprovider.CreateKeyFile(os.Args[1], os.Getenv("DITTOFS_ENCRYPTION_PASSPHRASE")); err != nil {
		fmt.Fprintln(os.Stderr, "night-keygen:", err)
		os.Exit(1)
	}
}
KEYGEN
    cd "$src"
    CGO_ENABLED=0 GOFLAGS=-buildvcs=false GOTOOLCHAIN=auto GOPATH="$WORK/go" GOMODCACHE="$WORK/go/mod" \
        GOCACHE="$WORK/go/build" go build -o "$WORK/build/bin/" ./cmd/dfs ./cmd/dfsctl ./cmd/night-keygen
    rm -rf "$src"
}

# dfs and dfsctl, with their home, config and state in the run's directory.
dfs_env() { env HOME="$RUN" XDG_CONFIG_HOME="$RUN/config" XDG_STATE_HOME="$RUN/state" PATH="$WORK/build/bin:$PATH" "$@"; }

start_dittofs() {
    local data="$DATA/dittofs"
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
EOF
    # The first start installs: it runs in a network namespace of its own (setup_boot), where the
    # API's pair is written, the init recorded by its marker runs once, and the stores, the user,
    # the share and the adapters are set up, so the measured server is the second start. The
    # admin's password travels in a file only, written under umask 077, and every CLI that needs
    # a credential reads a file.
    dfs_env unshare --net "$HERE/night.sh" setup_boot "$data" >>"$RES/dfs-setup.log" 2>&1 9<&-
    env HOME="$RUN" XDG_CONFIG_HOME="$RUN/config" XDG_STATE_HOME="$RUN/state" \
        setsid "$WORK/build/bin/dfs" start --config "$RUN/config.yaml" >>"$RES/dfs.log" 2>&1 </dev/null 9<&- &
    echo "$!" >"$RUN/pid"
    # Up to three minutes: the start waits for the block store's first probe, ten attempts with backoff.
    wait_port "$PORT_DFS" 280
}

# setup_boot DATA: the first start of dfs, in its own network namespace (see start_dittofs).
# The block store is S3, as a share needs one. Its endpoint (s3stub.py) answers only here, over
# TLS, so a created share can probe it; the measured server finds nothing there, starts with the
# store unhealthy, and keeps every write in its journal with the sync paused. So the run measures
# the frontend alone. No credential goes on a command line, where any user of the host can read it:
# the helper reads the admin's from its file, and so does every dfsctl call below.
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
    # The protocol key, which the init does not make: with NTLM on, the default, every password set
    # seals its NT hash under it, so without it the perf user's set-password is refused. Its file
    # is kept on a rerun too, as the hashes already sealed need it.
    night-keygen "$data/state/protocol.key"
    dfs_install_init "$data/init/dfs-initialised" "$data/state/admin-password" "$RUN/config.yaml"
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
    # Every step here exits with its own status on a failure, never 3 (dfsctl's is 1), so the known
    # entry that matches "exited 3" never excuses one (see start). The create prints the new record
    # as JSON, whose top-level id is the line indented two spaces.
    out="$(dfsctl store create --setting "remote.endpoint=https://127.0.0.1:$PORT_DEAD" \
        --setting remote.bucket=perf --setting remote.region=us-east-1 \
        --setting "remote.trust_roots=$(cat "$data/state/stub-cert.pem")" \
        --credential-file "$data/state/store-credential" -o json)"
    store_id="$(printf '%s\n' "$out" | sed -n 's/^  "id": "\([^"]*\)".*/\1/p' | head -n 1)"
    test -n "$store_id" || { echo "setup_boot: no store id in: $out" >&2; exit 1; }
    out="$(dfsctl namespace create --store "$store_id" --setting remote.prefix=perf/ -o json)"
    ns_id="$(printf '%s\n' "$out" | sed -n 's/^  "id": "\([^"]*\)".*/\1/p' | head -n 1)"
    test -n "$ns_id" || { echo "setup_boot: no namespace id in: $out" >&2; exit 1; }
    dfsctl user create "$PERF_USER" --uid "$(id -u "$PERF_USER")"
    printf '%s\n' "$PASSWORD" >"$data/state/perf-user-password"
    dfsctl user set-password "$PERF_USER" --password-file "$data/state/perf-user-password"
    # decision: the v1 share had its root owned by the perf user (--owner); v2 has no flag to set
    # an owner, so the root is owned by nobody, mode 0755, and the perf user may not be able to
    # write under it until a way to set the owner exists. The user keeps read-write, not admin:
    # admin would make DittoFS skip the permission checks that the Samba baseline pays, which
    # skews the comparison.
    dfsctl share create perf --path /perf --namespace "$ns_id" --client 0.0.0.0/0=read-write --client ::/0=read-write --squash none --flavor sys --flavor kerberos
    dfsctl grant set perf --user "$PERF_USER" --access read-write
    dfsctl adapter set nfs --enabled=false
    dfsctl adapter set smb --enabled --setting port="$PORT_DFS"
    dfsctl adapter list >"$RES/dittofs-adapters.txt"
}

start_samba() {
    mkdir -p "$WORK/samba/private" "$WORK/samba/lock" "$WORK/samba/state" "$WORK/samba/cache" "$WORK/samba/run" "$DATA/samba"
    chown "$PERF_USER:" "$DATA/samba"
    printf '%s\n%s\n' "$PASSWORD" "$PASSWORD" | smbpasswd -c "$HERE/smb.conf" -s -a "$PERF_USER" >/dev/null
    setsid smbd --foreground --no-process-group --configfile="$HERE/smb.conf" >>"$RES/smbd.out" 2>&1 </dev/null 9<&- &
    echo "$!" >"$RUN/pid"
    wait_port "$PORT_SAMBA" 60
}

# after_mark MARK: the lines of its input after the first line holding MARK.
after_mark() { awk -v m="$1" 'f; index($0, m) { f = 1 }'; }

# negotiate_refused TARGET ERROR: whether TARGET's mount, whose error is in the file ERROR (the
# mount's own, then the kernel's log for it), was refused at the SMB negotiate: TARGET is dittofs,
# the mount failed EOPNOTSUPP and the kernel logged that the server refused the dialect, which it
# logs only when the server refuses the negotiate itself.
negotiate_refused() {
    test "$1" = dittofs && grep -q '^mount error(95):' "$2" && grep -q 'CIFS: VFS: .*Dialect not supported by server' "$2"
}

# start TARGET: a fresh server for TARGET (dittofs or samba), its share mounted on DIR. The servers
# don't keep the lock's descriptor (9), so one that outlived the run could not hold the lock.
start() {
    local port=$PORT_DFS p mark
    for p in "$PORT_API" "$PORT_DFS" "$PORT_SAMBA" "$PORT_DEAD"; do
        ! listening "$p" || { log "port $p is in use"; return 1; }
    done
    # The host is shared: a target needs room for its data and the journal's dead data with some to spare.
    p="$(df --output=avail -BG "$DATA" | tail -1 | tr -dc 0-9)"
    test "$p" -ge "${MIN_FREE_GB:-80}" || { log "only ${p} GiB free on $DATA"; return 1; }
    mkdir -p "$RUN" "$RES" "$DIR"
    chmod 700 "$RUN"
    if test "$1" = samba; then port=$PORT_SAMBA && start_samba; else start_dittofs; fi
    printf 'username=%s\npassword=%s\n' "$PERF_USER" "$PASSWORD" >"$RUN/credentials"
    # The kernel says why a mount failed in its log alone, so a line written there before the mount
    # marks where the mount's own lines begin; on a host where it can't be written the mount still
    # runs, and a refusal reads as any other failure.
    mark="night.sh: mount of $1, $EPOCHREALTIME"
    echo "$mark" >/dev/kmsg || true
    if ! mount -t cifs //127.0.0.1/perf "$DIR" -o "$MOUNT_OPTS,port=$port,credentials=$RUN/credentials" 2>"$RUN/mount-error"; then
        dmesg | after_mark "$mark" >>"$RUN/mount-error" || true
        cat "$RUN/mount-error" >&2
        # decision: DittoFS's start exits 3 only here, when its share's mount is refused at the SMB
        # negotiate, as it is while the SMB adapter's table has no row and answers every command
        # not supported. Any other failure, of this mount, of Samba's or of any step before it,
        # exits with its own status, never 3, so the known entry that matches "exited 3" never
        # excuses it.
        negotiate_refused "$1" "$RUN/mount-error" && exit 3
        exit 1
    fi
    grep " $DIR " /proc/mounts >"$RES/mount.txt"
    grep -E 'Dialect|Signing|signed|Encrypt|Compress|Security' /proc/fs/cifs/DebugData >>"$RES/mount.txt" 2>/dev/null || true
}

matrix() {
    local dir="$DIR/matrix" out="$RES/matrix" rw bs t name failed=0 max=0
    mkdir -p "$dir" "$out"
    for t in $THREADS_LIST; do test "$t" -le "$max" || max=$t; done
    # One file per thread, laid out once: the reads read them and the writes write them over.
    # shellcheck disable=SC2016 # $jobnum is fio's
    fio --name=layout --directory="$dir" --filename_format='bench.$jobnum' --size="$FILE_SIZE" --rw=write \
        --bs=1m --numjobs="$max" --ioengine=psync --end_fsync=1 --output-format=json --output="$out/layout.json"
    for rw in $RW_LIST; do
        for bs in $BS_LIST; do
            for t in $THREADS_LIST; do
                case "$rw" in
                read) name=seq-read ;; randread) name=rand-read ;; write) name=seq-write ;; randwrite) name=rand-write ;;
                esac
                name="$name-$bs-t$t"
                # A write ends with an fsync of its file; 120 s caps a slow one.
                local how=(--runtime=120 --end_fsync=1)
                case "$rw" in *read) how=(--time_based --runtime="$RUNTIME" --ramp_time="$RAMP") ;; esac
                drop_caches
                # shellcheck disable=SC2016 # $jobnum is fio's
                fio --name="$name" --directory="$dir" --filename_format='bench.$jobnum' --size="$FILE_SIZE" \
                    --rw="$rw" --bs="$bs" --numjobs="$t" --ioengine=psync --direct=0 "${how[@]}" --group_reporting \
                    --write_bw_log="$out/$name" --write_iops_log="$out/$name" --log_avg_msec=1000 --per_job_logs=0 \
                    --output-format=json --output="$out/$name.json" || failed=$((failed + 1))
            done
        done
    done
    rm -rf "$dir"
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
        rm -rf "$dir"
    done
    test "$failed" -eq 0
}

# post NIGHT: posts NIGHT's summary by the rules above, in the thread of the day that slack-day,
# beside the nights, keeps. score.py's NIGHT/alert says new, same or clear; alert-open, beside the
# nights, stays from a night with a new flag or failure, or with any while no alert is open, to the
# next night with neither. known, which finish writes for a night that exits 3, replies in the
# day's thread without a broadcast and leaves alert-open as it stands.
post() {
    local work text broadcast=no open="" ts
    work="$(cd "$1/.." && pwd)"
    text="$(cat "$1/slack.txt")"
    case "$(cat "$1/alert" 2>/dev/null)" in
    new)
        broadcast=yes open=yes
        ;;
    same)
        # score.py marks a title only for a new flag, so an alert this opens gets its mark here.
        if test ! -e "$work/alert-open"; then
            broadcast=yes
            case "$text" in :x:*) ;; *) text=":warning: $text" ;; esac
        fi
        open=yes
        ;;
    known) ;;
    clear)
        if test -e "$work/alert-open"; then
            broadcast=yes open=no
            text=":white_check_mark: *Nightly performance: nothing flagged or failing any more*
$text"
        fi
        ;;
    esac
    test -n "${SLACK_DIR:-}" || return 0
    # shellcheck source-path=SCRIPTDIR source=../../test/scenarios/lib/slack.sh
    . "$TREE/test/scenarios/lib/slack.sh"
    ts="$(slack "$text" "$(slack_day "$work/slack-day" "Nightly performance")" "$broadcast")"
    # The alert state moves only with a post that went out, so the next night decides on what the
    # channel saw.
    test -n "$ts" || return 0
    case "$open" in
    yes) touch "$work/alert-open" ;;
    no) rm -f "$work/alert-open" ;;
    esac
}

case "${1:-}" in
build | start | setup_boot | matrix | mailbox | files | post) "$@"; exit ;;
"") ;;
*) echo "usage: night.sh" >&2; exit 2 ;;
esac

test "$(id -u)" -eq 0 || { echo "night.sh: run it as root" >&2; exit 2; }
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
# A night's results are in <date>/, the history score.py compares with; a smoke run or a second run
# the same day goes elsewhere.
NIGHT="$WORK/$(date +%F)"
test "$SMOKE" = no || NIGHT="$WORK/smoke-$(date +%F-%H%M%S)"
test ! -e "$NIGHT" || NIGHT="$WORK/$(date +%F-%H%M%S)"
mkdir -p "$NIGHT"
export NIGHT RUN="$WORK/run" CALIBRATION
date +%s >"$NIGHT/started"
echo "$HARNESS" >"$NIGHT/harness"
echo "night.sh: $NIGHT"
exec >>"$NIGHT/night.log" 2>&1
log "start: harness $HARNESS, calibration $CALIBRATION, smoke $SMOKE, $REPEATS repeat(s), matrix files $FILE_SIZE, hard stop $(date -d "@$DEADLINE" '+%F %T')"
printf 'step\ttarget\trepeat\tstatus\tseconds\n' >"$NIGHT/steps.tsv"

# step NAME TARGET REPEAT BOX [ARGS]: runs night.sh NAME [ARGS] in a time box cut to end before the
# hard stop, and records it in steps.tsv: ok, fail, timeout (killed at the box), refused (DittoFS's
# start exited 3, its share's mount refused at the SMB negotiate) or skipped (no time).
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
    } >"$NIGHT/host-$1.txt" 2>&1
    local d
    for d in /dev/nvme[0-9]; do
        if test -e "$d" && command -v nvme >/dev/null; then
            nvme smart-log "$d" -o json >"$NIGHT/nvme-$1-${d##*/}.json" 2>/dev/null || true
        fi
    done
}

# stop TARGET: unmounts it, stops its server and empties its data.
stop() {
    local mnt="$MNT/$1" pid
    timeout 60 umount "$mnt" 2>/dev/null || umount -l "$mnt" 2>/dev/null || true
    pid="$(cat "$RUN/pid" 2>/dev/null || true)"
    # SIGKILL: a graceful dfs stop would wait for uploads that never happen. Anything else started
    # from this run's configuration goes too.
    test -z "$pid" || kill -KILL -- "-$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
    pkill -KILL -f -- "--config $RUN/config.yaml" 2>/dev/null || true
    pkill -KILL -f -- "--configfile=$HERE/smb.conf" 2>/dev/null || true
    for _ in $(seq 50); do
        pgrep -f -- "--config $RUN/config.yaml|--configfile=$HERE/smb.conf" >/dev/null || break
        sleep 0.2
    done
    test "$1" != samba || cp "$WORK/samba/smbd.log" "$RES/" 2>/dev/null || true
    rm -rf "${DATA:?}/$1" "$RUN" "$WORK/samba"
    STARTED=""
}

finish() {
    local rc=$?
    set +e
    # decision: a status the known entry's "exited 3" would match, 3 or 30 to 39, leaves as 1: only
    # the refusal below exits 3.
    case "$rc" in 3 | 3?) rc=1 ;; esac
    test -z "$STARTED" || stop "$STARTED"
    test -z "$STATE" || host_state after
    rm -rf "$WORK/build" "$RUN"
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
    # A failed or timed-out step fails the night, and so does a night with no figure.
    if test "$rc" -eq 0 && { awk -F'\t' 'NR > 1 && ($4 == "fail" || $4 == "timeout") { f = 1 } END { exit !f }' "$NIGHT/steps.tsv" ||
        ! python3 -c 'import json, sys; sys.exit(json.load(open(sys.argv[1]))["results"]["extra"]["score"] is None)' "$NIGHT/summary.json"; }; then
        rc=1
        # decision: the night exits 3 only when every failure its summary lists is DittoFS's start
        # refused at its share's mount, or an area that start left incomplete, and Samba has points
        # in every area, each above zero in every repeat. score.py names one reason per incomplete
        # area, so the refusal would hide a Samba point missing. Any other failure (a Samba step, a
        # fio error, a figure missed for another reason) keeps exiting 1, so the known entry that
        # matches "exited 3" never excuses it.
        if python3 -B -c 'import csv, json, re, sys
night, repeats = sys.argv[1], [str(r + 1) for r in range(int(sys.argv[2]))]
sys.path.insert(0, sys.argv[3])
from score import AREAS
failures = json.load(open(night + "/summary.json"))["results"]["extra"]["failures"]
samba = {(p["point"], p["repeat"]): p for p in csv.DictReader(open(night + "/points.csv")) if p["target"] == "samba"}
sys.exit(not (all(re.fullmatch(r"(.+: incomplete, )?start dittofs r\d+: refused", f) for f in failures)
              and {p["area"] for p in samba.values()} == set(AREAS)
              and all(float(samba.get((n, r), {"value": 0})["value"]) > 0 for n, _ in samba for r in repeats)))' \
            "$NIGHT" "$REPEATS" "$HERE"; then
            rc=3
        fi
    fi
    # decision: a night that exits 3, DittoFS's mount refused at the SMB negotiate and Samba measured
    # in every area, is the known failure the perf-night cell excuses, so its post says that in the
    # day's thread with a warning, broadcasts nothing and leaves the alert as it stands; the night
    # that measures DittoFS again clears or raises it as usual.
    if test "$rc" -eq 3; then
        { echo ":warning: Nightly performance: DittoFS not measured, its SMB mount refused at negotiate until the SMB adapter serves its commands (the known failure); Samba measured in every area"
          tail -1 "$NIGHT/slack.txt"; } >"$NIGHT/slack.known" && mv "$NIGHT/slack.known" "$NIGHT/slack.txt"
        echo known >"$NIGHT/alert"
    fi
    test "$CALIBRATION" = yes || test "$SMOKE" = yes || "$HERE/night.sh" post "$NIGHT"
    test -z "${DT_OUT:-}" || cp "$NIGHT/summary.json" "$NIGHT/slack.txt" "$DT_OUT/"
    log "end ($rc): $(head -1 "$NIGHT/slack.txt")"
    exit "$rc"
}
STARTED="" STATE=""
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
step build - - 900 || true
host_state before
STATE=yes

DAY=$(($(date +%s) / 86400))
if test -x "$WORK/build/bin/dfs"; then
    for repeat in $(seq "$REPEATS"); do
        order=(dittofs samba)
        test $(((DAY + repeat) % 2)) -eq 1 || order=(samba dittofs)
        for target in "${order[@]}"; do
            test "$SMOKE" = yes || timeout 300 fstrim -v "$DATA" || true
            export DIR="$MNT/$target" RES="$NIGHT/r$repeat/$target" PASSWORD
            PASSWORD="$(secret)"
            rm -rf "${DATA:?}/$target" "$RUN"
            STARTED="$target"
            if step start "$target" "$repeat" 420 "$target"; then
                for s in matrix mailbox files; do step "$s" "$target" "$repeat" "$BOX" || true; done
            fi
            stop "$target"
        done
    done
fi
