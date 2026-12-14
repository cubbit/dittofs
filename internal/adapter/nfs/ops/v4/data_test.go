package v4

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The operation codes and statuses the data and not-supported rows are tested
// by, written from RFC 8881 sections 16.2 and 15.1 and RFC 7862 section 15
// rather than taken from the package or from wire.
const (
	codeCommit        = 5
	codeDelegPurge    = 7
	codeOpenAttr      = 19
	codeRead          = 25
	codeGetDeviceInfo = 47
	codeGetDeviceList = 48
	codeLayoutCommit  = 49
	codeLayoutGet     = 50
	codeLayoutReturn  = 51
	codeSetSSV        = 54
	codeAllocate      = 59
	codeCopyNotify    = 61
	codeIOAdvise      = 63
	codeLayoutError   = 64
	codeLayoutStats   = 65
	codeWriteSame     = 70

	statusNotSupp = 10004
	statusLocked  = 10012

	unstable = 0 // UNSTABLE4
	dataSync = 1 // DATA_SYNC4
	fileSync = 2 // FILE_SYNC4
)

// writeDue is a WRITE due its one Write, commitDue a COMMIT due its Commit.
var (
	writeDue  = adaptertest.Expect{Call: vfs.OpWrite}
	commitDue = adaptertest.Expect{Call: vfs.OpCommit}
)

// readArgsOf is READ4args: stateid, offset and count.
func readArgsOf(stateid []byte, off uint64, count uint32) []byte {
	return append(append(bytes.Clone(stateid), u64(off)...), words(count)...)
}

// writeArgsOf is WRITE4args: stateid, offset, stable_how4 and data.
func writeArgsOf(stateid []byte, off uint64, stable uint32, data []byte) []byte {
	return append(append(append(bytes.Clone(stateid), u64(off)...), words(stable)...), opaque(data)...)
}

// readOK is a READ's result laid out by hand: its head, eof and the data.
func readOK(data []byte, eof bool) []byte {
	e := uint32(0)
	if eof {
		e = 1
	}
	return append(append(opHead(codeRead, statusOK), words(e)...), opaque(data)...)
}

// writeOK is a WRITE's result laid out by hand: its head, the count, the
// stability committed and the verifier.
func writeOK(n int, committed uint32, verf vfs.Verifier) []byte {
	return append(append(opHead(codeWrite, statusOK), words(uint32(n), committed)...), verf[:]...)
}

