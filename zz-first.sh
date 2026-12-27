#!/usr/bin/env bash
# The scripts named in ONLY against Samba and the node; their captures go to ~/wire-node.
set -uo pipefail
D=$(mktemp -d); chmod 755 $D
go test -c -tags=wirediff -o $D/wire.test ./test/wire || exit 1
( cd test/wire && sudo -n env PATH="$PATH" $D/wire.test -test.v -test.run "TestWire/(${ONLY:-.*})/dittofs" -test.artifacts -test.outputdir=$D -test.count=${COUNT:-1} ) > $D/log 2>&1; echo "== run: exit $?"
grep -vE '^=== |--- PASS|^\s*$|level=(INFO|DEBUG)' $D/log | cut -c1-420 | head -${LINES_MAX:-700}
rm -rf ~/wire-node; mkdir ~/wire-node; sudo -n tar -C $D -cf - _artifacts log | tar -C ~/wire-node -xf -; ls ~/wire-node/_artifacts
echo "== end"
