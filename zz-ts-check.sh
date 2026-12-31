#!/usr/bin/env bash
# The check of smbtorture's turning on: dt's own tests, the cells CI keeps, the list against the pinned smbtorture, vet, lint and planted bugs.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
H="./test/harness/..."
( gofmt -s -d test/harness; echo "gofmt exit $?" ) > $D/gofmt 2>&1 &
( go vet $H ./cmd/dt/; echo "vet exit $?" ) > $D/vet 2>&1 &
( go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 && export PATH="$(go env GOPATH)/bin:$PATH"; golangci-lint run ./test/harness/run/; echo "lint exit $?" ) > $D/lint 2>&1 &
( bash test/no-comment-references.sh 2>&1 | tail -5; echo "references exit ${PIPESTATUS[0]}"; test/harness/bin/dt docs --check; echo "docs exit $?"; test/harness/bin/dt deadcode 2>&1 | tail -15; echo "deadcode exit ${PIPESTATUS[0]}" ) > $D/refs 2>&1 &
( python3 zz-ts-cells.py "$D"; echo "cells exit $?" ) > $D/cells 2>&1 &
( python3 zz-ts-list.py; echo "list exit $?" ) > $D/list 2>&1 &
( go test -count=1 -v -run 'Subunit|TestPRTier$' ./test/harness/run/ ./test/harness/plan/ 2>&1 | grep -E "^(--- |ok|FAIL|PASS)|_test.go:|SKIP"; echo "named exit ${PIPESTATUS[0]}"
  go test -count=1 -timeout=20m $H ./cmd/dt/ 2>&1 | grep -v "no test files"; echo "plain exit ${PIPESTATUS[0]}"
  python3 zz-ts-mutants.py; echo "mutants exit $?" ) > $D/tests 2>&1 &
wait
for f in gofmt vet lint refs cells list; do echo "== $f"; grep -v 'level=' $D/$f | cut -c1-600 | head -120; done
echo "== tests"; grep -vE '^ok|level=' $D/tests | cut -c1-500 | head -300
echo "== end"
