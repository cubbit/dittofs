package ops

import (
	"bytes"
	"encoding/binary"
	"math"
	"net/netip"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The control codes of a copy (MS-SMB2 2.2.31), and what one takes at most
// (RFC 22 Appendix F).
const (
	requestResumeKey = 0x00140078
	copychunk        = 0x001440F2
	copychunkWrite   = 0x001480F2

	mostChunks = 256
	mostChunk  = 1 << 20
	mostBytes  = 16 << 20
)

// chunk is one range a copy moves.
type chunk struct {
	src, dst int64
	n        uint32
}

// copyInput is a SRV_COPYCHUNK_COPY, written from MS-SMB2 2.2.31.1, whose
// ChunkCount is count.
func copyInput(key []byte, count uint32, chunks ...chunk) []byte {
	b := binary.LittleEndian.AppendUint32(bytes.Clone(key), count)
	b = binary.LittleEndian.AppendUint32(b, 0) // Reserved
	for _, c := range chunks {
		b = binary.LittleEndian.AppendUint64(b, uint64(c.src))
		b = binary.LittleEndian.AppendUint64(b, uint64(c.dst))
		b = binary.LittleEndian.AppendUint32(b, c.n)
		b = binary.LittleEndian.AppendUint32(b, 0) // Reserved
	}
	return b
}

// numbers is the three numbers of a SRV_COPYCHUNK_RESPONSE (MS-SMB2 2.2.32.1).
func numbers(chunks, partial, total uint32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, chunks)
	return binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(b, partial), total)
}

var copyLimits = numbers(mostChunks, mostChunk, mostBytes)

// control sends an IOCTL of code on id that takes room bytes, due the one
// call of its code where due, and answers its status and its output, nil where its reply is the
// ERROR response.
func (f *opened) control(t *testing.T, code uint32, id wire.FileID, input []byte, room uint32, due bool) (core.Status, []byte) {
	t.Helper()
	var e adaptertest.Expect
	if due {
		e.Call = map[uint32]vfs.Op{
			copychunk: vfs.OpCopy, copychunkWrite: vfs.OpCopy, duplicateExtents: vfs.OpClone, duplicateExtentsEx: vfs.OpClone,
			setZeroData: vfs.OpDeallocate, setSparse: vfs.OpSetAttr,
		}[code]
	}
	msg := ioctlMessage(code, id, input)
	binary.LittleEndian.PutUint32(msg[maxOutput:], room)
	binary.LittleEndian.PutUint16(msg[creditCharge:], uint16((max(uint32(len(input)), room)+oneCredit-1)/oneCredit))
	f.state.Current = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: 0x0311, Call: f.call, State: f.state, Expect: e})
	body := rep.Msg[wire.HeaderLen:]
	if bytes.Equal(body, []byte{9, 0, 0, 0, 0, 0, 0, 0, 0}) { // MS-SMB2 2.2.2
		return rep.Status, nil
	}
	if rep.Status == statusBufferTooSmall { // the error context that says how much it needs (MS-SMB2 2.2.2.1, 2.2.2.2)
		return rep.Status, body[8:]
	}
	var res ioctlResponse
	if n, err := res.DecodeWire(body, 0x0311); err != nil || n != len(body) || res.CtlCode != code || res.Persistent != id.Persistent || res.Volatile != id.Volatile {
		t.Fatalf("control code %#x on %+v, status %#x, is answered % x, which reads %+v (%v)", code, id, uint32(rep.Status), body, res, err)
	}
	return rep.Status, res.Output
}

// key is the resume key of id's open.
func (f *opened) key(t *testing.T, id wire.FileID) []byte {
	t.Helper()
	status, out := f.control(t, requestResumeKey, id, nil, 32, false)
	if status != 0 || len(out) != 32 {
		t.Fatalf("a resume key is answered %#x with % x, want 32 bytes", uint32(status), out)
	}
	return out[:24]
}

// put makes a file under the root that holds data.
func (f *opened) put(t *testing.T, name string, data []byte) {
	t.Helper()
	f.putIn(t, f.Mem.Store.Root, name, data)
}

