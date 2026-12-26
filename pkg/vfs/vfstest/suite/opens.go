package suite

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

func opens(t *testing.T, newFile func(t *testing.T) File) {
	// An open answers the access it holds: what a narrow one asked, and a
	// maximal one's rights, never the bit that asked for them.
	t.Run("GrantedIsTheOpensAccess", func(t *testing.T) {
		f := newFile(t)
		c, id := connected(t, f, vfs.ClientInfo{
			Protocol: vfs.ProtocolNFSv4,
			Name:     []byte("granted"),
			Boot:     [8]byte{1},
			Recovery: vfs.RecoverStatus,
		})

		open := func(owner string, access vfs.Access) vfs.OpenResult {
			t.Helper()

			r, err := f.Open(t.Context(), c, vfs.OpenRequest{
				H: f.H, Disposition: vfs.OpenExisting, Access: access,
				Owner: vfs.LockOwner{Client: id, Name: []byte(owner)},
			})
			if err != nil {
				t.Fatalf("Open asking %#x: %v", access, err)
			}

			return r
		}

		if r := open("narrow", vfs.ReadData); r.Granted != vfs.ReadData {
			t.Errorf("an open asking read data was granted %#x, want %#x", r.Granted, vfs.ReadData)
		}

		if r := open("maximal", vfs.MaximumAllowed); r.Granted == 0 || r.Granted != r.MaximalAccess {
			t.Errorf("a maximal open was granted %#x, want the caller's maximal access %#x",
				r.Granted, r.MaximalAccess)
		}
	})
}
