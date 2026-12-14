#!/usr/bin/env bash
# The competitor side of the nightly comparison: NFS-Ganesha, and the S3-backed FUSE mounts
# (JuiceFS, rclone, s3fs) re-exported over the kernel's NFS server. night.sh sources this file
# and dispatches a target's start, stop and loopback posture here.
#
# Every system serves one directory on loopback only. The S3-backed mounts talk to one
# loopback SeaweedFS per target; the network never moves a figure. The export options equal
# knfsd's in night.sh: rw,no_root_squash,no_subtree_check,secure, with fsid=0 for the v4 root.
#
# Flags marked VERIFY are the ones to confirm against the packaged versions on the bench host;
# the harness refuses a start it cannot make, rather than measuring something else.

PORT_GANESHA=18649
PORT_GANESHA_MNT=18650
PORT_S3=18333
PORT_S3_MASTER=19333
PORT_S3_VOLUME=18080
PORT_S3_FILER=18888
# SeaweedFS opens gRPC on each HTTP port plus 10000 by default.
PORT_S3_GRPC=28333
PORT_S3_MASTER_GRPC=29333 PORT_S3_VOLUME_GRPC=28080 PORT_S3_FILER_GRPC=28888

# fuse_mounted PATH: whether PATH is in the mount table, which still answers when a dead FUSE
# daemon makes the mountpoint itself return ENOTCONN (mountpoint(1) stats it first).
fuse_mounted() {
    awk -v p="$1" '$5 == p { found = 1 } END { exit !found }' /proc/self/mountinfo
}

# The Linux 6.19+ client asks a server for a directory delegation in a directory GETATTR.
# Ganesha 6.5 answers NFS4ERR_OP_ILLEGAL for that optional operation, which fails the compound
# and returns EREMOTEIO to every listing. Directory delegations are optional, so the client is
# told not to ask while Ganesha's v4.1 target runs, and the value found first is put back after,
# leaving the other NFSv4.1 comparisons on the kernel's default. The saved value carries the
# boot it was taken on, like the run's other claims: a value from an earlier boot is not this
# module's current default.
dir_delegations_off() {
    local p=/sys/module/nfsv4/parameters/directory_delegations f="$WORK/nfsv4-dir-delegations" \
        owned="$WORK/nfsv4-dir-delegations-owned" boot
    boot="$(cat /proc/sys/kernel/random/boot_id)"
    test -e "$p" || return 0
    if ! test -w "$p"; then
        log "nfsv4 directory_delegations is not writable; Ganesha's v4.1 listings may fail"
        return 0
    fi
    if ! test -s "$f" || test "$(cat "$owned" 2>/dev/null)" != "$boot"; then
        if ! { cat "$p" >"$f.tmp" 2>/dev/null && mv "$f.tmp" "$f" && echo "$boot" >"$owned"; }; then
            rm -f "$f.tmp"
            log "nfsv4 directory_delegations could not be saved; leaving it alone"
            return 0
        fi
    fi
    echo N >"$p" 2>/dev/null || log "nfsv4 directory_delegations could not be turned off"
}

dir_delegations_restore() {
    local p=/sys/module/nfsv4/parameters/directory_delegations f="$WORK/nfsv4-dir-delegations" \
        owned="$WORK/nfsv4-dir-delegations-owned"
    test -e "$f" || { rm -f "$f.tmp"; return 0; }
    if test -s "$f" && test "$(cat "$owned" 2>/dev/null)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
        if ! cat "$f" 2>/dev/null >"$p"; then
            log "nfsv4 directory_delegations could not be restored; keeping the saved value"
            return 0
        fi
    fi
    rm -f "$f" "$owned" "$f.tmp"
}

