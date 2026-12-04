package fixture

import (
	"fmt"
	"os"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// Unsupported says what of fixture f dt doesn't set up yet on platform goos,
// as runtime.GOOS names it, or returns "": what dt itself doesn't do
// (NotSetUp), then what the DittoFS server it starts doesn't serve yet
// (Unserved). A field that holds a matrix placeholder is checked once a cell
// fills it.
func Unsupported(f *registry.Fixture, goos string) string {
	if why := NotSetUp(f, goos); why != "" {
		return why
	}
	return Unserved(f)
}

// Unserved says what of fixture f the DittoFS server dt starts can't serve
// yet, or returns "".
//
// decision: a DittoFS fixture that serves SMB is refused, since dt enables
// no SMB adapter; one that mounts the share at a version other than NFSv3,
// since the node's NFS adapter answers MOUNT and NFSv3's file operations but
// of NFSv4 only NULL and NFSv4.1's session setup, so no such mount could
// succeed; one with namespaced clients, since Start brings none up; one on
// the S3 profile, since dt seeds no remote store a share's blocks could
// reach; and one naming a shares file, since a share's settings are written
// only through the settings API, which refuses them while the node's settings
// table declares no section at a share's scope. Each such cell would
// otherwise run against a server answering none of its tests. A fixture that
// serves NFS, mounted over NFSv3 or not at all, starts, with its users, on
// every other profile. Withdraw each refusal once its part serves.
func Unserved(f *registry.Fixture) string {
	switch {
	case f.Server == "knfsd":
		return ""
	case f.SMB.Enabled:
		return "dt serves no SMB through the node yet: it enables no SMB adapter"
	case f.Client != "":
		return "dt sets up no namespaced client for the node yet"
	case f.NFS.Mounts() && !mountsV3(f.NFS):
		return "dt mounts only NFSv3 through the node yet: its NFS adapter serves no NFSv4 file operation"
	case f.Profile == "badger-s3":
		return "dt seeds no remote store yet, so it sets up no S3 profile"
	case f.Shares != "":
		return "dt sets no share settings yet, so it reads no shares file"
	}
	return ""
}

// mountsV3 reports whether a mount of nfs asks for NFSv3, by its version or
// by the vers= its options give. A version a matrix placeholder holds counts,
// until a cell fills it.
func mountsV3(nfs registry.NFS) bool {
	v := nfs.Version
	if nfs.FromOptions {
		v = versOf(nfs.Options)
	}
	return v == "3" || len(registry.Placeholders(v)) > 0
}

// NotSetUp says what of fixture f dt itself doesn't set up yet on platform
// goos, whatever the server it starts serves, or returns "".
//
// decision: dt sets up Kerberos on Linux only, where the KDC runs in a
// container on the server's network, and for a server that serves SMB or
// NFS: the KDC holds the server's cifs/ and nfs/ principals, the node reads
// their keytab, and {user}'s ticket is in the cache {krb5-ccache} names, for
// a cell's own client to read. It mounts no share over Kerberos, since it
// gets no ticket for the kernel's client, so a fixture that mounts the share
// over NFS with Kerberos is refused rather than mounted over AUTH_SYS.
// Withdraw that refusal once dt gets the mount's ticket too.
func NotSetUp(f *registry.Fixture, goos string) string {
	fixed := func(s string) bool { return len(registry.Placeholders(s)) == 0 }
	if f.Server == "knfsd" {
		return "" // the registry lets it set only what dt sets
	}
	switch {
	case f.Server != "" && f.Server != "dfs" && fixed(f.Server):
		return fmt.Sprintf("dt doesn't set up a %s fixture yet", f.Server)
	case f.Profile != "memory" && f.Profile != "badger" && f.Profile != "badger-s3" && fixed(f.Profile):
		return fmt.Sprintf("dt doesn't set up the %q profile yet", f.Profile)
	case f.SMB.Mount && f.NFS.Mounts():
		return "dt doesn't mount a share over both NFS and SMB yet"
	case f.NFS.Mounts() && !f.NFS.FromOptions && fixed(f.NFS.Version) && mountVers[f.NFS.Version] == "":
		return fmt.Sprintf("dt doesn't mount NFS %s yet", f.NFS.Version)
	case f.NFS.Mounts() && fixed(f.NFS.Version) && goos != "linux":
		return "dt mounts NFS only on Linux yet"
	case f.Client != "" && goos != "linux":
		return "dt sets up namespaced clients only on Linux yet"
	case f.SMB.Encryption != "" && f.SMB.Encryption != "preferred" && fixed(f.SMB.Encryption):
		return fmt.Sprintf("dt doesn't set SMB encryption %q", f.SMB.Encryption)
	case f.Kerberos && (goos != "linux" || !f.SMB.Enabled && !f.NFS.Serves()):
		return "dt sets up Kerberos only for SMB or NFS on Linux yet"
	case f.Kerberos && f.NFS.Mounts():
		return "dt mounts no share over Kerberos yet"
	case f.Reset != "" && f.Reset != "each" && fixed(f.Reset):
		return fmt.Sprintf("dt doesn't reset shares %q", f.Reset)
	}
	return ""
}

// Placeholders names what fixture f gives a cell's commands, besides {bin}:
// {server}, {share}, {user}, {user2} and {password}, their password, {nfs-port}
// when it serves NFS, {smb-port} when it serves SMB, {mount} when it mounts the
// share, {bucket} on an S3 profile, {client2} with a second client, and
// {realm}, {krb5-conf} and {krb5-ccache} with Kerberos.
func Placeholders(f registry.Fixture) []string {
	if f.Server == "knfsd" {
		return []string{"server", "nfs-port"} // the kernel's server has no users, and runs no {bin}
	}
	names := []string{"server", "share", "user", "user2", "password"}
	if f.NFS.Serves() {
		names = append(names, "nfs-port")
	}
	if f.SMB.Enabled {
		names = append(names, "smb-port")
	}
	if f.NFS.Mounts() || f.SMB.Mount {
		names = append(names, "mount")
	}
	if f.Profile == "badger-s3" {
		names = append(names, "bucket")
	}
	if f.Clients == 2 {
		names = append(names, "client2")
	}
	if f.Kerberos {
		names = append(names, "realm", "krb5-conf", "krb5-ccache")
	}
	return names
}

// Network is the network the fixture's server is on, which a container joins
// to reach it: the host's, unless dt runs in a dtc container on a bridge
// network, whose network the container then shares.
func Network() string {
	if os.Getenv("DT_IN_CONTAINER") == "1" && os.Getenv("DT_HOSTNET") != "1" {
		return "container:" + os.Getenv("DT_CONTAINER_NAME")
	}
	return "host"
}
