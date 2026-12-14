#!/usr/bin/env bash
# NFS keeps working while S3 hangs or is down, over NFSv3. With S3 paused, a 1 MiB write ends
# within 45 s, a listing and dfsctl status answer within 10 s, and a 10 MiB write and its cut to
# 5 MiB complete. With S3 stopped, a new file is accepted and reads back, and a file deleted and
# written again reads as its new version. The NFS steps of 24, 70, 71 and 72 that develop serves,
# which this runs until RFC 22 serves SMB. The default build has no offload, so no read here
# needs S3: reads that fail while S3 is down, and the status reporting it, wait for a build with
# offload. libnfs's nfs-cp will not write over a file, so the new version follows a delete.
# setup's /test is owned by nobody, so no AUTH_SYS client may create a file in it (33): the files
# go in a share of the scenario's own, w, on /test's namespace and owned by tester, once the node
# serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
head -c 1M /dev/urandom >/tmp/b.bin
head -c 10M /dev/urandom >/tmp/f
mkdir /tmp/v
head -c 8M /dev/urandom >/tmp/v/v1
head -c 8M /dev/urandom >/tmp/v/v2
nfs-cp /etc/hostname "$W/h.txt$O3"
nfs-cp /tmp/v/v1 "$W/v$O3"

# S3 paused
s3 pause
date +%s >/tmp/t0
timeout 300 nfs-cp /tmp/b.bin "$W/b.bin$O3" >/tmp/put.out 2>&1 || echo "exit $?" >/tmp/put.rc
date +%s >/tmp/t1
timeout 300 nfs-ls "$W$O3" >/tmp/ls.out 2>&1 || echo "exit $?" >/tmp/ls.rc
timeout 300 dfsctl status -o json >>/tmp/ls.out 2>&1 || echo "exit $?" >>/tmp/ls.rc
date +%s >/tmp/t2
timeout 120 nfs-cp /tmp/f "$W/f$O3"
timeout 120 nfs-truncate "$W/f$O3" 5242880
nfs-ls "$W$O3" | tee /tmp/paused.ls
s3 resume

# S3 stopped
s3 stop
timeout 120 nfs-cp /tmp/b.bin "$W/b2.bin$O3"
nfs-cp "$W/b2.bin$O3" /tmp/b2.back
nfs-io unlink "$W/v$O3"
timeout 120 nfs-cp /tmp/v/v2 "$W/v$O3"
nfs-cp "$W/v$O3" /tmp/v.back

# Outcomes first, then the checks
cat /tmp/put.out /tmp/put.rc /tmp/ls.out /tmp/ls.rc 2>/dev/null || true
echo "write took $(($(cat /tmp/t1) - $(cat /tmp/t0))) s, listing and status $(($(cat /tmp/t2) - $(cat /tmp/t1))) s"
test $(($(cat /tmp/t1) - $(cat /tmp/t0))) -le 45
test $(($(cat /tmp/t2) - $(cat /tmp/t1))) -le 10
test ! -e /tmp/ls.rc
test "$(awk '$NF == "f" {print $5}' /tmp/paused.ls)" -eq 5242880
cmp /tmp/b2.back /tmp/b.bin
cmp /tmp/v.back /tmp/v/v2
