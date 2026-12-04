#!/usr/bin/env bash
#
# nfs-wire.sh — record one wire script against knfsd, or diff two recordings.
#
# record --script S --target HOST:PORT --out DIR [--iface I] [--tls]
#   Sets the host's knfsd up for the wire scripts, brings up client 1's
#   network namespace (test/nfs-mount/netns.sh), captures on the bridge every
#   packet to or from client 1, and runs the script S inside that namespace
#   as the invoking user: go test -tags=wirediff -run '^TestRunScript$' of
#   internal/adapter/adaptertest/nfswire, NFS at HOST:PORT and MOUNT at
#   mountd's pinned port on the same host. Writes DIR/S.reference.pcap and,
#   when the script passed, DIR/S.reference.skel; a failed script exits
#   nonzero and writes no skeleton. Needs root through sudo, from a user
#   other than root: the capture and the script run as that user. --tls
#   is for a script that negotiates RPC-with-TLS: only then is tlshd needed.
#
# diff --script S --reference F --candidate F --candidate-port N [--out DIR]
#   Diffs two recordings of S with pcap-diff.sh, decoding the candidate's
#   port N and the reference's mountd port as RPC, and leaves both captures,
#   both skeletons (DIR/S.reference.skel, DIR/S.candidate.skel, named as
#   record names its own) and the diff (DIR/S.diff) in DIR, a new directory
#   under TMPDIR when not given. Then requires each label S declares in both
#   skeletons (go test -tags=wirediff -run '^TestDeclaredLabels$'): a label
#   tshark renamed or stopped adding leaves both sides alike and the diff
#   blind. Exits with pcap-diff.sh's status, 0 identical, 1 divergence, 2 a
#   capture that could not be read, or 2 when a skeleton lacks a label.
#
# What record changes on the host, each step written under the marker
# directory before it is made, and undone on exit: a drop-in
# /etc/nfs.conf.d/nfs-wire.conf (UDP on, a short lease and grace, mountd on a
# fixed port), a drop-in /etc/exports.d/nfs-wire.exports (the export and a
# referral, limited to the namespace subnet, insecure since the dropped
# client binds no reserved port), a tmpfs at /nfswire, with --tls tlshd
# started when it was not running, nfs-server restarted (stopped again on exit
# when it was not running), an INPUT rule that lets client 1's subnet reach
# the host through the bridge alone (a host firewall drops it otherwise),
# inserted only when the host lacks it, and client 1's namespace with the
# bridge. A trap does not run on SIGKILL: a run that finds the marker undoes
# what it lists before anything else. One record runs at a time, holding a
# lock outside the marker; a namespace, the bridge or its forwarding rule
# already there is another harness's, and record refuses it.
#
# Usage:
#   sudo test/pcap-corpus/nfs-wire.sh record --script mount-null --target 10.51.0.1:2049 --out DIR
#   test/pcap-corpus/nfs-wire.sh diff --script mount-null --reference A.pcap --candidate B.pcap --candidate-port 12049

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"

# The recipe's knfsd: mountd pinned so the capture can be decoded by port,
# the least grace knfsd takes so a restart's grace ends soon, and a short
# lease for the scripts that let one expire.
MOUNTD_PORT=20048
GRACE_SECONDS=10
LEASE_SECONDS=15
GRACE_MARGIN_SECONDS=5
EXPORT_DIR=/nfswire
EXPORT_FSID=4242
REFERRAL_FSID=4243
# A pcap file's global header: what a capture of no packets holds.
PCAP_HEADER_BYTES=24
NFS_CONF=/etc/nfs.conf.d/nfs-wire.conf
EXPORTS=/etc/exports.d/nfs-wire.exports
MARKER=/var/lib/dittofs-nfs-wire
# Held for the whole of a record run, outside the marker that restore removes,
# so a second run refuses instead of undoing the first one's host changes.
LOCK=/run/lock/dittofs-nfs-wire.lock

usage() { grep '^#' "$0" | sed -n '3,$s/^# \{0,1\}//p' >&2; exit 2; }
refuse() { echo "nfs-wire.sh: $*" >&2; exit 2; }

