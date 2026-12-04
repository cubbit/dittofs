#!/usr/bin/env bash
# Tests for normalize.py, at the skeleton pcap-diff.sh diffs: each case feeds
# hand-written PDML in tshark's shape and checks which skeletons are equal,
# which differ, and which lines they hold. A rule that drops a compared value,
# or keeps a volatile one, turns a divergence into "identical" or a self-diff
# into a divergence, and nothing downstream notices.
#
# The fixtures live in testdata/normalize/; a fixture's @NAME@ tokens are
# filled per case, so a pair differs in the one value the case names. No
# tshark is needed.
#
# Usage: ./normalize_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NORMALIZE="$HERE/normalize.py"
FIXTURES="$HERE/testdata/normalize"
FAILURES=0

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

# render FIXTURE NAME=VALUE...: the fixture with each @NAME@ replaced.
render() {
  local pdml kv
  pdml="$(cat "$FIXTURES/$1")"
  shift
  for kv in "$@"; do
    pdml="${pdml//@${kv%%=*}@/${kv#*=}}"
  done
  printf '%s\n' "$pdml"
}

# skel PROTO...: the skeleton of the PDML on stdin, kept to PROTO's trees.
skel() {
  local args=() p
  for p in "$@"; do args+=(--proto "$p"); done
  python3 -I "$NORMALIZE" "${args[@]}"
}

# differ NAME A B / same NAME A B: two skeletons differ, or are equal.
differ() {
  if [[ "$2" != "$3" ]]; then ok "$1"; else fail "$1: the skeletons are equal, want them to differ"; fi
}
same() {
  if [[ "$2" == "$3" ]]; then ok "$1"; else fail "$1: the skeletons differ, want them equal:
$(diff <(printf '%s\n' "$2") <(printf '%s\n' "$3"))"; fi
}

# has NAME SKEL LINE / lacks NAME SKEL PATTERN: a line is in the skeleton, or
# no line matches the extended regex PATTERN.
has() {
  if grep -qxF -- "$3" <<<"$2"; then ok "$1"; else fail "$1: no line '$3' in:
$2"; fi
}
lacks() {
  local hit
  if hit="$(grep -E -- "$3" <<<"$2")"; then fail "$1: want no line matching '$3', got:
$hit"; else ok "$1"; fi
}

# A stateid: its seqid is compared, an ordinary one's other is not, a special
# one is compared whole, and an open-owner's seqid outside it stays dropped.
OTHER_A=0123456789abcdef01234567 OTHER_B=fedcba9876543210fedcba98
ZEROS=000000000000000000000000
stateid() { render stateid.pdml "OWNER_SEQID=${3:-5}" "SEQID=$1" "OTHER=$2" | skel nfs; }
seq1a="$(stateid 1 "$OTHER_A")"
differ "a stateid's seqid is compared" "$seq1a" "$(stateid 2 "$OTHER_A")"
same "an ordinary stateid's other is not" "$seq1a" "$(stateid 1 "$OTHER_B")"
differ "the current stateid differs from an ordinary one of seqid 1" "$seq1a" "$(stateid 1 "$ZEROS")"
same "an open-owner's seqid outside a stateid stays dropped" "$seq1a" "$(stateid 1 "$OTHER_A" 6)"
has "the seqid sits under the stateid's path" "$seq1a" \
  "nfs/nfs.ops.count/nfs.opcode=CLOSE (4)/nfs.stateid/nfs.stateid.seqid=1"
lacks "the stateid's hashes are dropped" "$seq1a" 'hash'

# ACCESS: the opcode's annotation and the ACL's ACE count are cut from the
# label, and the granted bits are compared as values instead.
# bit SHOW: the bit tshark shows as SHOW, True or False.
bit() { if [[ $1 == True ]]; then echo 1; else echo 0; fi; }
access() {
  render access.pdml "ANNOTATION=$1" "RD=$2" "RDBIT=$(bit "$2")" "LU=$3" "LUBIT=$(bit "$3")" "ACES=$4" | skel nfs
}
acc="$(access ', [Allowed: RD LU]' True True ' (3 ACEs)')"
same "an ACCESS annotation and an ACE count are cut" "$acc" "$(access ', [Access Denied: LU], [Allowed: RD]' True True ' (4 ACEs)')"
has "the ACCESS label ends at its number" "$acc" "nfs/nfs.ops.count/nfs.opcode=ACCESS (3)"
has "the ACL label ends at its number" "$acc" "nfs/nfs.ops.count/nfs.opcode=GETATTR (9)/nfs.attr=ACL (12)"
granted="$(access ', [Allowed: RD]' True False ' (3 ACEs)')"
differ "two ACCESS replies granting different rights differ" "$acc" "$granted"
has "a denied bit is labelled with its value" "$granted" \
  "nfs/nfs.ops.count/nfs.opcode=ACCESS (3)/nfs.access_rights/nfs.access_lookup=False"