// pattern is n bytes that differ from their neighbours.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// put writes data at off of h through the service as the administrator,
// unstable.
func put(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, off int64, data []byte) {
	t.Helper()
	if _, err := rn.Mem.Write(t.Context(), rn.Mem.Admin(), vfs.Anonymous(h), off, data, vfs.Unstable); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

// get is n bytes of h from off as the service reads them.
func get(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, off int64, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	rd, err := rn.Mem.Read(t.Context(), rn.Mem.Admin(), vfs.Anonymous(h), off, b)
	m := rd.N
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return b[:m]
}

// verifier is the share's write verifier now, a Commit's of h.
func verifier(t *testing.T, rn *adaptertest.Runner, h vfs.Handle) vfs.Verifier {
	t.Helper()
	v, err := rn.Mem.Commit(t.Context(), rn.Mem.Admin(), vfs.Anonymous(h), 0, 0)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return v
}

// errProbe is the error a probe's fault answers, which no row maps.
var errProbe = errors.New("probe")

// probed runs the member code over args at minor version minor on the
// current filehandle fh, its handlers over a service that fails op's next
// call with errProbe, and answers its result and whether op was called.
func probed(t *testing.T, rn *adaptertest.Runner, minor core.Version, fh vfs.Handle, code uint32, args []byte, op vfs.Op) ([]byte, bool) {
	t.Helper()
	probe := vfstest.Faults(rn.Rec)
	probe.Fail(op, errProbe)
	members := Table(&Handlers{VFS: probe}).Ops[wire.ProcCompound].Members
	r := &core.Request{Call: rn.Mem.Admin(), Version: minor, State: &protocol.State{Cur: protocol.Current{FH: fh}}}
	got := nfsharness.Member(t, rn, members, code, r, args, adaptertest.Expect{})
	return got, len(probe.Disarm()) == 0
}

// READ and WRITE read the special stateids as RFC 8881 has them: all zeros
// reaches Read and Write, all ones reaches Read and is NFS4ERR_BAD_STATEID
// for WRITE, and a special other beside any other seqid, the current stateid
// with none set among them, is NFS4ERR_BAD_STATEID for both with no call
// (RFC 8881 section 8.2.3, RFC 21 section 5.2). A stateid naming state
// reaches the service, as stateid_test.go's tests show.
func TestReadAndWriteReadTheSpecialStateids(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, h, 0, []byte("data"))
	for _, c := range []struct {
		name        string
		stateid     []byte
		read, write bool // reaches the call; else NFS4ERR_BAD_STATEID with none
	}{
		{"all zeros", anonymous, true, true},
		{"all ones", bypass, true, false},
		{"other zero, seqid 1", stateid(1, 0), false, false},
		{"other zero, seqid 7", stateid(7, 0), false, false},
		{"other all ones, seqid 0", stateid(0, 0xff), false, false},
	} {
		got, called := probed(t, rn, 1, h, codeRead, readArgsOf(c.stateid, 0, 4), vfs.OpRead)
		if want := opHead(codeRead, statusBadStateid); c.read && (!called || statusOf(got) != statusFault) || !c.read && (called || !bytes.Equal(got, want)) {
			t.Errorf("%s: READ answered %x, Read called %v; want it called %v", c.name, got, called, c.read)
		}
		if c.read {
			if got := member(t, rn, rn.Mem.Admin(), 1, h, codeRead, readArgsOf(c.stateid, 0, 4), adaptertest.Expect{}); !bytes.Equal(got, readOK([]byte("data"), true)) {
				t.Errorf("%s: READ answered %x, want %x", c.name, got, readOK([]byte("data"), true))
			}
		}
		e := adaptertest.Expect{}
		if c.write {
			e = writeDue
		}
		got = member(t, rn, rn.Mem.Admin(), 1, h, codeWrite, writeArgsOf(c.stateid, 0, unstable, []byte("d")), e)
		if s := statusOf(got); c.write && s != statusOK || !c.write && !bytes.Equal(got, opHead(codeWrite, statusBadStateid)) {
			t.Errorf("%s: WRITE answered %x, want it written %v", c.name, got, c.write)
		}
	}
}

// READ's Bound clamps the count to 1 MiB and to what room holds past the
// reply's fixed bytes, in whole XDR units, its padding counted in the bound,
// after lowering room by what the session's grant falls short of the record
// cap where SEQUENCE set the budget; a room that cannot hold one byte is not
// ok, and a count of 0 stays 0 (RFC 21 section 2.3, RFC 20 section 4.7).
func TestReadBoundClampsToRoomAndSession(t *testing.T) {
	for _, c := range []struct {
		name      string
		count     uint32
		room      int
		grant     int // set with Budgeted where not 0
		wantCount uint32
		wantBound int
		wantOK    bool
	}{
		{"1 MiB of room", 1 << 20, readFixed + 1<<20, 0, 1 << 20, readFixed + 1<<20, true},
		{"past 1 MiB", 2 << 20, 1 << 30, 0, 1 << 20, readFixed + 1<<20, true},
		{"room for 1001 bytes", 4096, readFixed + 1001, 0, 1000, readFixed + 1000, true},
		{"room for 3 bytes", 4096, readFixed + 3, 0, 0, 0, false},
		{"a count of 0", 0, readFixed, 0, 0, readFixed, true},
		{"a count of 5, padded", 5, 1 << 20, 0, 5, readFixed + 8, true},
		{"a grant of 512 KiB", 1 << 20, wire.MaxRecord, 512 << 10, uint32(512<<10 - readFixed), 512 << 10, true},
		{"a grant of the cap", 1 << 20, wire.MaxRecord, wire.MaxRecord, 1 << 20, readFixed + 1<<20, true},
		{"a grant leaving no byte", 4096, readFixed + 64, wire.MaxRecord - 64, 0, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &protocol.State{Grant: c.grant, Budgeted: c.grant > 0}
			a := readArgs{Count: c.count}
			n, ok := readBound(&core.Request{Version: 1, State: st}, &a, c.room)
			if ok != c.wantOK {
				t.Fatalf("ok %v, want %v", ok, c.wantOK)
			}
			if ok && (a.Count != c.wantCount || n != c.wantBound) {
				t.Errorf("count %d, bound %d in a room of %d; want %d and %d", a.Count, n, c.room, c.wantCount, c.wantBound)
			}
		})
	}
	// The grant is read only while Budgeted is set: a clamping row clears it
	// once its hook has run, and a READ after it is held to the record alone.
	st := &protocol.State{Grant: 512 << 10}
	a := readArgs{Count: 1 << 20}
	if n, ok := readBound(&core.Request{Version: 1, State: st}, &a, wire.MaxRecord); !ok || a.Count != 1<<20 || n != readFixed+1<<20 {
		t.Errorf("with the budget cleared, count %d, bound %d, %v; want the 1 MiB the record holds", a.Count, n, ok)
	}
}

