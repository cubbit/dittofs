//go:build e2e && unix

package helpers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/e2e/framework"
)

// MountNFS mounts share from the server with the kernel's NFS client at
// version vers, 3, 4.0, 4.1 or 4.2, under the security flavour sec, as
// mount's sec= names it (sys, krb5, krb5i, krb5p), and returns the mount, or
// the client's error without failing t, since a refused mount is what an
// admission row asserts. The mount runs as root holding the mount group
// alone, which every share grants read; Reach then presents an account. The
// test's end unmounts it and removes its mount point. NFSv3
// reaches MOUNT on the same port, and nolock answers its locks in the
// client; retry=0 makes a server that does not answer fail the mount at once.
func MountNFS(t *testing.T, share Share, vers, sec string) (*framework.Mount, error) {
	t.Helper()
	port := Start(t).NFSPort
	opts := fmt.Sprintf("vers=%s,port=%d,sec=%s,actimeo=0,retry=0", vers, port, sec)
	if vers == "3" {
		opts += fmt.Sprintf(",tcp,mountport=%d,nolock", port)
	}
	return MountNFSWith(t, share, opts)
}

// MountNFSWith mounts share as MountNFS does, with the mount options opts
// whole, the server's port among them.
func MountNFSWith(t *testing.T, share Share, opts string) (*framework.Mount, error) {
	t.Helper()
	s := Start(t)
	if s.NFSPort == 0 {
		t.Fatal("the server names no NFS port to mount from")
	}
	m, err := framework.MountAt(t, "nfs", s.Addr+":/"+share.Name, opts, mounter.GID)
	if err == nil {
		t.Cleanup(func() {
			m.Unmount()
			_ = os.Remove(m.Path)
		})
	}
	return m, err
}

// Reach is what who reaches of the mounted share m over AUTH_SYS, acting as
// its uid with its gids as its supplementary groups: Refused when it cannot
// list the share's root, Read when it can but cannot create a file there,
// ReadWrite when it can do both. A file it creates is removed again. A
// listing that fails for any reason but its permission, a mount gone stale
// among them, fails t, so a share nobody reaches does not read as refused.
//
// ponytail: a create the share root's own mode refuses also reads as Read,
// since both answer EACCES, so a caller first opens the root's mode to every
// admitted caller. Tell them apart here, by the root's mode or a probe as an
// account granted admin, once a new share's root mode is settled.
func Reach(t *testing.T, m *framework.Mount, who Account) Access {
	t.Helper()
	if _, err := framework.ListDirAsUID(t, who.UID, NoGroup, m.Path, who.GIDs...); err != nil {
		if !strings.Contains(err.Error(), "Permission denied") {
			t.Errorf("listing %s as uid %d: %v, want a listing or a permission refusal", m.Path, who.UID, err)
		}
		return Refused
	}
	probe := filepath.Join(m.Path, unique("reach"))
	if err := framework.WriteFileAsUID(t, who.UID, NoGroup, probe, []byte("reach"), who.GIDs...); err != nil {
		return Read
	}
	if err := framework.RemoveAsUID(t, who.UID, NoGroup, probe, who.GIDs...); err != nil {
		t.Errorf("removing %s as uid %d: %v", probe, who.UID, err)
	}
	return ReadWrite
}

// NoGroup is the primary gid Reach presents: below the server's default
// allocation range, which starts at 2 000 200 000, and neither root's 0 nor
// anonymous's 65534, so it maps to no group and a caller's groups are its
// gids alone. A user's record holds no primary gid the API could give it.
const NoGroup = 999_999
