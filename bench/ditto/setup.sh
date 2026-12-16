#!/usr/bin/env bash
# Sets up a Linux host for night.sh, as root, so a replaced host is ready again in minutes. It can
# run again at any time; it changes only what is missing or different.
#   setup.sh                      packages, the run's user, directories and the checkout
#   setup.sh cron                 the cron file that starts the night; after a smoke run passed
#   setup.sh remove               undoes all of the above but the packages, when no run holds the
#                                 lock; a split drive stays split but leaves /srv/perf and fstab
#   setup.sh split-drive DEV --yes
#                                 not part of the setup: takes DEV out of the host's RAID1 mirrors and
#                                 mounts it alone at /srv/perf/data, so the runs' writes stop
#                                 landing on the OS drive. The OS loses its redundancy, so the
#                                 host's administrator decides when.
# Environment: BRANCH (the checkout's branch, default develop), PERF_USER (dittofs-perf), SLACK_DIR
# and SCENARIO_HOST (written into the cron file for the nightly post). The Slack bot's token and
# channel go, by hand, in SECRETS: slack-token and slack-channel, root's and 0600, as SECRETS is 0700.
set -euo pipefail

REPO="$(cd "$(dirname "$0")/../.." && pwd)"
CHECKOUT=/srv/perf/dittofs
CRON=/etc/cron.d/dittofs-perf
SECRETS=/etc/dittofs-perf
LOCK=/var/tmp/dittofs-scenarios
PERF_USER="${PERF_USER:-dittofs-perf}"
# shellcheck source=unmount.sh
. "$REPO/bench/ditto/unmount.sh"

# installed PACKAGE: whether PACKAGE is installed, not merely known (a removed one keeps its config).
installed() { dpkg-query -W -f='${db:Status-Abbrev}' "$1" 2>/dev/null | grep -q '^ii'; }

refuse() { echo "setup.sh: $*" >&2; exit 2; }

install() {
    local p missing=() go
    # fio, Samba for the SMB baseline, the kernel NFS server for the NFS one, and the tools its
    # exports and the mounts need. Go, which night.sh builds dfs with: the minor version go.mod
    # pins, as Ubuntu packages it (golang-1.26-go, with golang-go for the go command). night.sh
    # builds with GOTOOLCHAIN=auto, so a later patch or toolchain line on develop fetches its
    # own toolchain.
    go="$(awk '$1 == "go" { split($2, v, "."); print v[1] "." v[2] }' "$REPO/go.mod")"
    for p in fio samba nfs-kernel-server nfs-common cifs-utils openssl nvme-cli python3 git curl iproute2 util-linux "golang-$go-go" golang-go; do
        installed "$p" || missing+=("$p")
    done
    if test "${#missing[@]}" -gt 0; then
        DEBIAN_FRONTEND=noninteractive apt-get update -qq
        apt-cache show "golang-$go-go" >/dev/null 2>&1 || refuse "this release has no golang-$go-go, the Go that go.mod pins; install Go $go first"
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "${missing[@]}" >/dev/null
    fi
    [[ "$(go version)" == "go version go$go"[.\ ]* ]] ||
        refuse "go on PATH is $(go version | cut -d' ' -f3), go.mod pins $go; put /usr/lib/go-$go/bin first on PATH"
    # The run starts its own smbd, and its own nfsd threads for the NFS comparison; the host is
    # dedicated to the night, so neither of its own may hold the ports.
    if command -v systemctl >/dev/null; then
        systemctl disable --now smbd nmbd 2>/dev/null || true
        systemctl disable --now nfs-server nfs-kernel-server 2>/dev/null || true
        # knfsd's mountd registers its MOUNT service in the host's rpcbind, where the knfsd
        # mount looks it up (the node registers nothing; its mount names both ports): nfs-common
        # ships it, but a host that had turned it off would refuse the knfsd target until it is
        # back.
        systemctl enable --now rpcbind.service rpcbind.socket 2>/dev/null || true
    fi
    # The Unix account the Samba baseline maps its SMB user to; the DittoFS user gets its uid.
    id "$PERF_USER" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$PERF_USER"
    mkdir -p /srv/perf/data /srv/perf/mnt /var/tmp/dittofs-perf
    mkdir -p "$SECRETS"
    chmod 700 "$SECRETS"
    test -d "$CHECKOUT/.git" ||
        git clone -q --branch "${BRANCH:-develop}" https://github.com/cubbit/dittofs "$CHECKOUT"
}