// The table's READ is a clamping row: held to the grant by its own hook, its
// bound is not refused for passing the budget SEQUENCE left, and once it has
// run no member after it is held to that budget (RFC 20 section 4.3).
func TestTheTablesReadClampsItsOwnReply(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	inv, _, err := members.Ops[codeRead].Decode(readArgsOf(anonymous, 0, 4096), 1)
	if err != nil {
		t.Fatal(err)
	}
	st := &protocol.State{Grant: 512 << 10, MaxReply: 64, Budgeted: true}
	n, err := inv.Bound(&core.Request{Version: 1, State: st}, wire.MaxRecord)
	if err != nil || n != readFixed+4096 {
		t.Fatalf("READ of 4096 bytes past a budget of 64 is bound %d, %v; want %d, held to the grant alone", n, err, readFixed+4096)
	}
	if st.Budgeted || st.MaxReply != 64 {
		t.Errorf("after READ, Budgeted %v and MaxReply %d; want the budget cleared, undebited", st.Budgeted, st.MaxReply)
	}
}

// READ's and READ_PLUS's reply data and WRITE's argument data are each held
// to transferSize by their xdr tag's max=, which a tag cannot spell as the
// constant.
func TestTheDataTagsAreTheTransferSize(t *testing.T) {
	want := fmt.Sprintf("max=%d", transferSize)
	for _, typ := range []reflect.Type{reflect.TypeFor[readResOk](), reflect.TypeFor[readPlusData](), reflect.TypeFor[writeArgs]()} {
		f, ok := typ.FieldByName("Data")
		if !ok || !slices.Contains(strings.Split(f.Tag.Get("xdr"), ","), want) {
			t.Errorf("%s.Data tag = %q, want %s", typ.Name(), f.Tag.Get("xdr"), want)
		}
	}
}

// Each stable_how4 is answered UNSTABLE4 for UNSTABLE4 and FILE_SYNC4 for
// both stable levels, never DATA_SYNC4 echoed; the reply's count is the bytes
// written, its verifier the service's, and the bytes read back (RFC 21
// section 9.1).
func TestWriteStability(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, c := range []struct {
		name      string
		stable    uint32
		committed uint32
	}{
		{"UNSTABLE4", unstable, unstable},
		{"DATA_SYNC4", dataSync, fileSync},
		{"FILE_SYNC4", fileSync, fileSync},
	} {
		data := []byte(c.name)
		got := member(t, rn, rn.Mem.Admin(), 0, h, codeWrite, writeArgsOf(anonymous, 0, c.stable, data), writeDue)
		if want := writeOK(len(data), c.committed, verifier(t, rn, h)); !bytes.Equal(got, want) {
			t.Errorf("%s: WRITE answered %x, want %x", c.name, got, want)
		}
		if back := get(t, rn, h, 0, len(data)); !bytes.Equal(back, data) {
			t.Errorf("%s: read back %q, want %q", c.name, back, data)
		}
	}
}

// A COMMIT's reply carries the verifier the service's Commit answers, byte
// for byte, and succeeds; a fault on Commit is what it answers, so the
// verifier comes from no other call (RFC 21 section 9.1).
func TestCommitAnswersCommitsVerifier(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, h, 0, []byte("unstable"))
	v := verifier(t, rn, h)
	got := member(t, rn, rn.Mem.Admin(), 1, h, codeCommit, append(u64(0), words(0)...), commitDue)
	if want := append(opHead(codeCommit, statusOK), v[:]...); !bytes.Equal(got, want) || v == (vfs.Verifier{}) {
		t.Errorf("COMMIT answered %x, want the service's verifier %x", got, want)
	}
	rn.Faults.Fail(vfs.OpCommit, vfs.ErrIO)
	if got := member(t, rn, rn.Mem.Admin(), 1, h, codeCommit, append(u64(0), words(0)...), commitDue); !bytes.Equal(got, opHead(codeCommit, statusIO)) {
		t.Errorf("COMMIT whose Commit failed answered %x, want %x", got, opHead(codeCommit, statusIO))
	}
}

