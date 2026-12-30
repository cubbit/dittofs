#!/usr/bin/env bash
# The container test alone, many times at once, each with a random seed: what it says where it fails.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
go test -c -o "$D/node.test" ./internal/node/ || exit 1
cd internal/node || exit 1
one() { mkdir -p "$D/t$1"; TMPDIR="$D/t$1" "$D/node.test" -test.run '^TestAProfileContainerKeepsEveryAnsweredWrite$' -test.v -test.timeout=6m > "$D/out$1" 2>&1; echo $? > "$D/rc$1"; rm -rf "$D/t$1"; }
export -f one; export D
seq 1 32 | xargs -P 8 -I{} bash -c 'one {}'
bad=0
for i in $(seq 1 32); do
  [ "$(cat "$D/rc$i")" = 0 ] && continue
  bad=$((bad+1)); echo "== run $i exit $(cat "$D/rc$i")"
  [ $bad -le 6 ] && { grep -v 'level=\(DEBUG\|INFO\)' "$D/out$i" | cut -c1-500 | tail -40; }
done
grep -h -- '--- ' "$D"/out* | sort | uniq -c | sort -rn | head -5
echo "== 32 runs, $bad failed"
