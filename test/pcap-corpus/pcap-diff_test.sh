#!/usr/bin/env bash
# Tests for pcap-diff.sh's exit status and the dissector hints it gives
# tshark: a capture that cannot be read must exit 2, never 1 (a divergence)
# or 0 (identical), and an NFS candidate on a non-standard port must be
# decoded as RPC.
#
# decision: tshark is replaced by a stand-in on PATH (testdata/bin/tshark),
# because tshark is not installed where this runs. The stand-in treats each
# "capture" as PDML that is already decoded and prints it, so normalize.py and
# diff run for real; it fails on cue (TSHARK_FAIL) and logs its arguments, the
# hints being pcap-diff.sh's output. The same paths against the real tshark, a truncated
# capture among them, are checked by hand on the recording host and written
# in nfs-wire/CAPTURE.md. Withdraw it once tshark runs here.
#
# Usage: ./pcap-diff_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PCAP_DIFF="$HERE/pcap-diff.sh"
FIXTURES="$HERE/testdata/normalize"
FAILURES=0

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export PATH="$HERE/testdata/bin:$PATH" TSHARK_LOG="$work/tshark.log"

# run ARGS...: runs pcap-diff.sh, leaving its status in rc, its stderr in err
# and its stdout in out.
run() {
  : >"$TSHARK_LOG"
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

ref="$work/ref.pdml" cand="$work/cand.pdml"
cp "$FIXTURES/null-call-reply.pdml" "$ref"
cp "$FIXTURES/null-call-reply.pdml" "$cand"

# A missing capture exits 2 naming it, before tshark is run.
run --reference "$work/absent.pcap" --candidate "$cand" --proto rpc
expect "a missing reference exits 2" 2 "$work/absent.pcap"
if [[ -s "$TSHARK_LOG" ]]; then fail "a missing capture still ran tshark"; else ok "a missing capture runs no tshark"; fi
run --reference "$ref" --candidate "$work/absent.pcap" --proto rpc
expect "a missing candidate exits 2" 2 "$work/absent.pcap"

# tshark failing on a capture exits 2 naming it and showing tshark's stderr,
# even when what it printed before failing makes a skeleton.
TSHARK_FAIL=1 run --reference "$ref" --candidate "$cand" --proto rpc
expect "tshark failing exits 2" 2 "tshark failed on the capture $ref"
expect "tshark's own stderr is shown" 2 "cut short"

# A capture where nothing decoded exits 2 naming it.
run --reference "$ref" --candidate "$FIXTURES/undecoded.pdml" --proto rpc
expect "an empty skeleton exits 2" 2 "no field to compare in the capture $FIXTURES/undecoded.pdml"

# Two captures of one shape are identical; of another, a divergence; and the
# skeletons stay in --skeleton-dir.
run --reference "$ref" --candidate "$cand" --proto rpc --skeleton-dir "$work/skel"
expect "identical captures exit 0" 0 ""
if [[ "$out" == "OK: structurally identical"* ]]; then ok "a match says so"; else fail "a match printed '$out'"; fi
if [[ -s "$work/skel/reference.skel" && -s "$work/skel/candidate.skel" ]]; then
  ok "the skeletons stay in --skeleton-dir"
else
  fail "--skeleton-dir $work/skel holds no reference.skel and candidate.skel"
fi
run --reference "$ref" --candidate "$FIXTURES/null-call.pdml" --proto rpc
expect "a divergence exits 1" 1 "DIVERGENCE"

# hints NAME WANT: the tshark arguments the last run logged hold WANT.
hints() {
  if grep -qF -- "$2" "$TSHARK_LOG"; then ok "$1"; else fail "$1: no '$2' in tshark's calls:
$(cat "$TSHARK_LOG")"; fi
}
nohint() {
  if grep -qF -- "$2" "$TSHARK_LOG"; then fail "$1: '$2' in tshark's calls:
$(cat "$TSHARK_LOG")"; else ok "$1"; fi
}

# The candidate's port is decoded as RPC on TCP and UDP when asked, the
# reference's mountd port likewise, and SMB's default stays TCP alone.
run --reference "$ref" --candidate "$cand" --proto rpc --candidate-port 12049 \
  --candidate-dissector rpc --reference-port 20048 --reference-port 20049
expect "an RPC hint runs" 0 ""
hints "the candidate's TCP port is hinted" "-r $cand -T pdml -d tcp.port==12049,rpc -d udp.port==12049,rpc"
hints "each reference port is hinted" "-r $ref -T pdml -d tcp.port==20048,rpc -d udp.port==20048,rpc -d tcp.port==20049,rpc -d udp.port==20049,rpc"
run --reference "$ref" --candidate "$cand" --proto rpc --candidate-port 12445
hints "SMB's default dissector is nbss" "-r $cand -T pdml -d tcp.port==12445,nbss"
nohint "nbss is not hinted on UDP" "udp.port==12445"
nohint "the reference has no hint unasked" "-r $ref -T pdml -d"

# tshark reads an empty configuration directory, never the user's.
cfg="$(cut -d'|' -f1 "$TSHARK_LOG" | sort -u)"
if [[ "$cfg" == empty ]]; then
  ok "tshark runs with an empty configuration directory"
else
  fail "tshark's WIRESHARK_CONFIG_DIR was '$cfg', want empty on every call"
fi

if [[ $FAILURES -gt 0 ]]; then
  echo "$FAILURES failed"
  exit 1
fi
echo "all passed"