// A Write answering ErrDelay, of DelayCommit, a stable write whose sync may
// have lost it, of DelayCapacity, a transient refusal, or of DelayClone, a
// write held behind a clone past its hold or its session's places, is
// NFS4ERR_DELAY, never success nor no space (RFC 21 sections 9.1, 9.3 and
// 11.5).
func TestWriteDelaysAreDelay(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, cause := range []vfs.DelayCause{vfs.DelayCommit, vfs.DelayCapacity, vfs.DelayClone} {
		rn.Faults.Fail(vfs.OpWrite, &vfs.Delay{Cause: cause})
		if got := member(t, rn, rn.Mem.Admin(), 1, h, codeWrite, writeArgsOf(anonymous, 0, fileSync, []byte("x")), writeDue); !bytes.Equal(got, opHead(codeWrite, statusDelay)) {
			t.Errorf("a Write delayed for %v answered %x, want %x", cause, got, opHead(codeWrite, statusDelay))
		}
	}
}

// ErrLocked and ErrShareViolation on a Write, a byte-range lock or an SMB
// open's share mode it conflicts with, are both NFS4ERR_LOCKED, never
// NFS4ERR_SHARE_DENIED nor NFS4ERR_FILE_OPEN (RFC 21 section 11.5).
func TestLockedWritesAreLocked(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, err := range []error{vfs.ErrLocked, vfs.ErrShareViolation} {
		rn.Faults.Fail(vfs.OpWrite, err)
		if got := member(t, rn, rn.Mem.Admin(), 1, h, codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x")), writeDue); !bytes.Equal(got, opHead(codeWrite, statusLocked)) {
			t.Errorf("a Write meeting %v answered %x, want %x", err, got, opHead(codeWrite, statusLocked))
		}
	}
}

// A WRITE to a file an SMB client marked read-only reaches Write, which
// refuses it, and is answered NFS4ERR_ACCESS with the file's bytes unchanged,
// at minor versions 0 and 1, for the administrator and for alice, whom the
// file's mode lets write: below the size, where it wants write data, and at
// the size, where it wants append data. The same WRITEs before the marker
// are written, so the marker is what refuses them (RFC 21 section 11.3, RFC
// 7 section 7.9).
func TestWriteToAReadOnlyFileIsAccess(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := grantedUser(t, rn)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	put(t, rn, h, 0, []byte("data"))
	callers := []struct {
		name string
		c    vfs.Call
	}{{"the administrator", rn.Mem.Admin()}, {"alice", alice}}
	var held []byte // the file's bytes when the marker is set
	// Each half writes a byte of its own, so a WRITE under the marker that
	// went through changes the file below the size as well as at it.
	for _, half := range []struct {
		when   string
		marked bool
		data   []byte
	}{{"before the marker", false, []byte("u")}, {"under the marker", true, []byte("m")}} {
		if half.marked {
			setFile(t, rn, h, vfs.Attrs{}.WithFlags(vfs.FlagReadOnly))
			held = get(t, rn, h, 0, int(file(t, rn, h).Size))
		}
		for _, cl := range callers {
			for minor := range core.Version(2) {
				size := file(t, rn, h).Size
				for _, at := range []struct {
					name string
					off  int64
				}{{"below the size", 0}, {"at the size", size}} {
					got := member(t, rn, cl.c, minor, h, codeWrite, writeArgsOf(anonymous, uint64(at.off), unstable, half.data), writeDue)
					if !half.marked && statusOf(got) != statusOK {
						t.Errorf("%s, minor %d: WRITE %s by %s answered %x, want it written", half.when, minor, at.name, cl.name, got)
					}
					if want := opHead(codeWrite, statusAccess); half.marked && !bytes.Equal(got, want) {
						t.Errorf("%s, minor %d: WRITE %s by %s answered %x, want %x", half.when, minor, at.name, cl.name, got, want)
					}
				}
				if !half.marked {
					continue
				}
				// Read one byte past the size, so an append that went
				// through shows as one byte more.
				if back := get(t, rn, h, 0, len(held)+1); !bytes.Equal(back, held) {
					t.Errorf("%s, minor %d: after %s's refused WRITEs the file holds %q, want %q", half.when, minor, cl.name, back, held)
				}
			}
		}
	}
}

