#!/usr/bin/env bash
# The restart tests, the durable ones and the container, side by side: each three times, then with -race.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
T="TestAPersistentOpenIsAsLeft|TestALockSentAgain|TestADeleteOnCloseOpenOfARevoked|TestADurableOpenMoves|TestALostSyncWindowFailsOneFlushOfAnOpen|TestADurableOpenGoes|TestAPersistentOpenStays"
go vet ./internal/node/; echo "== vet exit $?"
go test -c -o $D/plain ./internal/node/ && go test -race -c -o $D/race ./internal/node/ || exit 1
cd internal/node
( $D/plain -test.timeout=12m -test.count=3 -test.v -test.run "$T" > $D/a 2>&1; echo "restart exit $?" >> $D/a ) &
( $D/race -test.timeout=12m -test.count=3 -test.run "$T" > $D/b 2>&1; echo "restart race exit $?" >> $D/b ) &
wait
( $D/plain -test.timeout=12m -test.count=3 -test.v -test.run "TestAProfileContainer" > $D/c 2>&1; echo "container exit $?" >> $D/c ) &
( $D/race -test.timeout=12m -test.count=3 -test.v -test.run "TestAProfileContainer" > $D/d 2>&1; echo "container race exit $?" >> $D/d ) &
wait
for f in a b c d; do echo "== $f"; grep -vE 'level=|^=== (RUN|PAUSE|CONT)' $D/$f | cut -c1-700 | head -90; done
