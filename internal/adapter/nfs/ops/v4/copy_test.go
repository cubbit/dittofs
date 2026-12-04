package v4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The operation codes and values the COPY and CLONE tests read, written from
// RFC 7862 sections 3.3, 15.2 and 15.13 rather than taken from the package or
// from wire.
const (
	codeCopy  = 60
	codeClone = 71

	nl4Name = 1 // NL4_NAME
)

// copyDue is a COPY due its one Copy, cloneDue a CLONE due its one Clone.
var (
	copyDue  = adaptertest.Expect{Call: vfs.OpCopy}
	cloneDue = adaptertest.Expect{Call: vfs.OpClone}
)

// cloneArgsOf is CLONE4args: the two stateids, the two offsets and the count.
func cloneArgsOf(src, dst []byte, srcOff, dstOff, n uint64) []byte {
	return slices.Concat(src, dst, u64(srcOff), u64(dstOff), u64(n))
}

// copyArgsOf is COPY4args asking a consecutive, synchronous copy from no
// other server.
func copyArgsOf(src, dst []byte, srcOff, dstOff, n uint64) []byte {
	return copyArgsAsking(src, dst, srcOff, dstOff, n, true)
}

// copyArgsAsking is COPY4args with ca_synchronous as given, ca_consecutive
// true, and no source server.
func copyArgsAsking(src, dst []byte, srcOff, dstOff, n uint64, sync bool) []byte {
	s := uint32(0)
	if sync {
		s = 1
	}
	return append(cloneArgsOf(src, dst, srcOff, dstOff, n), words(1, s, 0)...)
}

// copyOK is a COPY's result laid out by hand: its head, write_response4 with
// no callback ID, the count, UNSTABLE4 and the verifier, then both
// requirements met.
func copyOK(n uint64, verf []byte) []byte {
	return slices.Concat(opHead(codeCopy, statusOK), words(0), u64(n), words(unstable), verf, words(1, 1))
}

// copyMember runs the member code over args as c at NFSv4.2, from the saved
// filehandle from into the current filehandle to, due e.
func copyMember(t *testing.T, rn *adaptertest.Runner, c vfs.Call, from, to vfs.Handle, code uint32, args []byte, e adaptertest.Expect) []byte {
	t.Helper()
	cp := newCompound(t, rn, c, 2)
	cp.state().Cur.FH = to
	cp.state().Saved.FH = from
	return nfsharness.Member(t, rn, cp.members, code, cp.r, args, e)
}

// copyProbed runs the member code over args as the administrator at NFSv4.2,
// from from into to, its handlers over a service that fails the next GetAttr,
// Copy and Clone with errProbe, and answers its result and whether any of the
// three was called.
func copyProbed(t *testing.T, rn *adaptertest.Runner, from, to vfs.Handle, code uint32, args []byte) ([]byte, bool) {
	t.Helper()
	probe := vfstest.Faults(rn.Rec)
	probes := []vfs.Op{vfs.OpGetAttr, vfs.OpCopy, vfs.OpClone}
	for _, op := range probes {
		probe.Fail(op, errProbe)
	}
	members := Table(&Handlers{VFS: probe}).Ops[wire.ProcCompound].Members
	r := &core.Request{Call: rn.Mem.Admin(), Version: 2, State: &protocol.State{Cur: protocol.Current{FH: to}, Saved: protocol.Current{FH: from}}}
	got := nfsharness.Member(t, rn, members, code, r, args, adaptertest.Expect{})
	return got, len(probe.Disarm()) < len(probes)
}

// commitVerf is the verifier a COMMIT of all of h answers at NFSv4.2.
func commitVerf(t *testing.T, rn *adaptertest.Runner, h vfs.Handle) []byte {
	t.Helper()
	got := member(t, rn, rn.Mem.Admin(), 2, h, codeCommit, append(u64(0), words(0)...), commitDue)
	head := opHead(codeCommit, statusOK)
	if !bytes.HasPrefix(got, head) || len(got) != len(head)+len(vfs.Verifier{}) {
		t.Fatalf("COMMIT of the destination answered %x, want NFS4_OK and a verifier", got)
	}
	return got[len(head):]
}

