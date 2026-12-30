#!/usr/bin/env bash
# The LOCK sent again and the durable open's test, then the two planted bugs that survived, alone.
set -uo pipefail
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
gofmt -s -l internal/node; go vet ./internal/node/; echo "== vet exit $?"
go test -race -count=3 -run 'TestALockSentAgainOnceTheNodeIsBackIsHeldOnce|TestADurableOpenGoesWithTheNodeAndNotWithItsConnection' ./internal/node/ 2>&1 | grep -v "level=" | tail -30; t=${PIPESTATUS[0]}; echo "== tests exit $t"
ONLY="a lock's sequence|a durable open closed" python3 ./zz-rs-mutants.py; rc=$?
echo "== mutants exit $rc"; [ $t = 0 ] && [ $rc = 0 ]; exit $?
