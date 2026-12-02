package v3

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// LOOKUP passes a name to the service byte for byte, one that is not UTF-8
// included, and answers the handle the service returned unchanged, the
// file's fattr3, and no directory attributes.
func TestLookupAnswersTheServicesHandle(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	name := []byte{'n', 0xff, 0xfe, 'x'} // not UTF-8
	g.create(t, root, string(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})

	h, f, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, name)
	if err != nil {
		t.Fatalf("the service's Lookup: %v", err)
	}
	got := g.call(t, procLookup, &lookup3Args{What: diropargs3{Dir: nfsFH3{Data: root}, Name: name}}, adaptertest.Expect{})
	want := append(append(words(0), opaque(h)...), words(1)...)
	want = append(append(want, fattrOf(f, 1, 100, 65534)...), words(0)...)
	if !bytes.Equal(got, want) {
		t.Errorf("LOOKUP of %x answered\n%x\nwant\n%x", name, got, want)
	}
}

// A name RFC 7 refuses is NFS3ERR_INVAL, a missing one NFS3ERR_NOENT, both
// with no directory attributes. A name at the share's 255-byte limit is
// found, one byte past it and at the 4096-byte cap is NFS3ERR_NAMETOOLONG,
// from the service, and only past the cap does the call fail decoding,
// GARBAGE_ARGS.
func TestLookupNames(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	long := bytes.Repeat([]byte{'a'}, 255)
	g.create(t, root, string(long), vfs.CreateArgs{Kind: vfs.CreateRegular})
	garbage := core.Status(wire.StatusAccept | wire.AcceptGarbageArgs)
	for _, c := range []struct {
		name string
		n    []byte
		want core.Status
	}{
		{"at the share's limit", long, 0},
		{"one byte past it", bytes.Repeat([]byte{'a'}, 256), 63},      // NFS3ERR_NAMETOOLONG
		{"at the decoder's cap", bytes.Repeat([]byte{'a'}, 4096), 63}, // NFS3ERR_NAMETOOLONG
		{"past the decoder's cap", bytes.Repeat([]byte{'a'}, 4097), garbage},
		{"holding a slash", []byte("a/b"), 22}, // NFS3ERR_INVAL
		{"missing", []byte("nothing"), 2},      // NFS3ERR_NOENT
	} {
		t.Run(c.name, func(t *testing.T) {
			// The arguments are laid out by hand, since the generated
			// encoder refuses a name past the cap.
			args := append(opaque(root), opaque(c.n)...)
			rep := g.rn.Run(t, g.tab, procLookup, &core.Request{Call: g.admin, Version: wire.VersNFS3}, args, adaptertest.Expect{})
			if rep.Status != c.want {
				t.Fatalf("LOOKUP of a %d-byte name answered status %#x, want %#x", len(c.n), uint32(rep.Status), uint32(c.want))
			}
			if c.want != 0 && c.want != garbage && !bytes.Equal(rep.Body, words(0)) {
				t.Errorf("LOOKUP's failure carried %x, want absent directory attributes", rep.Body)
			}
		})
	}
}

// A Lookup the service refuses is answered its status with no attributes.
func TestLookupFaults(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	args := &lookup3Args{What: diropargs3{Dir: nfsFH3{Data: root}, Name: []byte("f")}}
	for _, c := range []struct {
		name string
		op   vfs.Op
		err  error
		want uint32
	}{
		{"Lookup stale", vfs.OpLookup, vfs.ErrStale, 70},              // NFS3ERR_STALE
		{"Lookup not a directory", vfs.OpLookup, vfs.ErrNotDir, 20},   // NFS3ERR_NOTDIR
		{"Lookup refused access", vfs.OpLookup, vfs.ErrAccess, 13},    // NFS3ERR_ACCES
		{"Spell unavailable", vfs.OpSpell, vfs.ErrUnavailable, 10006}, // NFS3ERR_SERVERFAULT
	} {
		t.Run(c.name, func(t *testing.T) {
			g.rn.Faults.Fail(c.op, c.err)
			if got, want := g.call(t, procLookup, args, adaptertest.Expect{}), words(c.want, 0); !bytes.Equal(got, want) {
				t.Errorf("LOOKUP answered %x, want %x", got, want)
			}
		})
	}
}

// LOOKUP, LINK, an UNCHECKED CREATE of a held name and an EXCLUSIVE
// CREATE's retry, each after an UNSTABLE WRITE to the file, answer the file's size with the staged bytes,
// as GETATTR does, not the size last committed.
func TestNamesAnswerStagedWrites(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	data := bytes.Repeat([]byte("x"), 5000)
	excl := &create3Args{Where: where(root, "EXCLUSIVE"), How: createhow3{Mode: createExclusive, Verf: [8]byte{7}}}
	for _, c := range []struct {
		proc  string
		make  func() vfs.Handle // nil for a regular file named proc
		call  func(h vfs.Handle) []byte
		fattr func(h vfs.Handle) int // the offset of the file's fattr3 in the reply
	}{
		{"LOOKUP", nil, func(vfs.Handle) []byte {
			return g.call(t, procLookup, &lookup3Args{What: where(root, "LOOKUP")}, adaptertest.Expect{})
		}, func(h vfs.Handle) int { return 4 + len(opaque(h)) + 4 }},
		{"LINK", nil, func(h vfs.Handle) []byte {
			return g.call(t, procLink, &link3Args{File: nfsFH3{Data: h}, Link: where(root, "LINK2")}, linking)
		}, func(vfs.Handle) int { return 4 + 4 }},
		{"CREATE", nil, func(vfs.Handle) []byte {
			return g.call(t, procCreate, &create3Args{Where: where(root, "CREATE"), How: createhow3{Mode: createUnchecked}}, creating)
		}, func(h vfs.Handle) int { return 4 + 4 + len(opaque(h)) + 4 }},
		{"EXCLUSIVE", func() vfs.Handle {
			g.call(t, procCreate, excl, creating)
			h, _, err := g.rn.Mem.Lookup(t.Context(), g.admin, root, []byte("EXCLUSIVE"))
			if err != nil {
				t.Fatalf("the service's Lookup of the exclusive create: %v", err)
			}
			return h
		}, func(vfs.Handle) []byte {
			return g.call(t, procCreate, excl, creating)
		}, func(h vfs.Handle) int { return 4 + 4 + len(opaque(h)) + 4 }},
	} {
		t.Run(c.proc, func(t *testing.T) {
			var h vfs.Handle
			if c.make != nil {
				h = c.make()
			} else {
				h = g.create(t, root, c.proc, vfs.CreateArgs{Kind: vfs.CreateRegular})
			}
			g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Count: uint32(len(data)), Stable: stableHow{How: unstable}, Data: data}, writeCall)
			if got := g.file(t, h).Size; got != int64(len(data)) {
				t.Fatalf("GETATTR's size after the write is %d, want %d", got, len(data))
			}
			b := c.call(h)
			off := c.fattr(h) + 20 // size is fattr3's sixth field, after five words
			if len(b) < off+8 || binary.BigEndian.Uint32(b) != 0 {
				t.Fatalf("%s answered %x, want NFS3_OK with the file's attributes", c.proc, b)
			}
			if got := binary.BigEndian.Uint64(b[off:]); got != uint64(len(data)) {
				t.Errorf("%s answered the file's size %d, want the staged %d", c.proc, got, len(data))
			}
		})
	}
}
