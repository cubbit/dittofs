#!/bin/bash
# The Samba reference of DESIGN.md §3.2: a member server of the AD-DC fixture's
# domain, serving [profiles] from a loop-mounted ext4 with Windows ACLs only.
# It runs in a container of the AD-DC image, which already carries samba,
# winbind and krb5-user, started with this script as its entrypoint.
set -euo pipefail

REALM="${AD_REALM:-DITTOFS.AD}"
DOMAIN="${AD_DOMAIN:-DITTOFS}"
DC_IP="${DC_IP:?}"
ADMIN_PASSWORD="${AD_ADMIN_PASSWORD:-Passw0rd!2024}"
NETBIOS_NAME="${NETBIOS_NAME:-REF}"
realm_lc="${REALM,,}"

log() { echo "[ref] $*"; }

echo "$DC_IP dc.$realm_lc dc" >> /etc/hosts
printf 'search %s\nnameserver %s\n' "$realm_lc" "$DC_IP" > /etc/resolv.conf

cat > /etc/krb5.conf <<EOF
[libdefaults]
    default_realm = $REALM
    dns_lookup_realm = false
    dns_lookup_kdc = false
[realms]
    $REALM = {
        kdc = $DC_IP
        admin_server = $DC_IP
    }
[domain_realm]
    .$realm_lc = $REALM
    $realm_lc = $REALM
EOF

mkdir -p /srv/fuzz
if ! mountpoint -q /srv/fuzz; then
    truncate -s 8G /var/lib/fuzz.img
    mkfs.ext4 -q -F /var/lib/fuzz.img
    mount -o loop,user_xattr /var/lib/fuzz.img /srv/fuzz
fi
chmod 0777 /srv/fuzz

# The wire tests compare this server with DittoFS byte by byte, so what is a
# setting of the whole server is set as RFC 22 has it: signing required (§4.1)
# and no DFS (§3.1). Without the last two Samba grants no durable handle beside
# `kernel oplocks = no` (smb.conf(5), "durable handles").
# Their shares are one to write to, one to read, and one only alice enters.
wire="" shares=""
if [ "${WIRE:-}" = 1 ]; then
    wire="server signing = mandatory
    host msdfs = no
    kernel share modes = no
    posix locking = no"
    shares="wire wire-read wire-alice"
fi

# Every setting below is the documented Windows-ACL-only share. A setting
# added for a divergence says which one beside it (DESIGN.md §3.2).
rm -f /etc/samba/smb.conf
cat > /etc/samba/smb.conf <<EOF
[global]
    security = ads
    realm = $REALM
    workgroup = $DOMAIN
    netbios name = $NETBIOS_NAME
    idmap config * : backend = tdb
    idmap config * : range = 3000-7999
    idmap config $DOMAIN : backend = rid
    idmap config $DOMAIN : range = 10000-999999
    winbind use default domain = no
    # The lowest dialect RFC 22 has the node serve, so a round can draw vers=2.1, 3.0
    # or 3.02; 2.0.2 and SMB1 are refused, as RFC 22 §3.1 has the node do
    # (DESIGN.md §3.2).
    server min protocol = SMB2_10
    kernel oplocks = no
    ea support = yes
    store dos attributes = yes
    map acl inherit = yes
    # Samba's case-insensitive real-name cache is keyed by the parent
    # directory's file id and the upper-cased name, so an entry a round leaves
    # behind survives the round directory's removal: when a later round's
    # directory reuses the inode, a create of f0 answers F0, the old case. Off,
    # Samba still resolves a name case-insensitively by scanning the directory.
    stat cache = no
    log level = 1
    dedicated keytab file = /etc/krb5.keytab
    kerberos method = secrets and keytab
    $wire

[profiles]
    path = /srv/fuzz
    read only = no
    vfs objects = acl_xattr
    acl_xattr:ignore system acls = yes
    acl_xattr:default acl style = windows
EOF
for share in $shares; do
    read_only=no valid_users=""
    case $share in
        wire-read) read_only=yes ;;
        wire-alice) valid_users="$DOMAIN\\alice" ;;
    esac
    mkdir -p "/srv/fuzz/$share"
    chmod 0777 "/srv/fuzz/$share"
    cat >> /etc/samba/smb.conf <<EOF

[$share]
    path = /srv/fuzz/$share
    read only = $read_only
    valid users = $valid_users
    vfs objects = acl_xattr
    acl_xattr:ignore system acls = yes
    acl_xattr:default acl style = windows
EOF
done

log "joining $REALM"
for _ in 1 2 3 4 5; do
    if net ads join -U "Administrator%$ADMIN_PASSWORD" -S "dc.$realm_lc" --no-dns-updates; then
        break
    fi
    sleep 3
done
net ads testjoin

winbindd -D
smbd -D
for _ in $(seq 1 30); do
    wbinfo -p >/dev/null 2>&1 && wbinfo -u >/dev/null 2>&1 && break
    sleep 1
done
# The security privilege for the SACL (DESIGN.md §7.6).
net sam rights grant "$DOMAIN\\Domain Admins" SeSecurityPrivilege
net sam rights grant "$DOMAIN\\Administrator" SeSecurityPrivilege
# The share root's descriptor: Everyone full control, inherited by every round
# directory the admin creates. Without a stored one Samba synthesizes one from
# the Unix mode, which grants the domain admin nothing.
samba-tool ntacl set "O:BAG:DUD:PAI(A;OICI;0x1f01ff;;;WD)" /srv/fuzz --service=profiles
for share in $shares; do
    samba-tool ntacl set "O:BAG:DUD:PAI(A;OICI;0x1f01ff;;;WD)" "/srv/fuzz/$share" --service="$share"
done
touch /srv/.ready
log "ready"
exec tail -f /var/log/samba/log.smbd