# start_reexport TARGET EXPORT_DIR VERS: the kernel's NFS server over EXPORT_DIR, at NFSv3 or
# NFSv4.1, loopback alone. Its own mountd pid and export line live in WORK, so stop_competitor
# takes down exactly this target's server.
start_reexport() {
    local target=$1 dir=$2 vers=$3 pid v novers=""
    test -e /proc/fs/nfsd/threads || mount -t nfsd nfsd /proc/fs/nfsd
    rpcbind_up || return 1
    command -v rpcinfo >/dev/null || { log "$target: no rpcinfo for the mountd's registration"; return 1; }
    # Only a claim from this boot proves the running nfsd is ours; a foreign one on a
    # non-loopback address is not visible to start()'s loopback probe.
    if test "$(cat "$WORK/reexport-owned-$target" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
        rpc.nfsd 0 2>/dev/null || true
    fi
    # A running nfsd this boot did not claim is somebody else's, even if it answers only on
    # a non-loopback address; refuse rather than reconfigure and later stop it.
    if test "$(cat /proc/fs/nfsd/threads 2>/dev/null || echo 0)" != 0 &&
        test "$(cat "$WORK/reexport-owned-$target" 2>/dev/null || true)" != "$(cat /proc/sys/kernel/random/boot_id)"; then
        log "$target: the kernel's nfsd is already running and this night does not own it"
        return 1
    fi
    # Old pid files go before the new claim, so kill_reexport_mountd cannot mistake a stale
    # pid for this start's.
    kill_reexport_mountd
    echo "$(cat /proc/sys/kernel/random/boot_id)" >"$WORK/reexport-owned-$target"
    echo "$dir" >"$WORK/reexport-export-$target"
    exportfs -i -o "rw,no_root_squash,no_subtree_check,secure,fsid=0" 127.0.0.1:"$dir" || return 1
    setsid rpc.mountd --foreground >>"$RES/mountd.log" 2>&1 </dev/null 9<&- &
    echo "$!" >"$WORK/reexport-mountd-$target.pid"
    case "$vers" in
    41)
        # 4.1 implies 4; keep both like nfs_night.sh, never disable 4 while asking for 4.1.
        for v in $(sed 's/[-+]//g' /proc/fs/nfsd/versions); do
            case "$v" in 3 | 4 | 4.1) ;; *) novers="$novers --no-nfs-version $v" ;; esac
        done
        # shellcheck disable=SC2086 # novers is a list of flags
        rpc.nfsd --host 127.0.0.1 --port 2049 --rdma=0 $novers --nfs-version 3 --nfs-version 4.1 --no-udp --grace-time 10 8 || return 1
        case " $(cat /proc/fs/nfsd/versions) " in
        *" +3 "*" +4.1 "*) ;;
        *) log "$target: the kernel's nfsd did not enable 3 and 4.1"; return 1 ;;
        esac
        ;;
    *)
        for v in $(sed 's/[-+]//g' /proc/fs/nfsd/versions); do
            test "$v" = 3 || novers="$novers --no-nfs-version $v"
        done
        # shellcheck disable=SC2086
        rpc.nfsd --host 127.0.0.1 --port 2049 --rdma=0 $novers --nfs-version 3 --no-udp --grace-time 10 8 || return 1
        ;;
    esac
    wait_port 2049 60 || { log "$target: the kernel's nfsd did not start"; return 1; }
    # The mountd and lockd residuals a v3-serving kernel leaves, recorded every start.
    { date '+%F %T %Z'; ss -H -ltunp; } >"$RES/competitor-listeners-$target.txt"
    # A v3 mount consults rpcbind for the mountd; wait until its MOUNT v3 registration is up.
    if test "$vers" != 41; then
        for _ in $(seq 30); do
            if kill -0 "$(cat "$WORK/reexport-mountd-$target.pid" 2>/dev/null || echo 0)" 2>/dev/null &&
                rpcinfo -p 127.0.0.1 2>/dev/null | awk '$1 == 100005 && $2 == 3 && $3 == "tcp" { found = 1 } END { exit !found }'; then
                return 0
            fi
            sleep 1
        done
        log "$target: no MOUNT v3 registration from the re-export's mountd"
        return 1
    fi
    # A v4 start waits out its grace period before the first OPEN is answered.
    if test "$vers" = 41; then
        for _ in $(seq 30); do
            # Y means the grace period has ended; wait while it is not Y.
            test "$(cat /proc/fs/nfsd/v4_end_grace)" != Y || return 0
            sleep 1
        done
        log "$target: knfsd is still in its grace period"
        return 1
    fi
}

