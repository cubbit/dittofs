#!/usr/bin/env bash
# T15.9's stop on Windows: it builds, vets and lints for Windows here; it runs only on a Windows runner.
set -uo pipefail
rc=0
GOOS=windows go vet ./test/harness/...; r=$?; echo "== vetwin exit $r"; [ $r = 0 ] || rc=1
GOOS=windows go test -c -o /dev/null ./test/harness/fixture/; r=$?; echo "== winbuild exit $r"; [ $r = 0 ] || rc=1
GOOS=darwin go vet ./test/harness/...; r=$?; echo "== vetmac exit $r"; [ $r = 0 ] || rc=1
GOOS=windows go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./test/harness/fixture/ 2>&1 | tail -20; r=${PIPESTATUS[0]}; echo "== lintwin exit $r"; [ $r = 0 ] || rc=1
go test -count=1 -short ./test/harness/fixture/; r=$?; echo "== fixture exit $r"; [ $r = 0 ] || rc=1
echo "== exit $rc"; exit $rc
