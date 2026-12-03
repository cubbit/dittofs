package v4

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The operation codes, statuses and data_content4 values the SEEK and
// DEALLOCATE tests read, written from RFC 7862 sections 11.1, 15.4 and 15.11
// and RFC 8881 section 15.1 rather than taken from the package or from wire.
const (
	codeDeallocate = 62
	codeSeek       = 69

	statusNXIO         = 6
	statusUnionNotSupp = 10090

	seekForData = 0 // NFS4_CONTENT_DATA
	seekForHole = 1 // NFS4_CONTENT_HOLE

	block = 4096 // the unit the files here are laid out in
)

// deallocateDue is a DEALLOCATE due its one Deallocate.
var deallocateDue = adaptertest.Expect{Call: vfs.OpDeallocate}

// seekArgsOf is SEEK4args: stateid, offset and data_content4.
func seekArgsOf(stateid []byte, off uint64, what uint32) []byte {
	return append(append(bytes.Clone(stateid), u64(off)...), words(what)...)
}

// deallocateArgsOf is DEALLOCATE4args: stateid, offset and length.
func deallocateArgsOf(stateid []byte, off, n uint64) []byte {
	return append(append(bytes.Clone(stateid), u64(off)...), u64(n)...)
}

// seekOK is a SEEK's result laid out by hand: its head, sr_eof and sr_offset.
func seekOK(off uint64, eof bool) []byte {
	e := uint32(0)
	if eof {
		e = 1
	}
	return append(append(opHead(codeSeek, statusOK), words(e)...), u64(off)...)
}

// wantFile checks that a READ of all of h at NFSv4.2 answers want, at end of
// file.
func wantFile(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, want []byte) {
	t.Helper()
	got := member(t, rn, rn.Mem.Admin(), 2, h, codeRead, readArgsOf(anonymous, 0, uint32(len(want)+block)), adaptertest.Expect{})
	if !bytes.Equal(got, readOK(want, true)) {
		t.Errorf("READ of the file answered %s, want %s", short(got), short(readOK(want, true)))
	}
}

// smbClientAs is c as an SMB client connected on rn's service, made on the
// service directly, as the SMB adapter makes its opens.
func smbClientAs(t *testing.T, rn *adaptertest.Runner, c vfs.Call) vfs.Call {
	t.Helper()
	var proto vfs.Protocol
	var recovery vfs.RecoveryKind
	if err := proto.UnmarshalText([]byte("smb")); err != nil {
		t.Fatal(err)
	}
	if err := recovery.UnmarshalText([]byte("reconnect")); err != nil {
		t.Fatal(err)
	}
	c.Caps = vfs.SMBCaps
	c.Session = vfs.SessionRef{ID: 1}
	id, _, err := rn.Mem.Connect(t.Context(), c, vfs.ClientInfo{Protocol: proto, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: recovery}, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("the SMB client's Connect: %v", err)
	}
	c.Client = id
	return c
}

// On a file of data, a hole DEALLOCATE made and data, SEEK finds each from
// the other, never at end of file; in the last data a hole is the size at end
// of file, and so is data in a trailing hole; from the size SEEK is
// NFS4ERR_NXIO. READ answers the hole as zeros, the data around it unchanged
// (RFC 7862 sections 15.4.3 and 15.11.3, RFC 17 section 5.2).
func TestSeekFindsTheHoleDeallocateMade(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(3 * block)
	put(t, rn, h, 0, data)
	if got := member(t, rn, admin, 2, h, codeDeallocate, deallocateArgsOf(anonymous, block, block), deallocateDue); !bytes.Equal(got, opHead(codeDeallocate, statusOK)) {
		t.Fatalf("DEALLOCATE answered %x, want %x", got, opHead(codeDeallocate, statusOK))
	}
	wantFile(t, rn, h, slices.Concat(data[:block], make([]byte, block), data[2*block:]))
	tail := newFile(t, rn, "tail", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, tail, 0, pattern(block))
	setFile(t, rn, tail, vfs.Attrs{}.WithSize(2*block))
	for _, c := range []struct {
		name string
		h    vfs.Handle
		off  uint64
		what uint32
		want []byte
	}{
		{"data from the hole", h, block + 1, seekForData, seekOK(2*block, false)},
		{"a hole from the first data", h, 1, seekForHole, seekOK(block, false)},
		{"a hole from the hole", h, block, seekForHole, seekOK(block, false)},
		{"a hole inside the last data", h, 2*block + 1, seekForHole, seekOK(3*block, true)},
		{"data in a trailing hole", tail, block + 1, seekForData, seekOK(2*block, true)},
		{"data from the size", h, 3 * block, seekForData, opHead(codeSeek, statusNXIO)},
		{"a hole from the size", h, 3 * block, seekForHole, opHead(codeSeek, statusNXIO)},
	} {
		if got := member(t, rn, admin, 2, c.h, codeSeek, seekArgsOf(anonymous, c.off, c.what), adaptertest.Expect{}); !bytes.Equal(got, c.want) {
			t.Errorf("%s: SEEK answered %x, want %x", c.name, got, c.want)
		}
	}
}