# kill_reexport_mountd: every re-export's recorded mountd, name-checked so a recycled pid is
# never killed for somebody else. One mountd serves all of a boot's re-exports.
kill_reexport_mountd() {
    local f pid target
    for f in "$WORK"/reexport-mountd-*.pid; do
        test -e "$f" || continue
        # A pid file from an earlier boot names hardware we no longer own; remove it, kill
        # nothing by it.
        target="${f##*/reexport-mountd-}"; target="${target%.pid}"
        if test "$(cat "$WORK/reexport-owned-$target" 2>/dev/null || true)" != "$(cat /proc/sys/kernel/random/boot_id)"; then
            rm -f "$f"
            continue
        fi
        pid="$(cat "$f" 2>/dev/null || true)"
        if test -n "$pid" && grep -qa 'rpc.mountd' "/proc/$pid/cmdline" 2>/dev/null; then
            kill -TERM "$pid" 2>/dev/null || true
            for _ in $(seq 20); do test ! -e "/proc/$pid" && break; sleep 0.2; done
            if grep -qa 'rpc.mountd' "/proc/$pid/cmdline" 2>/dev/null; then
                kill -KILL "$pid" 2>/dev/null || true
            fi
        fi
        rm -f "$f"
    done
}

# stop_reexport TARGET: client unmount, mountd, export, kernel threads, in that order.
stop_reexport() {
    local target=$1 dir owned
    dir="$(cat "$WORK/reexport-export-$target" 2>/dev/null || true)"
    owned="$(cat "$WORK/reexport-owned-$target" 2>/dev/null || true)"
    timeout 60 umount -f "$MNT/$target" 2>/dev/null || umount -l "$MNT/$target" 2>/dev/null || true
    # Only a server this boot started is ours to stop: a refused start beside a foreign 2049
    # leaves no matching claim, and killing the host's nfsd then would be a bug, not cleanup.
    if test -n "$owned" && test "$owned" = "$(cat /proc/sys/kernel/random/boot_id)"; then
        kill_reexport_mountd
        test -z "$dir" || exportfs -u 127.0.0.1:"$dir" 2>/dev/null || true
        # A client still on the mount can hold the threads off; retry, and keep the claim
        # while 2049 stays busy, as the core knfsd stop does, so the next start reclaims it.
        for _ in 1 2 3 4 5; do
            rpc.nfsd 0 2>/dev/null || true
            listening 2049 || break
            sleep 1
        done
        ss -K state established '( sport = :2049 )' 2>/dev/null || true
        if ! listening 2049; then
            rm -f "$WORK/reexport-export-$target" "$WORK/reexport-owned-$target"
        fi
    fi
}

# reclaim_competitors: the re-exports and SeaweedFS a killed run left on this boot, taken down
# before a new night starts, so a leftover 2049 or 18333 never costs the next night its core
# comparison. A claim from an earlier boot is not this hardware's and is left alone.
reclaim_competitors() {
    local f target pid m
    for f in "$WORK"/reexport-owned-*; do
        test -e "$f" || continue
        target="${f##*/reexport-owned-}"
        test "$(cat "$f" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)" || continue
        log "reclaiming the re-export a killed run left for $target"
        stop_reexport "$target"
        rm -rf "${DATA:?}/$target"
    done
    for m in "$MNT"/fuse-*; do
        fusermount3 -u "$m" 2>/dev/null || true
        fuse_mounted "$m" && { umount -l "$m" 2>/dev/null || true; }
        target="${m##*/fuse-}"
        if test "$(cat "$WORK/fuse-$target-owned" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
            kill_named "$(cat "$WORK/fuse-$target.pid" 2>/dev/null || true)" "${target%-v41}" KILL
            rm -f "$WORK/fuse-$target.pid" "$WORK/fuse-$target-owned"
        fi
        rm -rf "${DATA:?}/$target"
    done
    for m in "$MNT"/ganesha*; do
        timeout 30 umount -f "$m" 2>/dev/null || umount -l "$m" 2>/dev/null || true
    done
    if test -e "$WORK/ganesha.pid" &&
        test "$(cat "$WORK/ganesha-owned" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
        pid="$(cat "$WORK/ganesha.pid" 2>/dev/null || true)"
        kill_named "$pid" ganesha TERM
        for _ in $(seq 20); do test -z "$pid" || test ! -e "/proc/$pid" && break; sleep 0.2; done
        kill_named "$pid" ganesha KILL
        rm -f "$WORK/ganesha.pid"
    fi
    rm -rf "${DATA:?}/ganesha" "${DATA:?}/ganesha-v41"
    for f in "$WORK"/seaweedfs-*-owned; do
        test -e "$f" || continue
        target="${f##*/seaweedfs-}"; target="${target%-owned}"
        test "$(cat "$f" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)" || continue
        pid="$(cat "$WORK/seaweedfs-$target.pid" 2>/dev/null || true)"
        if test -n "$pid" && grep -qa 'weed' "/proc/$pid/cmdline" 2>/dev/null; then
            log "reclaiming the SeaweedFS a killed run left for $target"
            kill -KILL -- "-$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
        fi
        rm -f "$WORK/seaweedfs-$target.pid" "$f"
        rm -rf "${DATA:?}/$target/s3"
    done
    # A killed run may have left Ganesha's client setting behind; reclaim is where it is put back.
    dir_delegations_restore
}