[[ $# -ge 1 ]] || usage
mode="$1"; shift
script="" target="" out="" iface="" ref="" cand="" cand_port="" tls=""
while [[ $# -gt 0 ]]; do
  [[ "$1" == --tls ]] && { tls=1; shift; continue; }
  [[ $# -ge 2 ]] || refuse "$1 needs a value"
  case "$1" in
    --script) script="$2" ;;
    --target) target="$2" ;;
    --out) out="$2" ;;
    --iface) iface="$2" ;;
    --reference) ref="$2" ;;
    --candidate) cand="$2" ;;
    --candidate-port) cand_port="$2" ;;
    *) refuse "unknown argument $1" ;;
  esac
  shift 2
done

# The script's name becomes a file name, so it is held to a registered
# script's shape before anything uses it.
[[ -n "$script" ]] || refuse "--script is required"
[[ "$script" =~ ^[a-z0-9-]+$ ]] || refuse "--script $script is not a script's name ([a-z0-9-]+)"

# diff_mode: pcap-diff.sh over the two recordings, the artifacts kept in $out.
diff_mode() {
  [[ -n "$ref" && -n "$cand" ]] || refuse "diff needs --reference and --candidate"
  [[ -n "$cand_port" ]] || refuse "diff needs --candidate-port: the node serves NFS on a port tshark does not decode unhinted"
  [[ -n "$out" ]] || out="$(mktemp -d "${TMPDIR:-/tmp}/nfs-wire.$script.XXXXXX")"
  mkdir -p "$out"
  local side f
  for side in reference candidate; do
    f="$ref"; [[ $side == candidate ]] && f="$cand"
    [[ -r "$f" ]] || refuse "cannot read the $side capture $f"
    [[ "$f" -ef "$out/$script.$side.pcap" ]] || cp "$f" "$out/$script.$side.pcap"
  done
  local rc=0
  bash "$HERE/pcap-diff.sh" --reference "$out/$script.reference.pcap" \
    --candidate "$out/$script.candidate.pcap" --candidate-port "$cand_port" \
    --candidate-dissector rpc --reference-port "$MOUNTD_PORT" \
    --proto rpc --proto nfs --proto mount --skeleton-dir "$out" --skeleton-name "$script" \
    >"$out/$script.diff" 2>&1 || rc=$?
  cat "$out/$script.diff"
  if [[ $rc -ne 2 ]]; then
    (cd "$ROOT" && NFSWIRE_SCRIPT="$script" NFSWIRE_REFERENCE_SKEL="$out/$script.reference.skel" \
      NFSWIRE_CANDIDATE_SKEL="$out/$script.candidate.skel" \
      go test -tags=wirediff -run '^TestDeclaredLabels$' -count=1 ./internal/adapter/adaptertest/nfswire/) >&2 ||
      { echo "nfs-wire.sh: a skeleton lacks a label $script declares" >&2; rc=2; }
  fi
  echo "nfs-wire.sh: captures, skeletons and diff in $out" >&2
  return "$rc"
}

# restore: undoes, from the last step back, every host change the marker
# lists, then removes the marker. Safe to run twice.
restore() {
  [[ -d "$MARKER" ]] || return 0
  set +e
  capture_stop 2>/dev/null
  [[ -e "$MARKER/netns" ]] && client_ns_down_all
  # The marker lists the rule only when this script inserted it, so the one
  # rule it inserted is deleted and a host's identical rule is left.
  # shellcheck disable=SC2046 # the rule is words, as iptables takes it
  [[ -e "$MARKER/input" ]] && iptables -D $(input_rule)
  [[ -e "$MARKER/tlshd" ]] && systemctl stop tlshd
  [[ -e "$MARKER/exports" ]] && rm -f "$EXPORTS"
  [[ -e "$MARKER/nfs.conf" ]] && rm -f "$NFS_CONF"
  if [[ -e "$MARKER/nfs-server" ]]; then
    systemctl stop nfs-server
  elif [[ -e "$MARKER/nfs.conf" || -e "$MARKER/exports" ]]; then
    systemctl restart nfs-server
    exportfs -ra
  fi
  [[ -e "$MARKER/tmpfs" ]] && mountpoint -q "$EXPORT_DIR" && umount "$EXPORT_DIR" && rmdir "$EXPORT_DIR"
  rm -rf "$MARKER"
  set -e
}

