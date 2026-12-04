#!/usr/bin/env bash
#
# pcap-diff.sh — structural wire-diff of a DittoFS capture against a reference
# capture from an official server, for the AD interop corpus (#1237).
#
# It decodes both pcaps with tshark, reduces each to a canonical structural
# skeleton (normalize.py — field shape, volatile values stripped), and diffs
# the skeletons. A non-empty diff means DittoFS emits a structurally different
# wire form than the reference (a missing/extra field, option, or flag) — the
# class of interop bug that "it compiles and a client connects" hides.
#
# Exit status: 0 = structurally identical, 1 = divergence (diff printed),
# 2 = usage or tooling error: a capture missing, tshark failing on one (a
# corrupt capture), or a capture with no field of the asked protocols (nothing
# decoded). A capture that cannot be read is never a divergence or a match.
#
# Usage:
#   pcap-diff.sh --reference ref.pcap --candidate dittofs.pcap --proto kerberos \
#                [--candidate-port 12445] [--candidate-dissector nbss] \
#                [--reference-port 20048 ...] [--skeleton-dir DIR [--skeleton-name N]] \
#                [--proto ldap ...]
#
# DittoFS runs SMB/NFS on non-standard ports; pass --candidate-port so tshark
# applies a dissector to the candidate capture's port: --candidate-dissector
# names it, nbss (SMB) by default, rpc for NFS and MOUNT. --reference-port,
# repeatable, hints the same dissector on a reference port that is not the
# protocol's well-known one, such as knfsd's mountd. --skeleton-dir keeps the
# two skeletons there, as reference.skel and candidate.skel, or as
# N.reference.skel and N.candidate.skel with --skeleton-name N, so diffs of
# several scripts can share one directory. tshark runs with
# an empty configuration directory, so no user preference changes a field.

set -euo pipefail

REF="" CAND="" CAND_PORT="" DISSECTOR="nbss" SKEL_DIR="" SKEL_NAME="" REF_PORTS=() PROTOS=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    -h|--help) grep '^#' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  esac
  [[ $# -ge 2 ]] || { echo "$1 needs a value" >&2; exit 2; }
  case "$1" in
    --reference) REF="$2"; shift 2 ;;
    --candidate) CAND="$2"; shift 2 ;;
    --candidate-port) CAND_PORT="$2"; shift 2 ;;
    --candidate-dissector) DISSECTOR="$2"; shift 2 ;;
    --reference-port) REF_PORTS+=("$2"); shift 2 ;;
    --skeleton-dir) SKEL_DIR="$2"; shift 2 ;;
    --skeleton-name) SKEL_NAME="$2."; shift 2 ;;
    --proto) PROTOS+=("--proto" "$2"); shift 2 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

[[ -z "$REF" || -z "$CAND" ]] && { echo "need --reference and --candidate" >&2; exit 2; }
for pcap in "$REF" "$CAND"; do
  [[ -r "$pcap" ]] || { echo "cannot read the capture $pcap" >&2; exit 2; }
done
command -v tshark >/dev/null || { echo "tshark not found" >&2; exit 2; }
HERE="$(cd "$(dirname "$0")" && pwd)"

# hint PORT: tshark's arguments decoding PORT with the chosen dissector.
# decision: nbss gets no UDP hint, since NetBIOS's session service runs over
# TCP alone and tshark refuses a dissector its port table does not hold; any
# other dissector is hinted on both, so an RPC program's UDP calls decode.
hint() {
  printf '%s\n' -d "tcp.port==$1,$DISSECTOR"
  [[ "$DISSECTOR" == nbss ]] || printf '%s\n' -d "udp.port==$1,$DISSECTOR"
}
cand_hint=() ref_hint=()
[[ -n "$CAND_PORT" ]] && mapfile -t cand_hint < <(hint "$CAND_PORT")
for port in "${REF_PORTS[@]}"; do
  mapfile -t -O "${#ref_hint[@]}" ref_hint < <(hint "$port")
done

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/wireshark"
if [[ -n "$SKEL_DIR" ]]; then
  mkdir -p "$SKEL_DIR"
  ref_skel="$SKEL_DIR/${SKEL_NAME}reference.skel" cand_skel="$SKEL_DIR/${SKEL_NAME}candidate.skel"
else
  ref_skel="$work/reference.skel" cand_skel="$work/candidate.skel"
fi

skel() { # <pcap> <skeleton> <extra tshark args...>
  local pcap="$1" out="$2" status
  shift 2
  set +e
  # The capture comes on stdin: Ubuntu's AppArmor profile for tshark lets it
  # open only files its user owns under /tmp or /var/tmp, so a capture in a
  # checkout under /home is refused by name but read through the shell's fd.
  WIRESHARK_CONFIG_DIR="$work/wireshark" tshark -r - -T pdml "$@" <"$pcap" 2>"$work/tshark.err" \
    | python3 -I "${HERE}/normalize.py" "${PROTOS[@]}" >"$out"
  status=("${PIPESTATUS[@]}")
  set -e
  if [[ ${status[0]} -ne 0 ]]; then
    cat "$work/tshark.err" >&2
    echo "tshark failed on the capture $pcap (exit ${status[0]})" >&2
    exit 2
  fi
  if [[ ${status[1]} -ne 0 ]]; then
    echo "normalize.py found no field to compare in the capture $pcap (exit ${status[1]})" >&2
    exit 2
  fi
}

skel "$REF" "$ref_skel" "${ref_hint[@]}"
skel "$CAND" "$cand_skel" "${cand_hint[@]}"

if diff -u --label "reference:$(basename "$REF")" --label "dittofs:$(basename "$CAND")" \
        "$ref_skel" "$cand_skel"; then
  echo "OK: structurally identical ($(wc -l < "$ref_skel" | tr -d ' ') fields)"
  exit 0
else
  echo "DIVERGENCE: DittoFS wire structure differs from reference (see -/+ above)" >&2
  exit 1
fi
