#!/usr/bin/env bash
# A grant's change reaches NFS at once, on new calls and on opens already held. On w, tester's
# read-write grant is removed while f is held open over NFSv3 and over NFSv4: a new read, a new
# write and a read through either open are refused. On r, the grant drops to read: a new read
# succeeds and a new write is refused. The NFS half of 30, which this runs until RFC 22 serves
# SMB. setup's /test is owned by nobody, so no AUTH_SYS client may create a file in it (33): the
# files go in shares of the scenario's own, on /test's namespace and owned by tester, once the
# node serves them.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
dfsctl share create r --path /r --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set r --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
timeout 30 bash -c "until dfsctl share get r -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
R='nfs://127.0.0.1/r'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
O4='?version=4&uid=1000&gid=1000'
head -c 1M /dev/urandom >/tmp/f
head -c 1M /dev/urandom >/tmp/w
nfs-cp /tmp/f "$W/f$O3"
nfs-cp /tmp/f "$R/f$O3"

# f held open over both versions, and read through each open
mkfifo /tmp/hold3 /tmp/hold4
nfs-hold "$W/f$O3" </tmp/hold3 >>/tmp/held3 &
H3=$!
nfs-hold "$W/f$O4" </tmp/hold4 >>/tmp/held4 &
H4=$!
exec 3>/tmp/hold3
exec 4>/tmp/hold4
echo >&3
echo >&4
for _ in $(seq 1 100); do test "$(stat -c %s /tmp/held3)" -ge 1048576 && test "$(stat -c %s /tmp/held4)" -ge 1048576 && break; sleep 0.1; done
cp /tmp/held3 /tmp/before3
cp /tmp/held4 /tmp/before4

# The grant on w removed: a new read, a new write, then a read through each open
dfsctl grant remove w --user tester
nfs-cp "$W/f$O3" /tmp/r1 && R1='read' || R1='refused'
nfs-cp /tmp/w "$W/n-revoked$O3" && R2='written' || R2='refused'
: >/tmp/held3
: >/tmp/held4
echo >&3
echo >&4
exec 3>&-
exec 4>&-
wait "$H3" && R3='read' || R3='refused'
wait "$H4" && R4='read' || R4='refused'

# The grant on r dropped to read: a new read, then a new write
dfsctl grant set r --user tester --access read
nfs-cp "$R/f$O3" /tmp/r5 && R5='read' || R5='refused'
nfs-cp /tmp/w "$R/n-granted$O3" && R6='written' || R6='refused'

# Outcomes first, then the checks
echo "removed: new read $R1, new write $R2, through the NFSv3 open $R3 ($(stat -c %s /tmp/held3) bytes), through the NFSv4 open $R4 ($(stat -c %s /tmp/held4) bytes); read only: new read $R5, new write $R6"
cmp /tmp/before3 /tmp/f
cmp /tmp/before4 /tmp/f
test "$R1" = refused
test "$R2" = refused
test "$R3" = refused
test "$R4" = refused
test "$R5" = read
cmp /tmp/r5 /tmp/f
test "$R6" = refused