// A Read torn after 100 bytes by ErrUnavailable, ErrCorrupt, ErrLost or ErrIO
// answers those 100 bytes, eof false, and the client's next READ meets the
// error; torn after none, the READ answers the error, NFS4ERR_DELAY for
// ErrUnavailable and NFS4ERR_IO for the others; torn by any other error, the
// error, its bytes dropped (RFC 21 section 11.5, RFC 17 section 5.2).
func TestATornReadIsAShortRead(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	data := pattern(300)
	put(t, rn, h, 0, data)
	args := readArgsOf(anonymous, 0, 300)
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
		got := member(t, rn, rn.Mem.Admin(), 0, h, codeRead, args, adaptertest.Expect{})
		want := opHead(codeRead, c.status)
		if c.short {
			want = readOK(data[:100], false)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("a Read torn after 100 bytes by %v answered %s, want %s", c.err, short(got), short(want))
		}
		rn.Faults.Tear(vfs.OpRead, 0, c.err)
		if got, want := member(t, rn, rn.Mem.Admin(), 0, h, codeRead, args, adaptertest.Expect{}), opHead(codeRead, c.status); !bytes.Equal(got, want) {
			t.Errorf("a Read torn after no byte by %v answered %x, want %x", c.err, got, want)
		}
	}
}

// READ, WRITE and COMMIT of a file that holds no content, made through the
// service, are answered from the service's TypeError and the minor version: a
// symbolic link NFS4ERR_INVAL at minor version 0 and NFS4ERR_SYMLINK from 1,
// a FIFO NFS4ERR_INVAL and NFS4ERR_WRONG_TYPE, and a directory NFS4ERR_ISDIR
// at both; the call is made and refused (RFC 21 section 11.5, RFC 8881
// sections 18.22.3 and 18.32.3, RFC 7530 section 16.23.4).
func TestIOOnAFileWithNoContent(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		name string
		args vfs.CreateArgs
		want [2]uint32 // at minor versions 0 and 1
	}{
		{"a symbolic link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("x")}, [2]uint32{statusInval, statusSymlink}},
		{"a FIFO", vfs.CreateArgs{Kind: vfs.CreateFifo}, [2]uint32{statusInval, statusWrongType}},
		{"a directory", vfs.CreateArgs{Kind: vfs.CreateDir}, [2]uint32{statusIsDir, statusIsDir}},
	} {
		h := newFile(t, rn, c.name, c.args)
		for minor, want := range c.want {
			for _, op := range []struct {
				code uint32
				args []byte
				due  adaptertest.Expect
			}{
				{codeRead, readArgsOf(anonymous, 0, 4), adaptertest.Expect{}},
				{codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x")), writeDue},
				{codeCommit, append(u64(0), words(0)...), commitDue},
			} {
				if got := member(t, rn, rn.Mem.Admin(), core.Version(minor), h, op.code, op.args, op.due); !bytes.Equal(got, opHead(op.code, want)) {
					t.Errorf("minor %d: operation %d on %s answered %x, want %x", minor, op.code, c.name, got, opHead(op.code, want))
				}
			}
		}
	}
}

// The edges of a 64-bit offset: a WRITE whose offset plus count passes the
// largest file is NFS4ERR_FBIG, and a COMMIT whose range wraps or whose offset
// passes it, a count of 0 at 2^63 among them, NFS4ERR_INVAL, each with no
// call, while either ending at 2^63 - 1 makes its call; a READ at 2^63 makes
// its one Read, answered no data and
// eof, so a share that refuses the caller answers its refusal; and a READ of
// count 0 is answered no data, its count never raised (RFC 21 section 2.3).
func TestOffsetEdges(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, h, 0, []byte("data"))
	if got := member(t, rn, rn.Mem.Admin(), 0, h, codeWrite, writeArgsOf(anonymous, math.MaxInt64-1, unstable, []byte("ab")), adaptertest.Expect{}); !bytes.Equal(got, opHead(codeWrite, statusFBig)) {
		t.Errorf("a WRITE of 2 bytes at 2^63 - 2 answered %x, want %x", got, opHead(codeWrite, statusFBig))
	}
	if _, called := probed(t, rn, 0, h, codeWrite, writeArgsOf(anonymous, math.MaxInt64-2, unstable, []byte("ab")), vfs.OpWrite); !called {
		t.Error("a WRITE of 2 bytes ending at 2^63 - 1 made no Write: it ends inside the largest file")
	}
	for _, c := range []struct {
		name   string
		offset uint64
		count  uint32
	}{
		{"whose range wraps", math.MaxUint64, 2},
		{"of count 0 at 2^63", 1 << 63, 0},
	} {
		commit := append(u64(c.offset), words(c.count)...)
		if got, called := probed(t, rn, 0, h, codeCommit, commit, vfs.OpCommit); called || !bytes.Equal(got, opHead(codeCommit, statusInval)) {
			t.Errorf("a COMMIT %s answered %x, Commit called %v; want %x and no call", c.name, got, called, opHead(codeCommit, statusInval))
		}
	}
	if _, called := probed(t, rn, 0, h, codeCommit, append(u64(math.MaxInt64-10), words(10)...), vfs.OpCommit); !called {
		t.Error("a COMMIT of 10 bytes ending at 2^63 - 1 made no Commit: it ends inside the largest file")
	}
	read := readArgsOf(anonymous, 1<<63, 10)
	if got := member(t, rn, rn.Mem.Admin(), 0, h, codeRead, read, adaptertest.Expect{}); !bytes.Equal(got, readOK(nil, true)) {
		t.Errorf("a READ at 2^63 answered %x, want %x", got, readOK(nil, true))
	}
	rn.Faults.Fail(vfs.OpRead, vfs.ErrAccess)
	if got := member(t, rn, rn.Mem.Admin(), 0, h, codeRead, read, adaptertest.Expect{}); !bytes.Equal(got, opHead(codeRead, statusAccess)) {
		t.Errorf("a refused READ at 2^63 answered %x, want %x", got, opHead(codeRead, statusAccess))
	}
	if got := member(t, rn, rn.Mem.Admin(), 0, h, codeRead, readArgsOf(anonymous, 0, 0), adaptertest.Expect{}); !bytes.Equal(got, readOK(nil, false)) {
		t.Errorf("a READ of count 0 answered %x, want %x", got, readOK(nil, false))
	}
}

