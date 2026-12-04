#!/usr/bin/env bash
# Tests for pcap-diff.sh's exit status and the dissector hints it gives
# tshark, run with the real tshark over captures already in the corpus: a
# capture that cannot be read must exit 2, never 1 (a divergence) or 0
# (identical), and a hint must change how its own side decodes, and only that
# side.
#
# The cases that run before tshark (the arguments, a missing capture) run
# anywhere. Where tshark is not installed the rest are skipped, and the test
# says so and exits 75, which dt reports as a command that ran nothing, so a
# host without tshark never counts as a pass.
#
# Usage: ./pcap-diff_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PCAP_DIFF="$HERE/pcap-diff.sh"
# knfsd's MOUNT and NFS NULLs, MNT, EXPORT and UMNT, mountd on port 20048.
MOUNT_NULL="$HERE/nfs-wire/mount-null.reference.pcap"
NFS3="$HERE/nfs3/reference.pcap"
SMB="$HERE/smb-sd/reference.pcap"
MOUNTD_PORT=20048
SMB_PORT=445
# Bytes cut off a capture's end, so its last packet ends short.
CUT_BYTES=10
EXIT_NOT_RUN=75
FAILURES=0

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

finish() {
  if [[ $FAILURES -gt 0 ]]; then
    echo "$FAILURES failed"
    exit 1
  fi
  echo "all passed"
  exit 0
}

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# run ARGS...: runs pcap-diff.sh, leaving its status in rc, its stderr in err
# and its stdout in out.
run() {
  out="$(bash "$PCAP_DIFF" "$@" 2>"$work/err")"
  rc=$?
  err="$(cat "$work/err")"
}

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

# mount_lines NAME SKEL WANT: whether SKEL holds a line of the MOUNT tree,
# WANT being "some" or "none".
mount_lines() {
  local got=none
  grep -q '^mount/' "$2" 2>/dev/null && got=some
  if [[ $got == "$3" ]]; then ok "$1"; else fail "$1: $2 holds $got MOUNT lines, want $3"; fi
}

# A flag with no value is a usage error.
run --candidate "$MOUNT_NULL" --reference
expect "a flag without its value exits 2" 2 "--reference needs a value"

# A missing capture exits 2 naming it, before tshark is run.
run --reference "$work/absent.pcap" --candidate "$MOUNT_NULL" --proto rpc
expect "a missing reference exits 2" 2 "$work/absent.pcap"
run --reference "$MOUNT_NULL" --candidate "$work/absent.pcap" --proto rpc
expect "a missing candidate exits 2" 2 "$work/absent.pcap"

if ! command -v tshark >/dev/null; then
  echo "SKIP: tshark not installed: the cases that decode a capture did not run"
  [[ $FAILURES -eq 0 ]] || finish
  exit "$EXIT_NOT_RUN"
fi
echo "tshark: $(tshark --version | head -n1)"

# Two runs of one capture are identical; two different captures diverge.
run --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --proto rpc --skeleton-dir "$work/skel"
expect "one capture on both sides exits 0" 0 ""
if [[ "$out" == "OK: structurally identical"* ]]; then ok "a match says so"; else fail "a match printed '$out'"; fi
if [[ -s "$work/skel/reference.skel" && -s "$work/skel/candidate.skel" ]]; then
  ok "the skeletons stay in --skeleton-dir"
else
  fail "--skeleton-dir $work/skel holds no reference.skel and candidate.skel"
fi
run --reference "$MOUNT_NULL" --candidate "$NFS3" --proto rpc
expect "two different captures exit 1" 1 "DIVERGENCE"

# --skeleton-name names both skeletons, so two diffs share one directory.
run --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --proto rpc --skeleton-dir "$work/named" --skeleton-name one
run --reference "$NFS3" --candidate "$NFS3" --proto rpc --skeleton-dir "$work/named" --skeleton-name two
if cmp -s "$work/named/one.reference.skel" "$work/skel/reference.skel" &&
  [[ -s "$work/named/one.candidate.skel" && -s "$work/named/two.reference.skel" && -s "$work/named/two.candidate.skel" ]] &&
  ! cmp -s "$work/named/one.reference.skel" "$work/named/two.reference.skel"; then
  ok "named skeletons of two diffs share a directory"
else
  fail "$work/named holds $(cd "$work/named" 2>/dev/null && echo *), want one.* and two.* skeletons, one's the first diff's"
fi

# tshark failing on a capture exits 2 naming it and showing tshark's stderr,
# even when the packets before the cut decode into a skeleton.
head -c "-$CUT_BYTES" "$MOUNT_NULL" >"$work/cut.pcap"
run --reference "$work/cut.pcap" --candidate "$MOUNT_NULL" --proto rpc
expect "tshark failing exits 2" 2 "tshark failed on the capture $work/cut.pcap"
expect "tshark's own stderr is shown" 2 "cut short"

# A capture where nothing of the asked protocol decoded exits 2 naming it.
run --reference "$NFS3" --candidate "$MOUNT_NULL" --proto nlm
expect "an empty skeleton exits 2" 2 "no field to compare in the capture $NFS3"

# A reference port hint decodes the reference alone: mountd's port read as
# SMB's nbss, the default dissector, loses the reference's MOUNT lines and
# keeps the candidate's, and the same hint on the candidate puts the two
# sides back in step. tshark refuses nbss on UDP, so an exit 0 also shows
# nbss is hinted on TCP alone.
run --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --proto rpc --proto mount \
  --reference-port "$MOUNTD_PORT" --skeleton-dir "$work/refhint"
expect "a hint on the reference alone diverges" 1 "DIVERGENCE"
mount_lines "the hinted reference decodes no MOUNT" "$work/refhint/reference.skel" none
mount_lines "the unhinted candidate decodes MOUNT" "$work/refhint/candidate.skel" some
run --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --proto rpc --proto mount \
  --reference-port "$MOUNTD_PORT" --candidate-port "$MOUNTD_PORT"
expect "the same nbss hint on both sides exits 0" 0 ""

# An rpc hint is given on TCP and UDP, both of which tshark accepts, and
# keeps mountd's port decoding as MOUNT.
run --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --proto rpc --proto mount \
  --reference-port "$MOUNTD_PORT" --candidate-port "$MOUNTD_PORT" --candidate-dissector rpc \
  --skeleton-dir "$work/rpchint"
expect "an rpc hint on both sides exits 0" 0 ""
mount_lines "an rpc hint keeps MOUNT" "$work/rpchint/candidate.skel" some

# The candidate's hint reaches the candidate: SMB's port read as RPC leaves
# no SMB2 field in it.
run --reference "$SMB" --candidate "$SMB" --proto smb2 --candidate-port "$SMB_PORT" --candidate-dissector rpc
expect "an rpc hint on the candidate's SMB port decodes no SMB2" 2 "no field to compare in the capture $SMB"

# tshark reads an empty configuration directory, never the caller's: a
# caller's decode-as entry reading NFS's port as nbss would leave no NFS.
mkdir "$work/cfg"
printf 'decode_as_entry: tcp.port,2049,(none),NBSS\n' >"$work/cfg/decode_as_entries"
WIRESHARK_CONFIG_DIR="$work/cfg" run --reference "$MOUNT_NULL" --candidate "$MOUNT_NULL" --proto nfs
expect "the caller's tshark configuration is ignored" 0 ""

finish
