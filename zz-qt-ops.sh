#!/usr/bin/env bash
# The check of a change to the quota query's own tests alone: that package's tests, its format, vet and lint, and the bugs planted in it.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
P="./internal/adapter/smb/ops/ ./internal/adapter/smb/wire/"
( gofmt -s -d internal/adapter/smb; echo "gofmt exit $?"; go vet $P; echo "vet exit $?" ) > $D/vet 2>&1 &
( go test -race -count=1 $P 2>&1; echo "race exit $?" ) > $D/race 2>&1 &
( go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 && export PATH="$(go env GOPATH)/bin:$PATH"; golangci-lint run $P; echo "lint exit $?" ) > $D/lint 2>&1 &
( ONLY="list|SID|quota" python3 zz-qt-mutants.py; echo "mutants exit $?" ) > $D/mutants 2>&1 &
wait
for f in vet race lint mutants; do echo "== $f"; grep -v 'level=' $D/$f | cut -c1-600 | head -400; done
echo "== end"; ! grep -qE 'exit [1-9]' $D/vet $D/race $D/lint $D/mutants