// filling is the service with its Read keeping the buffer it was handed.
type filling struct {
	vfs.Service
	dst []byte
}

func (f *filling) Read(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, dst []byte) (vfs.ReadResult, error) {
	f.dst = dst
	return f.Service.Read(ctx, c, ref, off, dst)
}

// A READ's data reaches the reply as a segment of its own, lent and never
// copied in: the encoded reply is its eof and length, the data, the very
// buffer Read filled, and the padding after it (RFC 20 section 5.3).
func TestReadDataIsItsOwnSegment(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	put(t, rn, h, 0, []byte("hello"))
	svc := &filling{Service: rn.Rec}
	members := Table(&Handlers{VFS: svc}).Ops[wire.ProcCompound].Members
	r := &core.Request{Call: rn.Mem.Admin(), Version: 0, State: &protocol.State{Cur: protocol.Current{FH: h}}}
	inv, _, err := members.Ops[codeRead].Decode(readArgsOf(anonymous, 0, 64), 0)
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
	if err := inv.Encode(&out, 0); err != nil {
		t.Fatal(err)
	}
	parts := out.AppendBuffers(nil)
	if len(parts) != 3 || !bytes.Equal(parts[0], words(1, 5)) || string(parts[1]) != "hello" || !bytes.Equal(parts[2], []byte{0, 0, 0}) {
		t.Fatalf("READ's reply went out in %d parts %x, want eof and length, the data hello as its own, and three bytes of padding", len(parts), parts)
	}
	if len(svc.dst) == 0 || &parts[1][0] != &svc.dst[0] {
		t.Error("READ's data is not the buffer Read filled: it was copied")
	}
}

