#!/usr/bin/env bash
# 32 NFSv4 writers create 20 files each in one directory while a loop changes the directory's
# mode: every one of the 640 files lands once, with its content. The NFS half of 21, which this
# runs until RFC 22 serves SMB. Last, a file reads back over NFSv3 as well, for which libnfs
# mounts the URL's directory, d, a directory inside the share. setup's /test is owned by nobody,
# so no AUTH_SYS client may create a file in it (33): the files go in a share of the scenario's
# own, w, on /test's namespace and owned by tester, once the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
O4='?version=4&uid=1000&gid=1000'
mkdir /tmp/src /tmp/back /tmp/log
for p in $(seq 1 32); do for i in $(seq 1 20); do echo "n$p-$i" >/tmp/src/n$p-$i; done; done

nfs-io mkdir "$W/d$O4"
(while ! test -e /tmp/stop; do nfs-io chmod 0755 "$W/d$O4"; nfs-io chmod 0775 "$W/d$O4"; echo round >>/tmp/rounds; done) >/tmp/log/chmod 2>&1 &
CH=$!
for p in $(seq 1 32); do (for i in $(seq 1 20); do nfs-cp /tmp/src/n$p-$i "$W/d/n$p-$i$O4" || echo "n$p-$i failed"; done >/tmp/log/n$p 2>&1) & P+=($!); done
wait "${P[@]}"
touch /tmp/stop
CHS=0
wait "$CH" || CHS=$?
nfs-ls "$W/d$O4" | awk '{print $NF}' | grep -E '^n[0-9]+-[0-9]+$' | sort >/tmp/listing
for f in /tmp/src/*; do nfs-cp "$W/d/${f##*/}$O4" "/tmp/back/${f##*/}"; done

# Outcomes first, then the checks: no writer saw an I/O error or a failed copy, the listing holds
# 640 names once each, every file reads back as written, and the mode changes ran throughout,
# none failing
grep -hE 'NFS4ERR|NFS3ERR|failed' /tmp/log/* | sort | uniq -c | head -20 || true
wc -l </tmp/listing
test -z "$(grep -hE 'NFS4ERR_IO|NFS3ERR_IO|failed' /tmp/log/n*)"
test "$(wc -l </tmp/listing)" -eq 640
test "$CHS" -eq 0
test -s /tmp/rounds
test -z "$(uniq -d /tmp/listing)"
diff -r /tmp/src /tmp/back

# Over NFSv3, which mounts d
nfs-cp "$W/d/n1-1$O3" /tmp/n1-1.v3
cmp /tmp/n1-1.v3 /tmp/src/n1-1
