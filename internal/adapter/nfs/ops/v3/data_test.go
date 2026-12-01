package v3

import (
	"bytes"
	"errors"
	"math"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The calls each data procedure is due: READ's Read changes nothing, so it
// is due none.
var (
	writeCall  = adaptertest.Expect{Call: vfs.OpWrite}
	commitCall = adaptertest.Expect{Call: vfs.OpCommit}
)

// The nfsstat3 values these tests expect, written from RFC 1813 section 2.6.
const (
	nfs3OK      = 0
	nfs3IO      = 5
	nfs3Acces   = 13
	nfs3Inval   = 22
	nfs3FBig    = 27
	nfs3Jukebox = 10008
)

// put writes data at off of h through the service as the administrator,
// unstable.
func (g *rig) put(t *testing.T, h vfs.Handle, off int64, data []byte) {
	t.Helper()
	if _, err := g.rn.Mem.Write(t.Context(), g.admin, vfs.Anonymous(h), off, data, vfs.Unstable); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

// get is n bytes of h from off as the service reads them.
func (g *rig) get(t *testing.T, h vfs.Handle, off int64, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	m, _, err := g.rn.Mem.Read(t.Context(), g.admin, vfs.Anonymous(h), off, b)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return b[:m]
}

// verifier is the share's write verifier now, a Commit's of h.
func (g *rig) verifier(t *testing.T, h vfs.Handle) vfs.Verifier {
	t.Helper()
	v, err := g.rn.Mem.Commit(t.Context(), g.admin, vfs.Anonymous(h), 0, 0)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return v
}

// readOK is a READ's success laid out by hand: its status, no post_op_attr,
// the count, eof and the data, padded.
func readOK(data []byte, eof bool) []byte {
	e := uint32(0)
	if eof {
		e = 1
	}
	b := append(words(nfs3OK, 0, uint32(len(data)), e, uint32(len(data))), data...)
	return append(b, make([]byte, (4-len(data)%4)%4)...)
}

// pattern is n bytes that differ from their neighbours.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// A READ asking 2 MiB of a file past 1 MiB is answered rtmax's 1 MiB with
// eof false, never refused nor answered past the cap; one asking a few bytes
// at the end is answered them with eof true.
func TestReadClampsToRtmax(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(rtmax + 5)
	g.put(t, h, 0, data)

	got := g.call(t, procRead, &read3Args{File: nfsFH3{Data: h}, Count: 2 << 20}, adaptertest.Expect{})
	if want := readOK(data[:rtmax], false); !bytes.Equal(got, want) {
		t.Errorf("a 2 MiB READ answered %d bytes beginning %x, want %d beginning %x", len(got), got[:min(len(got), 20)], len(want), want[:20])
	}
	got = g.call(t, procRead, &read3Args{File: nfsFH3{Data: h}, Offset: rtmax, Count: 100}, adaptertest.Expect{})
	if want := readOK(data[rtmax:], true); !bytes.Equal(got, want) {
		t.Errorf("a READ of the last 5 bytes answered %x, want %x", got, want)
	}
}

// READ's Bound lowers the count to what room holds past the reply's fixed
// bytes, a multiple of four, and answers a bound within room; a room that
// cannot hold four bytes is not ok, and a count of 0 stays 0.
func TestReadBoundClampsToRoom(t *testing.T) {
	r := &core.Request{Version: wire.VersNFS3}
	for _, c := range []struct {
		name      string
		count     uint32
		room      int
		wantCount uint32
		wantOK    bool
	}{
		{"room for all of it", 4096, 1 << 30, 4096, true},
		{"past rtmax", 2 << 20, 1 << 30, rtmax, true},
		{"room for 1001 bytes", 4096, readFixed + 1001, 1000, true},
		{"room for 3 bytes", 4096, readFixed + 3, 4096, false},
		{"a count of 0", 0, readFixed, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := read3Args{Count: c.count}
			n, ok := readBound(r, &a, c.room)
			if ok != c.wantOK {
				t.Fatalf("ok %v, want %v", ok, c.wantOK)
			}
			if !ok {
				return
			}
			if a.Count != c.wantCount {
				t.Errorf("count %d, want %d", a.Count, c.wantCount)
			}
			if n > c.room || n != readFixed+int(a.Count+3)&^3 {
				t.Errorf("bound %d for a count of %d in a room of %d, want the reply's size within the room", n, a.Count, c.room)
			}
		})
	}
}

// Each stable_how reaches Write as its Stability and the reply says
// UNSTABLE for UNSTABLE and FILE_SYNC for both stable levels, never
// DATA_SYNC echoed; the reply's wcc_data is the file before and after the
// write as the service holds them, its count the bytes written and its
// verifier the service's, and the bytes read back.
func TestWriteStability(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, c := range []struct {
		name      string
		stable    uint32
		committed uint32
	}{
		{"UNSTABLE", unstable, unstable},
		{"DATA_SYNC", dataSync, fileSync},
		{"FILE_SYNC", fileSync, fileSync},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := []byte("hello " + c.name)
			before := g.file(t, h)
			got := g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Offset: 3, Count: uint32(len(data)), Stable: stableHow{How: c.stable}, Data: data}, writeCall)
			after := g.file(t, h)
			v := g.verifier(t, h)
			want := append(words(nfs3OK), wccOf(&before, fattrOf(after, 1, 100, 65534))...)
			want = append(append(want, words(uint32(len(data)), c.committed)...), v[:]...)
			if !bytes.Equal(got, want) {
				t.Errorf("WRITE answered\n%x\nwant\n%x", got, want)
			}
			if back := g.get(t, h, 3, len(data)); !bytes.Equal(back, data) {
				t.Errorf("read back %q, want %q", back, data)
			}
		})
	}
}