// Zeros WRITE wrote stay data: a file of them holds no hole before its end,
// so SEEK for a hole answers its size at end of file, and for data its first
// byte (RFC 17 section 5.2: no adapter derives a hole from the bytes).
func TestSeekReadsZerosWrittenAsData(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "zeros", vfs.CreateArgs{Kind: vfs.CreateRegular})
	if got := member(t, rn, rn.Mem.Admin(), 2, h, codeWrite, writeArgsOf(anonymous, 0, fileSync, make([]byte, 2*block)), writeDue); statusOf(got) != statusOK {
		t.Fatalf("WRITE of zeros answered %x", got)
	}
	for _, c := range []struct {
		what uint32
		want []byte
	}{
		{seekForHole, seekOK(2*block, true)},
		{seekForData, seekOK(0, false)},
	} {
		if got := member(t, rn, rn.Mem.Admin(), 2, h, codeSeek, seekArgsOf(anonymous, 0, c.what), adaptertest.Expect{}); !bytes.Equal(got, c.want) {
			t.Errorf("SEEK for %d answered %x, want %x", c.what, got, c.want)
		}
	}
}

// A DEALLOCATE of no byte reaches Deallocate once and changes nothing: the
// file's version, size and bytes are as they were.
func TestDeallocateOfNoByteChangesNothing(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(block)
	put(t, rn, h, 0, data)
	before := file(t, rn, h)
	if got := member(t, rn, rn.Mem.Admin(), 2, h, codeDeallocate, deallocateArgsOf(anonymous, 0, 0), deallocateDue); !bytes.Equal(got, opHead(codeDeallocate, statusOK)) {
		t.Errorf("DEALLOCATE answered %x, want %x", got, opHead(codeDeallocate, statusOK))
	}
	if after := file(t, rn, h); after.Version != before.Version || after.Size != before.Size {
		t.Errorf("the file is at version %v, size %d; want %v, %d as before", after.Version, after.Size, before.Version, before.Size)
	}
	wantFile(t, rn, h, data)
}

// A DEALLOCATE whose range runs past the file's end leaves the size where it
// was, as a deallocate, unlike a write past the size, grows none (RFC 6
// section 3.5), and moves change forward: GETATTR answers both, and READ
// answers the hole as zeros up to the size (RFC 7862 section 15.4.3, RFC 21
// section 8.1).
func TestDeallocatePastTheEndKeepsTheSize(t *testing.T) {
	const bitChange = 3 // change (RFC 8881 section 5.6)
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(2 * block)
	put(t, rn, h, 0, data)
	// change is GETATTR's change, checked to be the file's Version, beside a
	// size checked to be the data's length.
	change := func() uint64 {
		t.Helper()
		version := file(t, rn, h).Version.Counter()
		want := attrsResult([]int{bitChange, bitSize}, hyper(version), hyper(uint64(len(data))))
		if got := getattr(t, rn, admin, 2, h, bitChange, bitSize); !bytes.Equal(got, want) {
			t.Fatalf("GETATTR of change and size answered %x, want change %d and size %d, %x", got, version, len(data), want)
		}
		return version
	}
	before := change()
	if got := member(t, rn, admin, 2, h, codeDeallocate, deallocateArgsOf(anonymous, block, 4*block), deallocateDue); !bytes.Equal(got, opHead(codeDeallocate, statusOK)) {
		t.Fatalf("DEALLOCATE answered %x, want %x", got, opHead(codeDeallocate, statusOK))
	}
	if after := change(); after <= before {
		t.Errorf("change is %d after the DEALLOCATE, from %d: want it moved forward", after, before)
	}
	wantFile(t, rn, h, slices.Concat(data[:block], make([]byte, block)))
}