// putIn is put in dir.
func (f *opened) putIn(t *testing.T, dir vfs.Handle, name string, data []byte) {
	t.Helper()
	made, err := f.Mem.Create(t.Context(), f.Mem.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o777)})
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off < len(data); off += mostChunk {
		piece := data[off:min(off+mostChunk, len(data))]
		if _, err := f.Mem.Write(t.Context(), f.Mem.Admin(), vfs.OpenRef{Kind: vfs.RefAnonymous, Handle: made.Handle}, int64(off), piece, vfs.Unstable); err != nil {
			t.Fatal(err)
		}
	}
}

// holds fails t where the file name names does not hold want alone.
func (f *opened) holds(t *testing.T, what, name string, want []byte) {
	t.Helper()
	h, file, err := f.Mem.Lookup(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte(name))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, file.Size)
	if len(got) > 0 {
		if _, err := f.Mem.Read(t.Context(), f.Mem.Admin(), vfs.OpenRef{Kind: vfs.RefAnonymous, Handle: h}, 0, got); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s: %s holds %d bytes, %.40q, want %d, %.40q", what, name, len(got), got, len(want), want)
	}
}

// newCopy is a client with the file src open to read, which holds data, dst
// open to read and write, and src's key.
func newCopy(t *testing.T, data []byte) (f *opened, dst wire.FileID, key []byte) {
	t.Helper()
	f = newOpened(t, 0)
	f.put(t, "src", data)
	f.put(t, "dst", nil)
	key = f.key(t, f.open(t, "src", readData, 0))
	return f, f.open(t, "dst", readData|writeData, 0), key
}

// A resume key is a reply of 32 bytes, 24 that name the open as a copy's
// source and a context of none, and a client that takes less is refused
// (MS-SMB2 3.3.5.15.5).
func TestAResumeKeyNamesItsOpen(t *testing.T) {
	f := newOpened(t, 0)
	f.put(t, "src", []byte("content"))
	f.put(t, "dst", nil)
	src, dst := f.open(t, "src", readData, 0), f.open(t, "dst", readData|writeData, 0)
	if status, out := f.control(t, requestResumeKey, src, nil, 31, false); status != statusInvalidParameter || out != nil {
		t.Errorf("a resume key for 31 bytes is answered %#x with % x, want %#x alone", uint32(status), out, uint32(statusInvalidParameter))
	}
	status, out := f.control(t, requestResumeKey, src, nil, 32, false)
	if status != 0 || len(out) != 32 || !bytes.Equal(out[24:28], make([]byte, 4)) {
		t.Fatalf("a resume key for 32 bytes is answered %#x with % x, want 32 bytes with a context length of 0", uint32(status), out)
	}
	status, got := f.control(t, copychunk, dst, copyInput(out[:24], 1, chunk{0, 0, 7}), 12, true)
	if want := numbers(1, 0, 7); status != 0 || !bytes.Equal(got, want) {
		t.Errorf("a copy by the key is answered %#x with % x, want % x", uint32(status), got, want)
	}
	f.holds(t, "a copy", "dst", []byte("content"))
}