# input_rule: the INPUT rule that admits client 1's subnet, on the bridge
# alone, to knfsd, mountd and the callback.
input_rule() { echo "INPUT -i $NS_BRIDGE -s $NS_SUBNET.0/24 -j ACCEPT"; }

# mark STEP: the marker records STEP before it is made.
mark() { : >"$MARKER/$1"; }

record_mode() {
  [[ -n "$target" ]] || refuse "record needs --target HOST:PORT"
  [[ -n "$out" ]] || refuse "record needs --out DIR"
  # The script runs as the user who asked through sudo, never as root: the
  # drop would otherwise keep root, and the capture would be root's.
  [[ -n "${SUDO_UID:-}" && -n "${SUDO_USER:-}" ]] || refuse "SUDO_UID is unset: run record through sudo from your own user"
  [[ "$SUDO_UID" != 0 ]] || refuse "SUDO_UID is 0: run record through sudo from a user other than root"
  [[ $EUID -eq 0 ]] || refuse "record needs root, to set knfsd up and to capture"
  local t
  for t in flock tcpdump tshark setpriv ip iptables exportfs systemctl mountpoint go python3; do
    command -v "$t" >/dev/null || refuse "missing: $t"
  done
  [[ -z "$tls" ]] || systemctl cat tlshd >/dev/null 2>&1 || refuse "missing: tlshd (ktls-utils)"

  # shellcheck source=../nfs-mount/netns.sh
  source "$ROOT/test/nfs-mount/netns.sh"
  # shellcheck source=capture.sh
  source "$HERE/capture.sh"

  exec {lock_fd}>"$LOCK"
  flock -n "$lock_fd" || refuse "another record holds $LOCK: its host changes are not this run's to undo"
  restore
  # A namespace, bridge or forwarding rule this script did not make belongs
  # to another run or harness: restore tears down both namespaces, the bridge
  # and the rule, and a kernel client's mounts would enter the capture.
  local n
  for n in 1 2; do
    if grep -qw "$(ns_name "$n")" < <(ip netns list 2>/dev/null); then
      refuse "client $n's namespace $(ns_name "$n") exists and is not this script's"
    fi
  done
  ! ip link show "$NS_BRIDGE" >/dev/null 2>&1 || refuse "the bridge $NS_BRIDGE exists and is not this script's"
  # shellcheck disable=SC2046 # the rule is words, as iptables takes it
  ! iptables -C $(ns_forward_rule) 2>/dev/null || refuse "the rule '$(ns_forward_rule)' exists and is not this script's"
  local f
  for f in "$NFS_CONF" "$EXPORTS"; do
    [[ ! -e "$f" ]] || refuse "$f exists and is not this script's"
  done
  ! mountpoint -q "$EXPORT_DIR" || refuse "$EXPORT_DIR is mounted and is not this script's"

  install -d -o "$SUDO_UID" -g "${SUDO_GID:-$SUDO_UID}" "$out"
  out="$(realpath "$out")"
  rm -f "$out/$script.reference.pcap" "$out/$script.reference.skel"

  mkdir -p "$MARKER"
  trap restore EXIT

  mark tmpfs
  mkdir -p "$EXPORT_DIR"
  mount -t tmpfs -o mode=0777 nfs-wire "$EXPORT_DIR"
  mkdir -p "$EXPORT_DIR/referral"
  mark nfs.conf
  mkdir -p "$(dirname "$NFS_CONF")"
  printf '%s\n' '[nfsd]' 'udp=y' "grace-time=$GRACE_SECONDS" "lease-time=$LEASE_SECONDS" \
    '[mountd]' "port=$MOUNTD_PORT" >"$NFS_CONF"
  mark exports
  mkdir -p "$(dirname "$EXPORTS")"
  printf '%s\n' \
    "$EXPORT_DIR $NS_SUBNET.0/24(rw,sync,no_subtree_check,insecure,fsid=$EXPORT_FSID)" \
    "$EXPORT_DIR/referral $NS_SUBNET.0/24(ro,no_subtree_check,insecure,fsid=$REFERRAL_FSID,refer=$EXPORT_DIR@$NS_SERVER_ADDR)" \
    >"$EXPORTS"
  if [[ -n "$tls" ]] && ! systemctl is-active -q tlshd; then
    mark tlshd
    systemctl start tlshd
  fi
  systemctl is-active -q nfs-server || mark nfs-server
  systemctl restart nfs-server
  exportfs -ra
  # shellcheck disable=SC2046 # the rule is words, as iptables takes it
  if ! iptables -C $(input_rule) 2>/dev/null; then
    mark input
    iptables -I $(input_rule)
  fi
  mark netns
  client_ns_up 1

  # A remote server's grace period has no clock a script can advance, so
  # waiting it out is the assertion that it ended.
  sleep $((GRACE_SECONDS + GRACE_MARGIN_SECONDS))

  local pcap="$out/$script.reference.pcap" rc=0 home
  home="$(getent passwd "$SUDO_USER" | cut -d: -f6)"
  CAPTURE_USER="$SUDO_USER" capture_start "${iface:-$NS_BRIDGE}" "host $(ns_addr 1)" "$pcap"
  # Every call waits for its reply, so when the test returns the last reply
  # has crossed the bridge and is in the capture.
  (cd "$ROOT" && client_ns_exec 1 setpriv --reuid="$SUDO_UID" --regid="${SUDO_GID:-$SUDO_UID}" \
    --init-groups -- env PATH="$PATH" HOME="$home" USER="$SUDO_USER" LOGNAME="$SUDO_USER" \
    NFSWIRE_SCRIPT="$script" NFSWIRE_TARGET="$target" \
    NFSWIRE_MOUNT_TARGET="${target%:*}:$MOUNTD_PORT" \
    go test -tags=wirediff -run '^TestRunScript$' -count=1 ./internal/adapter/adaptertest/nfswire/) || rc=$?
  capture_stop
  [[ $rc -eq 0 ]] || { echo "nfs-wire.sh: $script failed against $target; capture kept in $pcap, no skeleton" >&2; exit "$rc"; }
  # A script that passed sent calls, so a capture of no packets missed them.
  [[ "$(stat -c %s "$pcap")" -gt $PCAP_HEADER_BYTES ]] || refuse "$script passed but $pcap holds no packets: the capture missed the run"

  local skel="$out/$script.reference.skel" cfg
  cfg="$(mktemp -d)"
  chown "$SUDO_UID" "$cfg"
  # tshark dissects as the user the capture belongs to: Ubuntu's AppArmor
  # profile for tshark lets it read only files its user owns under /tmp or
  # /var/tmp, so root is refused the user's capture, and so is any --out
  # elsewhere.
  {
    echo "# $(tshark --version | head -n1)"
    setpriv --reuid="$SUDO_UID" --regid="${SUDO_GID:-$SUDO_UID}" --init-groups -- \
      env WIRESHARK_CONFIG_DIR="$cfg" tshark -r "$pcap" -T pdml \
      -d "tcp.port==$MOUNTD_PORT,rpc" -d "udp.port==$MOUNTD_PORT,rpc" |
      python3 -I "$HERE/normalize.py" --proto rpc --proto nfs --proto mount
  } >"$skel.tmp" || { rm -rf "$cfg" "$skel.tmp"; refuse "no skeleton from $pcap"; }
  rm -rf "$cfg"
  chown "$SUDO_UID" "$skel.tmp"
  mv "$skel.tmp" "$skel"
  echo "nfs-wire.sh: wrote $pcap and $skel"
}

case "$mode" in
  record) record_mode ;;
  diff) diff_mode ;;
  *) usage ;;
esac
