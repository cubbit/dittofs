package v4

import (
	"bytes"
	"context"
	"math"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// OP_READ_PLUS (RFC 7862 section 15.10), written from the RFC rather than
// taken from the package.
const codeReadPlus = 68

// readPlusArgsOf is READ_PLUS4args, READ4args' layout: stateid, offset and
// count.
func readPlusArgsOf(stateid []byte, off uint64, count uint32) []byte {
	return readArgsOf(stateid, off, count)
}

// readPlusHead is a READ_PLUS result's head, rpr_eof and the count of
// segments, laid out by hand.
func readPlusHead(eof bool, segments uint32) []byte {
	e := uint32(0)
	if eof {
		e = 1
	}
	return append(opHead(codeReadPlus, statusOK), words(e, segments)...)
}

// dataSegment is a READ_PLUS result of one data segment: data4 at off.
func dataSegment(off uint64, data []byte, eof bool) []byte {
	return slices.Concat(readPlusHead(eof, 1), words(seekForData), u64(off), opaque(data))
}

// holeSegment is a READ_PLUS result of one hole segment: data_info4 of n
// bytes at off.
func holeSegment(off, n uint64, eof bool) []byte {
	return slices.Concat(readPlusHead(eof, 1), words(seekForHole), u64(off), u64(n))
}

// noSegment is a READ_PLUS result of no segment.
func noSegment(eof bool) []byte { return readPlusHead(eof, 0) }

// holed is a file of data, a hole DEALLOCATE made and data, a block each,
// and its bytes.
func holed(t *testing.T, rn *adaptertest.Runner, name string) (vfs.Handle, []byte) {
	t.Helper()
	h := newFile(t, rn, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(3 * block)
	put(t, rn, h, 0, data)
	if _, err := rn.Mem.Deallocate(t.Context(), rn.Mem.Admin(), vfs.Anonymous(h), block, block); err != nil {
		t.Fatalf("Deallocate: %v", err)
	}
	return h, data
}

// A READ_PLUS answers one segment from Seek and Read: data alone is one data
// segment, at end of file when it reaches the size; from inside a hole
// followed by data one hole segment to the data, or to the count, not at end
// of file; from inside data followed by a hole one data segment to the hole;
// from a trailing hole one hole segment to the size at end of file, or to the
// count before it; from the size, or past the largest file, end of file with
// no segment; a count of 0 no segment, not at the end; and zeros WRITE wrote
// are a data segment, never a hole (RFC 7862 section 15.10, RFC 17 section
// 5.2).
func TestReadPlusAnswersOneSegment(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	full := newFile(t, rn, "full", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(3 * block)
	put(t, rn, full, 0, data)
	h, hd := holed(t, rn, "holed")
	tail := newFile(t, rn, "tail", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, tail, 0, pattern(block))
	setFile(t, rn, tail, vfs.Attrs{}.WithSize(2*block))
	zeros := newFile(t, rn, "zeros", vfs.CreateArgs{Kind: vfs.CreateRegular})
	if got := member(t, rn, admin, 2, zeros, codeWrite, writeArgsOf(anonymous, 0, fileSync, make([]byte, block)), writeDue); statusOf(got) != statusOK {
		t.Fatalf("WRITE of zeros answered %x", got)
	}
	for _, c := range []struct {
		name  string
		h     vfs.Handle
		off   uint64
		count uint32
		want  []byte
	}{
		{"data alone", full, 0, 4 * block, dataSegment(0, data, true)},
		{"data past the count", full, 0, 100, dataSegment(0, data[:100], false)},
		{"inside a hole followed by data", h, block + 1, 4 * block, holeSegment(block+1, block-1, false)},
		{"a hole with the data past the count", h, block, 100, holeSegment(block, 100, false)},
		{"inside data followed by a hole", h, 1, 4 * block, dataSegment(1, hd[1:block], false)},
		{"a trailing hole", tail, block + 1, 4 * block, holeSegment(block+1, block-1, true)},
		{"a trailing hole past the count", tail, block, 100, holeSegment(block, 100, false)},
		{"from the size", h, 3 * block, 10, noSegment(true)},
		{"from 2^63", h, 1 << 63, 10, noSegment(true)},
		{"from 2^64 - 1", h, math.MaxUint64, 10, noSegment(true)},
		{"a count of 0", h, 0, 0, noSegment(false)},
		{"zeros written as data", zeros, 0, 4 * block, dataSegment(0, make([]byte, block), true)},
	} {
		if got := member(t, rn, admin, 2, c.h, codeReadPlus, readPlusArgsOf(anonymous, c.off, c.count), adaptertest.Expect{}); !bytes.Equal(got, c.want) {
			t.Errorf("%s: READ_PLUS answered %s, want %s", c.name, short(got), short(c.want))
		}
	}
}

// The data and hole results match those laid out by hand from RFC 7862: a
// file of five bytes of data, and an 8192-byte file of no data, each read for
// 4096 bytes from 0 (RFC 20 section 5.4).
func TestReadPlusAnswersAsRFC7862(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	data := newFile(t, rn, "data", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, data, 0, []byte("hello"))
	hole := newFile(t, rn, "hole", vfs.CreateArgs{Kind: vfs.CreateRegular})
	setFile(t, rn, hole, vfs.Attrs{}.WithSize(2*block))
	for _, c := range []struct {
		golden string
		h      vfs.Handle
	}{
		{"rfc-nfs4-read-plus-data-result", data},
		{"rfc-nfs4-read-plus-hole-result", hole},
	} {
		if got, want := member(t, rn, rn.Mem.Admin(), 2, c.h, codeReadPlus, readPlusArgsOf(anonymous, 0, block), adaptertest.Expect{}), golden(t, c.golden); !bytes.Equal(got, want) {
			t.Errorf("%s: READ_PLUS answered %x, want %x", c.golden, got, want)
		}
	}
}

// seekCall is one Seek's what and limit.
type seekCall struct {
	what  vfs.SeekWhat
	limit int64
}

// seeking is the service with each Seek's what and limit kept, the call
// passed through unchanged.
type seeking struct {
	vfs.Service
	calls []seekCall
}

func (s *seeking) Seek(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, what vfs.SeekWhat, limit int64) (int64, bool, error) {
	s.calls = append(s.calls, seekCall{what, limit})
	return s.Service.Seek(ctx, c, ref, off, what, limit)
}

// Each Seek a READ_PLUS makes carries its count as the limit, so the service
// looks no further than the reply reaches: one for a hole from data, and one
// more for data from a hole (RFC 17 section 3.1).
func TestReadPlusSeeksNoFurtherThanItsCount(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h, _ := holed(t, rn, "f")
	for _, c := range []struct {
		name string
		off  uint64
		want []seekCall
	}{
		{"from data", 0, []seekCall{{vfs.SeekHole, 100}}},
		{"from a hole", block, []seekCall{{vfs.SeekHole, 100}, {vfs.SeekData, 100}}},
	} {
		svc := &seeking{Service: rn.Rec}
		members := Table(&Handlers{VFS: svc}).Ops[wire.ProcCompound].Members
		r := &core.Request{Call: rn.Mem.Admin(), Version: 2, State: &protocol.State{Cur: protocol.Current{FH: h}}}
		if got := nfsharness.Member(t, rn, members, codeReadPlus, r, readPlusArgsOf(anonymous, c.off, 100), adaptertest.Expect{}); statusOf(got) != statusOK {
			t.Fatalf("%s: READ_PLUS answered %x", c.name, got)
		}
		if !slices.Equal(svc.calls, c.want) {
			t.Errorf("%s: READ_PLUS of 100 bytes made the Seeks %+v, want %+v", c.name, svc.calls, c.want)
		}
	}
}

// READ_PLUS's Bound is READ's clamp over a reply whose fixed bytes count one
// data segment's header, rpr_eof, the count of segments, rpc_content,
// d_offset and d_data's length: the count held to room past them, and to the
// session's grant where SEQUENCE set the budget, in whole XDR units; a room
// that cannot hold one byte is not ok. The table's row clamps its own reply,
// so the budget is cleared after it (RFC 21 section 2.3, RFC 20 sections 4.3
// and 4.7).
func TestReadPlusBoundClampsToRoomAndSession(t *testing.T) {
	const fixed = wire.XDRUnit + wire.XDRUnit + wire.XDRUnit + wire.XDRHyper + wire.XDRUnit
	if readPlusFixed != fixed {
		t.Fatalf("readPlusFixed is %d, want %d: eof, a count, a data_content4, an offset and a length", readPlusFixed, fixed)
	}
	for _, c := range []struct {
		name      string
		count     uint32
		room      int
		grant     int // set with Budgeted where not 0
		wantCount uint32
		wantBound int
		wantOK    bool
	}{
		{"1 MiB of room", 1 << 20, fixed + 1<<20, 0, 1 << 20, fixed + 1<<20, true},
		{"room for 1001 bytes", 4096, fixed + 1001, 0, 1000, fixed + 1000, true},
		{"a grant of 512 KiB in 1 MiB of room", 1 << 20, wire.MaxRecord, 512 << 10, uint32(512<<10 - fixed), 512 << 10, true},
		{"room for 3 bytes", 4096, fixed + 3, 0, 0, 0, false},
		{"a count of 0", 0, fixed, 0, 0, fixed, true},
	} {
		st := &protocol.State{Grant: c.grant, Budgeted: c.grant > 0}
		a := readArgs{Count: c.count}
		n, ok := readPlusBound(&core.Request{Version: 2, State: st}, &a, c.room)
		if ok != c.wantOK || ok && (a.Count != c.wantCount || n != c.wantBound) {
			t.Errorf("%s: count %d, bound %d, ok %v; want %d, %d, %v", c.name, a.Count, n, ok, c.wantCount, c.wantBound, c.wantOK)
		}
	}
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	inv, _, err := members.Ops[codeReadPlus].Decode(readPlusArgsOf(anonymous, 0, block), 2)
	if err != nil {
		t.Fatal(err)
	}
	st := &protocol.State{Grant: 512 << 10, MaxReply: 64, Budgeted: true}
	if n, err := inv.Bound(&core.Request{Version: 2, State: st}, wire.MaxRecord); err != nil || n != fixed+block {
		t.Fatalf("the table's READ_PLUS of %d bytes past a budget of 64 is bound %d, %v; want %d, held to the grant alone", block, n, err, fixed+block)
	}
	if st.Budgeted || st.MaxReply != 64 {
		t.Errorf("after READ_PLUS, Budgeted %v and MaxReply %d; want the budget cleared, undebited", st.Budgeted, st.MaxReply)
	}
}

// A Read torn after 100 bytes by ErrUnavailable, ErrCorrupt, ErrLost or ErrIO
// answers those 100 bytes as a data segment, not at end of file, and the next
// READ_PLUS from there meets the error, NFS4ERR_DELAY for ErrUnavailable and
// NFS4ERR_IO for the others, never zeros for the bytes that failed; torn by
// any other error, the error (RFC 21 section 11.5, RFC 17 section 5.2).
func TestATornReadPlusIsAShortRead(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(300)
	put(t, rn, h, 0, data)
	for _, c := range []struct {
		err    error
		status uint32
		short  bool
	}{
		{vfs.ErrUnavailable, statusDelay, true},
		{vfs.ErrCorrupt, statusIO, true},
		{vfs.ErrLost, statusIO, true},
		{vfs.ErrIO, statusIO, true},
		{vfs.ErrAccess, statusAccess, false},
	} {
		rn.Faults.Tear(vfs.OpRead, 100, c.err)
		got := member(t, rn, rn.Mem.Admin(), 2, h, codeReadPlus, readPlusArgsOf(anonymous, 0, 300), adaptertest.Expect{})
		want := opHead(codeReadPlus, c.status)
		if c.short {
			want = dataSegment(0, data[:100], false)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("a Read torn after 100 bytes by %v answered %s, want %s", c.err, short(got), short(want))
		}
		rn.Faults.Tear(vfs.OpRead, 0, c.err)
		if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeReadPlus, readPlusArgsOf(anonymous, 100, 200), adaptertest.Expect{}), opHead(codeReadPlus, c.status); !bytes.Equal(got, want) {
			t.Errorf("the next READ_PLUS, its Read failing by %v, answered %x, want %x", c.err, got, want)
		}
	}
}

// A READ_PLUS's data reaches the reply as a segment of its own, lent and
// never copied in: the reply is its head and the data segment's, the very
// buffer Read filled, and the padding after it (RFC 20 section 5.3).
func TestReadPlusDataIsItsOwnSegment(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, h, 0, []byte("hello"))
	svc := &filling{Service: rn.Rec}
	members := Table(&Handlers{VFS: svc}).Ops[wire.ProcCompound].Members
	r := &core.Request{Call: rn.Mem.Admin(), Version: 2, State: &protocol.State{Cur: protocol.Current{FH: h}}}
	inv, _, err := members.Ops[codeReadPlus].Decode(readPlusArgsOf(anonymous, 0, 64), 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inv.Bound(r, 1<<30); err != nil {
		t.Fatalf("Bound refused a room of 1 GiB: %v", err)
	}
	if err := inv.Call(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	var out resources.Buf
	if err := inv.Encode(&out, 2); err != nil {
		t.Fatal(err)
	}
	parts := out.AppendBuffers(nil)
	head := slices.Concat(words(1, 1, seekForData), u64(0), words(5))
	if len(parts) != 3 || !bytes.Equal(parts[0], head) || string(parts[1]) != "hello" || !bytes.Equal(parts[2], []byte{0, 0, 0}) {
		t.Fatalf("READ_PLUS's reply went out in %d parts %x, want %x, the data hello as its own, and three bytes of padding", len(parts), parts, head)
	}
	if len(svc.dst) == 0 || &parts[1][0] != &svc.dst[0] {
		t.Error("READ_PLUS's data is not the buffer Read filled: it was copied")
	}
}

// READ_PLUS is made as the caller on the current filehandle: alice, whom the
// share grants read and write, is refused NFS4ERR_ACCESS on the
// administrator's 0600 file, which a READ_PLUS by the administrator reads.
func TestReadPlusJudgesTheCaller(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	put(t, rn, h, 0, []byte("data"))
	args := readPlusArgsOf(anonymous, 0, block)
	if got, want := member(t, rn, alice, 2, h, codeReadPlus, args, adaptertest.Expect{}), opHead(codeReadPlus, statusAccess); !bytes.Equal(got, want) {
		t.Errorf("alice's READ_PLUS answered %x, want %x", got, want)
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeReadPlus, args, adaptertest.Expect{}), dataSegment(0, []byte("data"), true); !bytes.Equal(got, want) {
		t.Errorf("the administrator's READ_PLUS answered %x, want %x", got, want)
	}
}

// The round trips READ_PLUS and READ take to read a 64 MiB file whole, on a
// file of 64 KiB data runs between 4 KiB holes and on one of 1 MiB data runs
// between 1 MiB holes, reported as replies per MiB: the measure that says
// when READ_PLUS's one segment a reply should become a list of segments.
func BenchmarkReadPlusRoundTrips(b *testing.B) {
	const (
		fileSize = 64 << 20
		count    = transferSize
	)
	mem := memory.NewTB(b)
	faults := vfstest.Faults(mem)
	rn := &adaptertest.Runner{Mem: mem, Faults: faults, Rec: vfstest.RecordMutations(faults)}
	admin := mem.Admin()
	members := Table(&Handlers{VFS: rn.Rec}).Ops[wire.ProcCompound].Members
	for _, shape := range []struct {
		name       string
		data, hole int64
	}{
		{"64KiB-data-4KiB-holes", 64 << 10, 4 << 10},
		{"1MiB-data-1MiB-holes", 1 << 20, 1 << 20},
	} {
		made, err := mem.Create(b.Context(), admin, mem.Store.Root, []byte(shape.name), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if err != nil {
			b.Fatal(err)
		}
		h, run := made.Handle, pattern(int(shape.data))
		for off := int64(0); off < fileSize; off += shape.data + shape.hole {
			if _, err := mem.Write(b.Context(), admin, vfs.Anonymous(h), off, run, vfs.Unstable); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := mem.SetAttr(b.Context(), admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(fileSize)}); err != nil {
			b.Fatal(err)
		}
		for _, op := range []struct {
			name string
			code uint32
		}{
			{"READ_PLUS", codeReadPlus},
			{"READ", codeRead},
		} {
			b.Run(shape.name+"/"+op.name, func(b *testing.B) {
				replies := 0
				for b.Loop() {
					for off := uint64(0); off < fileSize; replies++ {
						r := &core.Request{Call: admin, Version: 2, State: &protocol.State{Cur: protocol.Current{FH: h}}}
						got := nfsharness.Member(b, rn, members, op.code, r, readArgsOf(anonymous, off, count), adaptertest.Expect{})
						off += replyBytes(b, op.code, got)
					}
				}
				b.ReportMetric(float64(replies)/float64(b.N)/(fileSize>>20), "replies/MiB")
			})
		}
	}
}

// replyBytes is how far a READ's or READ_PLUS's result moves the reader: its
// data's length, or its one segment's.
func replyBytes(b *testing.B, code uint32, res []byte) uint64 {
	const (
		head      = 2 * wire.XDRUnit                         // the operation code and the status
		lenAt     = head + wire.XDRUnit                      // READ's data length, or the count of segments, past the eof
		contentAt = lenAt + wire.XDRUnit                     // a READ_PLUS segment's rpc_content
		armLenAt  = contentAt + wire.XDRUnit + wire.XDRHyper // d_data's length or di_length, past the segment's offset
	)
	word := func(at int) uint64 {
		return uint64(res[at])<<24 | uint64(res[at+1])<<16 | uint64(res[at+2])<<8 | uint64(res[at+3])
	}
	if statusOf(res) != statusOK {
		b.Fatalf("operation %d answered %x", code, res[:head])
	}
	if code == codeRead {
		return word(lenAt)
	}
	if word(lenAt) != 1 {
		b.Fatalf("READ_PLUS answered %d segments before the end", word(lenAt))
	}
	if word(contentAt) == seekForHole {
		return word(armLenAt)<<32 | word(armLenAt+wire.XDRUnit)
	}
	return word(armLenAt)
}

// racing is the service with one write made through mem after its nth Seek
// answers: a write that lands between the calls one READ_PLUS makes.
type racing struct {
	vfs.Service
	mem   *memory.Service
	h     vfs.Handle
	nth   int
	at    int64
	data  []byte
	seeks int
	err   error
}

func (s *racing) Seek(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, what vfs.SeekWhat, limit int64) (int64, bool, error) {
	pos, eof, err := s.Service.Seek(ctx, c, ref, off, what, limit)
	if s.seeks++; s.seeks == s.nth {
		_, s.err = s.mem.Write(ctx, s.mem.Admin(), vfs.Anonymous(s.h), s.at, s.data, vfs.FileSync)
	}
	return pos, eof, err
}

// A write landing in a hole while a READ_PLUS answers it is answered as data,
// never as a hole over bytes no longer zero: written at the offset after the
// first Seek, so the second finds data there, it is one data segment from the
// offset to the count, never a hole of no byte; written inside the hole after
// the second Seek, it is the data segment the hole's Read filled (RFC 7862
// section 15.10).
func TestReadPlusAnswersAWriteRacingIntoTheHole(t *testing.T) {
	const count = 100
	rn := adaptertest.NewRunner(t)
	x := []byte("xyz")
	for _, c := range []struct {
		name string
		nth  int
		at   int64
		want []byte
	}{
		{"at the offset, between the Seeks", 1, block, slices.Concat(x, make([]byte, count-len(x)))},
		{"inside the hole, after the Seeks", 2, block + 10, slices.Concat(make([]byte, 10), x, make([]byte, count-10-len(x)))},
	} {
		h, _ := holed(t, rn, c.name)
		svc := &racing{Service: rn.Rec, mem: rn.Mem, h: h, nth: c.nth, at: c.at, data: x}
		members := Table(&Handlers{VFS: svc}).Ops[wire.ProcCompound].Members
		r := &core.Request{Call: rn.Mem.Admin(), Version: 2, State: &protocol.State{Cur: protocol.Current{FH: h}}}
		got := nfsharness.Member(t, rn, members, codeReadPlus, r, readPlusArgsOf(anonymous, block, count), adaptertest.Expect{})
		if svc.err != nil {
			t.Fatalf("%s: the racing write: %v", c.name, svc.err)
		}
		if want := dataSegment(block, c.want, false); !bytes.Equal(got, want) {
			t.Errorf("%s: READ_PLUS answered %s, want %s", c.name, short(got), short(want))
		}
	}
}

// smbHoled is holed's file, mode 0666 so alice may open it, and alice's SMB
// call.
func smbHoled(t *testing.T, rn *adaptertest.Runner) (vfs.Handle, []byte, vfs.Call) {
	t.Helper()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	data := pattern(3 * block)
	put(t, rn, h, 0, data)
	if _, err := rn.Mem.Deallocate(t.Context(), rn.Mem.Admin(), vfs.Anonymous(h), block, block); err != nil {
		t.Fatalf("Deallocate: %v", err)
	}
	return h, data, smbClientAs(t, rn, grantedUser(t, rn))
}

// A hole another owner holds a mandatory lock over is refused NFS4ERR_LOCKED
// by READ_PLUS as by READ, since the hole is read before it is answered; the
// data before the lock is served (RFC 7862 section 15.10, RFC 17 section 5.2).
func TestReadPlusOfALockedHoleIsLocked(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h, data, alice := smbHoled(t, rn)
	owner := vfs.LockOwner{Client: alice.Client, Name: []byte("pc"), Stack: true}
	open, err := rn.Mem.Open(t.Context(), alice, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData, Owner: owner})
	if err != nil {
		t.Fatalf("alice's SMB open: %v", err)
	}
	if _, err := rn.Mem.Lock(t.Context(), alice, open.Ref, vfs.LockReq{
		Owner:  owner,
		Ranges: []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: block, Length: block}, Exclusive: true}},
	}); err != nil {
		t.Fatalf("alice's Lock of the hole: %v", err)
	}
	admin := rn.Mem.Admin()
	if got, want := member(t, rn, admin, 2, h, codeRead, readArgsOf(anonymous, block, 100), adaptertest.Expect{}), opHead(codeRead, statusLocked); !bytes.Equal(got, want) {
		t.Errorf("READ of the locked hole answered %s, want %x", short(got), want)
	}
	if got, want := member(t, rn, admin, 2, h, codeReadPlus, readPlusArgsOf(anonymous, block, 100), adaptertest.Expect{}), opHead(codeReadPlus, statusLocked); !bytes.Equal(got, want) {
		t.Errorf("READ_PLUS of the locked hole answered %s, want %x", short(got), want)
	}
	if got, want := member(t, rn, admin, 2, h, codeReadPlus, readPlusArgsOf(anonymous, 0, 100), adaptertest.Expect{}), dataSegment(0, data[:100], false); !bytes.Equal(got, want) {
		t.Errorf("READ_PLUS of the data before the lock answered %s, want %s", short(got), short(want))
	}
}

