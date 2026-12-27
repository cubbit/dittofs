#!/usr/bin/env bash
gofmt -s -l test/wire internal/node/nodetest; go vet -tags=wirediff ./test/wire; echo "vet tagged exit $?"; go vet ./test/wire; echo "vet exit $?"; go test -count=1 -run 'TestDivergences|TestCheck|TestScripts' ./test/wire; echo "offline exit $?"
