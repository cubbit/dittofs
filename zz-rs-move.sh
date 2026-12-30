#!/usr/bin/env bash
# The durable open that moves, and the record layer's own tests, with a session's end mended.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
( go test -count=5 -timeout=3m -run "TestADurableOpenMoves" ./internal/node/ > $D/a 2>&1; echo "moves exit $?" >> $D/a ) &
( go test -race -count=3 -timeout=4m -run "TestADurableOpenMoves" ./internal/node/ > $D/b 2>&1; echo "moves race exit $?" >> $D/b ) &
( go test -count=1 -timeout=5m ./internal/adapter/smb/ops/ > $D/c 2>&1; echo "ops exit $?" >> $D/c ) &
wait
rc=0; for f in a b c; do echo "== $f"; grep -vE 'level=' $D/$f | cut -c1-500 | head -60; grep -q "exit 0$" $D/$f || rc=1; done
echo "== exit $rc"; exit $rc
