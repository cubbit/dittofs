#!/usr/bin/env bash
# The hold's check: format, then lint, vet, tests and docs at once.
set -uo pipefail
D=$(mktemp -d); rc=0
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
[ -z "$(gofmt -s -l internal/vfs)" ] || { echo "NOT FORMATTED"; exit 1; }
job() { local n=$1; shift; ("$@" >$D/$n 2>&1; echo $? >$D/$n.rc) & }
lint() {
  export GOBIN=$D/bin
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 || return 1
  export PATH=$GOBIN:$PATH
  golangci-lint run ./internal/vfs/... && test/lint-extra/g115.sh
}
# The new test alone first: its failure, with what the engine logged, says more than the rest.
timeout 120 go test -count=3 -v -run "^TestAWritePastItsHoldNamesAStoreStalledMeanwhile\$" ./internal/vfs/integration/ >$D/first.log 2>&1; r=$?; echo "== first exit $r"
[ $r = 0 ] || { grep -v "encrypts:" $D/first.log | cut -c1-400 | tail -60; exit 1; }
job lint lint
job vet go vet ./internal/vfs/... ./internal/adapter/... ./internal/node/...
job node go test -count=1 ./internal/node/...
job race go test -race -count=1 ./internal/vfs/... ./pkg/vfs/...
job plain go test -count=1 ./internal/vfs/... ./pkg/vfs/... ./pkg/engine/... ./internal/adapter/...
job often go test -count=20 -run "^TestAWritePastItsHoldNamesAStoreStalledMeanwhile\$" ./internal/vfs/integration/
job docs test/harness/bin/dt docs --check
wait
for r in $D/*.rc; do n=$(basename $r .rc); echo "== $n exit $(cat $r)"; [ "$(cat $r)" = 0 ] || { rc=1; grep -vE "^ok |no test files" $D/$n | grep -v 'level=info' | tail -60; }; done
grep -hE "^(ok|FAIL)" $D/plain
[ $rc = 0 ] && { python3 ./zz-ha-mutants.py || rc=1; }
echo "== exit $rc"; exit $rc
