#!/usr/bin/env bash
# Identity through NFS and dfsctl: bob (uid 2002, alone in group bob, gid 2002) creates a file
# over NFSv3 and one over NFSv4 in a share he owns, and each belongs to 2002:2002; carol, a
# viewer, signs dfsctl in, reads the share list, and is refused a share create. The NFS half of
# 31 and the sign-in of 32, which this runs until RFC 22 serves SMB.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl user create bob --uid 2002
dfsctl group create bob --gid 2002
dfsctl group add-member bob bob
echo bob-secret >/tmp/bob.password
dfsctl user set-password bob --password-file /tmp/bob.password
dfsctl share create own --path /own --namespace "$N" --owner bob --group bob --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set own --user bob --access read-write
timeout 30 bash -c "until dfsctl share get own -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
B3='?version=3&uid=2002&gid=2002&nfsport=2049&mountport=2049'
B4='?version=4&uid=2002&gid=2002'

nfs-cp /etc/hostname "nfs://127.0.0.1/own/v3.txt$B3"
nfs-cp /etc/hostname "nfs://127.0.0.1/own/v4.txt$B4"
nfs-ls "nfs://127.0.0.1/own$B3" | tee /tmp/own.ls

dfsctl user create carol --uid 2003 --role viewer
echo carol-secret >/tmp/carol.password
dfsctl user set-password carol --password-file /tmp/carol.password
XDG_CONFIG_HOME=/tmp/carol dfsctl login --server "$(dfsctl context current -o json | jq -r .server_url)" --username carol --password-file /tmp/carol.password
XDG_CONFIG_HOME=/tmp/carol dfsctl share list -o json >/tmp/carol-list.out 2>&1 || echo "exit $?" >/tmp/carol-list.rc
XDG_CONFIG_HOME=/tmp/carol dfsctl share create c --path /c --namespace "$N" --flavor sys --client 0.0.0.0/0=read-write >/tmp/carol-create.out 2>&1 || echo "exit $?" >/tmp/carol-create.rc

# Outcomes first, then the checks: both files are bob's, and carol reads but does not create
cat /tmp/carol-list.out /tmp/carol-create.out
test "$(awk '$6 == "v3.txt" {print $3 ":" $4}' /tmp/own.ls)" = 2002:2002
test "$(awk '$6 == "v4.txt" {print $3 ":" $4}' /tmp/own.ls)" = 2002:2002
test ! -e /tmp/carol-list.rc
grep -q '"own"' /tmp/carol-list.out
test -e /tmp/carol-create.rc
grep -q "role does not permit" /tmp/carol-create.out
