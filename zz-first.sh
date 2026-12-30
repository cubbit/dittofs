#!/usr/bin/env bash
# The move's check, which starts its slow parts only once the packages build and their tests pass.
set -uo pipefail
echo "== gofmt"
go vet ./pkg/openstate/ ./internal/vfs/ ./pkg/vfs/... || { echo "vet first exit 1"; exit 1; }
go test -count=1 ./pkg/openstate/ ./internal/vfs/ 2>&1 | grep -v 'level=' | cut -c1-500 | head -150; r=${PIPESTATUS[0]}; echo "first tests exit $r"
[ "$r" = 0 ] || exit 1
exec ./zz-check.sh