# start_s3 TARGET: one SeaweedFS per S3-backed target, loopback only, its data under the
# target's own directory on the data drive. Plain HTTP: every connection is loopback, and
# DittoFS itself does not join this comparison until its remote tier lands.
start_s3() {
    local target=$1 dir="$DATA/$1/s3" id
    # The target's data is disposable: a fresh SeaweedFS never inherits a killed run's bucket.
    rm -rf "$dir"
    mkdir -p "$dir" "$RUN"
    if listening "$PORT_S3"; then
        local owned
        owned="$(cat "$WORK/seaweedfs-$target-owned" 2>/dev/null || true)"
        if test -n "$owned" && test "$owned" = "$(cat /proc/sys/kernel/random/boot_id)"; then
            log "$target: reclaiming the SeaweedFS a killed run left"
            kill_named "$(cat "$WORK/seaweedfs-$target.pid" 2>/dev/null || true)" weed KILL
            rm -f "$WORK/seaweedfs-$target.pid"
            for _ in $(seq 20); do listening "$PORT_S3" || break; sleep 0.2; done
        fi
        listening "$PORT_S3" && { log "$target: port $PORT_S3 is held by a foreign SeaweedFS"; return 1; }
    fi
    if ! listening "$PORT_S3"; then
        printf '{"identities":[{"name":"perf","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","Write"]}]}\n' \
            "$(secret)" "$(secret)" >"$RUN/s3-identities.json"
        chmod 600 "$RUN/s3-identities.json"
        # VERIFY: the port flags and -ip.bind of the packaged SeaweedFS release.
        # A flush on these mounts rewrites the whole object, so stable small writes make far
        # more garbage than live data; the default sweep only runs every 14 minutes, and the
        # 200 x 512 MiB cap fills before then. Sweep every 10 s plus SeaweedFS's own 0-120 s
        # jitter, with a low threshold, so reclaimable garbage stays under the cap. The sweep
        # shares the data disk with the measured points.
        setsid weed server -ip=127.0.0.1 -dir="$dir" -master.port="$PORT_S3_MASTER" \
            -volume.port="$PORT_S3_VOLUME" -filer.port="$PORT_S3_FILER" -s3 -s3.port="$PORT_S3" \
            -s3.config="$RUN/s3-identities.json" -master.electionTimeout=1s \
            -master.volumeSizeLimitMB=512 -volume.max=200 -master.vacuumIntervalSeconds=10 \
            -master.garbageThreshold=0.1 -master.maxParallelVacuumPerServer=4 \
            >>"$RES/seaweedfs.log" 2>&1 </dev/null 9<&- &
        echo "$!" >"$WORK/seaweedfs-$target.pid"
        echo "$(cat /proc/sys/kernel/random/boot_id)" >"$WORK/seaweedfs-$target-owned"
        wait_port "$PORT_S3" 60 || { log "$target: SeaweedFS did not start"; return 1; }
    fi
    id="$(sed -n 's/.*"accessKey":"\([^"]*\)".*/\1/p' "$RUN/s3-identities.json")"
    export AWS_ACCESS_KEY_ID="$id"
    AWS_SECRET_ACCESS_KEY="$(sed -n 's/.*"secretKey":"\([^"]*\)".*/\1/p' "$RUN/s3-identities.json")"
    export AWS_SECRET_ACCESS_KEY
    export S3_ENDPOINT="http://127.0.0.1:$PORT_S3" S3_BUCKET=perf
    # s3fs checks the bucket at mount time and JuiceFS/rclone want it to exist; create it
    # through rclone's on-the-fly S3 remote, so no extra client is needed.
    # Credentials through the environment, never a command line: any local user can read
    # /proc/<pid>/cmdline, and the loopback S3 would answer them.
    RCLONE_S3_PROVIDER=Other RCLONE_S3_ENDPOINT="$S3_ENDPOINT" \
        RCLONE_S3_ACCESS_KEY_ID="$AWS_ACCESS_KEY_ID" RCLONE_S3_SECRET_ACCESS_KEY="$AWS_SECRET_ACCESS_KEY" \
        RCLONE_S3_FORCE_PATH_STYLE=true \
        rclone mkdir ":s3:$S3_BUCKET" >>"$RES/s3-bucket.log" 2>&1 ||
        { log "$target: could not create the S3 bucket"; return 1; }
}

# mount_s3_fuse TARGET: the target's FUSE mount at MNT/fuse-TARGET. The three tools are
# configured as they normally run; no durability tier is claimed by this comparison.
mount_s3_fuse() {
    local target=$1 kind=$2 mnt="$MNT/fuse-$1" cache="$DATA/$1/cache" meta="$DATA/$1/meta" pid
    mkdir -p "$mnt" "$cache" "$meta"
    # A mount a killed run left is not this start's: unmount it before mounting afresh.
    if fuse_mounted "$mnt"; then
        fusermount3 -u "$mnt" 2>/dev/null || umount -l "$mnt" 2>/dev/null || true
    fi
    # A stale pid from an earlier boot is removed before the new claim; the daemon's own pid
    # and claim are written together once it starts, so a daemon that never mounts is still
    # ours to kill on the timeout path.
    rm -f "$WORK/fuse-$target.pid" "$WORK/fuse-$target-owned"
    case "$kind" in
    juicefs)
        # VERIFY: --no-usage-report, --no-agent and the metrics flag of the pinned release.
        ACCESS_KEY="$AWS_ACCESS_KEY_ID" SECRET_KEY="$AWS_SECRET_ACCESS_KEY" \
            juicefs format --storage s3 --bucket "$S3_ENDPOINT/$S3_BUCKET/juicefs" \
            --trash-days 0 "sqlite3://$meta/meta.db" perf >>"$RES/juicefs.log" 2>&1 || return 1
        setsid juicefs mount --cache-dir "$cache" --cache-size 10240 --writeback \
            --no-usage-report --metrics "127.0.0.1:$PORT_JFS_METRICS" \
            "sqlite3://$meta/meta.db" "$mnt" >>"$RES/juicefs.log" 2>&1 </dev/null 9<&- &
        echo "$!" >"$WORK/fuse-$target.pid"
        ;;
    rclone)
        # VERIFY: --vfs-write-back exists in the packaged rclone (1.53+).
        cat >"$RUN/rclone.conf" <<EOF
[perf]
type = s3
provider = Other
access_key_id = $AWS_ACCESS_KEY_ID
secret_access_key = $AWS_SECRET_ACCESS_KEY
endpoint = $S3_ENDPOINT
force_path_style = true
EOF
        chmod 600 "$RUN/rclone.conf"
        setsid rclone mount perf:"$S3_BUCKET"/rclone "$mnt" --config "$RUN/rclone.conf" \
            --cache-dir "$cache" --vfs-cache-mode writes --vfs-write-back 0s \
            >>"$RES/rclone.log" 2>&1 </dev/null 9<&- &
        echo "$!" >"$WORK/fuse-$target.pid"
        ;;
    s3fs)
        printf '%s:%s\n' "$AWS_ACCESS_KEY_ID" "$AWS_SECRET_ACCESS_KEY" >"$RUN/passwd-s3fs"
        chmod 600 "$RUN/passwd-s3fs"
        # VERIFY: multipart_size is the part size in MiB; 64 MiB keeps the largest point far
        # below S3's 10,000-part limit, whatever the packaged default is.
        setsid s3fs "$S3_BUCKET" "$mnt" -f -o "passwd_file=$RUN/passwd-s3fs" -o "url=$S3_ENDPOINT" \
            -o use_path_request_style -o allow_other -o "use_cache=$cache" -o multipart_size=64 \
            >>"$RES/s3fs.log" 2>&1 </dev/null 9<&- &
        echo "$!" >"$WORK/fuse-$target.pid"
        ;;
    esac
    echo "$(cat /proc/sys/kernel/random/boot_id)" >"$WORK/fuse-$target-owned"
    for _ in $(seq 60); do
        if fuse_mounted "$mnt"; then
            return 0
        fi
        # A daemon that exited never mounts: fail now, naming its log, instead of waiting the
        # whole minute. A stale pid or a zombie is not a live daemon either.
        pid="$(cat "$WORK/fuse-$target.pid" 2>/dev/null || true)"
        if test -n "$pid" &&
            { test ! -e "/proc/$pid" || test "$(awk '{print $3}' "/proc/$pid/stat" 2>/dev/null)" = Z; }; then
            log "$target: the FUSE daemon exited before mounting: $(tail -1 "$RES/$kind.log" 2>/dev/null || true)"
            return 1
        fi
        sleep 1
    done
    log "$target: the FUSE mount did not come up"
    return 1
}

# start_ganesha TARGET VERS: NFS-Ganesha over a local directory at its own ports, loopback
# alone. VERS is 3 or 41.
start_ganesha() {
    local target=$1 vers=$2 dir="$DATA/$1/export" protos=3
    mkdir -p "$dir" "$RUN"
    rpcbind_up || return 1
    test "$vers" = 41 && protos=4
    if test "$vers" = 41; then
        # Load the client module so its parameter exists, then stop it asking for a delegation
        # on this target's directories.
        modprobe nfsv4 2>/dev/null || true
        dir_delegations_off
    fi
    cat >"$RUN/ganesha.conf" <<EOF
NFS_CORE_PARAM {
    Bind_addr = 127.0.0.1;
    NFS_Port = $PORT_GANESHA;
    MNT_Port = $PORT_GANESHA_MNT;
    Protocols = $protos;
    Enable_NLM = false;
    Enable_RQUOTA = false;
    Enable_UDP = false;
}
NFSv4 { minor_versions = 1; Grace_Period = 10; }
EXPORT {
    Export_Id = 1;
    Path = "$dir";
    Pseudo = "/";
    Access_Type = RW;
    Squash = No_Root_Squash;
    SecType = sys;
    Transports = TCP;
    Protocols = $protos;
    PrivilegedPort = true;
    FSAL { Name = VFS; }
    CLIENT { Clients = 127.0.0.1; Access_Type = RW; }
}
LOG { Default_Log_Level = EVENT; }
EOF
    # VERIFY: every key above against the packaged Ganesha release.
    # A stale pid/claim from an earlier boot is never this start's.
    rm -f "$WORK/ganesha.pid" "$WORK/ganesha-owned"
    setsid ganesha.nfsd -F -f "$RUN/ganesha.conf" -L "$RES/ganesha.log" -p "$WORK/ganesha.pid" \
        -N NIV_EVENT >>"$RES/ganesha.out" 2>&1 </dev/null 9<&- &
    echo "$(cat /proc/sys/kernel/random/boot_id)" >"$WORK/ganesha-owned"
    wait_port "$PORT_GANESHA" 60 || { log "$target: Ganesha did not start"; return 1; }
    # A fresh v4 server answers while its grace period runs; wait it out before the mount.
    test "$vers" != 41 || sleep 12
}

# stop_competitor TARGET VERS: reverse of the start, nothing waits for an upload.
# kill_named PID PATTERN SIGNAL: kill only a process whose /proc command line names PATTERN,
# so a pid file that survived a reboot or a kill -9 never kills a recycled pid.
kill_named() {
    local pid=$1 pattern=$2 sig=${3:-KILL}
    test -n "$pid" || return 0
    grep -qa "$pattern" "/proc/$pid/cmdline" 2>/dev/null || return 0
    kill -"$sig" -- "-$pid" 2>/dev/null || kill -"$sig" "$pid" 2>/dev/null || true
}

stop_competitor() {
    local target=$1 base="${1%-v41}" pid wipe=yes
    case "$target" in
    ganesha*)
        timeout 60 umount -f "$MNT/$target" 2>/dev/null || umount -l "$MNT/$target" 2>/dev/null || true
        # Only this boot's Ganesha is ours to stop.
        if test "$(cat "$WORK/ganesha-owned" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
            pid="$(cat "$WORK/ganesha.pid" 2>/dev/null || true)"
            kill_named "$pid" ganesha TERM
            for _ in $(seq 20); do test -z "$pid" || test ! -e "/proc/$pid" && break; sleep 0.2; done
            kill_named "$pid" ganesha KILL
            ss -K state established '( sport = :'"$PORT_GANESHA"' )' 2>/dev/null || true
            for _ in $(seq 20); do listening "$PORT_GANESHA" || break; sleep 0.2; done
            rm -f "$WORK/ganesha.pid" "$WORK/ganesha-owned"
        fi
        dir_delegations_restore
        ;;
    juicefs* | rclone* | s3fs*)
        stop_reexport "$target"
        pid="$(cat "$WORK/fuse-$target.pid" 2>/dev/null || true)"
        fusermount3 -u "$MNT/fuse-$target" 2>/dev/null || true
        fuse_mounted "$MNT/fuse-$target" && { umount -l "$MNT/fuse-$target" 2>/dev/null || true; }
        if test "$(cat "$WORK/fuse-$target-owned" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
            kill_named "$pid" "$base" KILL
            rm -f "$WORK/fuse-$target-owned" "$WORK/fuse-$target.pid"
        fi
        if fuse_mounted "$MNT/fuse-$target"; then
            log "$target: FUSE mount is still mounted; not wiping its data"
            wipe=no
        fi
        if test "$(cat "$WORK/seaweedfs-$base-owned" 2>/dev/null || true)" = "$(cat /proc/sys/kernel/random/boot_id)"; then
            pid="$(cat "$WORK/seaweedfs-$base.pid" 2>/dev/null || true)"
            kill_named "$pid" weed KILL
            for _ in $(seq 20); do listening "$PORT_S3" || break; sleep 0.2; done
            rm -f "$WORK/seaweedfs-$base.pid" "$WORK/seaweedfs-$base-owned"
        fi
        ;;
    esac
    test "$wipe" = no || rm -rf "${DATA:?}/$target" "${DATA:?}/$base" "$RUN" 2>/dev/null || true
    test "$wipe" = yes
}

# assert_competitor_loopback TARGET VERS: the ports the target's own processes listen on.
assert_competitor_loopback() {
    local target=$1
    case "$target" in
    ganesha*) loopback_only "$PORT_GANESHA" "$PORT_GANESHA_MNT" || return 1 ;;
    juicefs* | rclone* | s3fs*)
        loopback_only 2049 "$PORT_S3" "$PORT_S3_MASTER" "$PORT_S3_VOLUME" "$PORT_S3_FILER" \
            "$PORT_S3_GRPC" "$PORT_S3_MASTER_GRPC" "$PORT_S3_VOLUME_GRPC" "$PORT_S3_FILER_GRPC" || return 1
        if test "${target}" = juicefs || test "${target}" = juicefs-v41; then
            loopback_only "$PORT_JFS_METRICS" || return 1
        fi
        ;;
    *) log "assert_competitor_loopback: unknown target '$target'"; return 1 ;;
    esac
}
