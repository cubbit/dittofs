#!/usr/bin/env bash
# The restart tests alone, three times each, and with -race.
set -uo pipefail
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
T="TestAPersistentOpenIsAsLeft|TestALockSentAgain|TestADeleteOnCloseOpenOfARevoked|TestADurableOpenMoves"
go vet ./internal/node/; echo "== vet exit $?"
for x in ${T//|/ }; do go test -count=3 -run "$x" -v ./internal/node/ 2>&1 | grep -vE "level=|^=== RUN" | head -40 | cut -c1-600; echo "== $x exit ${PIPESTATUS[0]}"; done
go test -race -count=2 -run "$T" ./internal/node/ 2>&1 | grep -v level= | tail -60 | cut -c1-600; echo "== race exit ${PIPESTATUS[0]}"
go test -count=1 ./internal/node/ 2>&1 | grep -v level= | tail -40 | cut -c1-400; echo "== node exit ${PIPESTATUS[0]}"
