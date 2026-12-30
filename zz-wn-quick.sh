#!/usr/bin/env bash
# The wire tests' branches moved onto another base: vet, lint, docs and the tests that need no Samba, side by side.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
P="./test/wire/ ./test/fsfuzz/... ./internal/node/nodetest/"
( go vet $P; echo "vet exit $?"; go vet -tags=wirediff ./test/wire/; echo "vet wirediff exit $?" ) > $D/vet 2>&1 &
( go test -count=1 -timeout=10m $P ./internal/adapter/adaptertest/... 2>&1 | grep -v "no test files"; echo "plain exit ${PIPESTATUS[0]}" ) > $D/plain 2>&1 &
( go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 && export PATH="$(go env GOPATH)/bin:$PATH"; golangci-lint run $P; echo "lint exit $?"; golangci-lint run --build-tags wirediff ./test/wire/; echo "lint wirediff exit $?" ) > $D/lint 2>&1 &
( test/harness/bin/dt docs --check; echo "docs exit $?"; test/harness/bin/dt deadcode 2>&1 | tail -15; echo "deadcode exit ${PIPESTATUS[0]}"; bash test/no-comment-references.sh 2>&1 | tail -5; echo "references exit ${PIPESTATUS[0]}" ) > $D/refs 2>&1 &
wait
for f in vet plain lint refs; do echo "== $f"; grep -v 'level=' $D/$f | cut -c1-500 | head -120; done
