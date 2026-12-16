#!/usr/bin/env bash
# Tests of force_unmount's two lookups (unmount.sh) on files of the test's own: nfs_dev reads a
# mount table written here, and nfs_shutdown writes under a temporary directory standing in for
# /sys/fs/nfs. Nothing is mounted, unmounted or shut down for real; unmount_root_test.sh does
# that, as root, against a real NFS server.
#
# Usage: bench/ditto/unmount_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

FAILURES=0
ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

# shellcheck source=unmount.sh
. "$HERE/unmount.sh"

# The mount table: two NFS mounts whose paths share a prefix, one with no optional fields, one
# with a blank in its path and one with a backslash, a FUSE mount, an NFS mount with another on
# top of it, and an NFS mount with a FUSE mount on top of it.
cat >"$TMP/mountinfo" <<'EOF'
22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
100 22 0:52 / /srv/perf/mnt/knfsd rw,nosuid,nodev,relatime shared:50 - nfs 127.0.0.1:/srv/perf/data/knfsd rw,vers=3
101 22 0:53 / /srv/perf/mnt/knfsd-v41 rw,relatime - nfs4 127.0.0.1:/ rw,vers=4.1
102 22 0:54 / /srv/perf/mnt/with\040blank rw,relatime shared:51 - nfs 127.0.0.1:/x rw,vers=3
103 22 0:55 / /srv/perf/mnt/fuse-a rw,relatime shared:52 - fuse daemon rw,user_id=0,group_id=0
104 22 0:56 / /srv/perf/mnt/stacked rw,relatime shared:53 - nfs 127.0.0.1:/old rw,vers=3
105 104 0:57 / /srv/perf/mnt/stacked rw,relatime shared:54 - nfs 127.0.0.1:/new rw,vers=3
106 22 0:58 / /srv/perf/mnt/back\134slash rw,relatime shared:55 - nfs 127.0.0.1:/y rw,vers=3
107 22 0:59 / /srv/perf/mnt/covered rw,relatime shared:56 - nfs 127.0.0.1:/z rw,vers=3
108 107 0:60 / /srv/perf/mnt/covered rw,relatime shared:57 - fuse.rclone rclone rw,user_id=0
EOF

# dev NAME MNT WANT: nfs_dev on the table above prints WANT for MNT, or fails when WANT is "".
dev() {
    local name=$1 mnt=$2 want=$3 got rc=0
    got="$(nfs_dev "$TMP/mountinfo" "$mnt")" || rc=$?
    if test -z "$want"; then
        if test "$rc" -ne 0 && test -z "$got"; then ok "$name"; else fail "$name: got '$got' (exit $rc), want a failure"; fi
    elif test "$rc" -eq 0 && test "$got" = "$want"; then
        ok "$name"
    else
        fail "$name: got '$got' (exit $rc), want '$want'"
    fi
}

dev "an NFS mount is found by its own path, not one that starts with it" /srv/perf/mnt/knfsd 0:52
dev "an nfs4 mount with no optional fields is found" /srv/perf/mnt/knfsd-v41 0:53
dev "a mount point with a blank is found by its escaped path" "/srv/perf/mnt/with blank" 0:54
dev "a mount point with a backslash is found by its escaped path" '/srv/perf/mnt/back\slash' 0:58
dev "a stacked mount gives the superblock on top" /srv/perf/mnt/stacked 0:57
dev "a FUSE mount is not NFS" /srv/perf/mnt/fuse-a ""
dev "an NFS mount under a FUSE mount is not the one on top" /srv/perf/mnt/covered ""
dev "a path missing from the mount table is not found" /srv/perf/mnt/gone ""
dev "a parent of a mount point is not that mount" /srv/perf/mnt ""

# The stand-in for /sys/fs/nfs: a shutdown file per superblock, as the client keeps one, each
# reading 0 until it is shut down.
SYS="$TMP/sys"
fresh() {
    rm -rf "$SYS"
    mkdir -p "$SYS/0:52" "$SYS/0:53" "$SYS/0:54"
    echo 0 >"$SYS/0:52/shutdown"
    echo 0 >"$SYS/0:53/shutdown"
}

fresh
if nfs_shutdown "$SYS" 0:52 && test "$(cat "$SYS/0:52/shutdown")" = 1 && test "$(cat "$SYS/0:53/shutdown")" = 0; then
    ok "a shutdown writes 1 to that superblock's file alone"
else
    fail "a shutdown writes 1 to that superblock's file alone: 0:52 reads $(cat "$SYS/0:52/shutdown"), 0:53 reads $(cat "$SYS/0:53/shutdown"), want 1 and 0"
fi

fresh
if nfs_shutdown "$SYS" 0:54; then
    fail "a superblock with no shutdown file: the shutdown succeeded, want a failure"
elif test -e "$SYS/0:54/shutdown"; then
    fail "a superblock with no shutdown file: the shutdown created one"
else
    ok "a superblock with no shutdown file fails and creates none"
fi

fresh
if nfs_shutdown "$SYS" 0:61; then
    fail "a superblock missing from sysfs: the shutdown succeeded, want a failure"
elif test -e "$SYS/0:61"; then
    fail "a superblock missing from sysfs: the shutdown created $SYS/0:61"
else
    ok "a superblock missing from sysfs fails and creates nothing"
fi

# A shutdown entry that refuses the write. A directory refuses it whoever writes, root too.
fresh
mkdir "$SYS/0:54/shutdown"
if nfs_shutdown "$SYS" 0:54; then
    fail "a refused write: the shutdown succeeded, want a failure"
else
    ok "a refused write fails the shutdown"
fi

test "$FAILURES" -eq 0 || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
