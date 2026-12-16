#!/usr/bin/env bash
# Tests of force_unmount (unmount.sh) against a fake mount table and a fake /sys/fs/nfs, with
# umount and timeout stubbed: nothing is mounted, unmounted or shut down for real.
#
# Usage: bench/ditto/unmount_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

FAILURES=0
ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

# The mount table: two NFS mounts whose paths share a prefix, one with no optional fields, one
# with a blank in its path, a FUSE mount, and an NFS mount on top of another, each with a
# shutdown file of its own.
cat >"$TMP/mountinfo" <<'EOF'
22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
100 22 0:52 / /srv/perf/mnt/knfsd rw,nosuid,nodev,relatime shared:50 - nfs 127.0.0.1:/srv/perf/data/knfsd rw,vers=3
101 22 0:53 / /srv/perf/mnt/knfsd-v41 rw,relatime - nfs4 127.0.0.1:/ rw,vers=4.1
102 22 0:54 / /srv/perf/mnt/with\040blank rw,relatime shared:51 - nfs 127.0.0.1:/x rw,vers=3
103 22 0:55 / /srv/perf/mnt/fuse-a rw,relatime shared:52 - fuse daemon rw,user_id=0,group_id=0
104 22 0:56 / /srv/perf/mnt/stacked rw,relatime shared:53 - nfs 127.0.0.1:/old rw,vers=3
105 104 0:57 / /srv/perf/mnt/stacked rw,relatime shared:54 - nfs 127.0.0.1:/new rw,vers=3
EOF

# The stubs: timeout passes its seconds on to umount, which logs each call with the devices
# shut down by then and fails a forced unmount while TMP/fail-f holds a count above 0.
mkdir -p "$TMP/bin"
cat >"$TMP/bin/timeout" <<'EOF'
#!/usr/bin/env bash
TIMEOUT_SECS=$1 && shift
export TIMEOUT_SECS
exec "$@"
EOF
cat >"$TMP/bin/umount" <<'EOF'
#!/usr/bin/env bash
shut=""
for f in "$NFS_SYSFS"/*/shutdown; do
    test -e "$f" || continue
    test "$(cat "$f")" != 1 || { d="${f%/shutdown}"; shut="$shut ${d##*/}"; }
done
echo "$1 ${TIMEOUT_SECS:-none} $2 shut:${shut:- none}" >>"$STUB_LOG"
test "$1" = -f || exit 0
n="$(cat "$STUB_DIR/fail-f")"
test "$n" -gt 0 || exit 0
echo $((n - 1)) >"$STUB_DIR/fail-f"
exit 32
EOF
chmod +x "$TMP/bin/timeout" "$TMP/bin/umount"

export MOUNTINFO="$TMP/mountinfo" NFS_SYSFS="$TMP/sys" STUB_LOG="$TMP/log" STUB_DIR="$TMP"
export PATH="$TMP/bin:$PATH"
# shellcheck source=unmount.sh
. "$HERE/unmount.sh"

# check NAME MNT FAILS EXPECTED [SECONDS]: force_unmount MNT [SECONDS] with the first FAILS forced
# unmounts failing, from a fresh sysfs; passes when it returns 0 and the stub's log is EXPECTED.
check() {
    local name=$1 mnt=$2 fails=$3 want=$4 got rc=0
    rm -rf "$NFS_SYSFS" "$STUB_LOG"
    for d in 0:52 0:53 0:54 0:55 0:56 0:57; do mkdir -p "$NFS_SYSFS/$d" && echo 0 >"$NFS_SYSFS/$d/shutdown"; done
    echo "$fails" >"$TMP/fail-f"
    : >"$STUB_LOG"
    force_unmount "$mnt" ${5:+"$5"} 2>/dev/null || rc=$?
    got="$(cat "$STUB_LOG")"
    if test "$rc" -eq 0 && test "$got" = "$want"; then
        ok "$name"
    else
        fail "$name: status $rc, calls:
$got
want:
$want"
    fi
}

check "a forced unmount that succeeds shuts nothing down" /srv/perf/mnt/knfsd 0 \
    "-f 60 /srv/perf/mnt/knfsd shut: none"

check "a forced unmount that fails shuts the mount's own client down before the lazy one" \
    /srv/perf/mnt/knfsd 2 \
    "-f 60 /srv/perf/mnt/knfsd shut: none
-f 30 /srv/perf/mnt/knfsd shut: 0:52
-l none /srv/perf/mnt/knfsd shut: 0:52"

check "a forced unmount that succeeds once the client is shut down needs no lazy one" \
    /srv/perf/mnt/knfsd-v41 1 \
    "-f 60 /srv/perf/mnt/knfsd-v41 shut: none
-f 30 /srv/perf/mnt/knfsd-v41 shut: 0:53"

check "a mount that is not NFS is never shut down" /srv/perf/mnt/fuse-a 2 \
    "-f 30 /srv/perf/mnt/fuse-a shut: none
-l none /srv/perf/mnt/fuse-a shut: none" 30

check "a mount point with a blank is found by its escaped path" "/srv/perf/mnt/with blank" 2 \
    "-f 60 /srv/perf/mnt/with blank shut: none
-f 30 /srv/perf/mnt/with blank shut: 0:54
-l none /srv/perf/mnt/with blank shut: 0:54"

check "a stacked mount shuts down the client on top" /srv/perf/mnt/stacked 2 \
    "-f 60 /srv/perf/mnt/stacked shut: none
-f 30 /srv/perf/mnt/stacked shut: 0:57
-l none /srv/perf/mnt/stacked shut: 0:57"

check "a path missing from the mount table is unmounted lazily, nothing shut down" /srv/perf/mnt/gone 2 \
    "-f 60 /srv/perf/mnt/gone shut: none
-l none /srv/perf/mnt/gone shut: none"

# A client too old for the shutdown file goes lazily as before, with no second forced unmount.
rm -rf "$NFS_SYSFS" && mkdir -p "$NFS_SYSFS"
echo 1 >"$TMP/fail-f" && : >"$STUB_LOG"
force_unmount /srv/perf/mnt/knfsd 2>/dev/null
if test "$(cat "$STUB_LOG")" = "-f 60 /srv/perf/mnt/knfsd shut: none
-l none /srv/perf/mnt/knfsd shut: none"; then
    ok "a client with no shutdown file is unmounted lazily"
else
    fail "a client with no shutdown file is unmounted lazily: $(cat "$STUB_LOG")"
fi

test "$FAILURES" -eq 0 || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
