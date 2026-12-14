#!/usr/bin/env bash
# A share's life through dfsctl, with NFS as the client: a share quiesced and resumed still
# serves its file over NFSv3, and a share is deleted, an empty one and one holding a file, with
# --force --wait, after which it is gone. The dfsctl steps of 45 and 72 that develop serves,
# which this runs until RFC 22 serves SMB. setup's /test is owned by nobody, so no AUTH_SYS
# client may create a file in it (33): the files go in a share of the scenario's own, w, on
# /test's namespace and owned by tester, once the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
head -c 8M /dev/urandom >/tmp/a.bin
nfs-cp /tmp/a.bin "$W/a.bin$O3"

# Quiesced and resumed: the file still lists and reads back
dfsctl share quiesce w
dfsctl share resume w
nfs-ls "$W$O3" | tee /tmp/resumed.ls
nfs-cp "$W/a.bin$O3" /tmp/a.back

# Deleted: an empty share, then w with its file
dfsctl share create x --path /x --namespace "$N" --flavor sys --client 0.0.0.0/0=read-write
timeout 30 bash -c "until dfsctl share get x -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
dfsctl share delete x --force --wait
dfsctl share delete w --force --wait
dfsctl share get x >/tmp/x.out 2>&1 || echo "exit $?" >/tmp/x.rc
dfsctl share get w >/tmp/w.out 2>&1 || echo "exit $?" >/tmp/w.rc

# Outcomes first, then the checks
cat /tmp/x.out /tmp/w.out
grep -qw a.bin /tmp/resumed.ls
cmp /tmp/a.back /tmp/a.bin
test -e /tmp/x.rc
test -e /tmp/w.rc
grep -q 'no share named "x"' /tmp/x.out
grep -q 'no share named "w"' /tmp/w.out
