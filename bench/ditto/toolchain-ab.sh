#!/usr/bin/env bash
# A/B of the Go toolchain dfs is built with, on the night's own steps: for each round and each
# toolchain (the order rotates every round), build dfs from this checkout's HEAD with exactly that
# toolchain, start DittoFS over NFSv3 as the night does, run the matrix's sequential points and the
# files step, stop it and empty its data. The code is the same for every toolchain; only Go moves.
#
#   toolchain-ab.sh ROUNDS TOOLCHAIN...      e.g. toolchain-ab.sh 3 go1.26.10 go1.27.3 go1.26.12
#   toolchain-ab.sh report BASE              every earlier run's summary, against toolchain BASE
#
# AB_RW, AB_BS and AB_THREADS narrow the matrix (default "read write", "4k 64k", "1 8"); AB_FILES
# names the files step's sets (default "4k 64k 1792k"), and an empty AB_FILES skips that step.
#
# Needs a host set up for night.sh (setup.sh) and passwordless sudo. Its state lives apart from the
# night's, under /var/tmp/dittofs-perf-ab, so it touches no night's history or trend.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="$(git -C "$HERE" rev-parse --show-toplevel)"
test "$#" -ge 2 || { echo "usage: toolchain-ab.sh ROUNDS TOOLCHAIN..." >&2; exit 2; }

if test "$(id -u)" -ne 0; then
    # git refuses a checkout another user owns; the job's checkout is the submitter's.
    # sudo resets the environment, so the knobs are carried across by name when set.
    keep=()
    for v in AB_RW AB_BS AB_THREADS AB_FILES; do test -z "${!v+x}" || keep+=("$v=${!v}"); done
    exec sudo -n env PATH="$PATH" HOME=/root GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory \
        GIT_CONFIG_VALUE_0='*' AB_REALGO="$(command -v go)" "${keep[@]}" "$0" "$@"
fi

if test "$1" = report; then
    for d in /var/tmp/dittofs-perf-ab/ab-*/; do
        echo "== $d"
        python3 -B "$HERE/toolchain-ab.py" "${d%/}" "$2"
    done
    exit 0
fi
ROUNDS="$1"
shift
TCS=("$@")
export PERF_WORK=/var/tmp/dittofs-perf-ab
WORK="$PERF_WORK"
# A host set up for the night keeps its data on /srv/perf; any other host (bench) gets a directory
# on its root disk, which must be a disk and not a tmpfs, and a free-space floor sized for these
# points rather than the night's bigwrite.
if test -d /srv/perf/data; then
    export PERF_DATA="${PERF_DATA:-/srv/perf/data}" PERF_MNT="${PERF_MNT:-/srv/perf/mnt}"
else
    export PERF_DATA="${PERF_DATA:-$WORK/data}" PERF_MNT="${PERF_MNT:-$WORK/mnt}" MIN_FREE_GB="${MIN_FREE_GB:-20}"
fi
OUT="$WORK/ab-$(date +%F-%H%M%S)"
mkdir -p "$OUT" "$WORK" "$PERF_DATA" "$PERF_MNT"
log() { echo "$(date '+%F %T') $*" | tee -a "$OUT/ab.log"; }

# fio: the host's, or else the night host's release built from source here, installing nothing.
if ! command -v fio >/dev/null; then
    if ! test -x "$WORK/fio-bin/fio"; then
        log "no fio: building fio-3.41"
        # make, too, from its package extracted here when the host has none: it needs only libc.
        if ! command -v make >/dev/null; then
            mkdir -p "$WORK/make-deb" && (cd "$WORK/make-deb" && apt-get download -q make >>"$OUT/fio-build.log" 2>&1 &&
                dpkg -x make_*.deb root) && export PATH="$WORK/make-deb/root/usr/bin:$PATH"
        fi
        rm -rf "$WORK/fio-src"
        git clone -q --depth 1 -b fio-3.41 https://github.com/axboe/fio.git "$WORK/fio-src" &&
            (cd "$WORK/fio-src" && ./configure --prefix="$WORK/fio-inst" >"$OUT/fio-build.log" 2>&1 &&
                make -j"$(nproc)" >>"$OUT/fio-build.log" 2>&1) &&
            mkdir -p "$WORK/fio-bin" && cp "$WORK/fio-src/fio" "$WORK/fio-bin/fio" ||
            { log "fio build failed"; tail -20 "$OUT/fio-build.log" 2>/dev/null; }
    fi
    export PATH="$WORK/fio-bin:$PATH"
fi
# The night's perf user only lends dfsctl a uid: the NFS mount is admitted through the Everyone
# grant. A host without that user lends the submitter's.
id dittofs-perf >/dev/null 2>&1 || export PERF_USER="${SUDO_USER:?}"
: "${PERF_USER:=dittofs-perf}"

