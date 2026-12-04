#!/usr/bin/env bash
# One packet capture, shared by the corpus's recording scripts. Sourced, not
# executed; every function is called by a script that runs as root.
#
# The recording scripts no longer hold tcpdump's process by hand: nfs-record.sh
# once did, and nfs-wire.sh needs the same start and stop on its bridge, so
# both live here. -U on purpose: a capture read before it was stopped must
# already hold every packet that crossed the interface, and a fully buffered
# one loses the tail. --immediate-mode for the same reason, one layer down:
# without it the kernel hands packets over a ring block at a time, and the
# block still filling when tcpdump is stopped is never read, so a short run
# stopped right after its last reply records nothing at all. -s 0 keeps
# whole packets, however long. -Z makes the
# capture run as ${CAPTURE_USER:-root} once its output file is open, so the
# file belongs to the user that asked for it; nfs-wire.sh sets the variable,
# and anything else captures as root.

# capture_pid is the running tcpdump's process id, or empty when nothing runs.
capture_pid=""

# capture_start IFACE FILTER OUT: runs tcpdump on IFACE for the packets
# FILTER matches (unquoted: a filter is tcpdump's words, not one string),
# writing them to OUT, and returns once tcpdump says it listens: a capture
# returned as ready before its filter and output are set up loses the first
# calls. If tcpdump exits first, its stderr is printed and the start fails
# naming OUT.
capture_start() {
  local log
  log="$(mktemp "${TMPDIR:-/tmp}/capture.XXXXXX.log")"
  # shellcheck disable=SC2086  # FILTER is tcpdump's argument words
  tcpdump -U --immediate-mode -i "$1" -s 0 -w "$3" -Z "${CAPTURE_USER:-root}" $2 2>"$log" &
  capture_pid=$!
  until grep -q 'listening on' "$log"; do
    if ! kill -0 "$capture_pid" 2>/dev/null; then
      cat "$log" >&2
      rm -f "$log"
      capture_pid=""
      echo "the capture on $1 to $3 exited before listening" >&2
      return 1
    fi
    sleep 0.1
  done
  rm -f "$log"
}

# capture_stop: interrupts the capture and waits for it, so its file holds
# every packet it saw and a closed pcap header. Nothing to stop is fine: the
# callers' traps run it whatever stopped a capture already.
capture_stop() {
  if [[ -n "$capture_pid" ]]; then
    kill -INT "$capture_pid"
    wait "$capture_pid" || true
    capture_pid=""
  fi
}
