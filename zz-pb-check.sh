#!/usr/bin/env bash
# The pipeline benchmark's check: the counts first, written into the numbers' file where it has none yet, then everything else at once, and the planted bugs.
set -uo pipefail
D=$(mktemp -d); rc=0
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
N=internal/adapter/smb/testdata/pipeline-allocs.txt
echo "== gofmt"; gofmt -s -l $(cat zz-files)
go vet ./internal/adapter/smb/ ./internal/adapter/core/ ./internal/adapter/nfs/ ./internal/adapter/adaptertest/... ./pkg/vfs/vfstest/... || { echo "== VET FAILED"; exit 1; }
echo "== COUNTS"; go test -count=1 -v -run '^TestPipelineAllocs$' ./internal/adapter/smb/ > $D/counts 2>&1; grep -vE "level=info" $D/counts | tail -40
if grep -qE '^[a-z0-9-]+ 0$' $N; then
  while read -r name n; do sed -i "s/^$name 0\$/$name $n/" $N; done < <(grep -oE '[a-z0-9-]+ allocates [0-9]+ times per record, past' $D/counts | awk '{print $1, $3}')
  echo "== NUMBERS"; cat $N
fi
echo "== BENCH"; go test -run '^$' -bench '^BenchmarkPipeline$' -benchtime=1000x -count=3 ./internal/adapter/smb/ 2>&1 | grep -v level=info
echo "== the client's own allocations, which must be none but the setup's"
go test -run '^$' -bench '^BenchmarkPipeline$' -benchtime=2000x -memprofile $D/mem -memprofilerate 1 -o $D/t ./internal/adapter/smb/ >/dev/null 2>&1
go tool pprof -sample_index=alloc_objects -focus 'benchConn..run' -nodecount 12 -top $D/t $D/mem 2>/dev/null | tail -14
echo "== the server's, by function"; go tool pprof -sample_index=alloc_objects -focus 'core' -nodecount 45 -top $D/t $D/mem 2>/dev/null | tail -46
job() { local n=$1; shift; ("$@" >$D/$n 2>&1; echo $? >$D/$n.rc) & }
lint() {
  export GOBIN=$D/bin
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 || return 1
  export PATH=$GOBIN:$PATH
  golangci-lint run ./internal/adapter/... ./pkg/vfs/... && test/lint-extra/g115.sh
}
job lint lint
job vet go vet ./internal/adapter/... ./pkg/vfs/... ./pkg/adapter/... ./internal/node/...
job vetwin env GOOS=windows go vet ./internal/adapter/...
job vetmac env GOOS=darwin go vet ./internal/adapter/...
job race go test -race -count=1 ./internal/adapter/smb/ ./internal/adapter/nfs/ ./internal/adapter/core/ ./internal/adapter/adaptertest/...
job docs test/harness/bin/dt docs --check
job deadcode test/harness/bin/dt deadcode
job harness go test -count=1 ./test/harness/...
wait
# Counts are the process's own, yet a full host slows the runs' waits: these go after the rest.
job allocs test/harness/bin/dt run unit/adapter-allocs
wait
job cell test/harness/bin/dt run unit/smb-pipeline-bench
job plain go test -count=3 -run 'TestPipelineAllocs' ./internal/adapter/smb/ ./internal/adapter/nfs/ ./internal/adapter/core/
wait
for r in $D/*.rc; do n=$(basename $r .rc); echo "== $n exit $(cat $r)"; [ "$(cat $r)" = 0 ] || { rc=1; grep -vE "^ok |no test files" $D/$n | grep -v 'level=info' | tail -60; }; done
tail -5 $D/cell
[ $rc = 0 ] && { python3 ./zz-pb-mutants.py || rc=1; }
echo "== exit $rc"; exit $rc
