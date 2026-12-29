package ops

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The control codes of a clone (MS-FSCC 2.3).
const (
	duplicateExtents   = 0x00098344
	duplicateExtentsEx = 0x000983E8
)

var cloneCodes = []uint32{duplicateExtents, duplicateExtentsEx}

// span is the range a clone moves.
type span struct{ src, dst, n int64 }

// cloneInput is code's request, written from MS-FSCC 2.3.7.2 and 2.3.9.2.
func cloneInput(code uint32, src wire.FileID, x span) []byte {
	var b []byte
	if code == duplicateExtentsEx {
		b = binary.LittleEndian.AppendUint64(b, 48) // StructureSize
	}
	for _, v := range []uint64{src.Persistent, src.Volatile, uint64(x.src), uint64(x.dst), uint64(x.n)} {
		b = binary.LittleEndian.AppendUint64(b, v)
	}
	if code == duplicateExtentsEx {
		b = binary.LittleEndian.AppendUint64(b, 0) // Flags, Reserved
	}
	return b
}

// clones sends a clone of x from src to dst by each code, with room for a
// copy's limits, due its Clone where due, and fails t where one is not answered
// want with no output.
func (f *opened) clones(t *testing.T, what string, src, dst wire.FileID, x span, due bool, want core.Status) {
	t.Helper()
	for _, code := range cloneCodes {
		if status, out := f.control(t, code, dst, cloneInput(code, src, x), 12, due); status != want || len(out) != 0 {
			t.Errorf("%s: a clone, %#x, is answered %#x with % x, want %#x alone", what, code, uint32(status), out, uint32(want))
		}
	}
}

// newClone is a client with the file src open to read, which holds content, and
// dst open to read and write, which holds before.
func newClone(t *testing.T) (f *opened, src, dst wire.FileID) {
	t.Helper()
	f = newOpened(t, 0)
	f.put(t, "src", []byte("content"))
	f.put(t, "dst", []byte("before."))
	return f, f.open(t, "src", readData, 0), f.open(t, "dst", readData|writeData, 0)
}

// Each code clones the range it names, at any alignment, past the
// destination's end too, and answers no output, whatever the client takes.
func TestAClone(t *testing.T) {
	for _, code := range cloneCodes {
		t.Run(fmt.Sprintf("%#x", code), func(t *testing.T) {
			f, src, dst := newClone(t)
			if status, out := f.control(t, code, dst, cloneInput(code, src, span{1, 5, 4}), 0, true); status != 0 || len(out) != 0 {
				t.Errorf("answered %#x with % x, want success alone", uint32(status), out)
			}
			f.holds(t, "a clone", "dst", []byte("beforonte"))
			f.holds(t, "a clone", "src", []byte("content"))
		})
	}
}

// An input cut short, then a source that is no open of the session, then a
// structure size that is not 48 is refused with no Clone, and a flag not known
// is ignored (MS-SMB2 3.3.5.15.17, 3.3.5.15.18, MS-FSCC 2.3.9.2).
func TestAClonesInput(t *testing.T) {
	f, src, dst := newClone(t)
	none := wire.FileID{Persistent: src.Persistent, Volatile: 1 << 40}
	whole := span{0, 0, 7}
	plain, ex := cloneInput(duplicateExtents, src, whole), cloneInput(duplicateExtentsEx, src, whole)
	sized := func(src wire.FileID, x span, n uint64) []byte {
		b := cloneInput(duplicateExtentsEx, src, x)
		binary.LittleEndian.PutUint64(b, n)
		return b
	}
	flagged := cloneInput(duplicateExtentsEx, src, whole)
	binary.LittleEndian.PutUint32(flagged[48:], 0xFFFFFFFF)
	for _, c := range []struct {
		name  string
		code  uint32
		input []byte
		want  core.Status
	}{
		{"a byte short", duplicateExtents, plain[:39], statusInvalidParameter},
		{"a byte short", duplicateExtentsEx, ex[:55], statusInvalidParameter},
		{"a byte short, of no open", duplicateExtents, cloneInput(duplicateExtents, none, whole)[:39], statusInvalidParameter},
		{"of size 47", duplicateExtentsEx, sized(src, whole, 47), statusNotSupported},
		{"of size 49", duplicateExtentsEx, sized(src, whole, 49), statusNotSupported},
		{"of size 48 and more past 32 bits", duplicateExtentsEx, sized(src, whole, 1<<32+48), statusNotSupported},
		{"of size 47 and no byte", duplicateExtentsEx, sized(src, span{}, 47), statusNotSupported},
		{"of size 47 and no open", duplicateExtentsEx, sized(none, whole, 47), statusInvalidHandle},
		{"with every flag", duplicateExtentsEx, flagged, statusOK},
		{"a byte long", duplicateExtents, append(slices.Clone(plain), 0), statusOK},
		{"a byte long", duplicateExtentsEx, append(slices.Clone(ex), 0), statusOK},
	} {
		if status, out := f.control(t, c.code, dst, c.input, 12, c.want == statusOK); status != c.want || len(out) != 0 {
			t.Errorf("a clone, %#x, %s is answered %#x with % x, want %#x alone", c.code, c.name, uint32(status), out, uint32(c.want))
		}
		want := "before."
		if c.want == statusOK {
			want = "content"
		}
		f.holds(t, "a clone "+c.name, "dst", []byte(want))
	}
}

