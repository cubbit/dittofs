#!/usr/bin/env bash
# The check of the quotas: generate, format, then lint, vet, tests and docs at once; the files changed come back as base64.
set -uo pipefail
D=$(mktemp -d); rc=0
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
gens() { cat internal/adapter/smb/ops/*gen.go internal/adapter/smb/ops/ioctl/*gen.go internal/adapter/smb/wire/*gen.go 2>/dev/null | cksum; }
stale=0; was=$(gens)
go generate ./internal/adapter/smb/ops/ ./internal/adapter/smb/wire/ || { echo "GENERATE FAILED"; exit 1; }
[ "$was" = "$(gens)" ] || stale=1 # a committed codec the generator writes otherwise
echo "== codec exit $stale"
gofmt -s -w internal/adapter/smb internal/adapter/translate internal/vfs pkg/vfs
echo "== FILES"; { cat zz-files; printf "%s\n" internal/adapter/smb/ops/codec_gen.go internal/adapter/smb/wire/codec_gen.go; } | sort -u > $D/files
tar czf - -T $D/files | base64 -w 200; echo "== ENDFILES"
job() { local n=$1; shift; ("$@" >$D/$n 2>&1; echo $? >$D/$n.rc) & }
lint() {
  export GOBIN=$D/bin
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 || return 1
  export PATH=$GOBIN:$PATH
  golangci-lint run ./internal/adapter/... && test/lint-extra/g115.sh
}
job lint lint
job vet go vet ./internal/... ./pkg/...
job node go test -count=1 ./internal/node/...
job vetwin env GOOS=windows go vet ./internal/adapter/smb/...
job vetmac env GOOS=darwin go vet ./internal/adapter/smb/...
job race go test -race -count=1 ./internal/adapter/smb/... ./internal/adapter/translate/ ./internal/adapter/adaptertest/...
job plain go test -count=1 ./internal/adapter/... ./pkg/adapter/...
job vfs go test -race -count=1 ./internal/vfs/ ./pkg/vfs/...
job fuzzwire go test -run='^$' -fuzz='^FuzzCodec$' -fuzztime=30s ./internal/adapter/smb/wire/
job docs test/harness/bin/dt docs --check
job fuzzops go test -run='^$' -fuzz='^FuzzCodec$' -fuzztime=15s ./internal/adapter/smb/ops/
job deadcode test/harness/bin/dt deadcode
job allocs go test -timeout=5m -count=1 ./internal/adapter/smb/ops/ ./internal/adapter/smb/protocol/ ./internal/adapter/smb/wire/
job surface go test -count=1 ./internal/adapter/core/ ./pkg/resources/
job harness go test -count=1 ./test/harness/...
wait
for r in $D/*.rc; do n=$(basename $r .rc); echo "== $n exit $(cat $r)"; [ "$(cat $r)" = 0 ] || { rc=1; grep -vE "^ok |no test files" $D/$n | grep -v 'level=info' | tail -60; }; done
grep -hE "^(ok|FAIL)" $D/plain
[ $rc = 0 ] && { python3 ./zz-qt-mutants.py || rc=1; }
[ $stale = 0 ] || rc=1
echo "== exit $rc"; exit $rc
