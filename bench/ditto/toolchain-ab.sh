#!/usr/bin/env bash
# A/B of the Go toolchain dfs is built with, on the night's own steps: for each round and each
# toolchain (the order rotates every round), build dfs from this checkout's HEAD with exactly that
# toolchain, start DittoFS over NFSv3 as the night does, run the matrix's sequential points and the
# files step, stop it and empty its data. The code is the same for every toolchain; only Go moves.
#
#   toolchain-ab.sh ROUNDS TOOLCHAIN...      e.g. toolchain-ab.sh 3 go1.26.10 go1.27.3 go1.26.12
#
# Needs a host set up for night.sh (setup.sh) and passwordless sudo. Its state lives apart from the
# night's, under /var/tmp/dittofs-perf-ab, so it touches no night's history or trend.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="$(git -C "$HERE" rev-parse --show-toplevel)"
test "$#" -ge 2 || { echo "usage: toolchain-ab.sh ROUNDS TOOLCHAIN..." >&2; exit 2; }

if test "$(id -u)" -ne 0; then
    # git refuses a checkout another user owns; the job's checkout is the submitter's.
    exec sudo -n env PATH="$PATH" HOME=/root GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory \
        GIT_CONFIG_VALUE_0='*' AB_REALGO="$(command -v go)" "$0" "$@"
fi

ROUNDS="$1"
shift
TCS=("$@")
export PERF_WORK=/var/tmp/dittofs-perf-ab PERF_DATA="${PERF_DATA:-/srv/perf/data}" PERF_MNT="${PERF_MNT:-/srv/perf/mnt}"
WORK="$PERF_WORK"
OUT="$WORK/ab-$(date +%F-%H%M%S)"
mkdir -p "$OUT" "$WORK"
log() { echo "$(date '+%F %T') $*" | tee -a "$OUT/ab.log"; }

# Preflight: everything a start needs, said at once rather than one failure at a time.
bad=0
for c in fio mount.nfs python3 unshare setsid fstrim; do command -v "$c" >/dev/null || { log "preflight: no $c"; bad=1; }; done
id dittofs-perf >/dev/null 2>&1 || { log "preflight: no dittofs-perf user"; bad=1; }
test -d "$PERF_DATA" || { log "preflight: no $PERF_DATA"; bad=1; }
test -d "$PERF_MNT" || mkdir -p "$PERF_MNT"
test -n "${AB_REALGO:-}" || { log "preflight: no go"; bad=1; }
test "$bad" -eq 0 || exit 2
log "host $(hostname), kernel $(uname -r), data $(df -h --output=source,fstype,size,avail "$PERF_DATA" | tail -1), local $("$AB_REALGO" version)"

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

secret() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }
export DEVELOP=HEAD RUN="$WORK/run" DIR="$PERF_MNT/dittofs-nfs" PERF_USER=dittofs-perf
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
        timeout 420 "$HERE/night.sh" start dittofs-nfs >"$RES/start.log" 2>&1 || { log "start failed"; tail -20 "$RES/start.log"; exit 1; }
        log "round $r: $tc: matrix"
        MATRIX_DIRECT=yes RW_LIST="read write" BS_LIST="4k 64k" THREADS_LIST="1 8" \
            timeout 2400 "$HERE/night.sh" matrix >"$RES/matrix.log" 2>&1 || log "matrix failed"
        log "round $r: $tc: files"
        FILE_SETS="4k 64k 1792k" timeout 1800 "$HERE/night.sh" files >"$RES/files.log" 2>&1 || log "files failed"
        "$HERE/night.sh" stop dittofs-nfs >"$RES/stop.log" 2>&1 || log "stop failed"
    done
done

python3 -B "$HERE/toolchain-ab.py" "$OUT" "${TCS[0]}" | tee "$OUT/summary.txt"
