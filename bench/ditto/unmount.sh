#!/usr/bin/env bash
# force_unmount, the teardown's unmount of a target's mount, sourced by night.sh, nfs_night.sh
# and setup.sh. competitors.sh calls it through night.sh.
#
# A lazy unmount of a hard NFS mount only detaches it: its superblock and dirty pages stay, and
# once the server stops, a writer still in a call and every later sync of that superblock wait
# on it forever, unkillable. So an NFS mount the forced unmount could not take has its client
# shut down first (the shutdown file the client keeps per superblock in sysfs), which fails
# every pending and later call on it with EIO, and only then goes lazily. A client too old for
# the file goes lazily as before.
#
# MOUNTINFO and NFS_SYSFS replace /proc/self/mountinfo and /sys/fs/nfs, for the tests.

# nfs_dev MNT: the major:minor of the NFS superblock mounted on MNT, from the mount table, as
# a stat of MNT would block on a dead server. The mount table escapes a blank, a tab, a newline
# and a backslash in a path as octal, so MNT is escaped the same way; it goes in through the
# environment, as awk -v would turn the escapes back. The last match is the mount on top.
nfs_dev() {
    # shellcheck disable=SC1003 # a backslash, quoted
    local p=${1//'\'/'\134'}
    p=${p//' '/'\040'}
    p=${p//$'\t'/'\011'}
    p=${p//$'\n'/'\012'}
    P="$p" awk '
        $5 == ENVIRON["P"] {
            # The optional fields end at "-"; the file system type follows it.
            for (i = 7; i <= NF && $i != "-"; i++) ;
            dev = ($(i + 1) == "nfs" || $(i + 1) == "nfs4") ? $3 : ""
        }
        END { if (dev == "") exit 1; print dev }' "${MOUNTINFO:-/proc/self/mountinfo}"
}

# force_unmount MNT [SECONDS]: a forced unmount of MNT given SECONDS (default 60); failing
# that, an NFS mount's client shut down and a second forced unmount; failing that, a lazy one.
# It never fails: a teardown goes on whatever is left.
force_unmount() {
    local mnt=$1 secs=${2:-60} dev f
    timeout "$secs" umount -f "$mnt" 2>/dev/null && return 0
    if dev="$(nfs_dev "$mnt")"; then
        f="${NFS_SYSFS:-/sys/fs/nfs}/$dev/shutdown"
        if test -e "$f"; then
            echo "force_unmount: $mnt would not unmount; shutting down its NFS client ($dev)" >&2
            { echo 1 >"$f"; } 2>/dev/null || true
            timeout 30 umount -f "$mnt" 2>/dev/null && return 0
        fi
    fi
    umount -l "$mnt" 2>/dev/null || true
}