// Offsets and lengths are 64-bit unsigned on the wire and never reach the
// service as a negative int64: SEEK from 2^63 or 2^64 - 1 is sought from the
// largest offset, past the end, and answered NFS4ERR_NXIO, where a negative
// offset would draw the service's range refusal, NFS4ERR_INVAL; DEALLOCATE
// from 2^63, or of 1 or 2 bytes from 2^63 - 1, is NFS4ERR_FBIG with no call,
// while one of no byte from 2^63 - 1 reaches Deallocate (RFC 7862 sections
// 15.4.3 and 15.11.3, RFC 8881 section 15.1.4.4).
func TestSeekAndDeallocatePastTheLargestFile(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(block)
	put(t, rn, h, 0, data)
	for _, off := range []uint64{1 << 63, math.MaxUint64} {
		for _, what := range []uint32{seekForData, seekForHole} {
			if got, want := member(t, rn, admin, 2, h, codeSeek, seekArgsOf(anonymous, off, what), adaptertest.Expect{}), opHead(codeSeek, statusNXIO); !bytes.Equal(got, want) {
				t.Errorf("SEEK for %d from %d answered %x, want %x", what, off, got, want)
			}
		}
	}
	for _, c := range []struct {
		name   string
		off, n uint64
		want   uint32
		due    adaptertest.Expect
	}{
		{"from 2^63", 1 << 63, 0, statusFBig, adaptertest.Expect{}},
		{"1 byte from 2^63 - 1", math.MaxInt64, 1, statusFBig, adaptertest.Expect{}},
		{"2 bytes from 2^63 - 1", math.MaxInt64, 2, statusFBig, adaptertest.Expect{}},
		{"the largest length from 1", 1, math.MaxUint64, statusFBig, adaptertest.Expect{}},
		{"no byte from 2^63 - 1", math.MaxInt64, 0, statusOK, deallocateDue},
	} {
		if got := member(t, rn, admin, 2, h, codeDeallocate, deallocateArgsOf(anonymous, c.off, c.n), c.due); !bytes.Equal(got, opHead(codeDeallocate, c.want)) {
			t.Errorf("DEALLOCATE %s answered %x, want %x", c.name, got, opHead(codeDeallocate, c.want))
		}
	}
	wantFile(t, rn, h, data)
}

// wireRange answers a range within the largest file as itself and refuses
// one whose offset, or whose end computed without wrapping, passes 2^63 - 1.
func TestWireRangeRefusesPastTheLargestFile(t *testing.T) {
	for _, c := range []struct {
		off, n    uint64
		wantOff   int64
		wantN     int64
		wantFound bool
	}{
		{0, 0, 0, 0, true},
		{math.MaxInt64, 0, math.MaxInt64, 0, true},
		{1, math.MaxInt64 - 1, 1, math.MaxInt64 - 1, true},
		{math.MaxInt64, 1, 0, 0, false},
		{1 << 63, 0, 0, 0, false},
		{1, math.MaxInt64, 0, 0, false},
		{math.MaxUint64, math.MaxUint64, 0, 0, false},
		{1 << 63, 1 << 63, 0, 0, false},  // a sum that wraps to 0
		{1, math.MaxUint64, 0, 0, false}, // likewise, from an offset within the file
	} {
		off, n, ok := wireRange(c.off, c.n)
		if ok != c.wantFound || ok && (off != c.wantOff || n != c.wantN) {
			t.Errorf("wireRange(%d, %d) = %d, %d, %v; want %d, %d, %v", c.off, c.n, off, n, ok, c.wantOff, c.wantN, c.wantFound)
		}
	}
}

// Every data_content4 from 0 to 3 is answered: NFS4_CONTENT_DATA and
// NFS4_CONTENT_HOLE reach Seek as data and a hole, and any other value is
// NFS4ERR_UNION_NOTSUPP with no call, never a default (RFC 7862 section
// 11.2, RFC 21 section 12's N26).
func TestSeekWhatIsTotal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, h, block, pattern(block)) // a hole, then data
	for _, c := range []struct {
		what uint32
		want []byte
	}{
		{0, seekOK(block, false)},
		{1, seekOK(0, false)},
		{2, opHead(codeSeek, statusUnionNotSupp)},
		{3, opHead(codeSeek, statusUnionNotSupp)},
	} {
		args := seekArgsOf(anonymous, 0, c.what)
		if got := member(t, rn, rn.Mem.Admin(), 2, h, codeSeek, args, adaptertest.Expect{}); !bytes.Equal(got, c.want) {
			t.Errorf("SEEK of data_content4 %d answered %x, want %x", c.what, got, c.want)
		}
		if _, called := probed(t, rn, 2, h, codeSeek, args, vfs.OpSeek); called != (statusOf(c.want) == statusOK) {
			t.Errorf("SEEK of data_content4 %d called Seek %v, want %v", c.what, called, !called)
		}
	}
}

