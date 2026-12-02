package nfs

import (
	"bytes"
	"net"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// pseudoTree serves the NFS adapter over the filesystem over memory with a
// share at /p/q, so "p" is a pseudo directory an AUTH_NONE caller walks into
// with no share's admission, and answers a connection to it and the
// pseudo-root's handle, which a GETFH reply carries.
func pseudoTree(t *testing.T) (net.Conn, vfs.Handle) {
	t.Helper()
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	mem.AddShare(t, "q", "/p/q")
	root, _, err := mem.Root(t.Context(), mem.Admin(), vfs.ShareRef{})
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	return dial(t, serve(t, d, nfsSettings(only4))), root
}

// Over loopback, through core, PUTPUBFH, SAVEFH, LOOKUP, RESTOREFH and GETFH
// answer the public filehandle saved before the LOOKUP, and PUTROOTFH,
// LOOKUP, LOOKUPP and GETFH the pseudo-root LOOKUPP went up to, each as the
// hand-written vector lays the reply out with the pseudo-root's handle last
// (RFC 7530 section 16, RFC 8881 section 18).
func TestTheFilehandleVectorsOverLoopback(t *testing.T) {
	c, root := pseudoTree(t)
	for _, v := range []string{"rfc-nfs4-putpubfh", "rfc-nfs4-lookupp"} {
		want := append(golden(t, v+"-reply"), opaque(root)...)
		if got := ask(t, c, golden(t, v+"-call")); !bytes.Equal(got, want) {
			t.Errorf("%s: answered %x, want %x", v, got, want)
		}
	}
}

// Over loopback, through core's own check of each member's needs, a GETFH
// after a successful SECINFO answers the current filehandle over NFSv4.0,
// which SECINFO keeps, and NFS4ERR_NOFILEHANDLE over NFSv4.1, where SECINFO
// consumed it, the COMPOUND's status with it, as the hand-written vectors
// lay the replies out (RFC 7530 section 16.31.4, RFC 8881 section
// 2.6.3.1.1.8, RFC 21 section 11.5).
func TestSecInfoConsumesTheFilehandleFromNFSv41(t *testing.T) {
	c, root := pseudoTree(t)
	want := append(golden(t, "rfc-nfs4-secinfo-v0-reply"), opaque(root)...)
	if got := ask(t, c, golden(t, "rfc-nfs4-secinfo-v0-call")); !bytes.Equal(got, want) {
		t.Errorf("NFSv4.0: answered %x, want %x", got, want)
	}
	want = golden(t, "rfc-nfs4-secinfo-v1-reply")
	if got := ask(t, c, golden(t, "rfc-nfs4-secinfo-v1-call")); !bytes.Equal(got, want) {
		t.Errorf("NFSv4.1: answered %x, want %x", got, want)
	}
}

// Over loopback, through core's own check of each member's needs, a GETFH
// after SECINFO_NO_NAME of either style, of the pseudo-root and of the parent
// of "p", answers NFS4ERR_NOFILEHANDLE, the COMPOUND's status with it, as the
// hand-written vectors lay the replies out: each style consumed the current
// filehandle (RFC 8881 sections 18.45.3 and 2.6.3.1.1.8).
func TestSecInfoNoNameConsumesTheFilehandle(t *testing.T) {
	c, _ := pseudoTree(t)
	for _, v := range []string{"rfc-nfs4-secinfo-no-name", "rfc-nfs4-secinfo-no-name-parent"} {
		if got, want := ask(t, c, golden(t, v+"-call")), golden(t, v+"-reply"); !bytes.Equal(got, want) {
			t.Errorf("%s: answered %x, want %x", v, got, want)
		}
	}
}
