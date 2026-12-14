#!/usr/bin/env bash
# A 2 GiB file written over NFSv3 in one sequential pass and read back byte for byte: 91's large
# file, small enough for the schedule, which this runs until RFC 22 serves SMB. setup's /test is
# owned by nobody, so no AUTH_SYS client may create a file in it (33): the file goes in a share of
# the scenario's own, w, on /test's namespace and owned by tester, once the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
head -c 2G /dev/urandom >/tmp/big

nfs-cp /tmp/big "$W/big$O3"
nfs-cp "$W/big$O3" /tmp/big.back
cmp /tmp/big.back /tmp/big
