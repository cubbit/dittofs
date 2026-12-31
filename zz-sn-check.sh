#!/usr/bin/env bash
# T15.11: the harness's and launchers' tests, the scorer's, the docs, and a refused SMB mount that fails its step.
set -uo pipefail
rc=0
(cd test/harness && go test -count=1 ./plan/ ./registry/ ./run/) || rc=1; echo "== harness exit $rc"
go test -count=1 ./test/launchers/; r=$?; echo "== launchers exit $r"; [ $r = 0 ] || rc=1
python3 -B bench/ditto/score_test.py > zz-sn-out 2>&1; r=$?; tail -4 zz-sn-out; echo "== score exit $r"; [ $r = 0 ] || rc=1
test/harness/bin/dt docs --check; r=$?; echo "== docs exit $r"; [ $r = 0 ] || rc=1
if command -v shellcheck > /dev/null; then shellcheck -S warning bench/ditto/night.sh; echo "== shellcheck exit $?"; else echo "== no shellcheck here"; fi
D=$(mktemp -d); trap 'rm -rf "$D"' EXIT
printf '#!/bin/sh\nexit 3\n' > "$D/night.sh"; chmod +x "$D/night.sh"
awk '/^step\(\) \{/{f=1} f; f&&/^}/{exit}' bench/ditto/night.sh > "$D/step.sh"
( HERE=$D NIGHT=$D RESERVE=0 DEADLINE=$(($(date +%s) + 600)); log() { :; }; . "$D/step.sh"; step start dittofs 1 60 dittofs ); r=$?
echo "step returned $r: $(cat "$D/steps.tsv")"
[ $r = 1 ] && grep -q "	fail	" "$D/steps.tsv" && echo "== refused mount exit 0" || { echo "== refused mount NOT a failure"; rc=1; }
echo "== exit $rc"; exit $rc
