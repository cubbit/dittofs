#!/usr/bin/env bash
# The check of the dialect range changed while SMB serves: lint, vet, tests and docs at once, then the planted bugs.
set -uo pipefail
D=$(mktemp -d); rc=0
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
job() { local n=$1; shift; ("$@" >$D/$n 2>&1; echo $? >$D/$n.rc) & }
lint() {
  export GOBIN=$D/bin
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 || return 1
  export PATH=$GOBIN:$PATH
  golangci-lint run ./internal/adapter/smb/... && test/lint-extra/g115.sh
}
job lint lint
job vet go vet ./internal/adapter/smb/...
job vetwin env GOOS=windows go vet ./internal/adapter/smb/...
job plain go test -count=1 ./internal/adapter/smb/... ./internal/adapter/adaptertest/...
job race go test -race -count=1 ./internal/adapter/smb/
job stress go test -race -count=60 -run '^TestNegotiateOverTheWire$' ./internal/adapter/smb/
job docs test/harness/bin/dt docs --check
wait
for r in $D/*.rc; do n=$(basename $r .rc); echo "== $n exit $(cat $r)"; [ "$(cat $r)" = 0 ] || { rc=1; grep -vE "^ok |no test files" $D/$n | grep -v 'level=info' | tail -60; }; done
[ $rc = 0 ] && { python3 ./zz-dl-mutants.py || rc=1; }
echo "== exit $rc"; exit $rc