// A COPY of 1 MiB between two files is one Copy answered synchronously,
// whether or not ca_synchronous asks it: wr_count the bytes copied, no
// callback ID, UNSTABLE4 and the verifier the destination's COMMIT then
// answers, which is not zero, and both requirements met; the destination
// reads the source's bytes (RFC 21 sections 9.1, 9.3 and 9.4, RFC 7862
// section 15.2.3).
func TestCopyAnswersSynchronouslyWithTheCommitsVerifier(t *testing.T) {
	const size = 1 << 20
	rn := adaptertest.NewRunner(t)
	src := newFile(t, rn, "src", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(size)
	put(t, rn, src, 0, data)
	for _, sync := range []bool{true, false} {
		dst := newFile(t, rn, fmt.Sprintf("dst-%v", sync), vfs.CreateArgs{Kind: vfs.CreateRegular})
		got := copyMember(t, rn, rn.Mem.Admin(), src, dst, codeCopy, copyArgsAsking(anonymous, anonymous, 0, 0, size, sync), copyDue)
		verf := commitVerf(t, rn, dst)
		if want := copyOK(size, verf); !bytes.Equal(got, want) {
			t.Errorf("ca_synchronous %v: COPY answered %s, want %s, the COMMIT's verifier", sync, short(got), short(want))
		}
		if bytes.Equal(verf, make([]byte, len(verf))) {
			t.Errorf("ca_synchronous %v: the COMMIT's verifier is zero, which cannot tell a verifier dropped", sync)
		}
		if got := get(t, rn, dst, 0, size+1); !bytes.Equal(got, data) {
			t.Errorf("ca_synchronous %v: the destination reads %s, want the source's %s", sync, short(got), short(data))
		}
	}
}

// A COPY the service answers short, as at the caller's deadline, is answered
// NFS4_OK with that count, never the count asked (RFC 21 section 9.3).
func TestCopyAnswersAShortCount(t *testing.T) {
	const size, torn = 1 << 20, 64 << 10
	rn := adaptertest.NewRunner(t)
	src := newFile(t, rn, "src", vfs.CreateArgs{Kind: vfs.CreateRegular})
	dst := newFile(t, rn, "dst", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, src, 0, pattern(size))
	rn.Faults.Tear(vfs.OpCopy, torn, nil)
	got := copyMember(t, rn, rn.Mem.Admin(), src, dst, codeCopy, copyArgsOf(anonymous, anonymous, 0, 0, size), copyDue)
	if want := copyOK(torn, commitVerf(t, rn, dst)); !bytes.Equal(got, want) {
		t.Errorf("a COPY torn at %d answered %s, want %s", torn, short(got), short(want))
	}
}

// A count of 0 copies or clones to the source's end, read by one GetAttr:
// from offset 10 of a 100-byte file the 90 bytes left, as one extent; from
// 100 an empty copy, NFS4_OK, reached through Copy with no extent for CLONE
// too, which has no empty form; from 101 the service's refusal of one empty
// extent past the size, NFS4ERR_INVAL. A destination offset that leaves no
// room for the 90 bytes below 2^63 is NFS4ERR_FBIG with no Copy (RFC 21
// section 9.3, RFC 7862 sections 15.2.3 and 15.13.3).
func TestACountOfZeroCopiesToTheSourcesEnd(t *testing.T) {
	const size, from = 100, 10
	rn := adaptertest.NewRunner(t)
	src := newFile(t, rn, "src", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(size)
	put(t, rn, src, 0, data)
	for i, c := range []struct {
		name string
		code uint32
		off  uint64
		due  adaptertest.Expect
		want func(verf []byte) []byte // the result, given the destination's verifier
		got  []byte                   // what the destination then reads
	}{
		{"COPY from 10", codeCopy, from, copyDue, func(v []byte) []byte { return copyOK(size-from, v) }, data[from:]},
		{"COPY from the size", codeCopy, size, copyDue, func(v []byte) []byte { return copyOK(0, v) }, nil},
		{"COPY past the size", codeCopy, size + 1, copyDue, func([]byte) []byte { return opHead(codeCopy, statusInval) }, nil},
		{"CLONE from 10", codeClone, from, cloneDue, func([]byte) []byte { return opHead(codeClone, statusOK) }, data[from:]},
		{"CLONE from the size", codeClone, size, copyDue, func([]byte) []byte { return opHead(codeClone, statusOK) }, nil},
		{"CLONE past the size", codeClone, size + 1, cloneDue, func([]byte) []byte { return opHead(codeClone, statusInval) }, nil},
	} {
		dst := newFile(t, rn, fmt.Sprintf("dst%d", i), vfs.CreateArgs{Kind: vfs.CreateRegular})
		args := cloneArgsOf(anonymous, anonymous, c.off, 0, 0)
		if c.code == codeCopy {
			args = copyArgsOf(anonymous, anonymous, c.off, 0, 0)
		}
		got := copyMember(t, rn, rn.Mem.Admin(), src, dst, c.code, args, c.due)
		if want := c.want(commitVerf(t, rn, dst)); !bytes.Equal(got, want) {
			t.Errorf("%s with a count of 0 answered %x, want %x", c.name, got, want)
		}
		if got := get(t, rn, dst, 0, size); !bytes.Equal(got, c.got) {
			t.Errorf("%s with a count of 0 left the destination %x, want %x", c.name, got, c.got)
		}
	}
	dst := newFile(t, rn, "far", vfs.CreateArgs{Kind: vfs.CreateRegular})
	if got, want := copyMember(t, rn, rn.Mem.Admin(), src, dst, codeCopy, copyArgsOf(anonymous, anonymous, from, math.MaxInt64-50, 0), adaptertest.Expect{}), opHead(codeCopy, statusFBig); !bytes.Equal(got, want) {
		t.Errorf("COPY of the 90 bytes from 10 to 2^63 - 50 answered %x, want %x", got, want)
	}
}

// A COPY or CLONE of one file onto an overlapping range of itself is the
// service's NFS4ERR_INVAL, made and refused, and the file reads unchanged
// (RFC 21 section 9.3, RFC 7862 sections 15.2.3 and 15.13.3).
func TestCopyAndCloneOntoAnOverlapAreRefused(t *testing.T) {
	const size = 4 * block
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(size)
	put(t, rn, h, 0, data)
	for _, c := range []struct {
		code uint32
		args []byte
		due  adaptertest.Expect
	}{
		{codeCopy, copyArgsOf(anonymous, anonymous, 0, block, 2*block), copyDue},
		{codeClone, cloneArgsOf(anonymous, anonymous, 0, block, 2*block), cloneDue},
	} {
		if got, want := copyMember(t, rn, rn.Mem.Admin(), h, h, c.code, c.args, c.due), opHead(c.code, statusInval); !bytes.Equal(got, want) {
			t.Errorf("operation %d onto an overlap answered %x, want %x", c.code, got, want)
		}
		if got := get(t, rn, h, 0, size+1); !bytes.Equal(got, data) {
			t.Errorf("operation %d onto an overlap left the file %s, want %s", c.code, short(got), short(data))
		}
	}
}

// A CLONE is one Clone of its whole range as one extent: the destination
// reads the source's range at its offset and nothing past it (RFC 21 section
// 9.3).
func TestCloneMovesItsRangeInOneCall(t *testing.T) {
	const size = 4 * block
	rn := adaptertest.NewRunner(t)
	src := newFile(t, rn, "src", vfs.CreateArgs{Kind: vfs.CreateRegular})
	dst := newFile(t, rn, "dst", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(size)
	put(t, rn, src, 0, data)
	if got, want := copyMember(t, rn, rn.Mem.Admin(), src, dst, codeClone, cloneArgsOf(anonymous, anonymous, block, block, 2*block), cloneDue), opHead(codeClone, statusOK); !bytes.Equal(got, want) {
		t.Errorf("CLONE answered %x, want %x", got, want)
	}
	want := slices.Concat(make([]byte, block), data[block:3*block])
	if got := get(t, rn, dst, 0, size); !bytes.Equal(got, want) {
		t.Errorf("the clone's destination reads %s, want %s", short(got), short(want))
	}
}

// A COPY or CLONE refuses before any call, GetAttr included: no saved
// filehandle is NFS4ERR_NOFILEHANDLE; a source range past the largest file,
// from 2^63 or wrapping past 2^64, NFS4ERR_INVAL, before the destination's
// range is read; a destination range past it NFS4ERR_FBIG; a COPY naming a
// source server NFS4ERR_NOTSUPP; and a source and destination stateid each
// checked against its own file, all ones refused NFS4ERR_BAD_STATEID for the
// destination, whose data changes, and taken for the source, which is only
// read; a stateid never issued reaches Copy or Clone, which answers it
// NFS4ERR_BAD_STATEID (RFC 7862 sections 15.2.3 and 15.13.3, RFC 8881 sections 8.2.3 and
// 15.1.4.4, RFC 21 section 9.3).
func TestCopyAndCloneRefuseBeforeAnyCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	src := newFile(t, rn, "src", vfs.CreateArgs{Kind: vfs.CreateRegular})
	dst := newFile(t, rn, "dst", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(block)
	put(t, rn, src, 0, data)
	server := slices.Concat(words(1, nl4Name), opaque([]byte("other")))
	for _, c := range []struct {
		name                   string
		src, dst               []byte // the stateids
		srcOff, dstOff, n      uint64
		copyWant, cloneWant    uint32
		copyCalled, cloneCalls bool
	}{
		{"a source from 2^63", anonymous, anonymous, 1 << 63, 0, 0, statusInval, statusInval, false, false},
		{"a source of 1 byte from 2^63", anonymous, anonymous, 1 << 63, 0, 1, statusInval, statusInval, false, false},
		{"a source wrapping past 2^64", anonymous, anonymous, 1, 0, math.MaxUint64, statusInval, statusInval, false, false},
		{"a destination from 2^63", anonymous, anonymous, 0, 1 << 63, 1, statusFBig, statusFBig, false, false},
		{"a destination from 2^63, count 0", anonymous, anonymous, 0, 1 << 63, 0, statusFBig, statusFBig, false, false},
		{"both from 2^63", anonymous, anonymous, 1 << 63, 1 << 63, 1, statusInval, statusInval, false, false},
		{"all ones for the destination", anonymous, bypass, 0, 0, block, statusBadStateid, statusBadStateid, false, false},
		{"a stateid never issued for the source", stateid(1, 0x5a), anonymous, 0, 0, block, statusOK, statusOK, true, true},
		{"all ones for the source", bypass, anonymous, 0, 0, block, statusOK, statusOK, true, true},
	} {
		for _, op := range []struct {
			code   uint32
			args   []byte
			want   uint32
			called bool
		}{
			{codeCopy, copyArgsOf(c.src, c.dst, c.srcOff, c.dstOff, c.n), c.copyWant, c.copyCalled},
			{codeClone, cloneArgsOf(c.src, c.dst, c.srcOff, c.dstOff, c.n), c.cloneWant, c.cloneCalls},
		} {
			got, called := copyProbed(t, rn, src, dst, op.code, op.args)
			want := opHead(op.code, op.want)
			if op.called {
				want = opHead(op.code, statusFault) // errProbe, which no row maps
			}
			if !bytes.Equal(got, want) || called != op.called {
				t.Errorf("operation %d of %s answered %x, called %v; want %x, called %v", op.code, c.name, got, called, want, op.called)
			}
		}
	}
	for _, op := range []struct {
		code uint32
		args []byte
		call vfs.Op
	}{
		{codeCopy, copyArgsOf(stateid(1, 0x5a), anonymous, 0, 0, block), vfs.OpCopy},
		{codeClone, cloneArgsOf(stateid(1, 0x5a), anonymous, 0, 0, block), vfs.OpClone},
	} {
		if got, want := copyMember(t, rn, rn.Mem.Admin(), src, dst, op.code, op.args, adaptertest.Expect{Call: op.call}), opHead(op.code, statusBadStateid); !bytes.Equal(got, want) {
			t.Errorf("operation %d of a stateid never issued for the source answered %x, want %x from the service", op.code, got, want)
		}
	}
	got, called := copyProbed(t, rn, src, dst, codeCopy, append(cloneArgsOf(anonymous, anonymous, 0, 0, block), append(words(1, 1), server...)...))
	if want := opHead(codeCopy, statusNotSupp); !bytes.Equal(got, want) || called {
		t.Errorf("COPY from another server answered %x, called %v; want %x and no call", got, called, want)
	}
	for _, code := range []uint32{codeCopy, codeClone} {
		args := cloneArgsOf(anonymous, anonymous, 0, 0, block)
		if code == codeCopy {
			args = copyArgsOf(anonymous, anonymous, 0, 0, block)
		}
		if got, called := copyProbed(t, rn, nil, dst, code, args); !bytes.Equal(got, opHead(code, statusNoFileHandle)) || called {
			t.Errorf("operation %d with no saved filehandle answered %x, called %v; want NFS4ERR_NOFILEHANDLE and no call", code, got, called)
		}
	}
	wantFile(t, rn, dst, nil)
}

// COPY and CLONE are made as the caller, from the saved filehandle's file
// into the current one's: alice, whom the share grants read and write, is
// refused NFS4ERR_ACCESS copying or cloning the administrator's 0600 file
// into a file she may write, and copying a file she may read into the
// administrator's 0644 file; every file is left as it was.
func TestCopyAndCloneJudgeTheCallerOnEachFile(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	private := newFile(t, rn, "private", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	open := newFile(t, rn, "open", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	readable := newFile(t, rn, "readable", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	files := []struct {
		h    vfs.Handle
		data []byte
	}{{private, pattern(block)}, {open, bytes.Repeat([]byte{1}, block)}, {readable, bytes.Repeat([]byte{2}, block)}}
	for _, f := range files {
		put(t, rn, f.h, 0, f.data)
	}
	for _, c := range []struct {
		name     string
		code     uint32
		from, to vfs.Handle
		due      adaptertest.Expect
	}{
		{"COPY from the 0600 file", codeCopy, private, open, copyDue},
		{"CLONE from the 0600 file", codeClone, private, open, cloneDue},
		{"COPY into the 0644 file", codeCopy, open, readable, copyDue},
	} {
		args := cloneArgsOf(anonymous, anonymous, 0, 0, block)
		if c.code == codeCopy {
			args = copyArgsOf(anonymous, anonymous, 0, 0, block)
		}
		if got, want := copyMember(t, rn, alice, c.from, c.to, c.code, args, c.due), opHead(c.code, statusAccess); !bytes.Equal(got, want) {
			t.Errorf("alice's %s answered %x, want %x", c.name, got, want)
		}
	}
	for _, f := range files {
		wantFile(t, rn, f.h, f.data)
	}
}

// The COPY and the COMMIT, and the CLONE, of the reference server's NFSv4.2
// capture, run on files laid out as its were, answer its results: the COPY's
// 8 KiB from offset 8 KiB of the source to 0 of the destination answered with
// the count, UNSTABLE4, the verifier the COMMIT after it answers and both
// requirements met, and the CLONE of count 0, the whole source, NFS4_OK. The
// capture's stateids are an open's the reference server issued, which this
// server does not issue, so each is replaced by the anonymous stateid, and its
// verifier, the reference server's own, by this server's COMMIT's (RFC 20
// section 5.4).
func TestCopyAndCloneAnswerAsKnfsd(t *testing.T) {
	// Where each captured compound of SEQUENCE, PUTFH, SAVEFH, PUTFH and the
	// operation holds the operation: in the call, its code, its arguments past
	// the two stateids, and their end; in the reply, its result and that
	// result's end, and where the COPY's verifier and the COMMIT's lie (RFC
	// 7862 sections 15.2 and 15.13, RFC 8881 sections 3.3.12 and 18.3).
	const (
		otherLen   = len(stateid4{}.Other)       // NFS4_OTHER_SIZE, a stateid4's other
		stateidLen = wire.XDRUnit + otherLen     // a stateid4: seqid and other
		resultHead = wire.XDRUnit + wire.XDRUnit // a result's code and status
		verfLen    = len(copyResOk{}.Verf)       // NFS4_VERIFIER_SIZE

		captureOpCode = 184                                         // the operation's code, past the four operations before it
		captureRanges = captureOpCode + wire.XDRUnit + 2*stateidLen // its offsets, past its two stateids
		captureResult = 104                                         // its result, past the four results before it

		copyArgsEnd  = captureRanges + 3*wire.XDRHyper + 3*wire.XDRUnit // past the count, the two requirements and an empty ca_source_server
		cloneArgsEnd = captureRanges + 3*wire.XDRHyper                  // past cl_count
		copyVerfAt   = captureResult + resultHead + wire.XDRUnit + wire.XDRHyper + wire.XDRUnit
		copyResEnd   = copyVerfAt + verfLen + 2*wire.XDRUnit // past the two requirements
		commitVerfAt = copyResEnd + resultHead
		cloneResEnd  = captureResult + resultHead // CLONE4res, its status alone
	)
	rn := adaptertest.NewRunner(t)
	src := newFile(t, rn, "src", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(4 * block)
	put(t, rn, src, 0, data)

	call, reply := golden(t, "knfsd-nfs4-nfs42-copy-commit-call"), golden(t, "knfsd-nfs4-nfs42-copy-commit-reply")
	if op := binary.BigEndian.Uint32(call[captureOpCode:]); op != codeCopy {
		t.Fatalf("the COPY capture's code reads %d, want %d", op, codeCopy)
	}
	if !bytes.Equal(reply[copyVerfAt:copyVerfAt+verfLen], reply[commitVerfAt:commitVerfAt+verfLen]) {
		t.Fatalf("the capture's COPY verifier %x is not its COMMIT's %x", reply[copyVerfAt:copyVerfAt+verfLen], reply[commitVerfAt:commitVerfAt+verfLen])
	}
	dst := newFile(t, rn, "dst", vfs.CreateArgs{Kind: vfs.CreateRegular})
	args := slices.Concat(anonymous, anonymous, call[captureRanges:copyArgsEnd])
	got := copyMember(t, rn, rn.Mem.Admin(), src, dst, codeCopy, args, copyDue)
	want := slices.Concat(reply[captureResult:copyVerfAt], commitVerf(t, rn, dst), reply[copyVerfAt+verfLen:copyResEnd])
	if !bytes.Equal(got, want) {
		t.Errorf("COPY answered %x, the reference server %x with this server's verifier", got, want)
	}
	if got := get(t, rn, dst, 0, len(data)); !bytes.Equal(got, data[2*block:]) {
		t.Errorf("the copy's destination reads %s, want the source's second 8 KiB %s", short(got), short(data[2*block:]))
	}

	call, reply = golden(t, "knfsd-nfs4-nfs42-clone-call"), golden(t, "knfsd-nfs4-nfs42-clone-reply")
	if op := binary.BigEndian.Uint32(call[captureOpCode:]); op != codeClone {
		t.Fatalf("the CLONE capture's code reads %d, want %d", op, codeClone)
	}
	dst = newFile(t, rn, "clone", vfs.CreateArgs{Kind: vfs.CreateRegular})
	args = slices.Concat(anonymous, anonymous, call[captureRanges:cloneArgsEnd])
	if got, want := copyMember(t, rn, rn.Mem.Admin(), src, dst, codeClone, args, cloneDue), reply[captureResult:cloneResEnd]; !bytes.Equal(got, want) {
		t.Errorf("CLONE answered %x, the reference server %x", got, want)
	}
	wantFile(t, rn, dst, data)
}

// ca_source_server is read with at most maxSourceServers entries, by its xdr
// tag's max=, which a tag cannot spell as the constant.
func TestTheSourceServerTagIsItsBound(t *testing.T) {
	want := fmt.Sprintf("max=%d", maxSourceServers)
	f, ok := reflect.TypeFor[copyArgs]().FieldByName("SourceServer")
	if !ok || !slices.Contains(strings.Split(f.Tag.Get("xdr"), ","), want) {
		t.Errorf("copyArgs.SourceServer tag = %q, want %s", f.Tag.Get("xdr"), want)
	}
}

// A COPY or CLONE whose destination stateid is the current stateid copies
// through the open a member before it set, as WRITE does; the source's
// stateid names the saved filehandle's file and is never the current one
// (RFC 8881 section 16.2.3.1.2, RFC 7862 sections 15.2.3 and 15.13.3).
func TestCopyAndCloneTakeTheCurrentStateidForTheDestination(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	src := newFile(t, rn, "src", vfs.CreateArgs{Kind: vfs.CreateRegular})
	dst := newFile(t, rn, "dst", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, src, 0, pattern(block))
	c := onSession(t, rn, "c", 1)
	open := opened(t, rn, c, dst)
	current := append(words(currentStateid.Seqid), make([]byte, len(currentStateid.Other))...)
	for _, op := range []struct {
		code uint32
		args []byte
		call vfs.Op
	}{
		{codeCopy, copyArgsOf(anonymous, current, 0, 0, block), vfs.OpCopy},
		{codeClone, cloneArgsOf(anonymous, current, 0, 0, block), vfs.OpClone},
	} {
		cp := newCompound(t, rn, c, 2)
		cp.state().Cur.FH, cp.state().Saved.FH = dst, src
		setCurrent(t, cp.r, open.State)
		if got := nfsharness.Member(t, rn, cp.members, op.code, cp.r, op.args, adaptertest.Expect{Call: op.call}); statusOf(got) != statusOK {
			t.Errorf("operation %d into the current stateid's open answered %x, want NFS4_OK", op.code, got)
		}
	}
}
