#!/usr/bin/env bash
# The check of the fixture that serves SMB: dt's own tests with a real dfs, 445 through sudo, vet, lint and planted bugs. The tests that bind 445 run one after another.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
H="./test/harness/..."
( gofmt -s -d test/harness; echo "gofmt exit $?" ) > $D/gofmt 2>&1 &
( go vet $H; echo "vet exit $?"; for os in windows darwin; do GOOS=$os go vet $H; echo "vet $os exit $?"; done ) > $D/vet 2>&1 &
( go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 && export PATH="$(go env GOPATH)/bin:$PATH"; golangci-lint run $H; echo "lint exit $?"; bash test/lint-extra/g115.sh 2>&1 | tail -15; echo "g115 exit ${PIPESTATUS[0]}" ) > $D/lint 2>&1 &
( bash test/no-comment-references.sh 2>&1 | tail -5; echo "references exit ${PIPESTATUS[0]}"; test/harness/bin/dt docs --check; echo "docs exit $?"; test/harness/bin/dt deadcode 2>&1 | tail -15; echo "deadcode exit ${PIPESTATUS[0]}"; test/harness/bin/dt list 2>&1 | grep -iE "smbtorture|wpts|smb" | cut -c1-200 ) > $D/refs 2>&1 &
( go test -count=1 -v -run 'SMB|StartCommand|End|Enable|FreePort|Unserved|Unsupported' ./test/harness/fixture/ 2>&1 | grep -E "^(=== RUN|--- |    --- |ok|FAIL|PASS)|_test.go:|SKIP"; echo "named exit ${PIPESTATUS[0]}"
  go test -count=1 -timeout=20m $H 2>&1 | grep -v "no test files"; echo "plain exit ${PIPESTATUS[0]}"
  go test -race -count=3 -timeout=20m -run 'SMB|StartCommand|End|Enable|Crash|Restart|Stop' ./test/harness/fixture/ 2>&1; echo "race exit $?"
  python3 zz-sf-mutants.py; echo "mutants exit $?" ) > $D/tests 2>&1 &
wait
for f in gofmt vet lint refs; do echo "== $f"; grep -v 'level=' $D/$f | cut -c1-600 | head -200; done
echo "== tests"; grep -vE '^ok|level=' $D/tests | cut -c1-500 | head -400
echo "== end"