// OPENATTR, DELEGPURGE, SET_SSV, the layout and device operations, ALLOCATE,
// COPY_NOTIFY, IO_ADVISE, WRITE_SAME, LAYOUTERROR and LAYOUTSTATS are each
// NFS4ERR_NOTSUPP from the first minor version that defines them, whatever
// their arguments, which the row takes to the COMPOUND's end, with no
// mutating call: an ALLOCATE answered success, or reaching Deallocate or
// Write, fails here (RFC 21 sections 3.3, 8.2 and 9.3).
func TestTheUnsupportedOperationsAreNotSupp(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		code  uint32
		minor core.Version
	}{
		{codeOpenAttr, 0}, {codeDelegPurge, 0}, {codeSetSSV, 1}, {codeLayoutGet, 1},
		{codeLayoutCommit, 1}, {codeLayoutReturn, 1}, {codeGetDeviceInfo, 1}, {codeGetDeviceList, 1},
		{codeAllocate, 2}, {codeCopyNotify, 2}, {codeIOAdvise, 2}, {codeWriteSame, 2},
		{codeLayoutError, 2}, {codeLayoutStats, 2},
	} {
		got := member(t, rn, rn.Mem.Admin(), c.minor, nil, c.code, words(1, 2, 3), adaptertest.Expect{})
		if want := opHead(c.code, statusNotSupp); !bytes.Equal(got, want) {
			t.Errorf("operation %d at minor version %d answered %x, want %x", c.code, c.minor, got, want)
		}
	}
}

// Each data and not-supported row serves the minor versions RFC 8881 section
// 18 and RFC 7530 section 16 define it in, READ, WRITE and COMMIT needing a
// current filehandle; COMMIT is a flush and LAYOUTRETURN a release while
// draining, every other refused; WRITE alone is cacheable, as it changes the
// file (RFC 21 section 11.5). NFSv4.2's not-supported rows and OFFLOAD_STATUS
// and OFFLOAD_CANCEL serve minor version 2 alone, the offload operations
// needing a current filehandle (RFC 7862 sections 15.8.3 and 15.9.3).
func TestTheDataRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code      uint32
		name      string
		first     core.Version
		needs     core.Needs
		role      core.Role
		cacheable bool
	}{
		{codeRead, "READ", 0, core.NeedsFH, core.RoleNone, false},
		{codeWrite, "WRITE", 0, core.NeedsFH, core.RoleNone, true},
		{codeCommit, "COMMIT", 0, core.NeedsFH, core.RoleFlush, false},
		{codeOpenAttr, "OPENATTR", 0, core.NeedsNothing, core.RoleNone, false},
		{codeDelegPurge, "DELEGPURGE", 0, core.NeedsNothing, core.RoleNone, false},
		{codeSetSSV, "SET_SSV", 1, core.NeedsNothing, core.RoleNone, false},
		{codeLayoutGet, "LAYOUTGET", 1, core.NeedsNothing, core.RoleNone, false},
		{codeLayoutCommit, "LAYOUTCOMMIT", 1, core.NeedsNothing, core.RoleNone, false},
		{codeLayoutReturn, "LAYOUTRETURN", 1, core.NeedsNothing, core.RoleRelease, false},
		{codeGetDeviceInfo, "GETDEVICEINFO", 1, core.NeedsNothing, core.RoleNone, false},
		{codeGetDeviceList, "GETDEVICELIST", 1, core.NeedsNothing, core.RoleNone, false},
		{codeAllocate, "ALLOCATE", 2, core.NeedsNothing, core.RoleNone, false},
		{codeCopyNotify, "COPY_NOTIFY", 2, core.NeedsNothing, core.RoleNone, false},
		{codeIOAdvise, "IO_ADVISE", 2, core.NeedsNothing, core.RoleNone, false},
		{codeWriteSame, "WRITE_SAME", 2, core.NeedsNothing, core.RoleNone, false},
		{codeLayoutError, "LAYOUTERROR", 2, core.NeedsNothing, core.RoleNone, false},
		{codeLayoutStats, "LAYOUTSTATS", 2, core.NeedsNothing, core.RoleNone, false},
		{codeOffloadStatus, "OFFLOAD_STATUS", 2, core.NeedsFH, core.RoleNone, false},
		{codeOffloadCancel, "OFFLOAD_CANCEL", 2, core.NeedsFH, core.RoleNone, false},
	} {
		op := members.Ops[c.code]
		if op == nil {
			t.Errorf("no row serves %s, code %d", c.name, c.code)
			continue
		}
		if op.Name != c.name {
			t.Errorf("code %d's row is named %s, want %s", c.code, op.Name, c.name)
		}
		if want := (core.Range{First: c.first, Last: 2}); op.Versions != want {
			t.Errorf("%s serves minor versions %+v, want %+v", c.name, op.Versions, want)
		}
		if op.Needs != c.needs {
			t.Errorf("%s needs %#x, want %#x", c.name, op.Needs, c.needs)
		}
		if op.Role != c.role {
			t.Errorf("%s's role while draining is %d, want %d", c.name, op.Role, c.role)
		}
		if op.Cacheable != c.cacheable {
			t.Errorf("%s is cacheable %v, want %v", c.name, op.Cacheable, c.cacheable)
		}
	}
}

