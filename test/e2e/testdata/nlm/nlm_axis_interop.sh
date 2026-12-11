#!/usr/bin/env bash
# Real NFSv3 NLM cross-protocol lock-interop driver (issue #1503).
#
# Proves DittoFS's unified lock manager coordinates byte-range locks across the
# NFSv3 NLM axis and the NFSv4 / SMB axes, using a REAL kernel NFSv3 client (no
# `nolock`). Requires dual network-namespace isolation — see
# docs/internals/testing.md ("Real NFSv3 NLM lock testing").
#
# Layout:
#   sns (server netns, 10.50.0.1) — dfs + its own rpcbind (private /run)
#   cns (client netns, 10.50.0.2) — kernel NFSv3 client + own rpcbind/statd
#   veth-s <-> veth-c joins them.
#
# Usage: nlm_axis_interop.sh <path-to-nlmlock.py>
# Emits one line per case:  "<CASE> conflict=<BLOCKED|ACQUIRED|...> afterRelease=<...>"
# and finally "NLM_AXIS_RESULT=PASS" or "=FAIL".
set -u

# System tools (ip, rpcbind, mount.nfs, mount.cifs, rpcinfo) live in sbin, which
# a restricted/Nix PATH may omit. Ensure they resolve.
export PATH="/usr/sbin:/sbin:/usr/bin:/bin:$PATH"

LOCKPY="${1:?path to nlmlock.py required}"
WORK="$(mktemp -d /tmp/nlm-e2e.XXXXXX)"
API=18080; NFSP=12049; SMBP=12445; PW=adminpassword
SIP=10.50.0.1; CIP=10.50.0.2
DFS="${DFS_BIN:-dfs}"; DFSCTL="${DFSCTL_BIN:-dfsctl}"

log() { echo "[nlm] $*"; }

clean_ns() {
  set +e
  for ns in sns cns; do
    ip netns pids "$ns" 2>/dev/null | xargs -r kill -9 2>/dev/null
  done
  ip netns del cns 2>/dev/null
  ip netns del sns 2>/dev/null
  ip link del veth-s 2>/dev/null
}
teardown() {
  clean_ns
  rm -rf "$WORK" 2>/dev/null
}
trap teardown EXIT

# --- 0. pre-clean leftovers from a prior aborted run (idempotent) ----------
clean_ns
sleep 0.3

# --- 1. netns + veth -------------------------------------------------------
ip netns add sns || exit 1
ip netns add cns || exit 1
ip link add veth-s type veth peer name veth-c || exit 1
ip link set veth-s netns sns
ip link set veth-c netns cns
ip netns exec sns ip addr add $SIP/24 dev veth-s
ip netns exec sns ip link set veth-s up
ip netns exec sns ip link set lo up
ip netns exec cns ip addr add $CIP/24 dev veth-c
ip netns exec cns ip link set veth-c up
ip netns exec cns ip link set lo up
ip netns exec cns ping -c1 -W2 $SIP >/dev/null 2>&1 && log "veth up" || { log "veth FAIL"; exit 1; }

# --- 2. server (dfs), installed on the host, then started in sns with a private /run and rpcbind
DITTOFS_NODE_ID="$(cat /proc/sys/kernel/random/uuid)"
# decision: the passphrase is this fixture's dev value: the store is created
# and wiped with $WORK every run, so nothing long lived is sealed under it.
DITTOFS_ENCRYPTION_PASSPHRASE=nlm-interop-passphrase
export DITTOFS_NODE_ID DITTOFS_ENCRYPTION_PASSPHRASE XDG_STATE_HOME="$WORK/state-home"
# The API's own state directory goes under $WORK as well: netns runs would
# otherwise share root's, and the run would leave files in a HOME it never
# set up.
mkdir -p "$WORK/init" "$WORK/journal" "$WORK/state" "$WORK/state-home"
umask 077
# The admin's password is the value the cifs mount below needs. The init, the
# sign-in and the mount read it from files under umask 077 instead of an
# argument or an exported variable, so no command line shows it to another user
# of this host. The init's marker sits
# under $WORK/init, beside the store's directories, so it guards the same
# installation and dies with $WORK when the run cleans it.
printf '%s' "$PW" > "$WORK/state/admin-password"
printf 'username=admin\npassword=%s\n' "$PW" > "$WORK/state/cifs-credentials"
# No sidecars.rpcbind.socket: the server runs in its own namespace over a private /run, so
# the default /run/rpcbind.sock is that namespace's own rpcbind, which it must register with
# for the clients to find its NLM; the host's rpcbind is never reached.
cat > "$WORK/config.yaml" <<CFG
logging: {level: info, format: text, output: stdout}
metadata:
  badger: {path: "$WORK/metadata"}
