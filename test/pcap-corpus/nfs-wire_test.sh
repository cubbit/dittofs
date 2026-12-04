#!/usr/bin/env bash
# Tests for nfs-wire.sh's arguments, the refusals record makes before it
# changes the host, and diff: a run that cannot record, or a diff that
# cannot read its captures, must stop with exit 2, and a diff, red or not,
# leaves both captures, both skeletons and the diff behind.
#
# record itself needs root, knfsd and tshark; it is run by hand on the
# recording host and written in nfs-wire/CAPTURE.md. Here only the refusals
# it makes before any change run, as a user other than root, so none of them
# can go on to change the host. diff runs the real tshark over knfsd's
# recording of mount-null; where tshark is not installed those cases are
# skipped, and the test says so and exits 75, which dt reports as a command
# that ran nothing.
#
# Usage: ./nfs-wire_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NFS_WIRE="$HERE/nfs-wire.sh"
MOUNT_NULL="$HERE/nfs-wire/mount-null.reference.pcap"
NFS3="$HERE/nfs3/reference.pcap"
NFS40="$HERE/nfs40/reference.pcap"
# knfsd's mountd port in the recording, which the candidate hint names too so
# both sides decode it alike.
MOUNTD_PORT=20048
# Bytes cut off a capture's end, so its last packet ends short.
CUT_BYTES=10
EXIT_NOT_RUN=75
FAILURES=0

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

if [[ $EUID -eq 0 ]]; then
  echo "FAIL: run as a user other than root: as root, record would set the host up"
  exit 1
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# run ARGS...: runs nfs-wire.sh with sudo's variables unset unless the case
# sets them, leaving its status in rc and its stderr in err.
run() {
  env -u SUDO_UID -u SUDO_GID -u SUDO_USER "${vars[@]}" bash "$NFS_WIRE" "$@" >"$work/out" 2>"$work/err"
  rc=$?
  err="$(cat "$work/err")"
}
vars=()

# expect NAME WANT_RC WANT_STDERR: the last run's status, and a text its
# stderr must hold.
expect() {
  if [[ $rc -ne $2 ]]; then
    fail "$1: exit $rc, want $2; stderr: $err"
  elif [[ "$err" != *"$3"* ]]; then
    fail "$1: stderr '$err' leaves out '$3'"
  else
    ok "$1"
  fi
}

# Arguments.
run
expect "no mode prints the usage" 2 "record --script S"
run replay --script mount-null
expect "an unknown mode prints the usage" 2 "record --script S"
run record --target 10.51.0.1:2049 --out "$work/rec"
expect "record needs a script" 2 "--script is required"
run record --script ../mount-null --target 10.51.0.1:2049 --out "$work/rec"
expect "a script name that is a path is refused" 2 "--script ../mount-null is not a script's name"
run record --script mount-null --target
expect "a flag without its value is refused" 2 "--target needs a value"

# record's refusals, each before any change.
vars=(SUDO_UID=1000 SUDO_USER=someone)
run record --script mount-null --out "$work/rec"
expect "record needs a target" 2 "record needs --target"
run record --script mount-null --target 10.51.0.1:2049
expect "record needs an output directory" 2 "record needs --out"
vars=()
run record --script mount-null --target 10.51.0.1:2049 --out "$work/rec"
expect "record refuses without sudo" 2 "SUDO_UID is unset"
vars=(SUDO_UID=0 SUDO_USER=root)
run record --script mount-null --target 10.51.0.1:2049 --out "$work/rec"
expect "record refuses root's own sudo" 2 "SUDO_UID is 0"
vars=(SUDO_UID=1000 SUDO_USER=someone)
run record --script mount-null --target 10.51.0.1:2049 --out "$work/rec"
expect "record refuses without root" 2 "record needs root"
run record --script mount-null --target node --out "$work/rec"
expect "record on the node refuses without root" 2 "record needs root, to capture"
vars=()
run record --script mount-null --target node --out "$work/rec"
expect "record on the node refuses without sudo" 2 "SUDO_UID is unset"
if [[ -e "$work/rec" ]]; then fail "a refused record made its output directory"; else ok "a refused record makes nothing"; fi

# diff's refusals.
run diff --script mount-null --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --out "$work/d0"
expect "diff needs the candidate's port" 2 "--candidate-port"
run diff --script mount-null --reference "$work/absent.pcap" --candidate "$MOUNT_NULL" --candidate-port "$MOUNTD_PORT" --out "$work/d0"
expect "diff refuses a missing capture" 2 "$work/absent.pcap"

if ! command -v tshark >/dev/null; then
  echo "SKIP: tshark not installed: the diffs did not run"
  if [[ $FAILURES -gt 0 ]]; then
    echo "$FAILURES failed"
    exit 1
  fi
  exit "$EXIT_NOT_RUN"
