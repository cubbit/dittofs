#!/usr/bin/env bash
# CHANGE_NOTIFY's first run: vet, then the tests of what it changes, without and with the race detector.
set -uo pipefail
D=$(mktemp -d); rc=0
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
gofmt -s -l internal/adapter pkg/openstate internal/vfs
go vet ./internal/adapter/... ./internal/vfs/... ./pkg/openstate/... ./pkg/vfs/... || { echo "== vet exit 1"; go test -vet=off -run "^$" -gcflags=-e ./internal/adapter/... ./internal/vfs/... ./pkg/openstate/... ./pkg/vfs/... 2>&1 | grep -vE "^ok |no test files" | head -c 16000; exit 1; }
job() { local n=$1; shift; ("$@" >$D/$n 2>&1; echo $? >$D/$n.rc) & }
job plain go test -timeout=8m -count=1 ./internal/adapter/smb/... ./internal/adapter/adaptertest/... ./pkg/openstate/ ./internal/vfs/
job race go test -race -timeout=8m -count=1 ./internal/adapter/smb/ ./internal/adapter/smb/ops/ ./internal/adapter/smb/protocol/ ./internal/adapter/adaptertest/
wait
for r in $D/*.rc; do n=$(basename $r .rc); echo "== $n exit $(cat $r)"; [ "$(cat $r)" = 0 ] || { rc=1; grep -vE "^ok |no test files" $D/$n | grep -v 'level=' | head -c 24000; }; done
grep -hE "^(ok|FAIL)" $D/plain $D/race
echo "== exit $rc"; exit $rc
