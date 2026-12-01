package v3

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// READLINK answers a symlink's stored target, its bytes as stored, with the
// symlink's fattr3; an object other than a symlink is NFS3ERR_INVAL with no
// attributes, and a GetAttr the service refuses its status.
func TestReadlink(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	target := []byte{'t', 0xff, '/', 'x'} // not UTF-8, three bytes past a word
	link := g.create(t, root, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: target})
	f := g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})

	got := g.call(t, procReadlink, &readlink3Args{Symlink: nfsFH3{Data: link}}, adaptertest.Expect{})
	want := append(append(words(0, 1), fattrOf(g.file(t, link), 1, 100, 65534)...), opaque(target)...)
	if !bytes.Equal(got, want) {
		t.Errorf("READLINK answered\n%x\nwant\n%x", got, want)
	}

	if got, want := g.call(t, procReadlink, &readlink3Args{Symlink: nfsFH3{Data: f}}, adaptertest.Expect{}), words(22, 0); !bytes.Equal(got, want) { // NFS3ERR_INVAL
		t.Errorf("READLINK of a regular file answered %x, want %x", got, want)
	}

	g.rn.Faults.Fail(vfs.OpGetAttr, vfs.ErrStale)
	if got, want := g.call(t, procReadlink, &readlink3Args{Symlink: nfsFH3{Data: link}}, adaptertest.Expect{}), words(70, 0); !bytes.Equal(got, want) { // NFS3ERR_STALE
		t.Errorf("READLINK of a stale handle answered %x, want %x", got, want)
	}
}