// A hole of a file another client caches writes for is recalled by
// READ_PLUS as by READ, each NFS4ERR_DELAY while the recall is out, since the
// hole is read before it is answered (RFC 7862 section 15.10, RFC 17 section
// 5.2).
func TestReadPlusOfAHoleRecallsAWriteGrant(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h, _, alice := smbHoled(t, rn)
	r, err := rn.Mem.Open(t.Context(), alice, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData,
		Want: vfs.GrantRead | vfs.GrantWrite, Owner: vfs.LockOwner{Client: alice.Client, Name: []byte("pc"), Stack: true}})
	if err != nil || r.Grant == nil {
		t.Fatalf("alice's SMB open asking read and write caching answered %+v, %v", r.Grant, err)
	}
	admin := rn.Mem.Admin()
	if got, want := member(t, rn, admin, 2, h, codeRead, readArgsOf(anonymous, block, 100), adaptertest.Expect{}), opHead(codeRead, statusDelay); !bytes.Equal(got, want) {
		t.Errorf("READ of the cached hole answered %s, want %x", short(got), want)
	}
	if got, want := member(t, rn, admin, 2, h, codeReadPlus, readPlusArgsOf(anonymous, block, 100), adaptertest.Expect{}), opHead(codeReadPlus, statusDelay); !bytes.Equal(got, want) {
		t.Errorf("READ_PLUS of the cached hole answered %s, want %x", short(got), want)
	}
}
