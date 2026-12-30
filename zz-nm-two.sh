#!/usr/bin/env bash
# The two tests mended last, five times and three with -race, beside the package's vet.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
T="TestAnNFSChangeReachesAnSMBWatch|TestAHandleDoesWhatItWasOpenedForAlone"
( go vet ./internal/node/ ./internal/adapter/smb/... > $D/v 2>&1; echo "vet exit $?" >> $D/v ) &
( go test -count=5 -timeout=3m -run "$T" ./internal/node/ > $D/a 2>&1; echo "two exit $?" >> $D/a ) &
( go test -race -count=3 -timeout=4m -run "$T" ./internal/node/ > $D/b 2>&1; echo "two race exit $?" >> $D/b ) &
wait
rc=0; for f in v a b; do echo "== $f"; grep -vE 'level=' $D/$f | cut -c1-500 | head -60; grep -q "exit 0$" $D/$f || rc=1; done
echo "== exit $rc"; exit $rc