// SEEK reads its stateid before its data_content4, as the reference server
// does, and DEALLOCATE its range before its stateid, as WRITE does: a special
// other beside another seqid is NFS4ERR_BAD_STATEID for a SEEK of data, and
// one no state's type tag names, other all ones beside seqid 0, is
// NFS4ERR_BAD_STATEID beside data_content4 2 too, each with no call; that
// stateid beside a range ending past 2^64 is NFS4ERR_FBIG. A stateid this
// server never issued reaches Seek, which answers it NFS4ERR_BAD_STATEID.
// What the anonymous stateid admits is judged by the call alone, which
// data_content4 2 never reaches, so a caller the file refuses is
// NFS4ERR_UNION_NOTSUPP there and NFS4ERR_ACCESS for data (RFC 8881 section
// 8.2.3, RFC 21 section 5.2).
func TestSeekAndDeallocateOrderTheirRefusals(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	put(t, rn, h, 0, pattern(block))
	for _, c := range []struct {
		name string
		code uint32
		args []byte
		op   vfs.Op
		want uint32
	}{
		{"SEEK of data under a special other beside another seqid", codeSeek, seekArgsOf(stateid(2, 0), 0, seekForData), vfs.OpSeek, statusBadStateid},
		{"SEEK of data_content4 2 under a tag no state names", codeSeek, seekArgsOf(stateid(0, 0xff), 0, 2), vfs.OpSeek, statusBadStateid},
		{"DEALLOCATE past 2^64 under a tag no state names", codeDeallocate, deallocateArgsOf(stateid(0, 0xff), math.MaxUint64, 2), vfs.OpDeallocate, statusFBig},
	} {
		if got, called := probed(t, rn, 2, h, c.code, c.args, c.op); called || !bytes.Equal(got, opHead(c.code, c.want)) {
			t.Errorf("%s answered %x, called %v; want %x and no call", c.name, got, called, opHead(c.code, c.want))
		}
	}
	unissued := seekArgsOf(stateid(1, 0x5a), 0, seekForData)
	if _, called := probed(t, rn, 2, h, codeSeek, unissued, vfs.OpSeek); !called {
		t.Error("SEEK of data under a stateid never issued made no Seek call")
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeSeek, unissued, adaptertest.Expect{}), opHead(codeSeek, statusBadStateid); !bytes.Equal(got, want) {
		t.Errorf("SEEK of data under a stateid never issued answered %x, want %x", got, want)
	}
	alice := grantedUser(t, rn)
	for _, c := range []struct {
		what uint32
		want uint32
	}{
		{2, statusUnionNotSupp},
		{seekForData, statusAccess},
	} {
		if got, want := member(t, rn, alice, 2, h, codeSeek, seekArgsOf(anonymous, 0, c.what), adaptertest.Expect{}), opHead(codeSeek, c.want); !bytes.Equal(got, want) {
			t.Errorf("alice's anonymous SEEK of data_content4 %d answered %x, want %x", c.what, got, want)
		}
	}
}

// SEEK and DEALLOCATE are made as the caller on the current filehandle
// through the open their stateid names: alice, whom the share grants read and
// write, is refused NFS4ERR_ACCESS on the administrator's 0600 file by both,
// which leaves its bytes as they were; only the all-zeros stateid reaches the
// call for DEALLOCATE, all ones being refused NFS4ERR_BAD_STATEID as for any
// change of data (RFC 8881 section 8.2.3).
func TestSeekAndDeallocateJudgeTheCaller(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	data := pattern(block)
	put(t, rn, h, 0, data)
	if got, want := member(t, rn, alice, 2, h, codeSeek, seekArgsOf(anonymous, 0, seekForHole), adaptertest.Expect{}), opHead(codeSeek, statusAccess); !bytes.Equal(got, want) {
		t.Errorf("alice's SEEK answered %x, want %x", got, want)
	}
	if got, want := member(t, rn, alice, 2, h, codeDeallocate, deallocateArgsOf(anonymous, 0, block), deallocateDue), opHead(codeDeallocate, statusAccess); !bytes.Equal(got, want) {
		t.Errorf("alice's DEALLOCATE answered %x, want %x", got, want)
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeDeallocate, deallocateArgsOf(bypass, 0, block), adaptertest.Expect{}), opHead(codeDeallocate, statusBadStateid); !bytes.Equal(got, want) {
		t.Errorf("DEALLOCATE under all ones answered %x, want %x", got, want)
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeSeek, seekArgsOf(bypass, 0, seekForHole), adaptertest.Expect{}), seekOK(block, true); !bytes.Equal(got, want) {
		t.Errorf("SEEK under all ones answered %x, want %x", got, want)
	}
	wantFile(t, rn, h, data)
}

