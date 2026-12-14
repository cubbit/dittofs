#!/usr/bin/env bash
# The control plane's checks on stores and namespaces, with NFS as the one client: at create, a
# transform no chain has, a transforms value that is no list and a misspelt key are refused, and
# so is a namespace that encrypts on a store whose chain does not; once a namespace holds data,
# its store's bucket and its prefix stay; a second namespace on the same bucket and prefix is
# refused. The checks of 10 and 11 that develop's settings table serves, which this runs until
# RFC 22 serves SMB. A refusal is read from the command's exit status and output, and a kept
# value from a read back.

rclone mkdir s3:opts
rclone mkdir s3:other
rclone mkdir s3:dittofs/shared
S="$(dfs-store opts)"
N="$(dfsctl namespace create --store "$S" --setting remote.prefix=used/ --encrypts=false -o json | jq -r .id)"
dfsctl share create used --path /used --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set used --user tester --access read-write
timeout 30 bash -c "until dfsctl share get used -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
head -c 8M /dev/urandom >/tmp/u.bin

# Each refused at create
dfs-store opts --setting 'remote.transforms=[{"name":"bogus"}]' >/tmp/b1.out 2>&1 || echo "exit $?" >/tmp/b1.rc
dfs-store opts --setting remote.transforms=zstd >/tmp/b2.out 2>&1 || echo "exit $?" >/tmp/b2.rc
dfs-store opts --setting remote.compresion=zstd >/tmp/b3.out 2>&1 || echo "exit $?" >/tmp/b3.rc
dfsctl namespace create --store "$S" --setting remote.prefix=o3/ --encrypts >/tmp/o3.out 2>&1 || echo "exit $?" >/tmp/o3.rc

# The used namespace: a file written, then an edit of its store's bucket and of its prefix
nfs-cp /tmp/u.bin "nfs://127.0.0.1/used/u.bin$O3"
dfsctl store update "$S" --setting remote.bucket=other >/tmp/e1.out 2>&1 || echo "exit $?" >/tmp/e1.rc
dfsctl setting set "namespace:$N" remote.prefix moved/ >/tmp/e2.out 2>&1 || echo "exit $?" >/tmp/e2.rc
dfsctl store get "$S" -o json | jq -c '.spec.settings["remote.bucket"]' | tee /tmp/bucket.json
dfsctl namespace get "$N" -o json | jq -c '.spec.settings["remote.prefix"]' | tee /tmp/prefix.json

# A second namespace on the bucket and prefix of another, through a store of its own
SX="$(dfs-store dittofs)"
dfsctl namespace create --store "$SX" --setting remote.prefix=shared/ --encrypts=false -o json
SY="$(dfs-store dittofs)"
dfsctl namespace create --store "$SY" --setting remote.prefix=shared/ --encrypts=false -o json >/tmp/ny.out 2>&1 || echo "exit $?" >/tmp/ny.rc
dfsctl namespace list -o json | tee /tmp/namespaces.json

# Outcomes first, then the checks: every create and edit above was refused; only the misspelt key
# as an unknown one, and the encrypts and prefix refusals name their field; no namespace
# encrypts; the bucket and the prefix kept their values
for f in /tmp/b1 /tmp/b2 /tmp/b3 /tmp/o3 /tmp/e1 /tmp/e2 /tmp/ny; do echo "== $f: $(cat $f.rc 2>/dev/null || echo accepted): $(tr '\n' ' ' <$f.out)"; done
test -e /tmp/b1.rc
test -e /tmp/b2.rc
test -e /tmp/b3.rc
test -e /tmp/o3.rc
test -e /tmp/e1.rc
test -e /tmp/e2.rc
test -e /tmp/ny.rc
test -z "$(grep unknown_key /tmp/b1.out /tmp/b2.out /tmp/o3.out /tmp/ny.out)"
grep -q unknown_key /tmp/b3.out
grep -q '(field remote\.compresion)' /tmp/b3.out
grep -q spec.settings.encrypts /tmp/o3.out
grep -q '(field spec\.settings\.remote\.prefix)' /tmp/ny.out
jq -e 'all(.[]; .spec.settings.encrypts != true)' /tmp/namespaces.json
test "$(cat /tmp/bucket.json)" = '"opts"'
test "$(cat /tmp/prefix.json)" = '"used/"'