fi
echo "tshark: $(tshark --version | head -n1)"

# artifacts DIR NAME: DIR holds both captures, both skeletons and the diff,
# each named after the script.
artifacts() {
  local f missing=()
  for f in mount-null.reference.pcap mount-null.candidate.pcap mount-null.reference.skel mount-null.candidate.skel mount-null.diff; do
    [[ -s "$1/$f" ]] || missing+=("$f")
  done
  if [[ ${#missing[@]} -eq 0 ]]; then ok "$2"; else fail "$2: $1 lacks ${missing[*]}"; fi
}

# A diff whose skeletons lack a label the script declares exits 2, though
# the two are identical: tshark left both sides alike and the diff blind.
# NFSv4.0's recording holds no MOUNT call, so neither side has mount-null's
# MNT (1).
run diff --script mount-null --reference "$NFS40" --candidate "$NFS40" --candidate-port "$MOUNTD_PORT" --out "$work/d0"
expect "a diff whose skeletons lack mount-null's labels exits 2" 2 "lacks a label mount-null declares"

# A diff of one recording against itself is identical and leaves its
# artifacts. The candidate's port is decoded as RPC: given as mountd's, the
# candidate keeps its MOUNT lines, which a hint of any other dissector loses.
run diff --script mount-null --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --candidate-port "$MOUNTD_PORT" --out "$work/d1"
expect "a diff of two like recordings exits 0" 0 ""
artifacts "$work/d1" "an identical diff keeps its artifacts"
if grep -q '^mount/mount.procedure_v3=MNT (1)$' "$work/d1/mount-null.candidate.skel" 2>/dev/null; then
  ok "the candidate's port is decoded as RPC"
else
  fail "$work/d1/mount-null.candidate.skel holds no 'mount/mount.procedure_v3=MNT (1)': the candidate's port was not decoded as RPC"
fi

# A diff against another recording is a divergence, and keeps its artifacts.
run diff --script mount-null --reference "$MOUNT_NULL" --candidate "$NFS3" --candidate-port "$MOUNTD_PORT" --out "$work/d2"
expect "a diff of two unlike recordings exits 1" 1 ""
artifacts "$work/d2" "a red diff keeps its artifacts"
if grep -q DIVERGENCE "$work/d2/mount-null.diff"; then ok "the diff file holds the divergence"; else fail "$work/d2/mount-null.diff holds no DIVERGENCE"; fi
if [[ "$err" == *"mount-null: no divergence excuses"* ]]; then
  ok "the divergence check names a line no entry excuses"
else
  fail "the red diff's stderr names no line the divergence check left unexcused: $err"
fi

# The divergence check, over udp-null's entry, which excuses the replies'
# RPC fields on the reference's side. mount-null's recording against itself
# holds udp-null's labels and no difference, so the entry no longer differs.
run diff --script udp-null --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --candidate-port "$MOUNTD_PORT" --out "$work/d4"
expect "a diff whose entry no longer differs exits 1" 1 "the divergence udp-null rpc/rpc.msgtyp=Reply (1) no longer differs"
# Against its calls alone, every reply's RPC fields are the reference's
# alone and excused, and the reply bodies' fields, which sit under no
# entry's field, are not.
tshark -r - -d "tcp.port==$MOUNTD_PORT,rpc" -Y 'rpc.msgtyp == 0' -w "$work/calls.pcap" <"$MOUNT_NULL" 2>/dev/null
run diff --script udp-null --reference "$MOUNT_NULL" --candidate "$work/calls.pcap" --candidate-port "$MOUNTD_PORT" --out "$work/d5"
expect "a diff with lines beyond its entry exits 1" 1 'no divergence excuses "-mount/mount.status=OK (0)"'
if [[ "$err" == *'excuses "-rpc/rpc.msgtyp=Reply (1)'* || "$err" == *"udp-null rpc/rpc.msgtyp=Reply (1) no longer differs"* ]]; then
  fail "the entry did not excuse the replies' RPC fields, or was not held by them: $err"
else
  ok "the entry excuses and is held by the replies' RPC fields"
fi

# A truncated capture is a capture that could not be read, never a diff.
head -c "-$CUT_BYTES" "$MOUNT_NULL" >"$work/cut.pcap"
run diff --script mount-null --reference "$work/cut.pcap" --candidate "$MOUNT_NULL" --candidate-port "$MOUNTD_PORT" --out "$work/d3"
expect "a diff of a truncated capture exits 2" 2 ""
if grep -q 'tshark failed on the capture' "$work/d3/mount-null.diff"; then
  ok "the diff file says tshark failed"
else
  fail "$work/d3/mount-null.diff does not say 'tshark failed on the capture'"
fi

if [[ $FAILURES -gt 0 ]]; then
  echo "$FAILURES failed"
  exit 1
fi
echo "all passed"
