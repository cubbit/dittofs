package v3

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// GETATTR answers each File as fattr3, every field from its RFC 21 section
// 11.3 source: a file's nlink its Nlink, a directory's 2 plus its three
// subdirectories, the root's owner, which has no uid, and the
// administrator's group of one, which has no gid, as 65534, the root's unset
// access time clamped to 0, fileid the Number and no byte of the FileID
// anywhere; the handle reaches the service as sent, so one byte changed is
// another, stale, handle.
func TestGetattrAnswersFattr3(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	f := g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o640)})
	d := g.create(t, root, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	for _, n := range []string{"a", "b", "c"} {
		g.create(t, d, n, vfs.CreateArgs{Kind: vfs.CreateDir})
	}
	for _, c := range []struct {
		name  string
		h     vfs.Handle
		nlink uint32
		uid   uint32
	}{
		{"a file", f, 1, 100},
		{"a directory with three subdirectories", d, 5, 100},
		{"the root, holding one", root, 3, 65534},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := g.file(t, c.h)
			got := g.call(t, procGetattr, &getattr3Args{Object: nfsFH3{Data: c.h}}, adaptertest.Expect{})
			want := append(words(0), fattrOf(file, c.nlink, c.uid, 65534)...)
			if !bytes.Equal(got, want) {
				t.Errorf("GETATTR answered\n%x\nwant\n%x", got, want)
			}
			if bytes.Contains(got, file.ID[:]) {
				t.Errorf("GETATTR's reply %x carries the FileID %x", got, file.ID[:])
			}
		})
	}
	t.Run("a handle with one byte changed", func(t *testing.T) {
		other := bytes.Clone(f)
		other[len(other)-1] ^= 1
		got := g.call(t, procGetattr, &getattr3Args{Object: nfsFH3{Data: other}}, adaptertest.Expect{})
		if want := words(70); !bytes.Equal(got, want) { // NFS3ERR_STALE
			t.Errorf("GETATTR of another handle answered %x, want %x", got, want)
		}
	})
}

// A GetAttr the service refuses is answered its status with no attributes,
// and a Spell refused other than "no principal holds it" fails the call,
// NFS3ERR_SERVERFAULT, rather than showing 65534 (RFC 18 section 4.1).
func TestGetattrRefusals(t *testing.T) {
	g := newRig(t)
	f := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	args := &getattr3Args{Object: nfsFH3{Data: f}}
	for _, c := range []struct {
		name string
		op   vfs.Op
		err  error
		want uint32
	}{
		{"GetAttr refused access", vfs.OpGetAttr, vfs.ErrAccess, 13},                  // NFS3ERR_ACCES
		{"GetAttr delayed", vfs.OpGetAttr, &vfs.Delay{Cause: vfs.DelayRecall}, 10008}, // NFS3ERR_JUKEBOX
		{"Spell unavailable", vfs.OpSpell, vfs.ErrUnavailable, 10006},                 // NFS3ERR_SERVERFAULT
	} {
		t.Run(c.name, func(t *testing.T) {
			g.rn.Faults.Fail(c.op, c.err)
			if got := g.call(t, procGetattr, args, adaptertest.Expect{}); !bytes.Equal(got, words(c.want)) {
				t.Errorf("GETATTR answered %x, want %x", got, words(c.want))
			}
		})
	}
}

// A file written and not yet committed answers GETATTR's used as the bytes
// it holds, not 0, so a client does not take it for all hole.
func TestGetattrUsedCountsUncommittedWrites(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(1 << 20)
	g.put(t, h, 0, data)

	got := g.call(t, procGetattr, &getattr3Args{Object: nfsFH3{Data: h}}, adaptertest.Expect{})
	var a fattr3
	if _, err := a.DecodeWire(got[wire.XDRUnit:], wire.VersNFS3); err != nil { // past the nfsstat3
		t.Fatalf("GETATTR answered %x: %v", got, err)
	}
	if a.Used != uint64(len(data)) {
		t.Errorf("GETATTR after an unstable write of %d bytes: used %d, want %d", len(data), a.Used, len(data))
	}
}

// GETATTR of a symlink reports its target's length in bytes as size and
// nothing as used.
func TestGetattrOfASymlinkReportsItsTargetsLength(t *testing.T) {
	g := newRig(t)
	const target, targetBytes = "dé/目", 7
	link := g.create(t, g.rn.Mem.Store.Root, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte(target)})
	f := g.file(t, link)
	f.Size, f.Charged = targetBytes, 0
	got := g.call(t, procGetattr, &getattr3Args{Object: nfsFH3{Data: link}}, adaptertest.Expect{})
	if want := append(words(0), fattrOf(f, 1, 100, 65534)...); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of a symlink to %d bytes answered\n%x\nwant\n%x", targetBytes, got, want)
	}
}
