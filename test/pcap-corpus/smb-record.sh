#!/usr/bin/env bash
#
# smb-record.sh — record Samba's reference captures for the SMB areas.
#
# Starts the domain controller of test/integration/ad-dc and the Samba member
# server of test/fsfuzz/fixture/smb on a docker network of their own, and
# runs Samba's own clients (smbclient, rpcclient, smbcacls, smbtorture) from a
# third container against the member's share, each area under tcpdump on the
# network's bridge:
#
#   session  NEGOTIATE at each dialect from 2.1 to 3.1.1, and from an SMB1
#            client; SESSION_SETUP with NTLM, Kerberos, a wrong password and
#            no user; reauthentication, a reconnect that names the previous
#            session, a second connection bound to one, LOGOFF and ECHO. The
#            member's cifs/ keys are kept as <outdir>/session/cifs.keytab
#   tree     TREE_CONNECT, one of a share that does not exist, and
#            TREE_DISCONNECT; srvsvc, wkssvc and lsarpc over IPC$
#   io       CREATE with its contexts, READ, WRITE, FLUSH, CLOSE, and chains
#   info     QUERY_DIRECTORY, QUERY_INFO and SET_INFO; streams, rename, links
#   lease    leases v1 and v2, oplocks, and their breaks
#   durable  durable handles v1 and v2, reconnect, replay, app instance ids
#   lock     LOCK, a blocked one, CANCEL; CHANGE_NOTIFY
#   sd       security descriptors, queried and set
#   ioctl    the control codes
#
# Every client requires signing and none asks for encryption: an encrypted
# message cannot be cut. An area with an encrypted message fails, and so does
# one with no SMB2 frame, or with an unsigned request, but for NEGOTIATE, ECHO
# and the SESSION_SETUP of a session with no key yet, which Samba's client does
# not sign, and the two requests of the session area's anonymous session, which
# has no key.
#
# For the durable area alone the share also gets `kernel share modes = no` and
# `posix locking = no`, without which Samba grants no durable handle beside
# the fixture's `kernel oplocks = no` (smb.conf(5), "durable handles").
#
# The only credentials used are the fixture's own, committed ones; the domain
# and its keys are made for the run and gone after it.
#
# Each area's frames with a payload between the client and the member's port
# 445 are kept in <outdir>/<area>/reference.pcap. <outdir>/versions names the
# servers', the client's and the tools' versions.
#
# Run it on a throwaway host: it starts privileged containers, which loop
# mount a filesystem, and adds a docker network with its bridge and firewall
# rules. It refuses to start unless SMB_RECORD_THROWAWAY_HOST=1 says the host
# is one, or when a container or network of its names is already there. On
# exit it removes the containers and the network it made; the images stay.
#
# Needs root, docker, tcpdump and tshark. Run by hand; no suite runs it.
#
# Usage:
#   sudo SMB_RECORD_THROWAWAY_HOST=1 smb-record.sh <outdir> [area...]

set -euo pipefail