// A WRITE whose data runs past its count writes only count bytes; one whose
// data falls short of it is NFS3ERR_INVAL and writes nothing.
func TestWriteCountAgainstData(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Count: 3, Data: []byte("abcdef")}, writeCall)
	if back := g.get(t, h, 0, 10); string(back) != "abc" {
		t.Errorf("a count of 3 over 6 bytes wrote %q, want %q", back, "abc")
	}
	got := g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Offset: 3, Count: 4, Data: []byte("xyz")}, adaptertest.Expect{})
	if want := append(words(nfs3Inval), wccOf(nil, nil)...); !bytes.Equal(got, want) {
		t.Errorf("a count of 4 over 3 bytes answered %x, want %x", got, want)
	}
	if size := g.file(t, h).Size; size != 3 {
		t.Errorf("the refused write left size %d, want 3", size)
	}
}

// A FILE_SYNC WRITE whose sync may have lost it, ErrDelay of DelayCommit, is
// NFS3ERR_JUKEBOX, never success; the client's resent WRITE succeeds and
// reads back.
func TestWriteDelayedCommitIsResent(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	args := &write3Args{File: nfsFH3{Data: h}, Count: 5, Stable: stableHow{How: fileSync}, Data: []byte("hello")}
	g.rn.Faults.Fail(vfs.OpWrite, &vfs.Delay{Cause: vfs.DelayCommit})
	got := g.call(t, procWrite, args, writeCall)
	if want := append(words(nfs3Jukebox), wccOf(nil, nil)...); !bytes.Equal(got, want) {
		t.Errorf("a WRITE whose sync failed answered %x, want %x", got, want)
	}
	got = g.call(t, procWrite, args, writeCall)
	if s := got[:4]; !bytes.Equal(s, words(nfs3OK)) {
		t.Errorf("the resent WRITE answered status %x, want NFS3_OK", s)
	}
	if back := g.get(t, h, 0, 5); string(back) != "hello" {
		t.Errorf("the resent WRITE read back %q, want %q", back, "hello")
	}
}

// After an unstable WRITE, a loss of the file's unstable writes reaches the
// client as a COMMIT that succeeds with a verifier other than the WRITE's,
// never as an error and never as the old verifier; its wcc_data is absent,
// since Commit answers no File.
func TestCommitAfterALossAnswersANewVerifier(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	got := g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Count: 5, Data: []byte("hello")}, writeCall)
	written := got[len(got)-8:]
	f := g.file(t, h)
	g.rn.Mem.Content.Lose(f.Share, f.ID)

	got = g.call(t, procCommit, &commit3Args{File: nfsFH3{Data: h}}, commitCall)
	v := g.verifier(t, h)
	if want := append(append(words(nfs3OK), wccOf(nil, nil)...), v[:]...); !bytes.Equal(got, want) {
		t.Errorf("COMMIT after a loss answered %x, want %x", got, want)
	}
	if bytes.Equal(got[len(got)-8:], written) {
		t.Errorf("COMMIT after a loss answered the WRITE's verifier %x", written)
	}
}

// ErrIO on a COMMIT and on a FILE_SYNC WRITE is NFS3ERR_IO, not the fault.
func TestIOFailuresAreNFS3ErrIO(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	want := append(words(nfs3IO), wccOf(nil, nil)...)
	g.rn.Faults.Fail(vfs.OpCommit, vfs.ErrIO)
	if got := g.call(t, procCommit, &commit3Args{File: nfsFH3{Data: h}}, commitCall); !bytes.Equal(got, want) {
		t.Errorf("a failed COMMIT answered %x, want %x", got, want)
	}
	g.rn.Faults.Fail(vfs.OpWrite, vfs.ErrIO)
	if got := g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Count: 1, Stable: stableHow{How: fileSync}, Data: []byte("x")}, writeCall); !bytes.Equal(got, want) {
		t.Errorf("a failed FILE_SYNC WRITE answered %x, want %x", got, want)
	}
}