// A source that names no open of the session is an invalid handle, whichever
// half of its FileId is another's, and one of no byte too. The request's own
// open closed is a closed file.
func TestACloneWhoseSourceIsNoOpen(t *testing.T) {
	f, src, dst := newClone(t)
	refused := func(what string, src, dst wire.FileID) {
		t.Helper()
		f.clones(t, what, src, dst, span{0, 0, 7}, false, statusInvalidHandle)
		f.clones(t, what+", of no byte", src, dst, span{}, false, statusInvalidHandle)
	}
	refused("another persistent half", wire.FileID{Persistent: src.Persistent ^ 1, Volatile: src.Volatile}, dst)
	refused("another volatile half", wire.FileID{Persistent: src.Persistent, Volatile: 1 << 40}, dst)

	first := f.state
	f.state = f.trees.state(protocol.SessionAuthenticated, sealed())
	f.state.Tree = first.Tree
	f.state.Files.AddTree(first.Tree.ID)
	f.open(t, "src", readData, 0) // of the same volatile half
	refused("another session's source", src, f.open(t, "dst", readData|writeData, 0))
	f.state = first

	for _, id := range []wire.FileID{src, dst} {
		if status, _ := f.closeOf(t, 0, id, true); status != 0 {
			t.Fatalf("the CLOSE is answered %#x", uint32(status))
		}
		if id == src {
			refused("a source closed", src, dst)
		}
	}
	f.clones(t, "a destination closed", f.open(t, "src", readData, 0), dst, span{0, 0, 7}, false, statusFileClosed)
	f.holds(t, "every clone refused", "dst", []byte("before."))
}

// A source may be on another tree of the session. One on a share of another
// namespace is refused, and that share judges the caller at the clone. A named
// pipe is no destination.
func TestACloneFromAnotherTree(t *testing.T) {
	f, _, dst := newClone(t)
	share, root := f.Mem.AddShare(t, "second", "/second")
	f.putIn(t, root, "src", []byte("content"))
	tree := f.state.Tree
	from := func(path string) wire.FileID {
		t.Helper()
		rep, _ := f.run(t, f.state, f.call, connect(t, path))
		connected(t, rep, f.state)
		if f.state.Tree.ID == tree.ID {
			t.Fatalf("%s is connected as tree %d, which the destination is on", path, tree.ID)
		}
		id := f.open(t, "src", readData, 0)
		f.state.Tree = tree
		return id
	}
	whole := span{0, 0, 7}
	second := from(`\\nas\second`)
	f.clones(t, "a source in another namespace", second, dst, whole, true, statusNotSupported)
	f.Mem.Admit(t, share, memory.Policy{Clients: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})
	f.clones(t, "a source on a share that no longer admits the caller", second, dst, whole, true, statusAccessDenied)
	f.holds(t, "a clone refused", "dst", []byte("before."))

	same := from(f.share())
	f.clones(t, "a source on another tree", same, dst, whole, true, statusOK)
	f.holds(t, "a clone from another tree", "dst", []byte("content"))

	tree.Pipe = true
	f.clones(t, "a named pipe", same, dst, whole, false, statusNotSupported)
}