# Each status a reply carries is compared: RPC's accept state, NFSv3's,
# MOUNT's (an MNT answered OK against one refused) and a COMPOUND's.
OK_ACCEPT='RPC executed successfully (0)'
status() { render status.pdml "ACCEPT=${1:-$OK_ACCEPT}" "NFS3=${2:-NFS3_OK (0)}" "MOUNT=${3:-OK (0)}" "NFS4=${4:-NFS4_OK (0)}" | skel rpc nfs mount; }
base="$(status)"
differ "an RPC accept state is compared" "$base" "$(status "remote can't support program (1)")"
differ "an NFSv3 status is compared" "$base" "$(status "" "NFS3ERR_NOENT (2)")"
differ "an MNT refused differs from one answered OK" "$base" "$(status "" "" "ERR_NOENT (2)")"
differ "a COMPOUND's status is compared" "$base" "$(status "" "" "" "NFS4ERR_NOENT (2)")"
has "an NFSv3 procedure is labelled" "$base" "nfs/nfs.procedure_v3=LOOKUP (3)"
has "a MOUNT procedure is labelled" "$base" "mount/mount.procedure_v3=MNT (1)"
# A normalised name beside a compared status masks only itself.
has "a dropped field beside a status keeps the status" "$base" "mount/mount.status=OK (0)"
lacks "the dropped field is gone" "$base" 'fhandle'

# AUTH_ERROR's reason is compared, and a label whose name holds parentheses
# is cut after its number, not after the first parenthesis.
auth() { render auth-error.pdml "REASON=$1" | skel rpc; }
badcred="$(auth 'bad credential (seal broken) (1)')"
differ "an AUTH_ERROR reason is compared" "$badcred" "$(auth 'client must begin new session (2)')"
has "a reason's label keeps its parentheses" "$badcred" \
  "rpc/rpc.msgtyp=Reply (1)/rpc.state_auth=bad credential (seal broken) (1)"

# A reply's RPC fields sit under its message type, and the capture's request
# and response tracking is dropped: a call whose reply was captured has the
# same call lines as one whose reply was not.
alone="$(skel rpc <"$FIXTURES/null-call.pdml")"
paired="$(skel rpc <"$FIXTURES/null-call-reply.pdml")"
same "a call's lines do not depend on its reply's capture" "$alone" \
  "$(grep -v '^rpc/rpc\.msgtyp=Reply (1)' <<<"$paired")"
has "a reply's fields nest under its message type" "$paired" \
  "rpc/rpc.msgtyp=Reply (1)/rpc.state_accept=RPC executed successfully (0)"
has "a call's fields stay flat" "$alone" "rpc/rpc.msgtyp=Call (0)"
lacks "no tracking field is kept" "$paired" 'rpc\.(repframe|reqframe|time)'

# An empty array is told by its missing count and elements, as a list with
# one is by having them: tshark's "no values" marker for it is dropped, so a
# reply listing no location has no line under the list that one listing a
# location lacks.
NO_VALUES='<field name="rpc.array_no_values" showname="no values" show="" value=""/>'
ONE_LOCATION='<field name="rpc.array.len" showname="num: 1" show="1" value="00000001"/><field name="nfs.servers" showname="servers" show="" value=""/>'
locations() { render fs-locations.pdml "LOCATIONS=$1" | skel nfs; }
none="$(locations "$NO_VALUES")"
lacks "an empty array's marker is dropped" "$none" 'array_no_values'
differ "an empty location list differs from one listing a location" "$none" "$(locations "$ONE_LOCATION")"
lacks "an empty location list has no line under the list" "$none" 'nfs\.fattr4\.fs_location/'

# A rule names a field, never a message: no dropped prefix is the name of a
# protocol the corpus compares.
PROTOCOLS=(kerberos spnego ldap nfs mount nlm stat rpc smb2)
# shellcheck disable=SC2016  # the program is Python's, read from argv
if wide="$(python3 -I -c '
import importlib.util, sys
spec = importlib.util.spec_from_file_location("normalize", sys.argv[1])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
print(" ".join(d for d in m.DROP_FIELDS if d in sys.argv[2:]))
' "$NORMALIZE" "${PROTOCOLS[@]}")" && [[ -z "$wide" ]]; then
  ok "no dropped prefix names a whole protocol"
else
  fail "DROP_FIELDS drops whole protocols: '$wide'"
fi

# A capture in which nothing of the asked protocol decoded fails, rather than
# giving an empty skeleton that equals another empty one.
out="$(skel nfs <"$FIXTURES/undecoded.pdml" 2>"$work/err")"
rc=$?
err="$(cat "$work/err")"
if [[ $rc -ne 0 && -z "$out" && "$err" == *"no field of nfs"* ]]; then
  ok "an empty skeleton fails"
else
  fail "an empty skeleton: exit $rc, stdout '$out', stderr '$err'; want nonzero, nothing, 'no field of nfs'"
fi

if [[ $FAILURES -gt 0 ]]; then
  echo "$FAILURES failed"
  exit 1
fi
echo "all passed"
