#!/usr/bin/env bash
# Deleting a file leaves the files that share its content whole, over NFSv3: a is deleted while
# b holds a's content and c its first half, and a small file is deleted beside a large one; b, c
# and the large file read back intact, again after a clean restart and after a crash. Three
# deleted files stay deleted across the crash, and the node takes a new write after it. The NFS
# half of 41, 42 and 44, which this runs until RFC 22 serves SMB. The default build has no
# offload, so the bucket is not read: whether a GC frees the deleted blocks there waits for a
# build with offload. setup's /test is owned by nobody, so no AUTH_SYS client may create a file
# in it (33): the files go in a share of the scenario's own, w, on /test's namespace and owned
# by tester, once the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
head -c 32M /dev/urandom >/tmp/a.bin
cp /tmp/a.bin /tmp/b.bin
(head -c 16M /tmp/a.bin && head -c 16M /dev/urandom) >/tmp/c.bin
printf 'Hello world\n' >/tmp/test.txt
cp /usr/local/bin/dfsctl /tmp/large.bin
(cd /tmp && sha256sum b.bin c.bin large.bin >/tmp/kept.sha256)
mkdir /tmp/x /tmp/back1 /tmp/back2 /tmp/back3
for F in 1 2 3; do head -c 8M /dev/urandom >/tmp/x/$F.bin; done

# a and the small file deleted; the others read back
for F in a.bin b.bin c.bin test.txt large.bin; do nfs-cp "/tmp/$F" "$W/$F$O3"; done
nfs-io unlink "$W/a.bin$O3"
nfs-io unlink "$W/test.txt$O3"
for F in b.bin c.bin large.bin; do nfs-cp "$W/$F$O3" "/tmp/back1/$F"; done

# After a clean restart
dfs-server stop
dfs-server start
for F in b.bin c.bin large.bin; do nfs-cp "$W/$F$O3" "/tmp/back2/$F"; done

# Three files written and deleted, then a crash and a start
for F in 1 2 3; do nfs-cp /tmp/x/$F.bin "$W/x$F.bin$O3"; done
for F in 1 2 3; do nfs-io unlink "$W/x$F.bin$O3"; done
dfs-server kill
dfs-server start
nfs-ls "$W$O3" | tee /tmp/after-crash.ls
nfs-cp /tmp/x/1.bin "$W/after.bin$O3"
for F in b.bin c.bin large.bin; do nfs-cp "$W/$F$O3" "/tmp/back3/$F"; done

# The checks: the kept files read back whole each time, the deleted ones stay gone, and the new
# write landed
(cd /tmp/back1 && sha256sum -c /tmp/kept.sha256)
(cd /tmp/back2 && sha256sum -c /tmp/kept.sha256)
(cd /tmp/back3 && sha256sum -c /tmp/kept.sha256)
test "$(grep -cE 'a\.bin|test\.txt|x[0-9]\.bin' /tmp/after-crash.ls)" -eq 0
nfs-ls "$W$O3" | grep -w after.bin