// A copy at each limit is made, and one past it is answered the limits, with no
// Copy (MS-SMB2 3.3.5.15.6).
func TestACopysLimits(t *testing.T) {
	f, dst, key := newCopy(t, make([]byte, mostChunk+1))
	many := func(n int, size uint32) []chunk { return slices.Repeat([]chunk{{0, 0, size}}, n) }
	whole := many(16, mostChunk)
	for _, c := range []struct {
		name  string
		input []byte
		pipe  bool
		want  []byte // of a copy made; nil: the limits
	}{
		{"256 chunks", copyInput(key, 256, many(256, 1)...), false, numbers(256, 0, 256)},
		{"257 chunks", copyInput(key, 257, many(257, 1)...), false, nil},
		{"a chunk of 1 MiB", copyInput(key, 1, chunk{0, 0, mostChunk}), false, numbers(1, 0, mostChunk)},
		{"a chunk of a byte more", copyInput(key, 1, chunk{0, 0, mostChunk + 1}), false, nil},
		{"16 MiB", copyInput(key, 16, whole...), false, numbers(16, 0, mostBytes)},
		{"16 MiB and a byte", copyInput(key, 17, append(slices.Clone(whole), chunk{0, 0, 1})...), false, nil},
		{"256 chunks of the most a length says", copyInput(key, 256, many(256, math.MaxUint32)...), false, nil},
		{"a chunk of no byte", copyInput(key, 2, chunk{0, 0, 1}, chunk{0, 1, 0}), false, nil},
		{"a chunk fewer than counted", copyInput(key, 3, many(2, 1)...), false, nil},
		{"the most a count says", copyInput(key, math.MaxUint32, many(2, 1)...), false, nil},
		{"half a chunk", copyInput(key, 1, chunk{0, 0, 1})[:32+12], false, nil},
		{"more chunks than counted", copyInput(key, 1, many(2, 1)...), false, numbers(1, 0, 1)},
		{"31 bytes", copyInput(key, 0)[:31], false, nil},
		{"nothing", nil, false, nil},
		{"a target of -2", copyInput(key, 1, chunk{0, -2, 1}), false, nil},
		{"a pipe's", copyInput(key, 1, chunk{0, 0, 1}), true, nil},
	} {
		f.state.Tree.Pipe = c.pipe
		for _, code := range []uint32{copychunk, copychunkWrite} {
			status, out := f.control(t, code, dst, c.input, 12, c.want != nil)
			want, wantStatus := c.want, statusOK
			if want == nil {
				want, wantStatus = copyLimits, statusInvalidParameter
			}
			if status != wantStatus || !bytes.Equal(out, want) {
				t.Errorf("a copy, %#x, of %s is answered %#x with % x, want %#x with % x", code, c.name, uint32(status), out, uint32(wantStatus), want)
			}
		}
	}
	f.state.Tree.Pipe = true
	if status, _ := f.control(t, requestResumeKey, dst, nil, 32, false); status != statusNotSupported {
		t.Errorf("a named pipe's resume key is answered %#x, want %#x", uint32(status), uint32(statusNotSupported))
	}
}

// A key names an open of its own session, for as long as it is open, and is
// looked up before anything else is judged (MS-SMB2 3.3.5.15.6).
func TestAKeyThatNamesNoOpen(t *testing.T) {
	f, dst, key := newCopy(t, []byte("content"))
	refused := func(what string, id wire.FileID, key []byte) {
		t.Helper()
		for _, c := range []struct {
			name  string
			count uint32
			room  uint32
		}{{"", 1, 12}, {", past the limits", 257, 12}, {", for 11 bytes", 1, 11}} {
			if status, out := f.control(t, copychunk, id, copyInput(key, c.count, chunk{0, 0, 7}), c.room, false); status != statusObjectNameNotFound || out != nil {
				t.Errorf("a copy by a key %s%s is answered %#x with % x, want %#x alone", what, c.name, uint32(status), out, uint32(statusObjectNameNotFound))
			}
		}
	}
	for i := range key {
		altered := bytes.Clone(key)
		altered[i] ^= 1
		refused("with a byte changed", dst, altered)
	}
	first := f.state
	f.state = f.trees.state(protocol.SessionAuthenticated, sealed())
	f.state.Tree = first.Tree
	f.state.Files.AddTree(first.Tree.ID)
	f.open(t, "src", readData, 0) // of the same volatile half
	refused("of another session", f.open(t, "dst", readData|writeData, 0), key)
	f.state = first

	id := wire.FileID{Persistent: binary.LittleEndian.Uint64(key), Volatile: binary.LittleEndian.Uint64(key[8:])}
	if status, _ := f.closeOf(t, 0, id, true); status != 0 {
		t.Fatalf("the source's CLOSE is answered %#x", uint32(status))
	}
	refused("of an open closed", dst, key)
	for n := range 1000 {
		enter(t, f.state, f.state.Tree.ID, vfs.OpenID(1000+n))
	}
	refused("of an open closed 1000 opens ago", dst, key)
	f.holds(t, "every copy refused", "dst", nil)
}

