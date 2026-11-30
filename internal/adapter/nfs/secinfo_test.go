package nfs

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// Over loopback, through core's own check of each member's needs, a GETFH
// after a successful SECINFO answers the current filehandle over NFSv4.0,
// which SECINFO keeps, and NFS4ERR_NOFILEHANDLE over NFSv4.1, where SECINFO
// consumed it, the COMPOUND's status with it, as the hand-written vectors
// lay the replies out (RFC 7530 section 16.31.4, RFC 8881 section
// 2.6.3.1.1.8, RFC 21 section 11.5).
func TestSecInfoConsumesTheFilehandleFromNFSv41(t *testing.T) {
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	mem.AddShare(t, "q", "/p/q")
	root, _, err := mem.Root(t.Context(), mem.Admin(), vfs.ShareRef{})
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	c := dial(t, serve(t, d, nfsSettings(only4)))

	want := append(golden(t, "rfc-nfs4-secinfo-v0-reply"), opaque(root)...)
	if got := ask(t, c, golden(t, "rfc-nfs4-secinfo-v0-call")); !bytes.Equal(got, want) {
		t.Errorf("NFSv4.0: answered %x, want %x", got, want)
	}
	want = golden(t, "rfc-nfs4-secinfo-v1-reply")
	if got := ask(t, c, golden(t, "rfc-nfs4-secinfo-v1-call")); !bytes.Equal(got, want) {
		t.Errorf("NFSv4.1: answered %x, want %x", got, want)
	}
}
