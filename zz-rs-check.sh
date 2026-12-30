#!/usr/bin/env bash
# The check of what an SMB open is once its client takes it back: format, vet, the tests of what the branch changes, lint and planted bugs, side by side.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
P="./internal/node/..."
( gofmt -s -d internal pkg; echo "gofmt exit $?" ) > $D/gofmt 2>&1 &
( go vet ./internal/... ./cmd/...; echo "vet exit $?"; for os in windows darwin; do GOOS=$os go vet $P; echo "vet $os exit $?"; done ) > $D/vet 2>&1 &
( go test -count=1 -timeout=20m $P 2>&1 | grep -v "no test files"; echo "plain exit ${PIPESTATUS[0]}" ) > $D/plain 2>&1 &
( go test -race -count=3 -timeout=20m -run "TestAPersistentOpenIsAsLeft|TestALockSentAgain|TestADeleteOnCloseOpenOfARevoked|TestADurableOpenMoves|TestALostSyncWindowFailsOneFlushOfAnOpen|TestADurableOpenGoes|TestAPersistentOpenStays|TestAProfileContainer" ./internal/node/ 2>&1; echo "race exit $?" ) > $D/race 2>&1 &
( go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 && export PATH="$(go env GOPATH)/bin:$PATH"; golangci-lint run $P; echo "lint exit $?"; bash test/lint-extra/g115.sh 2>&1 | tail -15; echo "g115 exit ${PIPESTATUS[0]}" ) > $D/lint 2>&1 &
( bash test/no-comment-references.sh 2>&1 | tail -5; echo "references exit ${PIPESTATUS[0]}"; test/harness/bin/dt docs --check; echo "docs exit $?"; test/harness/bin/dt deadcode 2>&1 | tail -15; echo "deadcode exit ${PIPESTATUS[0]}" ) > $D/refs 2>&1 &
( python3 zz-rs-mutants.py; echo "mutants exit $?" ) > $D/mutants 2>&1 &
wait
for f in gofmt vet race lint refs mutants; do echo "== $f"; grep -v 'level=' $D/$f | cut -c1-600 | head -400; done
echo "== plain"; grep -vE '^ok|level=' $D/plain | cut -c1-500 | head -150
echo "== end"