// An SMB open denying read and write refuses another client's anonymous SEEK,
// a read of no byte, its READ_PLUS and its DEALLOCATE, a write, each
// NFS4ERR_LOCKED, which RFC 7862 section 11.2 lists for each, and the file is unchanged (RFC 17
// section 5.2, RFC 21 section 11.5).
func TestSeekAndDeallocateUnderAnSMBDenyMode(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	data := pattern(block)
	put(t, rn, h, 0, data)
	alice := grantedUser(t, rn)
	open, err := rn.Mem.Open(t.Context(), smbClientAs(t, rn, alice), vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Deny: vfs.ReadData | vfs.WriteData})
	if err != nil {
		t.Fatalf("alice's SMB open denying read and write: %v", err)
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeSeek, seekArgsOf(anonymous, 0, seekForHole), adaptertest.Expect{}), opHead(codeSeek, statusLocked); !bytes.Equal(got, want) {
		t.Errorf("SEEK under the deny mode answered %x, want %x", got, want)
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeDeallocate, deallocateArgsOf(anonymous, 0, block), deallocateDue), opHead(codeDeallocate, statusLocked); !bytes.Equal(got, want) {
		t.Errorf("DEALLOCATE under the deny mode answered %x, want %x", got, want)
	}
	if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeReadPlus, readPlusArgsOf(anonymous, 0, block), adaptertest.Expect{}), opHead(codeReadPlus, statusLocked); !bytes.Equal(got, want) {
		t.Errorf("READ_PLUS under the deny mode answered %x, want %x", got, want)
	}
	if _, err := rn.Mem.Close(t.Context(), smbClientAs(t, rn, alice), open.Ref, vfs.Seqs{}); err != nil {
		t.Fatalf("alice's SMB close: %v", err)
	}
	wantFile(t, rn, h, data)
}

// SEEK, DEALLOCATE and READ_PLUS of a file that holds no content, made
// through the service: DEALLOCATE is NFS4ERR_WRONG_TYPE for a symbolic link, a FIFO and a
// directory alike, as RFC 7862 section 15.4.3 requires of anything but a
// regular file, while SEEK and READ_PLUS answer their valid errors,
// NFS4ERR_SYMLINK, NFS4ERR_WRONG_TYPE and NFS4ERR_ISDIR (RFC 7862 section 11.2, RFC 21
// section 11.5).
func TestSeekAndDeallocateOnAFileWithNoContent(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		name string
		args vfs.CreateArgs
		seek uint32
	}{
		{"a symbolic link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("x")}, statusSymlink},
		{"a FIFO", vfs.CreateArgs{Kind: vfs.CreateFifo}, statusWrongType},
		{"a directory", vfs.CreateArgs{Kind: vfs.CreateDir}, statusIsDir},
	} {
		h := newFile(t, rn, c.name, c.args)
		if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeDeallocate, deallocateArgsOf(anonymous, 0, block), deallocateDue), opHead(codeDeallocate, statusWrongType); !bytes.Equal(got, want) {
			t.Errorf("DEALLOCATE of %s answered %x, want %x", c.name, got, want)
		}
		if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeSeek, seekArgsOf(anonymous, 0, seekForData), adaptertest.Expect{}), opHead(codeSeek, c.seek); !bytes.Equal(got, want) {
			t.Errorf("SEEK of %s answered %x, want %x", c.name, got, want)
		}
		if got, want := member(t, rn, rn.Mem.Admin(), 2, h, codeReadPlus, readPlusArgsOf(anonymous, 0, block), adaptertest.Expect{}), opHead(codeReadPlus, c.seek); !bytes.Equal(got, want) {
			t.Errorf("READ_PLUS of %s answered %x, want %x", c.name, got, want)
		}
	}
}