// A source may be on another tree of the session. One on a share of another
// namespace is refused, and that share judges the caller at the copy and not at
// the open alone.
func TestACopyFromAnotherTree(t *testing.T) {
	f, dst, _ := newCopy(t, []byte("content"))
	share, root := f.Mem.AddShare(t, "second", "/second")
	f.putIn(t, root, "src", []byte("content"))
	tree := f.state.Tree
	from := func(path string) []byte {
		t.Helper()
		rep, _ := f.run(t, f.state, f.call, connect(t, path))
		connected(t, rep, f.state)
		if f.state.Tree.ID == tree.ID {
			t.Fatalf("%s is connected as tree %d, which the destination is on", path, tree.ID)
		}
		key := f.key(t, f.open(t, "src", readData, 0))
		f.state.Tree = tree
		return copyInput(key, 1, chunk{0, 0, 7})
	}
	if status, out := f.control(t, copychunk, dst, from(f.share()), 12, true); status != 0 || !bytes.Equal(out, numbers(1, 0, 7)) {
		t.Errorf("a copy from another tree is answered %#x with % x, want its 7 bytes", uint32(status), out)
	}
	f.holds(t, "a copy from another tree", "dst", []byte("content"))

	second := from(`\\nas\second`)
	if status, out := f.control(t, copychunk, dst, second, 12, true); status != statusNotSupported || out != nil {
		t.Errorf("a copy from another namespace is answered %#x with % x, want %#x alone", uint32(status), out, uint32(statusNotSupported))
	}
	f.Mem.Admit(t, share, memory.Policy{Clients: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})
	if status, out := f.control(t, copychunk, dst, second, 12, true); status != statusAccessDenied || out != nil {
		t.Errorf("a copy from a share that no longer admits the caller is answered %#x with % x, want %#x alone", uint32(status), out, uint32(statusAccessDenied))
	}
	f.holds(t, "a copy refused", "dst", []byte("content"))
}

