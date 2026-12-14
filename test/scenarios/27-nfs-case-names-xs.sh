#!/usr/bin/env bash
# NFS is case-sensitive: over NFSv3 and NFSv4, a name and the same name in another case are two
# files, each listed and each with its own content. The NFS half of 20, which this runs until
# RFC 22 serves SMB. setup's /test is owned by nobody, so no AUTH_SYS client may create a file in
# it (33): the files go in a share of the scenario's own, w, on /test's namespace and owned by
# tester, once the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
O4='?version=4&uid=1000&gid=1000'
echo upper >/tmp/upper.txt
echo lower >/tmp/lower.txt

nfs-cp /tmp/upper.txt "$W/README$O3"
nfs-cp /tmp/lower.txt "$W/readme$O3"
nfs-cp /tmp/upper.txt "$W/NOTES$O4"
nfs-cp /tmp/lower.txt "$W/notes$O4"
nfs-ls "$W$O3" | awk '{print $NF}' | sort | tee /tmp/v3.names
nfs-ls "$W$O4" | awk '{print $NF}' | sort | tee /tmp/v4.names
nfs-cat "$W/README$O3" >/tmp/README.back
nfs-cat "$W/readme$O3" >/tmp/readme.back
nfs-cat "$W/NOTES$O4" >/tmp/NOTES.back
nfs-cat "$W/notes$O4" >/tmp/notes.back

# The checks: both versions list all four names, and each file holds what was written to it
for F in README readme NOTES notes; do grep -qx "$F" /tmp/v3.names; done
for F in README readme NOTES notes; do grep -qx "$F" /tmp/v4.names; done
test "$(cat /tmp/README.back)" = upper
test "$(cat /tmp/readme.back)" = lower
test "$(cat /tmp/NOTES.back)" = upper
test "$(cat /tmp/notes.back)" = lower