// SEEK, DEALLOCATE, COPY, CLONE and READ_PLUS are rows of NFSv4.2 alone, so
// their codes under NFSv4.0 and NFSv4.1 are refused by their rows' versions and
// answered as ILLEGAL; each needs the current filehandle and is refused while
// draining, and none is cacheable, since SEQUENCE's row, which runs before
// each, already hands the compound to the slot (RFC 7862 section 15, RFC 21
// section 11.5, RFC 20 section 4.7).
func TestTheHoleRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code uint32
		name string
	}{
		{codeSeek, "SEEK"},
		{codeDeallocate, "DEALLOCATE"},
		{codeCopy, "COPY"},
		{codeClone, "CLONE"},
		{codeReadPlus, "READ_PLUS"},
	} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}
		if op.Name != c.name {
			t.Errorf("code %d's row is named %s, want %s", c.code, op.Name, c.name)
		}
		if want := (core.Range{First: 2, Last: 2}); op.Versions != want {
			t.Errorf("%s serves minor versions %+v, want %+v", c.name, op.Versions, want)
		}
		if op.Needs != core.NeedsFH {
			t.Errorf("%s needs %#x, want the current filehandle", c.name, op.Needs)
		}
		if op.Role != core.RoleNone {
			t.Errorf("%s's role while draining is %d, want none", c.name, op.Role)
		}
		if op.Cacheable {
			t.Errorf("%s is cacheable, want not", c.name)
		}
		for minor := range core.Version(2) {
			if s, _, _, _ := members.Errors.Map(core.ErrVersion, op, minor); s != core.Status(wire.NFS4ErrOpIllegal) {
				t.Errorf("minor %d: %s refused by its versions answers %d, want NFS4ERR_OP_ILLEGAL", minor, c.name, s)
			}
		}
	}
}

// The DEALLOCATE and the SEEK of the reference server's NFSv4.2 capture, run
// in its order on a file of 128 KiB of data, answer its results: the first
// block deallocated, then data sought from 0 found past it, not at end of
// file. The capture's stateids are an open's the reference server issued,
// which this server does not issue, so each is replaced by the anonymous
// stateid (RFC 20 section 5.4).
func TestSeekAndDeallocateAnswerAsKnfsd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, h, 0, pattern(32*block))
	// Where each captured compound of SEQUENCE, PUTFH and the operation holds
	// the operation: in the call, its code, its stateid4, its offset and the
	// end of its arguments, which GETATTR follows in the DEALLOCATE's; in the
	// reply, its result and that result's end (RFC 7862 sections 15.4.1 and
	// 15.11.1, RFC 8881 section 3.3.12).
	const (
		otherLen   = 12                          // NFS4_OTHER_SIZE, a stateid4's other
		resultHead = wire.XDRUnit + wire.XDRUnit // a result's code and status

		captureOpCode  = 152                                      // the operation's code, after SEQUENCE's and PUTFH's arguments
		captureStateid = captureOpCode + wire.XDRUnit             // its stateid4: seqid, then other
		captureOffset  = captureStateid + wire.XDRUnit + otherLen // its offset
		captureResult  = 88                                       // its result, after SEQUENCE's and PUTFH's

		deallocateArgsEnd = captureOffset + wire.XDRHyper + wire.XDRHyper             // past da_offset and da_length
		seekArgsEnd       = captureOffset + wire.XDRHyper + wire.XDRUnit              // past sa_offset and sa_what
		deallocateResEnd  = captureResult + resultHead                                // DEALLOCATE4res, its status alone
		seekResEnd        = captureResult + resultHead + wire.XDRUnit + wire.XDRHyper // past sr_eof and sr_offset
	)
	for _, c := range []struct {
		name            string
		code            uint32
		argsEnd, resEnd int
		due             adaptertest.Expect
	}{
		{"deallocate", codeDeallocate, deallocateArgsEnd, deallocateResEnd, deallocateDue},
		{"seek", codeSeek, seekArgsEnd, seekResEnd, adaptertest.Expect{}},
	} {
		call := golden(t, "knfsd-nfs4-nfs42-"+c.name+"-call")
		reply := golden(t, "knfsd-nfs4-nfs42-"+c.name+"-reply")
		if op := binary.BigEndian.Uint32(call[captureOpCode:]); op != c.code {
			t.Fatalf("%s: the capture's code reads %d, want %d", c.name, op, c.code)
		}
		args := append(bytes.Clone(anonymous), call[captureOffset:c.argsEnd]...)
		if got, want := member(t, rn, rn.Mem.Admin(), 2, h, c.code, args, c.due), reply[captureResult:c.resEnd]; !bytes.Equal(got, want) {
			t.Errorf("%s answered %x, the reference server %x", c.name, got, want)
		}
	}
}
