#!/usr/bin/env bash
# Stores whose chain compresses (zstd) or encrypts (aes-gcm), with a share on each, over NFSv3:
# a file that starts with the compression frame's magic and one that does not read back as
# written, a namespace that encrypts is created and its file reads back before and after a clean
# restart, and a start with the wrong passphrase is refused on the storage key. The checks of 12
# and 13 that develop serves, which this runs until RFC 22 serves SMB. The default build has no
# offload, so no block reaches the bucket and every read is served locally: whether a cold read
# undoes the chain, and that no plaintext reaches the bucket, waits for a build with offload.
# The wrong passphrase comes last, since the server is left stopped.

rclone mkdir s3:zstd
rclone mkdir s3:enc
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
Z='nfs://127.0.0.1/zstd'
E='nfs://127.0.0.1/enc'
mkdir /tmp/z /tmp/back /tmp/back2
head -c 64K /dev/urandom >/tmp/random.bin
printf 'DFCMP\001' | cat - /tmp/random.bin >/tmp/z/magic.bin
printf 'XFCMP\001' | cat - /tmp/random.bin >/tmp/z/plain.bin
awk 'BEGIN { for (i = 0; i < 150000; i++) print "PLAINTEXT-MARKER-0123456789" }' >/tmp/m.bin
head -c 16M /dev/urandom >>/tmp/m.bin

SZ="$(dfs-store zstd --setting 'remote.transforms=[{"name":"zstd"}]')"
NZ="$(dfsctl namespace create --store "$SZ" --setting remote.prefix=zstd/ --encrypts=false -o json | jq -r .id)"
dfsctl share create zstd --path /zstd --namespace "$NZ" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set zstd --user tester --access read-write
SE="$(dfs-store enc --setting 'remote.transforms=[{"name":"aes-gcm"}]')"
NE="$(dfsctl namespace create --store "$SE" --setting remote.prefix=enc/ --encrypts -o json | jq -r .id)"
dfsctl share create enc --path /enc --namespace "$NE" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set enc --user tester --access read-write
dfsctl store get "$SZ" -o json
dfsctl store get "$SE" -o json
dfsctl namespace get "$NE" -o json | tee /tmp/namespace.json
timeout 30 bash -c "until dfsctl share get zstd -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
timeout 30 bash -c "until dfsctl share get enc -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"

# Written and read back, then read again after a clean restart
for F in magic.bin plain.bin; do nfs-cp "/tmp/z/$F" "$Z/$F$O3"; done
nfs-cp /tmp/m.bin "$E/m.bin$O3"
for F in plain.bin magic.bin; do nfs-cp "$Z/$F$O3" "/tmp/back/$F"; done
nfs-cp "$E/m.bin$O3" /tmp/back/m.bin
dfs-server stop
dfs-server start
nfs-cp "$Z/magic.bin$O3" /tmp/back2/magic.bin
nfs-cp "$E/m.bin$O3" /tmp/back2/m.bin

# A start with the wrong passphrase
dfs-server stop
dfs-server start DITTOFS_ENCRYPTION_PASSPHRASE=wrong-passphrase >/tmp/wrong.out 2>&1 || echo "exit $?" >/tmp/wrong.rc
cat /tmp/wrong.out
grep 'the storage key' /logs/dfs.log || true

# The checks: the namespace encrypts, every read matched what was written, and the wrong
# passphrase stopped the start on the storage key
jq -e '.spec.settings.encrypts == true' /tmp/namespace.json
cmp /tmp/z/plain.bin /tmp/back/plain.bin
cmp /tmp/z/magic.bin /tmp/back/magic.bin
cmp /tmp/m.bin /tmp/back/m.bin
cmp /tmp/z/magic.bin /tmp/back2/magic.bin
cmp /tmp/m.bin /tmp/back2/m.bin
test -e /tmp/wrong.rc
grep -q 'the storage key: keyprovider: unwrap failed' /logs/dfs.log
