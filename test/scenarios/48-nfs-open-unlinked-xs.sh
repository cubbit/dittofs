#!/usr/bin/env bash
# A file held open over NFSv4 and deleted by another client over NFSv3 still reads in full
# through the open. The NFS half of 43, which this runs until RFC 22 serves SMB. The default
# build has no offload, so the bucket is not read: whether a GC spares the open file's blocks
# there waits for a build with offload. setup's /test is owned by nobody, so no AUTH_SYS client
# may create a file in it (33): the file goes in a share of the scenario's own, w, on /test's
# namespace and owned by tester, once the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
O4='?version=4&uid=1000&gid=1000'
head -c 32M /dev/urandom >/tmp/f
nfs-cp /tmp/f "$W/f$O3"

# f held open and read through the open, then deleted, then read through the open again
mkfifo /tmp/hold
nfs-hold "$W/f$O4" </tmp/hold >>/tmp/held &
H=$!
exec 3>/tmp/hold
echo >&3
for _ in $(seq 1 300); do test "$(stat -c %s /tmp/held)" -ge 33554432 && break; sleep 0.1; done
cp /tmp/held /tmp/before
nfs-io unlink "$W/f$O3"
nfs-ls "$W$O3" | tee /tmp/after.ls
: >/tmp/held
echo >&3
exec 3>&-
wait "$H" && R='read' || R='refused'

# Outcomes first, then the checks: both reads through the open returned f, and f is no longer
# listed
echo "read through the open after the delete: $R, $(stat -c %s /tmp/held) bytes"
cmp /tmp/before /tmp/f
test "$R" = read
cmp /tmp/held /tmp/f
test "$(grep -cw f /tmp/after.ls)" -eq 0