# Preflight: everything a start needs, said at once rather than one failure at a time.
bad=0
for c in fio mount.nfs python3 unshare setsid fstrim; do command -v "$c" >/dev/null || { log "preflight: no $c"; bad=1; }; done
case "$(stat -f -c %T "$PERF_DATA")" in tmpfs | ramfs) log "preflight: $PERF_DATA is a tmpfs"; bad=1 ;; esac
test -n "${AB_REALGO:-}" || { log "preflight: no go"; bad=1; }
test "$bad" -eq 0 || exit 2
log "points: rw ${AB_RW:-read write}, bs ${AB_BS:-4k 64k}, threads ${AB_THREADS:-1 8}, files ${AB_FILES-4k 64k 1792k}"
log "host $(hostname), kernel $(uname -r), cpus $(nproc), data $PERF_DATA on $(df -h --output=source,fstype,size,avail "$PERF_DATA" | tail -1), $(fio --version), perf user $PERF_USER, local $("$AB_REALGO" version)"

# The scenario runs and the night take this lock; hold it so neither starts under the A/B.
LOCK=/var/tmp/dittofs-scenarios
mkdir -p "$LOCK"
exec 9<"$LOCK"
flock -w 1800 9 || { log "the lock stayed held"; exit 75; }

# A go that builds with exactly the toolchain under test: night.sh's build sets GOTOOLCHAIN=auto,
# which never moves below the local release, so the wrapper overrides it.
WRAP="$WORK/wrap"
mkdir -p "$WRAP"
printf '#!/bin/sh\nexec env GOTOOLCHAIN="$AB_TC" "%s" "$@"\n' "$AB_REALGO" >"$WRAP/go"
chmod +x "$WRAP/go"

# dump: the tail of every log of the run that failed, since the job's log is all the submitter sees.
dump() { local f; for f in "$RES"/*.log "$RES"/*/*.log; do test -s "$f" || continue; echo "== $f"; tail -40 "$f"; done; }
secret() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }
export DEVELOP=HEAD RUN="$WORK/run" DIR="$PERF_MNT/dittofs-nfs" PERF_USER
cleanup() { "$HERE/night.sh" stop dittofs-nfs >/dev/null 2>&1 || true; }
trap cleanup EXIT

for r in $(seq "$ROUNDS"); do
    n=${#TCS[@]}
    for i in $(seq 0 $((n - 1))); do
        tc="${TCS[$(((i + r - 1) % n))]}"
        RES="$OUT/r$r-$tc" NIGHT="$OUT/r$r-$tc"
        export RES NIGHT AB_TC="$tc" PASSWORD
        PASSWORD="$(secret)"
        mkdir -p "$RES"
        log "round $r: $tc: build"
        PATH="$WRAP:$PATH" timeout 1800 "$HERE/night.sh" build >"$RES/build.log" 2>&1 || { log "build failed"; tail -20 "$RES/build.log"; exit 1; }
        built="$("$AB_REALGO" version "$WORK/build/bin/dfs" | awk '{print $2}')"
        echo "$built" >"$RES/toolchain"
        test "$built" = "$tc" || { log "dfs was built with $built, not $tc"; exit 1; }
        rm -rf "${PERF_DATA:?}/dittofs-nfs" "$RUN"
        timeout 300 fstrim -v "$PERF_DATA" >>"$OUT/ab.log" 2>&1 || true
        log "round $r: $tc: start"
        timeout 420 bash -x "$HERE/night.sh" start dittofs-nfs >"$RES/start.log" 2>&1 || { log "start failed"; dump; exit 1; }
        log "round $r: $tc: matrix"
        MATRIX_DIRECT=yes RW_LIST="${AB_RW:-read write}" BS_LIST="${AB_BS:-4k 64k}" THREADS_LIST="${AB_THREADS:-1 8}" \
            timeout 2400 "$HERE/night.sh" matrix >"$RES/matrix.log" 2>&1 || log "matrix failed"
        if test -n "${AB_FILES-4k 64k 1792k}"; then
            log "round $r: $tc: files"
            FILE_SETS="${AB_FILES-4k 64k 1792k}" timeout 1800 "$HERE/night.sh" files >"$RES/files.log" 2>&1 || log "files failed"
        fi
        "$HERE/night.sh" stop dittofs-nfs >"$RES/stop.log" 2>&1 || log "stop failed"
    done
done

python3 -B "$HERE/toolchain-ab.py" "$OUT" "${TCS[0]}" | tee "$OUT/summary.txt"
for d in "$WORK"/ab-*/; do
    test "${d%/}" != "$OUT" || continue
    echo "== earlier: ${d%/}"
    python3 -B "$HERE/toolchain-ab.py" "${d%/}" "${TCS[0]}" || true
done
