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
# unmount_test.sh tests nfs_dev and nfs_shutdown on files of its own; unmount_root_test.sh runs
# force_unmount against a real NFS server and client.

# Seconds a forced unmount gets after its TERM before its KILL.
UNMOUNT_KILL_AFTER=5

# nfs_dev MOUNTINFO MNT: the major:minor of the NFS superblock mounted on MNT, from the mount
# table MOUNTINFO (/proc/self/mountinfo), as a stat of MNT would block on a dead server. The
# mount table escapes a blank, a tab, a newline and a backslash in a path as octal, so MNT is
# escaped the same way; it goes in through the environment, as awk -v would turn the escapes
# back. The last match is the mount on top. Fails when that mount is not NFS, or there is none.
nfs_dev() {
    # shellcheck disable=SC1003 # a backslash, quoted
    local p=${2//'\'/'\134'}
    p=${p//' '/'\040'}
    p=${p//$'\t'/'\011'}
    p=${p//$'\n'/'\012'}
    P="$p" awk '
        $5 == ENVIRON["P"] {
            # The optional fields end at "-"; the file system type follows it.
            for (i = 7; i <= NF && $i != "-"; i++) ;
            dev = ($(i + 1) == "nfs" || $(i + 1) == "nfs4") ? $3 : ""
        }
        END { if (dev == "") exit 1; print dev }' "$1"
}

# nfs_shutdown SYSFS DEV: shuts down the NFS client of superblock DEV through its shutdown file
# under SYSFS (/sys/fs/nfs). Fails, and creates nothing, when the file is missing (no such
# superblock, or a client too old for it); fails when the write is refused.
nfs_shutdown() {
    local f="$1/$2/shutdown"
    test -e "$f" || return 1
    { echo 1 >"$f"; } 2>/dev/null
}

# force_unmount MNT [SECONDS]: a forced unmount of MNT given SECONDS (default 60); failing
# that, an NFS mount's client shut down and, once it is, a second forced unmount given SECONDS;
# failing that, a lazy one. It never fails: a teardown goes on whatever is left.
force_unmount() {
    local mnt=$1 secs=${2:-60} dev
    # -k: a umount that blocks or outlives the TERM while it waits on the server gets a KILL.
    timeout -k "$UNMOUNT_KILL_AFTER" "$secs" umount -f "$mnt" 2>/dev/null && return 0
    if dev="$(nfs_dev /proc/self/mountinfo "$mnt")"; then
        if nfs_shutdown /sys/fs/nfs "$dev"; then
            echo "force_unmount: $mnt would not unmount; shut down its NFS client ($dev)" >&2
            timeout -k "$UNMOUNT_KILL_AFTER" "$secs" umount -f "$mnt" 2>/dev/null && return 0
        else
            echo "force_unmount: $mnt would not unmount, and its NFS client ($dev) could not be shut down" >&2
        fi
    fi
    umount -l "$mnt" 2>/dev/null || true
}
