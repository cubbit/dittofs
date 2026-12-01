package v3

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The ACCESS3 bits, written from RFC 1813 section 3.3.4.
const (
	read3    = 0x01
	lookup3  = 0x02
	modify3  = 0x04
	extend3  = 0x08
	delete3  = 0x10
	execute3 = 0x20
)

// ACCESS answers, bit by bit, what the service grants the caller on a file
// and on a directory: the owner, the share's administrator, with read and
// write on the file, and execute through its privilege since another class
// has it, and every mode bit on the directory; and another user, with read
// and execute on the file and read alone on the directory. A bit with no
// meaning for the type, LOOKUP and DELETE on a file and EXECUTE on a
// directory, is never answered; each bit asked alone comes back alone or not
// at all, and the object's attributes are absent.
func TestAccessAnswersTheGrantedBits(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	f := g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o605)})
	d := g.create(t, root, "d", vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o704)})
	other := readWriter(t, g)
	for _, c := range []struct {
		name   string
		caller vfs.Call
		h      vfs.Handle
		want   uint32
	}{
		{"the owner, privileged, on the file", g.admin, f, read3 | modify3 | extend3 | execute3},
		{"another user on the file", other, f, read3 | execute3},
		{"the owner on the directory", g.admin, d, read3 | lookup3 | modify3 | extend3 | delete3},
		{"another user on the directory", other, d, read3},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, bit := range []uint32{read3, lookup3, modify3, extend3, delete3, execute3} {
				got := g.callAs(t, c.caller, procAccess, &access3Args{Object: nfsFH3{Data: c.h}, Access: bit}, adaptertest.Expect{})
				if want := words(0, 0, c.want&bit); !bytes.Equal(got, want) {
					t.Errorf("ACCESS of %#x answered %x, want %x", bit, got, want)
				}
			}
			got := g.callAs(t, c.caller, procAccess, &access3Args{Object: nfsFH3{Data: c.h}, Access: 0x3f}, adaptertest.Expect{})
			if want := words(0, 0, c.want); !bytes.Equal(got, want) {
				t.Errorf("ACCESS of every bit answered %x, want %x", got, want)
			}
		})
	}
}

// An Access or GetAttr the service refuses is answered its status with no
// attributes.
func TestAccessFaults(t *testing.T) {
	g := newRig(t)
	f := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	args := &access3Args{Object: nfsFH3{Data: f}, Access: 0x3f}
	for _, c := range []struct {
		name string
		op   vfs.Op
		err  error
		want uint32
	}{
		{"GetAttr stale", vfs.OpGetAttr, vfs.ErrStale, 70},                          // NFS3ERR_STALE
		{"Access delayed", vfs.OpAccess, &vfs.Delay{Cause: vfs.DelayRecall}, 10008}, // NFS3ERR_JUKEBOX
	} {
		t.Run(c.name, func(t *testing.T) {
			g.rn.Faults.Fail(c.op, c.err)
			if got, want := g.call(t, procAccess, args, adaptertest.Expect{}), words(c.want, 0); !bytes.Equal(got, want) {
				t.Errorf("ACCESS answered %x, want %x", got, want)
			}
		})
	}
}

// readWriter is a call by a second user the share grants read-write, its
// grant the administrator's copied, since an adapter's test may not import
// the store's types.
func readWriter(t *testing.T, g *rig) vfs.Call {
	t.Helper()
	c := adaptertest.OtherUser(t, g.rn.Mem)
	fs := g.rn.Mem.Store
	cp := fs.Store.ControlPlane()
	gr, ok, err := cp.ShareGrant(t.Context(), fs.Share.ID, fs.Admin.Principal)
	if err != nil || !ok {
		t.Fatalf("the administrator's grant: %v, found %v", err, ok)
	}
	gr.Principal, gr.Version = c.Identity.Evidence.Principal, 0
	if err := gr.Access.UnmarshalText([]byte("read-write")); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.SetGrant(t.Context(), gr, 0); err != nil {
		t.Fatalf("SetGrant: %v", err)
	}
	return c
}