// A copy needs read data or execute on its source and write data on its
// destination, and FSCTL_SRV_COPYCHUNK read data there too, as each open was
// granted them.
func TestACopysAccess(t *testing.T) {
	f := newOpened(t, 0)
	f.put(t, "src", []byte("content"))
	const execute = 0x20
	for _, c := range []struct {
		name     string
		code     uint32
		src, dst uint32
		called   bool
		want     core.Status
	}{
		{"no read of the source", copychunk, readAttributes, readData | writeData, true, statusAccessDenied},
		{"no read of the source, for writing", copychunkWrite, readAttributes, readData | writeData, true, statusAccessDenied},
		{"execute alone on the source", copychunk, execute, readData | writeData, true, statusOK},
		{"execute alone on the source, for writing", copychunkWrite, execute, readData | writeData, true, statusOK},
		{"no write", copychunk, readData, readData, true, statusAccessDenied},
		{"no write, for writing", copychunkWrite, readData, readData, true, statusAccessDenied},
		{"append alone, for writing", copychunkWrite, readData, appendData, true, statusAccessDenied},
		{"no read", copychunk, readData, writeData, false, statusAccessDenied},
		{"no read, for writing", copychunkWrite, readData, writeData, true, statusOK},
	} {
		f.put(t, c.name, []byte("before."))
		key := f.key(t, f.open(t, "src", c.src, 0))
		dst := f.open(t, c.name, c.dst, 0)
		want := []byte("before.")
		if c.want == statusOK {
			want = []byte("content")
		}
		if status, out := f.control(t, c.code, dst, copyInput(key, 1, chunk{0, 0, 7}), 12, c.called); status != c.want || (out != nil) != (c.want == statusOK) {
			t.Errorf("%s: answered %#x with % x, want %#x", c.name, uint32(status), out, uint32(c.want))
		}
		f.holds(t, c.name, c.name, want)
		if status, _ := f.control(t, c.code, dst, copyInput(key, 0), 12, c.called); status != c.want {
			t.Errorf("%s: a copy of no chunk is answered %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
	}
}

// A copy the service refuses, or whose client takes too little, is a failure
// with no limits in its answer, which a client would keep to.
func TestACopyRefusedStatesNoLimits(t *testing.T) {
	f, dst, key := newCopy(t, []byte("content"))
	f.make(t, "dir", vfs.CreateArgs{Kind: vfs.CreateDir})
	dir := f.open(t, "dir", readData|writeData, directoryFile)
	dirKey, dstKey := f.key(t, dir), f.key(t, dst)
	if status, _ := f.control(t, copychunk, dst, copyInput(key, 1, chunk{0, 0, 7}), 12, true); status != 0 {
		t.Fatalf("the first copy is answered %#x", uint32(status))
	}
	for _, c := range []struct {
		name  string
		on    wire.FileID
		key   []byte
		chunk chunk
		room  uint32
	}{
		{"ranges that overlap", dst, dstKey, chunk{0, 3, 4}, 12},
		{"a range past the source's end", dst, key, chunk{1, 0, 7}, 12},
		{"a target of -1", dst, key, chunk{0, -1, 7}, 12},
		{"a source of -1", dst, key, chunk{-1, 0, 7}, 12},
		{"a directory", dst, dirKey, chunk{0, 0, 7}, 12},
		{"a file onto a directory", dir, key, chunk{0, 0, 7}, 12},
		{"a file, for 11 bytes", dst, key, chunk{0, 0, 7}, 11},
		{"too much, for 11 bytes", dst, key, chunk{0, 0, mostChunk + 1}, 11},
	} {
		if status, out := f.control(t, copychunk, c.on, copyInput(c.key, 1, c.chunk), c.room, c.room == 12); status != statusInvalidParameter || out != nil {
			t.Errorf("a copy of %s is answered %#x with % x, want %#x alone", c.name, uint32(status), out, uint32(statusInvalidParameter))
		}
		f.holds(t, "a copy of "+c.name, "dst", []byte("content"))
	}
	if status, out := f.control(t, copychunk, dst, nil, 11, false); status != statusInvalidParameter || out != nil {
		t.Errorf("a copy of nothing for 11 bytes is answered %#x with % x, want %#x alone", uint32(status), out, uint32(statusInvalidParameter))
	}
}

// A copy the service cuts short is a success that says how far it got.
func TestACopyCutShortCountsWhatItWrote(t *testing.T) {
	f, dst, key := newCopy(t, []byte("0123456789"))
	f.Faults.Tear(vfs.OpCopy, 6, nil)
	status, out := f.control(t, copychunk, dst, copyInput(key, 3, chunk{0, 0, 4}, chunk{4, 4, 4}, chunk{8, 8, 2}), 12, true)
	if want := numbers(1, 2, 6); status != 0 || !bytes.Equal(out, want) {
		t.Errorf("a copy cut 2 bytes into its second chunk is answered %#x with % x, want % x", uint32(status), out, want)
	}
}

// Chunks are copied in the order sent, so a file shifts right within itself
// when they are sent from its end backwards.
func TestACopyKeepsItsChunksOrder(t *testing.T) {
	f := newOpened(t, 0)
	f.put(t, "dst", []byte("aaaabbbbcccc"))
	id := f.open(t, "dst", readData|writeData, 0)
	input := copyInput(f.key(t, id), 3, chunk{8, 12, 4}, chunk{4, 8, 4}, chunk{0, 4, 4})
	if status, out := f.control(t, copychunk, id, input, 12, true); status != 0 || !bytes.Equal(out, numbers(3, 0, 12)) {
		t.Errorf("the shift is answered %#x with % x, want 3 chunks of 12 bytes", uint32(status), out)
	}
	f.holds(t, "the shift", "dst", []byte("aaaaaaaabbbbcccc"))
}

// A copy of no chunk succeeds with zeros.
func TestACopyOfNoChunk(t *testing.T) {
	f, dst, key := newCopy(t, []byte("content"))
	if status, out := f.control(t, copychunk, dst, copyInput(key, 0), 12, true); status != 0 || !bytes.Equal(out, numbers(0, 0, 0)) {
		t.Errorf("answered %#x with % x, want a success with zeros", uint32(status), out)
	}
}

// An open the service no longer has may be a copy's source, so the destination
// keeps its FileId.
func TestACopyWhoseOpenIsGoneKeepsItsDestination(t *testing.T) {
	f, dst, key := newCopy(t, []byte("content"))
	f.Faults.Fail(vfs.OpCopy, &vfs.StateError{Kind: vfs.StateBadState})
	input := copyInput(key, 1, chunk{0, 0, 7})
	if status, _ := f.control(t, copychunk, dst, input, 12, true); status != statusFileClosed {
		t.Errorf("a copy with an open gone is answered %#x, want %#x", uint32(status), uint32(statusFileClosed))
	}
	if status, _ := f.control(t, copychunk, dst, input, 12, true); status != 0 {
		t.Errorf("the next copy onto it is answered %#x, want success", uint32(status))
	}
}