cron() {
    cat >"$CRON" <<EOF
# DittoFS nightly performance run (bench/ditto in $CHECKOUT): as root from 18:45 to its hard stop
# at 05:45, under the lock of the scenario runs (/var/tmp/dittofs-scenarios), so they never overlap.
# Results and logs: /var/tmp/dittofs-perf. Remove with: $CHECKOUT/bench/ditto/setup.sh remove
# CALIBRATION=yes runs every point three times and posts nothing: the first week. With no, it
# posts one summary a night to the channel in SLACK_DIR.
# The night's paths: the defaults below; a manual run with another layout sets PERF_*.
CALIBRATION=yes
SLACK_DIR=${SLACK_DIR:-/etc/dittofs-perf}
PERF_DATA=/srv/perf/data
PERF_MNT=/srv/perf/mnt
PERF_WORK=/var/tmp/dittofs-perf
SCENARIO_HOST=${SCENARIO_HOST:-$(hostname -s)}
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
# The log path is left for the cron-time shell to take from PERF_WORK above: this heredoc
# expands here otherwise, and PERF_WORK belongs to the file, not to setup.sh.
45 18 * * * root $CHECKOUT/bench/ditto/night.sh >>\$PERF_WORK/cron.log 2>&1
EOF
    chmod 644 "$CRON"
}

# The stock fusermount3 profile allows FUSE mounts only in a few places, such as the home
# directory, /mnt, /media and /tmp. rclone mounts through that setuid helper while s3fs and
# JuiceFS call mount(2) themselves, so rclone alone is refused under /srv. This local override
# allows the run's own fuse-* directories, and nothing wider; a marked block keeps an
# operator's own local/fusermount3 content intact.
# strip_fuse_block FILE: remove the harness's own lines by exact match, leaving any operator
# content below an interrupted block in place.
strip_fuse_block() {
    local f=$1
    awk '
        $0 == "# dittofs-perf: fuse mounts" { next }
        $0 == "# dittofs-perf: end" { next }
        $0 == "mount fstype=@{fuse_types} options=(nosuid,nodev) options in (ro,rw,noatime,dirsync,nodiratime,noexec,sync) -> /srv/perf/mnt/fuse-*/," { next }
        $0 == "umount /srv/perf/mnt/fuse-*/," { next }
        { print }
    ' "$f" >"$f.tmp" && mv "$f.tmp" "$f"
}

apparmor_fuse_mounts() {
    local f=/etc/apparmor.d/local/fusermount3
    test -e /etc/apparmor.d/fusermount3 || return 0
    command -v apparmor_parser >/dev/null || return 0
    command install -d -m 0755 "${f%/*}"
    # An interrupted earlier append can leave the start marker without its end; drop the lines
    # this function wrote so the block is written whole again, without touching anything else.
    if grep -qx '# dittofs-perf: fuse mounts' "$f" 2>/dev/null &&
        ! grep -qx '# dittofs-perf: end' "$f" 2>/dev/null; then
        strip_fuse_block "$f"
    fi
    if ! grep -qx '# dittofs-perf: fuse mounts' "$f" 2>/dev/null; then
        # Start the block on its own line whatever an existing file ends with.
        test ! -s "$f" || test -z "$(tail -c1 "$f")" || echo >>"$f"
        cat >>"$f" <<'EOF'
# dittofs-perf: fuse mounts
mount fstype=@{fuse_types} options=(nosuid,nodev) options in (ro,rw,noatime,dirsync,nodiratime,noexec,sync) -> /srv/perf/mnt/fuse-*/,
umount /srv/perf/mnt/fuse-*/,
# dittofs-perf: end
EOF
    fi
    apparmor_parser -r /etc/apparmor.d/fusermount3
}

# competitors: the software the competitor comparisons need, separately from a nightly-only
# host's package set. The two release binaries are pinned by the caller: set JUICEFS_URL and
# JUICEFS_SHA256, SEAWEEDFS_URL and SEAWEEDFS_SHA256, so the host fetches a version whose
# checksum was recorded, not whatever a tag points at today.
competitors() {
    local p missing=() dir=/usr/local/lib/dittofs-perf
    for p in nfs-ganesha nfs-ganesha-vfs rclone s3fs fuse3; do
        installed "$p" || missing+=("$p")
    done
    if test "${#missing[@]}" -gt 0; then
        DEBIAN_FRONTEND=noninteractive apt-get update -qq
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "${missing[@]}" >/dev/null
    fi
    if command -v systemctl >/dev/null; then
        systemctl disable --now nfs-ganesha 2>/dev/null || true
        systemctl enable --now rpcbind.service rpcbind.socket 2>/dev/null || true
    fi
    mkdir -p "$dir"
    install_pinned juicefs "${JUICEFS_URL:-}" "${JUICEFS_SHA256:-}" JUICEFS
    install_pinned weed "${SEAWEEDFS_URL:-}" "${SEAWEEDFS_SHA256:-}" SEAWEEDFS
    apparmor_fuse_mounts
}

