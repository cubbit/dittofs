#!/usr/bin/env bash
# Vet, the offline tests, the generated docs, the live scripts, and the suite as dt grades it.
set -uo pipefail
D=$(mktemp -d); chmod 755 $D
echo "== gofmt: $(gofmt -s -l test/wire internal/node/nodetest | tr '\n' ' ')"
( go vet -tags=wirediff ./test/wire ./internal/node/nodetest > $D/v1 2>&1; echo "== vet tagged exit $?" >> $D/v1 ) &
( go test -count=1 ./test/wire > $D/v2 2>&1; echo "== offline exit $?" >> $D/v2 ) &
( cp docs/internals/testing.md $D/testing.md; test/harness/bin/dt docs > $D/v3 2>&1; echo "== dt docs exit $?" >> $D/v3
  diff $D/testing.md docs/internals/testing.md > $D/docs.diff && echo "== docs unchanged" >> $D/v3
  test/harness/bin/dt docs --check >> $D/v3 2>&1; echo "== dt docs --check exit $?" >> $D/v3 ) &
wait
cat $D/v1 $D/v2 $D/v3 | cut -c1-500; echo "== docs diff"; cut -c1-300 $D/docs.diff | head -40
go test -c -tags=wirediff -o $D/wire.test ./test/wire || exit 1
( cd test/wire && sudo -n env PATH="$PATH" $D/wire.test -test.v -test.run "TestWire/(${ONLY:-.*})/dittofs" -test.artifacts -test.outputdir=$D -test.count=1 ) > $D/log 2>&1; echo "== run: exit $?"
grep -vE '^=== |--- PASS|^\s*$|level=(INFO|DEBUG)' $D/log | cut -c1-420 | head -300
rm -rf ~/wire-node; mkdir ~/wire-node; sudo -n tar -C $D -cf - _artifacts log | tar -C ~/wire-node -xf -; ls ~/wire-node/_artifacts
echo "== dt run"; test/harness/bin/dt run smb-wire > $D/dt 2>&1; echo "== dt run smb-wire exit $?"; tail -80 $D/dt | cut -c1-400
test/harness/bin/dt run smb-wire TestWire/negotiate > $D/dt1 2>&1; echo "== dt run smb-wire TestWire/negotiate exit $?"; tail -30 $D/dt1 | cut -c1-300
echo "== end"