// A clone needs read data or execute on its source and write data on its
// destination, as each open was granted them, unless it is of no byte, whose
// offsets are not judged either.
func TestAClonesAccess(t *testing.T) {
	f := newOpened(t, 0)
	f.put(t, "src", []byte("content"))
	const execute = 0x20
	for _, c := range []struct {
		name     string
		src, dst uint32
		want     core.Status
	}{
		{"no read of the source", readAttributes, readData | writeData, statusAccessDenied},
		{"execute alone on the source", execute, writeData, statusOK},
		{"no write", readData, readData, statusAccessDenied},
		{"append alone", readData, appendData, statusAccessDenied},
		{"no read of the destination", readData, writeData, statusOK},
	} {
		f.put(t, c.name, []byte("before."))
		src, dst := f.open(t, "src", c.src, 0), f.open(t, c.name, c.dst, 0)
		f.clones(t, c.name+", of no byte", src, dst, span{-1, -1, 0}, false, statusOK)
		f.holds(t, c.name+", of no byte", c.name, []byte("before."))
		f.clones(t, c.name, src, dst, span{0, 0, 7}, true, c.want)
		want := "before."
		if c.want == statusOK {
			want = "content"
		}
		f.holds(t, c.name, c.name, []byte(want))
	}
}

// A range the service refuses is the plain failure of its error, never a
// copy's limits, and changes nothing.
func TestACloneRefusedChangesNothing(t *testing.T) {
	f, src, dst := newClone(t)
	f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	dir := f.open(t, "dir", readData|writeData, directoryFile)
	for _, c := range []struct {
		name     string
		src, dst wire.FileID
		x        span
	}{
		{"ranges that overlap", dst, dst, span{0, 3, 4}},
		{"a range a byte past the source's end", src, dst, span{1, 0, 7}},
		{"a source of -1", src, dst, span{-1, 0, 7}},
		{"a target of -1", src, dst, span{0, -1, 7}},
		{"-1 bytes", src, dst, span{0, 0, -1}},
		{"4 GiB more than the source", src, dst, span{0, 0, 1<<32 + 7}},
		{"a source 4 GiB past the end", src, dst, span{1 << 32, 0, 7}},
		{"the most bytes a length says", src, dst, span{1, 1, math.MaxInt64}},
		{"a directory", dir, dst, span{0, 0, 7}},
		{"a file onto a directory", src, dir, span{0, 0, 7}},
	} {
		f.clones(t, c.name, c.src, c.dst, c.x, true, statusInvalidParameter)
		f.holds(t, c.name, "dst", []byte("before."))
	}
	f.clones(t, "ranges that touch", dst, dst, span{0, 3, 3}, true, statusOK)
	f.holds(t, "ranges that touch", "dst", []byte("befbef."))
}

// A Clone's error is answered as the error table has it, never a copy's limits,
// and neither open leaves the table where one is gone, since the error does not
// say which.
func TestAClonesErrors(t *testing.T) {
	f, src, dst := newClone(t)
	for _, c := range []struct {
		err  error
		want core.Status
	}{
		{vfs.ErrInvalid, statusInvalidParameter},
		{&vfs.CrossError{Kind: vfs.CrossNamespace}, statusNotSupported},
		{&vfs.StateError{Kind: vfs.StateBadState}, statusFileClosed},
	} {
		for _, code := range cloneCodes {
			f.Faults.Fail(vfs.OpClone, c.err)
			if status, out := f.control(t, code, dst, cloneInput(code, src, span{0, 0, 7}), 12, true); status != c.want || out != nil {
				t.Errorf("a clone, %#x, refused %v is answered %#x with % x, want %#x alone", code, c.err, uint32(status), out, uint32(c.want))
			}
		}
	}
	f.holds(t, "a clone refused", "dst", []byte("before."))
	f.clones(t, "the next one", src, dst, span{0, 0, 7}, true, statusOK)
}