// knfsd's captured READ of NFSv4.0 and WRITE of NFSv4.1, each under the
// anonymous stateid in place of the open's, answer knfsd's results: the READ
// byte for byte over a file holding the bytes knfsd read, the WRITE but for
// its verifier, which is the service's (RFC 20 section 5.4).
func TestReadAndWriteAnswerAsKnfsd(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	// READ's code is at 116 of the call, its arguments to the end; its result
	// runs from 44 to the reply's end.
	call, reply := golden(t, "knfsd-nfs4-nfs40-read-call"), golden(t, "knfsd-nfs4-nfs40-read-reply")
	put(t, rn, h, 0, []byte("deleg\n"))
	args := append(bytes.Clone(anonymous), call[136:]...)
	if got := member(t, rn, rn.Mem.Admin(), 0, h, codeRead, args, adaptertest.Expect{}); !bytes.Equal(got, reply[44:]) {
		t.Errorf("READ answered %x, knfsd %x", got, reply[44:])
	}
	// WRITE's code is at 152 of the call, its arguments to the end; its result
	// runs from 88, its verifier the last 8 bytes.
	call, reply = golden(t, "knfsd-nfs4-nfs41-write-call"), golden(t, "knfsd-nfs4-nfs41-write-reply")
	args = append(bytes.Clone(anonymous), call[172:]...)
	got := member(t, rn, rn.Mem.Admin(), 1, h, codeWrite, args, writeDue)
	if v := verifier(t, rn, h); len(got) != len(reply)-88 || !bytes.Equal(got[:16], reply[88:104]) || !bytes.Equal(got[16:], v[:]) {
		t.Errorf("WRITE answered %x, knfsd %x with the service's verifier %x", got, reply[88:], v)
	}
}

// READ's and WRITE's arguments, knfsd's captured ones, decode, and their
// replies encode into a pooled reply with room, READ's data lent as its
// segment, with no allocation (RFC 20 section 6.10).
func TestReadWriteCodecAllocatesNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	for _, c := range []struct {
		name string
		args []byte
		dec  interface {
			DecodeWire([]byte, uint32) (int, error)
		}
	}{
		{"READ", golden(t, "knfsd-nfs4-nfs40-read-call")[120:], new(readArgs)},
		{"WRITE", golden(t, "knfsd-nfs4-nfs41-write-call")[156:], new(writeArgs)},
	} {
		if n := testing.AllocsPerRun(100, func() { _, _ = c.dec.DecodeWire(c.args, 1) }); n != 0 {
			t.Errorf("%s's decode allocates %v times, want 0", c.name, n)
		}
	}
	seg := &resources.Buf{B: []byte("hello\n")}
	pool := resources.NewBufPool(resources.NewWaitBudget("allocs", 1<<30))
	for _, c := range []struct {
		name string
		res  interface {
			EncodeWire(uint32, *resources.Buf) error
		}
	}{
		{"READ", &readRes{Ok: &readResOk{EOF: true, Data: seg}}},
		{"WRITE", &writeRes{Ok: &writeResOk{Count: 6, Committed: stableHow{How: fileSync}}}},
	} {
		round := func() {
			out, _ := pool.TryGet(netip.Addr{}, 256)
			_ = c.res.EncodeWire(1, out)
			out.Release()
		}
		for range 3 {
			round() // warm the pool and the reply's lists of parts
		}
		if n := testing.AllocsPerRun(100, round); n != 0 {
			t.Errorf("%s's encode allocates %v times, want 0", c.name, n)
		}
	}
}