# install_pinned NAME URL SHA256: NAME installed from URL only when its checksum matches, both
# given. A missing pair refuses rather than installing an unpinned release.
install_pinned() {
    local name=$1 url=$2 sum=$3 prefix=$4 tmp found dir=/usr/local/lib/dittofs-perf
    if command -v "$name" >/dev/null; then
        # An existing binary is this setup's only when its recorded checksum matches; one an
        # operator installed is left alone rather than silently accepted or overwritten.
        test -f "$dir/$name.sha256" || refuse "$name exists but is not setup.sh's pinned release; remove it or reinstall with ${prefix}_SHA256"
        test -z "$sum" || test "$(cat "$dir/$name.sha256")" = "$sum" || refuse "$name is pinned to another release; run setup.sh remove first"
        return 0
    fi
    test -n "$url" && test -n "$sum" ||
        refuse "$name is absent: set ${prefix}_URL and ${prefix}_SHA256 to a pinned release"
    tmp="$(mktemp)"
    curl -fsSL "$url" -o "$tmp" || { rm -f "$tmp"; refuse "$name: download failed"; }
    echo "$sum  $tmp" | sha256sum -c - >/dev/null || { rm -f "$tmp"; refuse "$name: checksum mismatch"; }
    case "$url" in
    *.tar.gz | *.tgz)
        # One directory per pinned release, so an earlier extraction can never be linked by a
        # later install's find.
        rm -rf "$dir/$name-$sum"
        mkdir -p "$dir/$name-$sum"
        tar -xzf "$tmp" -C "$dir/$name-$sum"
        found="$(find "$dir/$name-$sum" -type f -name "$name" -perm -u+x | head -1)"
        test -n "$found" || { rm -f "$tmp"; refuse "$name: no $name binary in the archive"; }
        ln -sf "$found" "/usr/local/bin/$name"
        ;;
    *)
        command install -m 0755 "$tmp" "/usr/local/bin/$name"
        ;;
    esac
    rm -f "$tmp"
    echo "$sum" >"$dir/$name.sha256"
}