[[ $# -ge 1 ]] || { grep '^#' "$0" | sed -n '3,$s/^# \{0,1\}//p'; exit 2; }
[[ ${SMB_RECORD_THROWAWAY_HOST:-} == 1 ]] || {
  echo "refusing: starts privileged containers and a docker network; set SMB_RECORD_THROWAWAY_HOST=1 on a throwaway host" >&2
  exit 2
}
[[ $EUID -eq 0 ]] || { echo "needs root" >&2; exit 2; }
for t in docker tcpdump tshark; do
  command -v "$t" >/dev/null || { echo "missing: $t" >&2; exit 2; }
done
mkdir -p "$1"
out="$(realpath "$1")"; shift
all=(session tree io info lease durable lock sd ioctl)
areas=("$@")
[[ ${#areas[@]} -gt 0 ]] || areas=("${all[@]}")
for a in "${areas[@]}"; do
  [[ " ${all[*]} " == *" $a "* ]] || { echo "unknown area: $a (one of: ${all[*]})" >&2; exit 2; }
done

here="$(dirname "$(realpath "$0")")"
repo="$(realpath "$here/../..")"
source "$here/capture.sh"

net=smb-record bridge=smbrec0
dc=smb-record-dc ref=smb-record-ref client=smb-record-client
dc_ip=10.89.78.10 ref_ip=10.89.78.11 client_ip=10.89.78.12
# The suite's smbtorture image, whose Samba is the client of every area.
toolbox=quay.io/samba.org/samba-toolbox:v0.8
# The fixture's committed credentials.
user='DITTOFS\alice%TestPassword01!' admin='DITTOFS\Administrator%Passw0rd!2024'
server=ref.dittofs.ad

for c in "$dc" "$ref" "$client"; do
  ! docker container inspect "$c" >/dev/null 2>&1 || { echo "container $c exists and is not this run's" >&2; exit 2; }
done
! docker network inspect "$net" >/dev/null 2>&1 || { echo "network $net exists and is not this run's" >&2; exit 2; }

scratch="$(mktemp -d /tmp/smb-record.XXXXXX)"
cleanup() {
  set +e
  capture_stop
  docker rm -f -v "$client" "$ref" "$dc" >/dev/null 2>&1
  docker network rm "$net" >/dev/null 2>&1
  rm -rf --one-file-system "$scratch"
}
trap cleanup EXIT

# wait_for <seconds> <what> <cmd...>: poll until cmd succeeds.
wait_for() {
  local n="$1" what="$2" i; shift 2
  for ((i = 0; i < n; i++)); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 1
  done
  echo "$what: not ready after $n s" >&2
  return 1
}

echo "building the images"
docker build -q -t dittofs-ad-dc-test "$repo/test/integration/ad-dc" >/dev/null
docker build -q -t fsfuzz-ref -f "$repo/test/fsfuzz/fixture/smb/Dockerfile.ref" "$repo/test/fsfuzz/fixture/smb" >/dev/null
docker pull -q "$toolbox" >/dev/null

echo "starting the domain controller and the member"
docker network create --subnet 10.89.78.0/24 -o com.docker.network.bridge.name="$bridge" "$net" >/dev/null
mkdir "$scratch/keytabs"
docker run -d --privileged --name "$dc" --hostname dc --network "$net" --ip "$dc_ip" \
  -v "$scratch/keytabs:/keytabs" dittofs-ad-dc-test >/dev/null
wait_for 300 "the domain controller" test -e "$scratch/keytabs/.ready" || { docker logs --tail 40 "$dc" >&2; exit 1; }
docker exec "$dc" samba-tool dns add 127.0.0.1 dittofs.ad ref A "$ref_ip" -U 'Administrator%Passw0rd!2024' >/dev/null
docker run -d --privileged --name "$ref" --hostname ref --network "$net" --ip "$ref_ip" \
  -e DC_IP="$dc_ip" fsfuzz-ref >/dev/null
wait_for 180 "the member" docker exec "$ref" test -f /srv/.ready || { docker logs --tail 40 "$ref" >&2; exit 1; }
# The name the client's Kerberos ticket is for, so its keys export under it.
docker exec "$dc" samba-tool spn add "cifs/$server" 'REF$' >/dev/null

cat >"$scratch/krb5.conf" <<EOF
[libdefaults]
    default_realm = DITTOFS.AD
    dns_lookup_realm = false
    dns_lookup_kdc = false
[realms]
    DITTOFS.AD = {
        kdc = $dc_ip
    }
[domain_realm]
    .dittofs.ad = DITTOFS.AD
EOF
docker run -d --name "$client" --hostname client --network "$net" --ip "$client_ip" \
  --dns "$dc_ip" --dns-search dittofs.ad -v "$scratch/krb5.conf:/etc/krb5.conf:ro" \
  --entrypoint sleep "$toolbox" infinity >/dev/null

{
  echo "member: $(docker exec "$ref" smbd --version)"
  echo "client: $(docker exec "$client" smbclient --version)"
  echo "tshark: $(tshark --version 2>/dev/null | head -1)"
  echo "kernel: $(uname -r)"
} | tee "$out/versions"

# smb <smbclient args...>: smbclient on the share as alice, signing required.
smb() { docker exec -i "$client" smbclient "//$server/profiles" -U "$user" --client-protection=sign "$@"; }

# refused <status> <cmd...>: cmd must fail and name that NT status.
refused() {
  local want="$1" got; shift
  if got="$("$@" 2>&1)"; then echo "expected $want, and it succeeded: $*" >&2; return 1; fi
  [[ "$got" == *"$want"* ]] || { echo "expected $want: $got" >&2; return 1; }
}

# torture <test...>: each smbtorture test on the share as alice, signing
# required, which smbtorture reads from the configuration alone. A test's
# verdict is about Samba, not about the capture, so a failure is printed and
# the recording goes on.
torture() {
  local t
  for t in "$@"; do
    if docker exec "$client" timeout 120 smbtorture "//$server/profiles" -U "$user" \
      --option='client signing=required' --option=torture:smbd=false "$t" >"$scratch/torture.log" 2>&1; then
      echo "  $t: ok"
    else
      echo "  $t: $(grep -m1 -E '^(failure|error|skip)|Unknown' "$scratch/torture.log" || tail -1 "$scratch/torture.log")"
    fi
  done
}

# rpc <rpcclient command>: one RPC command over a named pipe of the member.
rpc() { docker exec "$client" rpcclient "ncacn_np:$server" -U "$user" --client-protection=sign -c "$1"; }

# start_dump <area>: tcpdump on the bridge until stop_dump, for the client's
# traffic with the member's SMB port.
start_dump() {
  mkdir -p "$out/$1"
  rm -f "$out/$1/reference.pcap" "$out/$1/refused.pcap" # an earlier run's, whose keytab this one replaces
  capture_start "$bridge" "host $client_ip and host $ref_ip and tcp port 445" "$scratch/$1.pcap"
}

# frames <capture> <filter>: how many of its frames the filter matches.
frames() { tshark -r "$1" -Y "$2" 2>/dev/null | wc -l; }

# stop_dump <area>: keep the frames with a payload, unless none is SMB2, one is
# an encrypted message, which opens with 0xFD 'SMB' after its direct-TCP header,
# or a request that should be signed is not: the session area's anonymous
# session alone sends such, a TREE_CONNECT and a TREE_DISCONNECT. No
# SESSION_SETUP is checked: one of a session with no key yet is unsigned, and
# nothing in its header tells it from a reauthentication or a bind. A capture
# refused is kept as refused.pcap. tshark works in $scratch: Ubuntu's AppArmor
# profile gives it no other directory.
stop_dump() {
  sleep 1 # bounded: lets the last replies cross the bridge before the capture stops
  capture_stop
  local f="$scratch/$1.reference.pcap" smb2 encrypted unsigned anonymous=0
  tshark -r "$scratch/$1.pcap" -Y 'tcp.len > 0' -F pcap -w "$f" 2>/dev/null
  smb2="$(frames "$f" smb2)"
  encrypted="$(frames "$f" 'tcp.payload[4:4] == fd:53:4d:42')"
  unsigned="$(frames "$f" 'smb2.flags.response == 0 && smb2.flags.signature == 0 && !(smb2.cmd in {0, 1, 13})')"
  echo "$1: $smb2 SMB2 frames, $(stat -c %s "$f") bytes, $encrypted encrypted, $unsigned requests unsigned"
  [[ "$1" != session ]] || anonymous=2
  if ((smb2 == 0 || encrypted != 0 || unsigned != anonymous)); then
    cp "$f" "$out/$1/refused.pcap"
    return 1
  fi
  cp "$f" "$out/$1/reference.pcap"
}

area_session() {
  local m
  for m in SMB2_10 SMB3_00 SMB3_02 SMB3_11; do
    smb -m "$m" -c 'echo 1 dittofs; logoff' >/dev/null
  done
  # An SMB1 client offering SMB2: its SMB1 NEGOTIATE gets an SMB2 answer.
  smb --option=clientminprotocol=NT1 -m SMB3 -c quit >/dev/null
  docker exec "$client" smbclient "//$server/profiles" -U 'alice@DITTOFS.AD%TestPassword01!' \
    --use-kerberos=required --client-protection=sign -c quit
  refused NT_STATUS_LOGON_FAILURE docker exec "$client" smbclient "//$server/profiles" \
    -U 'DITTOFS\alice%wrong' --client-protection=sign -c quit
  # No user: an anonymous session has no key, so nothing it sends is signed.
  docker exec "$client" smbclient "//$server/IPC\$" -N -U '%' -c quit
  torture smb2.session.reconnect1 smb2.session.reauth1 smb2.session.bind1 smb2.session-id
  # The keys the captured Kerberos ticket is encrypted with, so a test can
  # accept it.
  docker exec "$dc" samba-tool domain exportkeytab /keytabs/member.keytab --principal="cifs/$server@DITTOFS.AD" >/dev/null
  cp "$scratch/keytabs/member.keytab" "$out/session/cifs.keytab"
}

area_tree() {
  smb -c 'tdis; tcon profiles' >/dev/null
  refused NT_STATUS_BAD_NETWORK_NAME docker exec "$client" smbclient "//$server/nosuchshare" \
    -U "$user" --client-protection=sign -c quit
  docker exec "$client" smbclient -L "//$server" -U "$user" --client-protection=sign >/dev/null
  rpc 'srvinfo; netshareenumall; netsharegetinfo profiles 1; netsharegetinfo profiles 2; netsharegetinfo profiles 501; netsharegetinfo profiles 1005' || true
  rpc 'srvinfo 100; netshareenumall 0; netshareenumall 501; netsharegetinfo profiles 0' || true
  rpc 'wkssvc_wkstagetinfo 100; wkssvc_wkstagetinfo 101' || true
  rpc 'lsaquery; lookupnames DITTOFS\alice; lookupsids S-1-1-0; lookupsids3 S-1-1-0; lookupnames4 DITTOFS\alice' || true
  torture smb2.tcon
}

area_io() {
  smb -c 'put /etc/krb5.conf io-file; get io-file /dev/null; del io-file' >/dev/null
  torture smb2.create.blob smb2.create.open smb2.create.aclfile smb2.create.leading-slash \
    smb2.read.eof smb2.read.dir \
    smb2.compound.related1 smb2.compound.related2 smb2.compound.related3 \
    smb2.compound.unrelated1 smb2.compound.invalid1 smb2.compound.interim1 \
    smb2.compound_async.flush_close smb2.compound_async.flush_flush
}

area_info() {
  smb -c 'put /etc/krb5.conf info-file; allinfo info-file; stat info-file; altname info-file; volume; du; setmode info-file +r; setmode info-file -r; hardlink info-file info-link; rename info-file info-renamed; ls; mkdir info-dir; ls info-*; rmdir info-dir; del info-renamed; del info-link' || true
  torture smb2.getinfo.fsinfo smb2.getinfo.qfile_buffercheck smb2.getinfo.qfs_buffercheck \
    smb2.getinfo.qsec_buffercheck smb2.getinfo.granted smb2.getinfo.complex smb2.setinfo \
    smb2.dir.one smb2.streams.dir smb2.streams.io smb2.streams.names smb2.streams.rename \
    smb2.rename.simple smb2.rename.simple_modtime smb2.fileid.fileid smb2.ea.acl_xattr
}

area_lease() {
  torture smb2.lease.request smb2.lease.upgrade smb2.lease.breaking1 \
    smb2.dirlease.v2_request smb2.dirlease.v2_request_parent smb2.lease.v2_epoch1 smb2.lease.v2_breaking3 \
    smb2.lease.complex1 smb2.lease.lock1 smb2.lease.unlink smb2.lease.break_twice \
    smb2.oplock.exclusive1 smb2.oplock.batch1 smb2.oplock.levelii501 smb2.oplock.brl1 smb2.oplock.doc
}

area_durable() {
  trap 'capture_stop; docker exec "$ref" sh -c "mv /etc/samba/smb.conf.fixture /etc/samba/smb.conf && smbcontrol smbd reload-config"' EXIT
  docker exec "$ref" sh -c 'cp /etc/samba/smb.conf /etc/samba/smb.conf.fixture &&
    printf "    kernel share modes = no\n    posix locking = no\n" >>/etc/samba/smb.conf && smbcontrol smbd reload-config'
  sleep 1 # bounded: the listening smbd reads the file before the next connection
  torture smb2.durable-open.reopen1 smb2.durable-open.reopen2 smb2.durable-open.reopen2-lease \
    smb2.durable-open.file-position smb2.durable-v2-open.create-blob \
    smb2.durable-v2-open.reopen1 smb2.durable-v2-open.reopen1a smb2.durable-v2-open.reopen2 \
    smb2.durable-v2-open.reopen2-lease-v2 smb2.durable-v2-open.app-instance \
    smb2.replay.replay-commands smb2.replay.replay-regular smb2.replay.replay3 smb2.replay.replay4
}

area_lock() {
  torture smb2.lock.valid-request smb2.lock.rw-exclusive smb2.lock.rw-shared smb2.lock.unlock \
    smb2.lock.async smb2.lock.cancel smb2.lock.cancel-tdis smb2.lock.multiple-unlock \
    smb2.notify.valid-req smb2.notify.dir smb2.notify.close \
    smb2.notify.tdis smb2.notify.logoff smb2.notify.double smb2.notify.file
}

area_sd() {
  local cacls=(docker exec "$client" smbcacls "//$server/profiles" sd-file --client-protection=sign)
  smb -c 'put /etc/krb5.conf sd-file' >/dev/null
  "${cacls[@]}" -U "$user"
  "${cacls[@]}" -U "$user" --add 'ACL:DITTOFS\bob:ALLOWED/0x0/READ'
  "${cacls[@]}" -U "$admin" --chown 'DITTOFS\Administrator' || true
  "${cacls[@]}" -U "$admin" --sddl --query-security-info=0xf || true
  torture smb2.acls.CREATOR smb2.acls.GENERIC smb2.acls.OWNER smb2.acls.DYNAMIC \
    smb2.acls.MXAC-NOT-GRANTED smb2.sdread
  smb -c 'del sd-file' >/dev/null || true
}

area_ioctl() {
  torture smb2.ioctl.shadow_copy smb2.ioctl.req_resume_key smb2.ioctl.req_two_resume_keys \
    smb2.ioctl.copy_chunk_simple smb2.ioctl.copy_chunk_multi smb2.ioctl.copy_chunk_limits \
    smb2.ioctl.copy_chunk_bad_key smb2.ioctl.copy_chunk_write_access \
    smb2.ioctl.sparse_file_flag smb2.ioctl.sparse_set_nobuf smb2.ioctl.sparse_qar smb2.ioctl.sparse_punch \
    smb2.ioctl.dup_extents_simple smb2.ioctl.compress_file_flag \
    smb2.ioctl.network_interface_info smb2.multichannel.generic.interface_info smb2.ioctl.bug14788.NETWORK_INTERFACE
}

# Each area runs in a subshell of its own, so one that fails is named and the
# others are still recorded. Not in a condition, where set -e has no effect.
failed=()
for a in "${areas[@]}"; do
  set +e
  (
    set -e
    trap capture_stop EXIT
    start_dump "$a"
    "area_$a"
    stop_dump "$a"
  )
  [[ $? -eq 0 ]] || failed+=("$a")
  set -e
done
[[ ${#failed[@]} -eq 0 ]] || { echo "failed: ${failed[*]}" >&2; exit 1; }