journals:
  - {path: "$WORK/journal"}
keys:
  storage:
    kind: local
    local: {file: "$WORK/state/storage.key"}
api:
  listen: ["127.0.0.1:$API"]
CFG

# The install helper: the same init recorder the compose stack sources, its
# marker beside the stores. It runs on the host, before the netns server
# starts over the installation it wrote.
# shellcheck source=/dev/null
. "$(cd "$(dirname "$0")" && pwd)/../../../../scripts/lib/dfs-install.sh"
dfs_install_init "$WORK/init/marker" "$WORK/state/admin-password" "$WORK/config.yaml" || { log "init FAIL"; exit 1; }

ip netns exec sns unshare --mount bash -c "
  mount -t tmpfs tmpfs /run
  mkdir -p /run/rpcbind /run/sendsigs.omit.d
  rpcbind
  sleep 0.5
  exec $DFS start --config $WORK/config.yaml
" >"$WORK/dfs.out" 2>&1 &

# The first fill writes the journal's whole default stock before readiness
# answers: 35 segments of 256 MiB, measured at 39-55 s on a CI runner. Give
# it minutes, and log the elapsed time so a slow fill is visible.
waited=$SECONDS
ready=0
for _ in $(seq 1 300); do
  if ip netns exec sns curl -sf http://127.0.0.1:$API/health/ready >/dev/null 2>&1; then
    log "server ready after $((SECONDS - waited))s"
    ready=1
    break
  fi
  sleep 1
done
if [ "$ready" != 1 ]; then
  log "server never ready after $((SECONDS - waited))s"
  tail -20 "$WORK/dfs.out" 2>/dev/null
  exit 1
fi

# --- 3. provision (dfsctl, inside sns so the API is reachable) -------------
NS="ip netns exec sns"
export XDG_CONFIG_HOME="$WORK/cfg"; mkdir -p "$XDG_CONFIG_HOME"
$NS env XDG_CONFIG_HOME="$XDG_CONFIG_HOME" $DFSCTL login --server "http://127.0.0.1:$API" --username admin --password-file "$WORK/state/admin-password" || { log "login FAIL"; exit 1; }
dctl() { $NS env XDG_CONFIG_HOME="$XDG_CONFIG_HOME" $DFSCTL "$@"; }

