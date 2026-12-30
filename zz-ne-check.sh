#!/usr/bin/env bash
# The refused sign-ins' check: format, then lint, vet, tests and docs at once; the files changed come back as base64.
set -uo pipefail
D=$(mktemp -d); rc=0
gofmt -s -w $(cat zz-files)
echo "== FILES"; sort -u zz-files > $D/files
tar czf - -T $D/files | base64 -w 200; echo "== ENDFILES"
job() { local n=$1; shift; ("$@" >$D/$n 2>&1; echo $? >$D/$n.rc) & }
lint() {
  export GOBIN=$D/bin
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 || return 1
  export PATH=$GOBIN:$PATH
  golangci-lint run ./internal/adapter/... ./internal/identity/... ./pkg/identity/... ./pkg/vfs/... ./internal/vfs/... ./internal/node/... && test/lint-extra/g115.sh
}
job lint lint
job vet go vet ./internal/... ./pkg/... ./cmd/... ./test/...
job node go test -count=1 ./internal/node/...
job race go test -race -count=1 ./internal/adapter/gss/... ./internal/adapter/smb/... ./internal/adapter/adaptertest/... ./internal/identity/... ./pkg/identity/...
job stress go test -race -count=20 -run 'Keyless|Refus|SignIn|SPNEGO|NTLM' ./internal/adapter/gss/ ./internal/identity/ ./internal/adapter/smb/
job nodestress go test -race -count=10 -run 'TestANodeWithNoKeyLogsTheKerberosItRefuses' ./internal/node/
job plain go test -count=1 ./pkg/vfs/... ./internal/vfs/... ./internal/adapter/... ./internal/identity/... ./pkg/identity/... ./pkg/adapter/...
job docs test/harness/bin/dt docs --check
job deadcode test/harness/bin/dt deadcode
job harness go test -count=1 ./test/harness/...
wait
for r in $D/*.rc; do n=$(basename $r .rc); echo "== $n exit $(cat $r)"; [ "$(cat $r)" = 0 ] || { rc=1; grep -vE "^ok |no test files" $D/$n | grep -v 'level=info' | tail -60; }; done
grep -hE "^(ok|FAIL)" $D/plain
[ $rc = 0 ] && { python3 ./zz-ne-mutants.py || rc=1; }
echo "== exit $rc"; exit $rc
