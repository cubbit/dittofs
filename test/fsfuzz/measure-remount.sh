#!/usr/bin/env bash
# Measure fsfuzz remount and round timings against the --dut ref controls.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"
tag="${USER:-fsfuzz}-$$"
bindir="/var/tmp/fsfuzz-measure-$tag"
mkdir -m 0755 -p "$bindir"
bin="$bindir/fsfuzz"
work=$(mktemp -d)
reports="$work/reports"
mkdir -p "$reports"

go build -o "$bin" ./test/fsfuzz/cmd/fsfuzz
chmod 0755 "$bin"

cleanup() {
  sudo "$bin" fixture down --proto smb >/dev/null 2>&1 || true
  sudo "$bin" fixture down --proto nfs >/dev/null 2>&1 || true
  sudo rm -rf "$work" "$bindir" >/dev/null 2>&1 || true
}
trap cleanup EXIT

run_cell() {
  name=$1
  proto=$2
  shift 2
  echo
  echo "===== $name ====="
  set +e
  sudo "$bin" "$@" --reports "$reports/$name"
  rc=$?
  set -e
  echo "run-exit=$rc"
  if [ -f "$reports/$name/mount-options.txt" ]; then
    sudo sed -n '/# round timing/,$p' "$reports/$name/mount-options.txt"
  else
    echo "no timing report at $reports/$name/mount-options.txt"
  fi
  sudo "$bin" fixture down --proto "$proto" >/dev/null 2>&1 || true
}

fixture_up() {
  proto=$1
  shift
  set +e
  sudo "$bin" fixture up "$@"
  up=$?
  if [ "$up" -ne 0 ]; then
    echo "fixture-up-exit=$up (retrying once)"
    sudo "$bin" fixture down --proto "$proto" >/dev/null 2>&1 || true
    sudo "$bin" fixture up "$@"
    up=$?
  fi
  set -e
  echo "fixture-up-exit=$up"
  return "$up"
}

smb_cell() {
  auth=$1
  name="smb-$auth"
  echo
  echo "===== $name fixture ====="
  if ! fixture_up smb --proto smb --dut ref --auth "$auth" --profile sd; then
    sudo "$bin" fixture down --proto smb >/dev/null 2>&1 || true
    return 0
  fi
  run_cell "$name" smb run --proto smb --dut ref --gen 5 --from 1000 --count 300 --minimise=false
}

smb_cell ntlm
smb_cell krb5

echo
echo "===== nfs-v3 fixture ====="
if ! fixture_up nfs --proto nfs --vers 3 --dut ref; then
  sudo "$bin" fixture down --proto nfs >/dev/null 2>&1 || true
else
  run_cell nfs-v3 nfs run --proto nfs --dut ref --gen 5 --from 1000 --count 300 --minimise=false
fi
