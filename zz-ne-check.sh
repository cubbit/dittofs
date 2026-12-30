#!/usr/bin/env bash
# SMB's scripted client check: generate, format, then lint, vet, tests and docs at once; the files changed come back as base64.
set -uo pipefail
D=$(mktemp -d); rc=0
gens() { cat internal/adapter/smb/ops/*gen.go internal/adapter/smb/ops/ioctl/*gen.go internal/adapter/smb/wire/*gen.go 2>/dev/null | cksum; }
stale=0; was=$(gens)
go generate ./internal/adapter/smb/ops/ ./internal/adapter/smb/ops/ioctl/ || { echo "GENERATE FAILED"; exit 1; }
[ "$was" = "$(gens)" ] || stale=1 # a committed codec the generator writes otherwise
echo "== codec exit $stale"
gofmt -s -w internal/adapter/smb internal/adapter/adaptertest/smbclient
echo "== FILES"; { cat zz-files; echo internal/adapter/smb/ops/codec_gen.go; echo internal/adapter/smb/ops/ioctl/codec_gen.go; } | sort -u > $D/files
tar czf - -T $D/files | base64 -w 200; echo "== ENDFILES"
job() { local n=$1; shift; ("$@" >$D/$n 2>&1; echo $? >$D/$n.rc) & }
lint() {
  export GOBIN=$D/bin
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 || return 1
  export PATH=$GOBIN:$PATH
  golangci-lint run ./internal/adapter/... ./pkg/vfs/... ./pkg/vfs/vfstest/... ./pkg/adapter/... ./pkg/openstate/... ./internal/node/... && test/lint-extra/g115.sh
}
job lint lint
job vet go vet ./internal/adapter/... ./pkg/vfs/... ./pkg/adapter/... ./pkg/openstate/... ./internal/node/...
job node go test -count=1 ./internal/node/...
job vetwin env GOOS=windows go vet ./internal/adapter/smb/...
job vetmac env GOOS=darwin go vet ./internal/adapter/smb/...
job race go test -race -count=1 ./internal/adapter/smb/... ./internal/adapter/adaptertest/...
job stress go test -race -count=20 -run 'SignIn|Setup|SetUp|Session|Owner|Identity|Leg|Wait' ./internal/adapter/smb/ ./internal/adapter/smb/ops/ ./internal/adapter/smb/protocol/
job plain go test -count=1 ./pkg/vfs/... ./internal/adapter/adaptertest/... ./internal/adapter/nfs/... ./internal/adapter/core/ ./internal/adapter/gss/... ./internal/adapter/smb/... ./pkg/adapter/...
job docs test/harness/bin/dt docs --check
job fuzzops go test -run='^$' -fuzz='^FuzzCodec$' -fuzztime=15s ./internal/adapter/smb/ops/
job fuzzioctl go test -run='^$' -fuzz='^FuzzCodec$' -fuzztime=15s ./internal/adapter/smb/ops/ioctl/
job deadcode test/harness/bin/dt deadcode
job harness go test -count=1 ./test/harness/...
wait
for r in $D/*.rc; do n=$(basename $r .rc); echo "== $n exit $(cat $r)"; [ "$(cat $r)" = 0 ] || { rc=1; grep -vE "^ok |no test files" $D/$n | grep -v 'level=info' | tail -60; }; done
grep -hE "^(ok|FAIL)" $D/plain
[ $rc = 0 ] && { python3 ./zz-ne-mutants.py || rc=1; }
[ $stale = 0 ] || rc=1
echo "== exit $rc"; exit $rc
