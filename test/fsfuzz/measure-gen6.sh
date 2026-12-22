#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
bin=/var/tmp/fsfuzz-measure-bin
go build -o "$bin" ./test/fsfuzz/cmd/fsfuzz
out=$(mktemp -d /tmp/fsfuzz-measure-XXXXXX)
sudo chmod 0755 "$out"
cleanup() { sudo "$bin" fixture down --proto nfs || true; }
trap cleanup EXIT
echo "== fixture up (vers 3, ref) =="
/usr/bin/time -f "fixture-up wall=%e s" sudo "$bin" fixture up --proto nfs --vers 3 --dut ref
echo "== gen 5 50 rounds =="
/usr/bin/time -f "gen5-50 wall=%e s" sudo "$bin" run --proto nfs --dut ref --gen 5 --from 1 --count 50 --minimise=false --stop --reports "$out/gen5"
echo "== gen 6 50 rounds =="
/usr/bin/time -f "gen6-50 wall=%e s" sudo "$bin" run --proto nfs --dut ref --gen 6 --from 1 --count 50 --minimise=false --stop --reports "$out/gen6"
echo "== gen 6 coverage =="
cat "$out/gen6/mount-options.txt"