remove() {
    local b f m pid pattern work="${PERF_WORK:-/var/tmp/dittofs-perf}"
    if test -d "$LOCK"; then
        exec 9<"$LOCK"
        flock -n 9 || refuse "a run holds $LOCK; remove when it has ended"
    fi
    rm -f "$CRON"
    # The host change competitors() made: drop the harness's AppArmor lines and reload the
    # profile. Only those exact lines go, so operator content is never removed with them.
    if test -e /etc/apparmor.d/local/fusermount3; then
        if grep -qx '# dittofs-perf: fuse mounts' /etc/apparmor.d/local/fusermount3 ||
            grep -qx '# dittofs-perf: end' /etc/apparmor.d/local/fusermount3; then
            strip_fuse_block /etc/apparmor.d/local/fusermount3
        fi
        test -s /etc/apparmor.d/local/fusermount3 || rm -f /etc/apparmor.d/local/fusermount3
        if command -v apparmor_parser >/dev/null; then
            apparmor_parser -r /etc/apparmor.d/fusermount3 2>/dev/null || true
        fi
    fi
    # Stop what a killed run left before the unmounts: its daemons hold the data directory
    # busy, and an unmount there would fail under set -e before they are killed.
    for f in /var/tmp/dittofs-perf/*.pid; do
        test -e "$f" || continue
        pid="$(cat "$f" 2>/dev/null || true)"
        case "${f##*/}" in
        ganesha.pid) pattern=ganesha ;;
        seaweedfs-*) pattern=weed ;;
        *mountd*) pattern=rpc.mountd ;;
        fuse-*) pattern="juicefs|rclone|s3fs" ;;
        *) pattern="" ;;
        esac
        if test -z "$pattern" || test -z "$pid" ||
            test "$(stat -c %Y "$f")" -lt "$(awk '/^btime/ {print $2}' /proc/stat)" ||
            ! grep -qaE "$pattern" "/proc/$pid/cmdline" 2>/dev/null; then
            rm -f "$f"
            continue
        fi
        kill -KILL "$pid" 2>/dev/null || true
        for _ in $(seq 20); do test ! -e "/proc/$pid" && break; sleep 0.2; done
    done
    # Stop the kernel's nfsd only when a claim from this boot proves it is the run's.
    for f in /var/tmp/dittofs-perf/knfsd-owned /var/tmp/dittofs-perf/reexport-owned-*; do
        test -f "$f" || continue
        test "$(cat "$f" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)" || continue
        rpc.nfsd 0 2>/dev/null || true
        break
    done
    for m in /srv/perf/mnt/fuse-* /srv/perf/mnt/*; do
        force_unmount "$m" 30
    done
    # A drive that split-drive took out of the mirror stays split; only its mount goes.
    ! mountpoint -q /srv/perf/data ||
        { timeout 30 umount -f /srv/perf/data 2>/dev/null || umount -l /srv/perf/data 2>/dev/null || true; }
    sed -i '/^LABEL=dittofs-perf /d' /etc/fstab
    # A release binary is removed only when setup.sh recorded installing it.
    for b in juicefs weed; do
        test ! -f "/usr/local/lib/dittofs-perf/$b.sha256" || rm -f "/usr/local/bin/$b"
    done
    # A run killed during Ganesha's v4.1 target may have left the client setting at N; put the
    # saved value back while its record still exists, but only on the boot that saved it. A
    # failed write keeps the record, so a later remove or a reboot still has the value.
    if test -s "$work/nfsv4-dir-delegations" &&
        test "$(cat "$work/nfsv4-dir-delegations-owned" 2>/dev/null)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
        if ! cat "$work/nfsv4-dir-delegations" 2>/dev/null \
            >/sys/module/nfsv4/parameters/directory_delegations; then
            echo "setup.sh: could not restore nfsv4 directory_delegations; saved value kept in $work" >&2
        fi
    fi
    rm -f "$work/nfsv4-dir-delegations.tmp"
    rm -rf /srv/perf /var/tmp/dittofs-perf "$SECRETS" /usr/local/lib/dittofs-perf
    ! id "$PERF_USER" >/dev/null 2>&1 || userdel "$PERF_USER"
}

# split_drive DEV: takes DEV out of the md arrays it mirrors, then makes DEV one ext4 file system
# mounted at /srv/perf/data. It checks first and changes nothing unless all of these hold: DEV is a
# whole disk; neither it nor any of its partitions is mounted or swap by itself (the EFI system
# partition is mounted from the drive the host boots from); and everything using them is an md
# array that is not degraded, so its member on the other drive keeps it whole. To undo: unmount
# /srv/perf/data and drop its fstab line, copy the other drive's partition table onto DEV
# (sfdisk -d OTHER | sfdisk DEV), add each partition back to its array (mdadm /dev/mdN --add PART),
# wait for the resync, then grub-install DEV.
split_drive() {
    local dev="$1" disk sys part holder members=() m
    test "${2:-}" = --yes || refuse "split-drive $dev --yes: it breaks the RAID1 mirror"
    disk="${dev#/dev/}"
    test -d "/sys/block/$disk" || refuse "split-drive: $dev is not a whole disk; nothing was changed"
    for sys in "/sys/block/$disk" "/sys/block/$disk/$disk"*; do
        test -d "$sys/holders" || continue
        part="/dev/${sys##*/}"
        ! findmnt -rn --source "$part" >/dev/null || refuse "split-drive: $part is mounted; nothing was changed"
        ! grep -q "^$part " /proc/swaps || refuse "split-drive: $part is swap; nothing was changed"
        for holder in "$sys"/holders/*; do
            test -e "$holder" || continue
            holder="${holder##*/}"
            [[ "$holder" == md* ]] || refuse "split-drive: $part is used by $holder; nothing was changed"
            test "$(cat "/sys/block/$holder/md/degraded")" -eq 0 ||
                refuse "split-drive: /dev/$holder is degraded, $part may be its last copy; nothing was changed"
            members+=("/dev/$holder $part")
        done
    done
    for m in "${members[@]}"; do
        mdadm "${m% *}" --fail "${m#* }" --remove "${m#* }"
        mdadm --zero-superblock "${m#* }"
    done
    wipefs -a "$dev"
    parted -s "$dev" mklabel gpt mkpart dittofs-perf ext4 1MiB 100%
    udevadm settle
    mkfs.ext4 -q -L dittofs-perf "${dev}p1"
    grep -q '^LABEL=dittofs-perf ' /etc/fstab || echo 'LABEL=dittofs-perf /srv/perf/data ext4 defaults,noatime 0 2' >>/etc/fstab
    mkdir -p /srv/perf/data
    mount /srv/perf/data
}

test "$(id -u)" -eq 0 || { echo "setup.sh: run it as root" >&2; exit 2; }
case "${1:-}" in
"") install ;;
competitors) competitors ;;
cron) cron ;;
remove) remove ;;
split-drive) split_drive "${2:?setup.sh split-drive DEV --yes}" "${3:-}" ;;
*) echo "usage: setup.sh [competitors | cron | remove | split-drive DEV --yes]" >&2; exit 2 ;;
esac