# dfsctl runs every provisioning command below, each credential through a
# file under the same umask 077 the admin's was. The block store is a remote
# one at an endpoint nothing answers: v2 has no in-memory block store, and
# the driver needs only a store bound to the namespace for the mounts.
printf '{"access_key_id":"test","secret_access_key":"unreachable"}\n' > "$WORK/state/store-credential"
id_of() { sed -n 's/^  "id": "\([^"]*\)".*/\1/p' | head -n 1; }
out="$(dctl store create --setting remote.endpoint=http://127.0.0.1:1 --setting remote.bucket=nlm --setting remote.region=us-east-1 --setting 'remote.materials={"key_file":"/etc/dittofs/master.key"}' --credential-file "$WORK/state/store-credential" -o json)" || { log "store FAIL"; exit 1; }
S="$(printf '%s\n' "$out" | id_of)"
[ -n "$S" ] || { log "no store id in: $out"; exit 1; }
out="$(dctl namespace create --store "$S" --setting remote.prefix=nlm/ --encrypts=false -o json)" || { log "namespace FAIL"; exit 1; }
N="$(printf '%s\n' "$out" | id_of)"
[ -n "$N" ] || { log "no namespace id in: $out"; exit 1; }
dctl share create export --path /export --namespace "$N" --client 0.0.0.0/0=read-write --client ::/0=read-write --squash none --flavor sys || { log "share FAIL"; exit 1; }
# The v1 share took --default-permission read-write. In v2 a caller with no grant of its own
# resolves to no access, and an unsquashed one is then refused at every mount, so Everyone gets
# read-write on the share.
dctl grant set export --principal-id 00000000-0000-0000-0000-000000000003 --access read-write || { log "grant FAIL"; exit 1; }
dctl adapter set nfs --enabled --setting port="$NFSP" || { log "nfs adapter FAIL"; exit 1; }
dctl adapter set smb --enabled --setting port="$SMBP" || { log "smb adapter FAIL"; exit 1; }
# The v1 NFS settings line is dropped, not translated: the v2 NFS section
# declares no portmapper or UDP keys, and its core binds no UDP listener by
# design. The rpcbind probe below stays the honest signal of what the server
# registered.
# NLM (100021) must be registered in sns's rpcbind. The adapter picks the
# register-with-system setting up from the settings poll, so wait rather than
# sampling once.
for _ in $(seq 1 60); do
  $NS rpcinfo -p $SIP 2>/dev/null | grep -qE "^ *100021 " && break
  sleep 0.5
done
if $NS rpcinfo -p $SIP 2>/dev/null | grep -qE "^ *100021 "; then
  log "NLM registered:"; $NS rpcinfo -p $SIP 2>/dev/null | grep -E "^ *100021 " | sed 's/^/[nlm]   /'
else
  log "NLM NOT registered in sns rpcbind"; $NS rpcinfo -p $SIP 2>/dev/null | sed 's/^/[nlm]   /'; exit 1
fi

# The client shell makes the lock files and the mount points: back to the default mode, not the
# 077 the credential files above needed.
umask 022
# --- 4. client side: mounts + all cases in ONE cns/unshare shell -----------
ip netns exec cns unshare --mount bash -s "$LOCKPY" "$SIP" "$NFSP" "$SMBP" "$WORK/state/cifs-credentials" <<'CLIENT'
set -u
LOCKPY="$1"; SIP="$2"; NFSP="$3"; SMBP="$4"; CREDS="$5"
cl() { echo "[cns] $*"; }

mount -t tmpfs tmpfs /run
mkdir -p /run/rpcbind /run/sendsigs.omit.d
rpcbind
sleep 0.3
( rpc.statd --no-notify 2>/dev/null || rpc.statd 2>/dev/null ) ; sleep 0.3

# A failed mount would leave a plain local dir behind, so locks would be
# resolved locally and the cases would be meaningless — hard-fail instead.
mkdir -p /mnt/v3 /mnt/v4 /mnt/smb
mount -t nfs -o nfsvers=3,tcp,port=$NFSP,mountport=$NFSP,actimeo=0 $SIP:/export /mnt/v3 || { cl "V3_MOUNT_FAIL"; exit 1; }
mount -t nfs -o nfsvers=4.0,tcp,port=$NFSP $SIP:/export /mnt/v4 || { cl "V4_MOUNT_FAIL"; exit 1; }
mount -t cifs -o port=$SMBP,credentials=$CREDS,vers=3.0 //$SIP/export /mnt/smb || { cl "SMB_MOUNT_FAIL"; exit 1; }
mount | grep -E "/mnt/(v3|v4|smb)" | sed 's/^/[cns]   /'