// The edges of a 64-bit offset: a WRITE past the largest file is
// NFS3ERR_FBIG and a COMMIT whose range wraps NFS3ERR_INVAL, each with no
// call; a READ at 2^63 makes its one Read, answered no byte and eof, so a
// share that refuses the caller answers its refusal.
func TestOffsetEdges(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	got := g.call(t, procWrite, &write3Args{File: nfsFH3{Data: h}, Offset: math.MaxInt64, Count: 2, Data: []byte("ab")}, adaptertest.Expect{})
	if want := append(words(nfs3FBig), wccOf(nil, nil)...); !bytes.Equal(got, want) {
		t.Errorf("a WRITE at 2^63 - 1 of 2 bytes answered %x, want %x", got, want)
	}
	got = g.call(t, procCommit, &commit3Args{File: nfsFH3{Data: h}, Offset: math.MaxUint64, Count: 2}, adaptertest.Expect{})
	if want := append(words(nfs3Inval), wccOf(nil, nil)...); !bytes.Equal(got, want) {
		t.Errorf("a COMMIT whose range wraps answered %x, want %x", got, want)
	}
	read := &read3Args{File: nfsFH3{Data: h}, Offset: 1 << 63, Count: 10}
	if got := g.call(t, procRead, read, adaptertest.Expect{}); !bytes.Equal(got, readOK(nil, true)) {
		t.Errorf("a READ at 2^63 answered %x, want %x", got, readOK(nil, true))
	}
	g.rn.Faults.Fail(vfs.OpRead, vfs.ErrAccess)
	if got := g.call(t, procRead, read, adaptertest.Expect{}); !bytes.Equal(got, words(nfs3Acces, 0)) {
		t.Errorf("a refused READ at 2^63 answered %x, want %x", got, words(nfs3Acces, 0))
	}
}

// A Read that answers bytes and then a failure of the chunk after them is a
// short read of those bytes, eof false, for ErrUnavailable, ErrCorrupt,
// ErrLost and ErrIO; with no byte, or for any other error, the error.
func TestShortRead(t *testing.T) {
	for _, c := range []struct {
		name    string
		n       int
		err     error
		wantN   int
		wantErr error
	}{
		{"no error", 4, nil, 4, nil},
		{"unavailable after bytes", 4, vfs.ErrUnavailable, 4, nil},
		{"corrupt after bytes", 4, vfs.ErrCorrupt, 4, nil},
		{"lost after bytes", 4, vfs.ErrLost, 4, nil},
		{"io after bytes", 4, vfs.ErrIO, 4, nil},
		{"unavailable, no byte", 0, vfs.ErrUnavailable, 0, vfs.ErrUnavailable},
		{"corrupt, no byte", 0, vfs.ErrCorrupt, 0, vfs.ErrCorrupt},
		{"lost, no byte", 0, vfs.ErrLost, 0, vfs.ErrLost},
		{"io, no byte", 0, vfs.ErrIO, 0, vfs.ErrIO},
		{"access after bytes", 4, vfs.ErrAccess, 0, vfs.ErrAccess},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, eof, err := shortRead(c.n, c.err == nil, c.err)
			if n != c.wantN || !errors.Is(err, c.wantErr) || (c.wantErr == nil) != (err == nil) {
				t.Errorf("shortRead(%d, %v) is %d, %v; want %d, %v", c.n, c.err, n, err, c.wantN, c.wantErr)
			}
			if c.err != nil && eof {
				t.Errorf("shortRead(%d, %v) answered eof", c.n, c.err)
			}
		})
	}
}

// A READ's data reaches the reply as a segment of its own, the buffer Read
// filled, never copied in: the encoded reply is its head, that buffer and
// the padding after it.
func TestReadDataIsItsOwnSegment(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	g.put(t, h, 0, []byte("hello"))
	var b resources.Buf
	if err := (&read3Args{File: nfsFH3{Data: h}, Count: 64}).EncodeWire(wire.VersNFS3, &b); err != nil {
		t.Fatal(err)
	}
	r := &core.Request{Call: g.admin, Version: wire.VersNFS3}
	inv, _, err := g.tab.Ops[procRead].Decode(b.B, wire.VersNFS3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inv.Bound(r, 1<<30); err != nil {
		t.Fatal("Bound refused a room of 1 GiB")
	}
	if err := inv.Call(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	var out resources.Buf
	if err := inv.Encode(&out, wire.VersNFS3); err != nil {
		t.Fatal(err)
	}
	parts := out.AppendBuffers(nil)
	if len(parts) != 3 || string(parts[1]) != "hello" || !bytes.Equal(parts[2], []byte{0, 0, 0}) {
		t.Errorf("READ's reply went out in %d parts %x, want its head, the data hello as its own, and three bytes of padding", len(parts), parts)
	}
}