# Per-run scratch for holder handshake files (avoids collisions between runs).
TMPD=$(mktemp -d)
ACQ="$TMPD/acq"; REL="$TMPD/rel"

# seed a shared file (same backing object on the server)
echo seed > /mnt/v3/lock.dat 2>/dev/null || echo seed > /mnt/smb/lock.dat 2>/dev/null || echo seed > /mnt/v4/lock.dat
sleep 0.3

# Warm-up: the client lockd/statd NLM handshake is not instant after the first
# NFSv3 mount; a lock can transiently fail with ENOLCK/NLM4_DENIED_NOLOCKS.
# Poll a throwaway NLM lock until it is granted before running the cases.
warm_ok=no
for i in $(seq 1 40); do
  if python3 "$LOCKPY" try /mnt/v3/warmup.dat w 0 100 2>/dev/null | grep -q ACQUIRED; then
    warm_ok=yes; cl "NLM warm-up ok after $((i*250))ms"; break
  fi
  sleep 0.25
done
# Hard-fail if NLM never came ready: otherwise a not-ready lock manager (ENOLCK)
# could be misread as a conflict and green-light a server that never coordinated.
[ "$warm_ok" = yes ] || { cl "NLM_WARMUP_FAILED"; exit 1; }

FAILS=0
run_case() { # name holder_path tester_path
  local name="$1" hp="$2" tp="$3"
  rm -f "$ACQ" "$REL"
  python3 "$LOCKPY" hold "$hp" w 0 100 "$ACQ" "$REL" &
  local hpid=$!
  for _ in $(seq 1 50); do [ -f "$ACQ" ] && break; sleep 0.1; done
  if ! grep -q ok "$ACQ" 2>/dev/null; then
    echo "$name conflict=HOLDER_FAIL($(tr '\n' ' ' <"$ACQ" 2>/dev/null)) afterRelease=NA"
    kill $hpid 2>/dev/null; wait $hpid 2>/dev/null; FAILS=$((FAILS+1)); return
  fi
  local res; res=$(python3 "$LOCKPY" try "$tp" w 0 100 2>/dev/null)
  touch "$REL"; wait $hpid 2>/dev/null
  # The holder has exited, but its unlock travels through its client's kernel
  # to the server, and one try after a fixed pause can arrive first. Poll the
  # conflicting lock for up to 10 s instead, by the clock: each try starts
  # python3 and makes a round trip, so a count of tries runs longer.
  local res2="" deadline=$((SECONDS + 10))
  while [ "$SECONDS" -lt "$deadline" ]; do
    res2=$(python3 "$LOCKPY" try "$tp" w 0 100 2>/dev/null)
    [ "$res2" = ACQUIRED ] && break
    sleep 0.1
  done
  echo "$name conflict=$res afterRelease=$res2"
  # A pass = the conflicting lock was denied by the server, then granted once
  # the holder released. Anything else (ACQUIRED-while-held, ERROR, ...) fails.
  [ "$res" = BLOCKED ] && [ "$res2" = ACQUIRED ] || FAILS=$((FAILS+1))
}

run_case NLM_vs_SMB   /mnt/v3/lock.dat  /mnt/smb/lock.dat
run_case NLM_vs_NFSv4 /mnt/v3/lock.dat  /mnt/v4/lock.dat
run_case SMB_vs_NLM   /mnt/smb/lock.dat /mnt/v3/lock.dat
run_case NFSv4_vs_NLM /mnt/v4/lock.dat  /mnt/v3/lock.dat

umount -f -l /mnt/v3 /mnt/v4 /mnt/smb 2>/dev/null
if [ "$FAILS" -eq 0 ]; then echo "NLM_AXIS_RESULT=PASS"; else echo "NLM_AXIS_RESULT=FAIL"; fi
exit "$FAILS"
CLIENT
client_rc=$?
[ "$client_rc" -eq 0 ] || { log "client cases failed (rc=$client_rc)"; exit "$client_rc"; }
