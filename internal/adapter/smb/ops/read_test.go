package ops

import (
	"bytes"
	"encoding/binary"
	"math"
	"net/netip"
	"runtime"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A READ that ends at the file's end is a success only where it reached
// MinimumCount and, if it asked for a byte, read one. A MinimumCount above what
// was asked is never reached (MS-SMB2 3.3.5.12).
func TestAReadAtTheEndOfTheFile(t *testing.T) {
	content := pattern(10)
	f := newOpenFile(t, content)
	for _, c := range []struct {
		name          string
		offset        uint64
		length, least uint32
		status        core.Status
		want          []byte
	}{
		{"a byte at the end", 10, 1, 0, statusEndOfFile, nil},
		{"a byte at the end, one at the least", 10, 1, 1, statusEndOfFile, nil},
		{"a byte past the end", 12, 1, 0, statusEndOfFile, nil},
		{"nothing at the end", 10, 0, 0, 0, nil},
		{"nothing past the end", 12, 0, 0, 0, nil},
		{"nothing at the end, one byte at the least", 10, 0, 1, statusEndOfFile, nil},
		{"past the end, all that is left at the least", 6, 8, 4, 0, content[6:]},
		{"past the end, a byte more than is left at the least", 6, 8, 5, statusEndOfFile, nil},
		{"to the end", 8, 2, 2, 0, content[8:]},
		{"in the middle, more than it asks at the least", 2, 1, 2, statusEndOfFile, nil},
		{"nothing in the middle, one byte at the least", 2, 0, 1, statusEndOfFile, nil},
	} {
		rep := f.sends(t, 0x0311, readOf(f.id, c.offset, c.length, c.least))
		if rep.Status != c.status || (c.status == 0 && !bytes.Equal(rep.Msg[wire.HeaderLen:], readBody(c.want))) {
			t.Errorf("%s: status %#x and % x; want %#x and the bytes % x", c.name, uint32(rep.Status), rep.Msg[wire.HeaderLen:], uint32(c.status), c.want)
		}
	}
}

// A READ goes through an open granted read data or execute, as a Windows server
// takes it, and through one granted neither is STATUS_ACCESS_DENIED.
func TestTheRightAReadNeeds(t *testing.T) {
	content := pattern(5)
	f := newOpenFile(t, content)
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: f.file}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(0o777)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		access vfs.Access
		status core.Status
	}{
		{"read data", vfs.ReadData, 0},
		{"execute", vfs.Execute | vfs.ReadAttributes, 0},
		{"read attributes", vfs.ReadAttributes, statusAccessDenied},
		{"write data", vfs.WriteData, statusAccessDenied},
	} {
		rep := f.sends(t, 0x0311, readOf(f.grants(t, c.access), 0, 5, 0))
		if rep.Status != c.status || (c.status == 0 && !bytes.Equal(rep.Msg[wire.HeaderLen:], readBody(content))) {
			t.Errorf("%s: status %#x and % x; want %#x", c.name, uint32(rep.Status), rep.Msg[wire.HeaderLen:], uint32(c.status))
		}
	}
}

// A Read that fails after some bytes answers them where they reach MinimumCount,
// and its own error otherwise, with no byte: never the end of the file, and damaged
// content told from a device that failed.
func TestAReadThatFailsPartWay(t *testing.T) {
	const statusFileCorrupt core.Status = 0xC0000102
	content := pattern(10)
	f := newOpenFile(t, content)
	for failed, refused := range map[error]core.Status{
		vfs.ErrUnavailable: statusIODeviceError, vfs.ErrIO: statusIODeviceError, vfs.ErrCorrupt: statusFileCorrupt, vfs.ErrLost: statusIODeviceError,
	} {
		for _, c := range []struct {
			read   int
			least  uint32
			status core.Status
		}{
			{0, 0, refused},
			{3, 4, refused},
			{3, 11, refused},
			{4, 4, 0},
			{1, 0, 0},
		} {
			f.Faults.Tear(vfs.OpRead, c.read, failed)
			rep := f.sends(t, 0x0311, readOf(f.id, 0, 10, c.least))
			body := rep.Msg[wire.HeaderLen:]
			if rep.Status != c.status || (c.status == 0 && !bytes.Equal(body, readBody(content[:c.read]))) || (c.status != 0 && bytes.Contains(body, content[:3])) {
				t.Errorf("%v after %d bytes, %d at the least: status %#x and % x; want %#x", failed, c.read, c.least, uint32(rep.Status), body, uint32(c.status))
			}
		}
	}
}

// inRoom is READ msg run with room for a reply, as core gives it, and what it
// reserves of the room.
func (f *openFile) inRoom(t *testing.T, room int, msg []byte) (status core.Status, reply []byte, reserved int) {
	t.Helper()
	op := f.table.Ops[cmdRead]
	inv, _, err := op.Decode(msg[wire.HeaderLen:], 0x0311)
	if err != nil {
		t.Fatal(err)
	}
	r := &core.Request{Call: f.call, Version: 0x0311, State: f.s}
	f.s.Charge = binary.LittleEndian.Uint16(msg[6:])
	if reserved, err = inv.Bound(r, room); err != nil {
		t.Fatal(err)
	}
	if err := inv.Call(t.Context(), r); err != nil {
		status, _, _, _ = f.table.Errors.Map(err, op, r.Version)
		return status, nil, reserved
	}
	var out resources.Buf
	if err := inv.Encode(&out, 0x0311); err != nil {
		t.Fatal(err)
	}
	return 0, joined(&out), reserved
}

// A READ the server has less room for than it asks is answered what fits, as a
// success where that reaches MinimumCount. Where it does not, the client is told
// of the end of the file only if the file ends before MinimumCount, and
// otherwise that the server lacks the room.
func TestAReadPastTheRoomForItsReply(t *testing.T) {
	const beside = 16 // a READ's reply but its data
	content := pattern(10)
	f := newOpenFile(t, content)
	for _, c := range []struct {
		name          string
		room          int
		offset        uint64
		length, least uint32
		status        core.Status
		want          []byte
	}{
		{"one byte at the least", beside + 4, 0, 8, 1, 0, content[:4]},
		{"all at the least", beside + 4, 0, 8, 8, statusInsufficientResources, nil},
		{"what is left at the least", beside + 3, 6, 8, 4, statusInsufficientResources, nil},
		{"more than is left at the least", beside + 3, 6, 8, 5, statusEndOfFile, nil},
		{"more than it asks at the least", beside + 4, 0, 8, 9, statusEndOfFile, nil},
		{"room for all of it", beside + 8, 0, 8, 8, 0, content[:8]},
		{"no room, one byte at the least", beside, 0, 8, 1, 0, content[:1]},
	} {
		status, reply, reserved := f.inRoom(t, c.room, readOf(f.id, c.offset, c.length, c.least))
		if status != c.status || (status == 0 && !bytes.Equal(reply, readBody(c.want))) {
			t.Errorf("%s: status %#x and % x; want %#x and the bytes % x", c.name, uint32(status), reply, uint32(c.status), c.want)
		}
		if reserved > max(c.room, beside+1) || len(reply) > reserved {
			t.Errorf("%s: it reserves %d bytes of %d for a reply of %d", c.name, reserved, c.room, len(reply))
		}
	}
}

// A READ reserves its reply at the Length it asks, not at the most a READ
// answers, and one refused for its Length a reply of no data.
func TestWhatAReadReserves(t *testing.T) {
	f := newOpenFile(t, pattern(10))
	for _, c := range []struct {
		length uint32
		want   int
	}{
		{0, 17}, {1, 17}, {5, 21}, {8 << 20, 16 + 8<<20}, {8<<20 + 1, 17}, {math.MaxUint32, 17},
	} {
		if _, _, got := f.inRoom(t, math.MaxInt32, readOf(f.id, 0, c.length, 0)); got != c.want {
			t.Errorf("a READ of %d bytes reserves %d for its reply, want %d", c.length, got, c.want)
		}
	}
	// A pipe's for a session with no key reserves the small buffer at most.
	for _, c := range []struct {
		kind protocol.SessionKind
		pipe bool
		want int
	}{
		{protocol.SessionAuthenticated, true, 16 + 8<<20},
		{protocol.SessionGuest, false, 16 + 8<<20},
		{protocol.SessionGuest, true, protocol.KeylessReply},
		{protocol.SessionNull, true, protocol.KeylessReply},
	} {
		tree, session := *f.s.Tree, *f.s.Session
		tree.Pipe, session.Kind = c.pipe, c.kind
		f.s.Tree, f.s.Session = &tree, &session
		if _, _, got := f.inRoom(t, math.MaxInt32, readOf(f.id, 0, 8<<20, 0)); got != c.want {
			t.Errorf("a READ of 8 MiB by a session of kind %d, on a pipe's tree %t, reserves %d, want %d", c.kind, c.pipe, got, c.want)
		}
	}
}

// allocated is the bytes run allocates.
func allocated(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A READ or a WRITE past 8 MiB, or past what its CreditCharge pays for, is
// STATUS_INVALID_PARAMETER with no call made, and a READ draws no buffer first.
func TestATransferPastItsLimits(t *testing.T) {
	const most, credit = 8 << 20, 64 << 10
	f := newOpenFile(t, nil)
	for _, c := range []struct {
		name string
		msg  []byte
		paid uint64
		want core.Status
	}{
		{"a READ of 8 MiB", readOf(f.id, 0, most, 0), most, statusEndOfFile},
		{"a READ of 8 MiB and a byte", readOf(f.id, 0, most+1, 0), most + 1, statusInvalidParameter},
		{"a READ of 4 GiB less a byte", readOf(f.id, 0, math.MaxUint32, 0), math.MaxUint32, statusInvalidParameter},
		{"a READ of 64 KiB for a credit", readOf(f.id, 0, credit, 0), credit, statusEndOfFile},
		{"a READ of 64 KiB and a byte for a credit", readOf(f.id, 0, credit+1, 0), credit, statusInvalidParameter},
		{"a WRITE of 8 MiB and a byte", writeOf(f.id, 0, 0, make([]byte, most+1)), most + 1, statusInvalidParameter},
		{"a WRITE of 64 KiB and a byte for a credit", writeOf(f.id, 0, 0, make([]byte, credit+1)), credit, statusInvalidParameter},
	} {
		msg := charged(c.msg, c.paid)
		spent := allocated(func() {
			if rep := f.sends(t, 0x0311, msg); rep.Status != c.want {
				t.Errorf("%s: status %#x, want %#x", c.name, uint32(rep.Status), uint32(c.want))
			}
		})
		if c.want != statusInvalidParameter {
			continue
		}
		if f.svc.reads+f.svc.writes != 0 || spent > most/2 {
			t.Errorf("%s: refused after %d calls and %d bytes allocated, want no call and no buffer", c.name, f.svc.reads+f.svc.writes, spent)
		}
	}
	// The service refuses these for want of space, so none is kept past the test.
	for _, n := range []int{most, credit} {
		f.Faults.Fail(vfs.OpWrite, vfs.ErrNoSpace)
		rep := f.sends(t, 0x0311, writeOf(f.id, 0, 0, make([]byte, n)), vfs.OpWrite)
		if rep.Status != wire.StatusDiskFull || len(f.svc.bytes) != n {
			t.Errorf("a WRITE of %d bytes, paid for: status %#x, and %d bytes at the service; want the service's, and all of them", n, uint32(rep.Status), len(f.svc.bytes))
		}
	}
}

// A file's largest offset is 2^63 - 1: a READ or a WRITE whose bytes would end
// past it, or that starts past it, is STATUS_INVALID_PARAMETER with no call
// made, and one that ends there reaches the service.
func TestATransferPastTheLargestOffset(t *testing.T) {
	const largest = math.MaxInt64
	f := newOpenFile(t, pattern(10))
	for _, c := range []struct {
		offset uint64
		n      uint32
		served bool
	}{
		{largest - 1, 1, true},
		{largest, 0, true},
		{largest, 1, false},
		{largest + 1, 0, false},
		{largest + 1, 1, false},
		{math.MaxUint64, 0, false},
		{math.MaxUint64, 1, false},
	} {
		var write []vfs.Op
		if c.served {
			write = append(write, vfs.OpWrite)
		}
		for _, m := range []struct {
			name string
			msg  []byte
			due  []vfs.Op
		}{
			{"READ", readOf(f.id, c.offset, c.n, 0), nil},
			{"WRITE", writeOf(f.id, c.offset, 0, make([]byte, c.n)), write},
		} {
			if len(m.due) > 0 {
				f.Faults.Fail(vfs.OpWrite, vfs.ErrNoSpace) // no store here holds a file that long
			}
			rep := f.sends(t, 0x0311, m.msg, m.due...)
			if served := f.svc.reads+f.svc.writes == 1; served != c.served || served == (rep.Status == statusInvalidParameter) {
				t.Errorf("a %s of %d bytes at %d: status %#x, a call made: %t; want a call: %t", m.name, c.n, c.offset, uint32(rep.Status), served, c.served)
			}
		}
	}
}

// Data by RDMA is refused on a connection that has none, from SMB 3.0 on;
// before it the Channel is reserved, and ignored.
func TestATransferByRDMAIsRefused(t *testing.T) {
	const channel = wire.HeaderLen + 36 // a READ's; a WRITE's is 4 before
	f := newOpenFile(t, pattern(10))
	for v, want := range map[core.Version]core.Status{0x0210: 0, 0x0300: statusInvalidParameter, 0x0302: statusInvalidParameter, 0x0311: statusInvalidParameter} {
		read, write := readOf(f.id, 0, 5, 0), writeOf(f.id, 0, 0, pattern(5))
		read[channel], write[channel-4] = 1, 1
		if rep := f.sends(t, v, read); rep.Status != want {
			t.Errorf("a READ on channel 1 at %#x: status %#x, want %#x", v, uint32(rep.Status), uint32(want))
		}
		var due []vfs.Op
		if want == 0 {
			due = []vfs.Op{vfs.OpWrite}
		}
		if rep := f.sends(t, v, write, due...); rep.Status != want {
			t.Errorf("a WRITE on channel 1 at %#x: status %#x, want %#x", v, uint32(rep.Status), uint32(want))
		}
	}
}

// A READ's and a WRITE's codecs allocate nothing, a READ's data lent to its
// reply (RFC 20 section 6.10).
func TestReadAndWriteCodecsAllocateNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	read, write := golden(t, "samba-io-read-request")[wire.HeaderLen:], golden(t, "samba-io-write-request")[wire.HeaderLen:]
	var a readRequest
	var b writeRequest
	pool := resources.NewBufPool(resources.NewWaitBudget("allocs", 1<<30))
	reply := &readResponse{Data: &resources.Buf{B: capturedFile}}
	encode := func(e func(out *resources.Buf) error) func() error {
		return func() error {
			out, _ := pool.TryGet(netip.Addr{}, 256)
			defer out.Release()
			return e(out)
		}
	}
	for _, c := range []struct {
		name string
		run  func() error
	}{
		{"a READ's request", func() error { _, err := a.DecodeWire(read, 0x0311); return err }},
		{"a WRITE's request", func() error { _, err := b.DecodeWire(write, 0x0311); return err }},
		{"a READ's reply", encode(func(out *resources.Buf) error { return reply.EncodeWire(0x0311, out) })},
		{"a WRITE's reply", encode(func(out *resources.Buf) error { return (&writeResponse{Count: 5}).EncodeWire(0x0311, out) })},
	} {
		var err error
		run := func() { err = c.run() }
		for range 3 {
			run() // the pool and the reply's list of parts
		}
		if n := testing.AllocsPerRun(100, run); n != 0 || err != nil {
			t.Errorf("%s: %v allocations, %v; want none", c.name, n, err)
		}
	}
}

// A READ draws its buffer from the pool and gives it back with its reply, so
// one after another allocates nothing of a file's size, also where the file
// holds far less than was asked.
func TestAReadReusesItsBuffer(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("under the race detector the pool drops some of what it is given")
	}
	const asked, runs = 1 << 20, 50
	f := newOpenFile(t, pattern(10))
	h := &Handlers{VFS: f.Mem, Reads: resources.NewBufPool(f.reads)}
	req := readRequest{readMessage: readMessage{FileIDPersistent: f.id.Persistent, FileIDVolatile: f.id.Volatile, Length: asked}, Sent: asked}
	f.s.Charge = 16
	read := func() {
		res, err := h.read(t.Context(), &core.Request{Call: f.call, Version: 0x0311, State: f.s}, req)
		if err != nil {
			t.Fatal(err)
		}
		if n := f.reads.Reserved(); n < asked {
			t.Fatalf("a READ holds %d bytes of the pool, want its %d", n, asked)
		}
		res.Release()
	}
	read()
	if per := allocated(func() {
		for range runs {
			read()
		}
	}) / runs; per > asked/16 {
		t.Errorf("a READ allocates %d bytes, want its buffer drawn from the pool", per)
	}
	if n := f.reads.Reserved(); n != 0 {
		t.Errorf("%d bytes of the pool are held once every reply is released, want none", n)
	}
}

// A READ refused after its Read gives its buffer back.
func TestARefusedReadGivesItsBufferBack(t *testing.T) {
	f := newOpenFile(t, pattern(10))
	for _, refuse := range []func() []byte{
		func() []byte { f.Faults.Fail(vfs.OpRead, vfs.ErrIO); return readOf(f.id, 0, 10, 0) },
		func() []byte { return readOf(f.id, 10, 10, 0) },
	} {
		rep := f.sends(t, 0x0311, refuse())
		if n := f.reads.Reserved(); rep.Status == 0 || f.svc.reads != 1 || n != 0 {
			t.Errorf("status %#x after %d reads, and %d bytes of the pool held; want a refusal after one, and none", uint32(rep.Status), f.svc.reads, n)
		}
	}
}

// openErrors is what the service says of an open it holds no more, and of one it
// holds for another client.
var openErrors = []struct {
	kind vfs.StateKind
	gone bool
}{
	{vfs.StateBadState, true}, {vfs.StateStaleState, true}, {vfs.StateStaleClient, true}, {vfs.StateNotYours, false}, {vfs.StateOpenMode, false},
}

// A READ, a WRITE and a LOCK are on the open their FileId names, and a related one
// on its chain's. One that names none is STATUS_FILE_CLOSED with no call made.
func TestTheOpenAFileIdNames(t *testing.T) {
	f := newOpenFile(t, pattern(10))
	first, _ := f.s.Files.Get(f.s.Tree.ID, f.id)
	f.id = f.opens(t, false)
	for _, c := range []struct {
		name  string
		id    wire.FileID
		chain bool        // it is related, after a member on the first open
		ref   vfs.OpenRef // the open it reaches; zero: none
	}{
		{"its FileId", f.id, false, f.ref},
		{"its chain's", relatedID, true, first.Ref},
		{"none", wire.FileID{Persistent: 1, Volatile: 99}, false, vfs.OpenRef{}},
	} {
		served, want := c.ref.Open != 0, statusFileClosed
		if served {
			want = statusOK
		}
		for _, m := range []struct {
			name string
			msg  []byte
			due  []vfs.Op
		}{
			{"READ", readOf(c.id, 0, 5, 0), nil},
			{"WRITE", writeOf(c.id, 0, 0, pattern(5)), []vfs.Op{vfs.OpWrite}},
			{"LOCK", lockOf(c.id, 0, element{100, 1, shared | failNow}), []vfs.Op{vfs.OpLock}},
		} {
			if !served {
				m.due = nil
			}
			setCurrent(f.s, first)
			f.svc.ref = vfs.OpenRef{}
			if c.chain {
				m.msg[16] |= wire.FlagRelatedOperations // the header's Flags, whose first byte has the bit
			}
			if rep := f.sends(t, 0x0311, m.msg, m.due...); rep.Status != want || f.svc.ref.Open != c.ref.Open {
				t.Errorf("a %s of %s: status %#x through %+v; want %#x through %+v", m.name, c.name, uint32(rep.Status), f.svc.ref, uint32(want), c.ref)
			}
		}
	}
}

// A READ and a WRITE of a FileId whose CLOSE succeeded are STATUS_FILE_CLOSED with no
// call made. Catches an entry the CLOSE left in the table.
func TestATransferAfterTheClose(t *testing.T) {
	f := newOpenFile(t, pattern(10))
	if rep := f.sends(t, 0x0311, byFileIDMessage(cmdClose, 0, f.id), vfs.OpClose); rep.Status != 0 {
		t.Fatalf("the CLOSE is answered %#x, want success", uint32(rep.Status))
	}
	for name, msg := range map[string][]byte{"READ": readOf(f.id, 0, 5, 0), "WRITE": writeOf(f.id, 0, 0, pattern(5))} {
		if rep := f.sends(t, 0x0311, msg); rep.Status != statusFileClosed || f.svc.reads+f.svc.writes != 0 {
			t.Errorf("a %s after it: status %#x with %d calls, want %#x with none", name, uint32(rep.Status), f.svc.reads+f.svc.writes, uint32(statusFileClosed))
		}
	}
}

// Each member of the chain CREATE, WRITE, CLOSE, READ is on the file the CREATE
// opened, until the CLOSE. Catches a member served after its chain's close.
func TestAChainEndsWithItsClose(t *testing.T) {
	const size = 5
	f := newOpened(t, 0)
	f.open(t, "file.txt", readData|writeData, 0)
	for _, m := range []struct {
		name string
		msg  []byte
		due  vfs.Op
		want core.Status
	}{
		{"WRITE", writeOf(relatedID, 0, 0, pattern(size)), vfs.OpWrite, statusOK},
		{"CLOSE", byFileIDMessage(cmdClose, 0, relatedID), vfs.OpClose, statusOK},
		{"READ", readOf(relatedID, 0, size, 0), 0, statusFileClosed},
	} {
		m.msg[headerFlags] |= relatedFlag
		q := smbharness.Request{Msg: m.msg, Version: 0x0311, Call: f.call, State: f.state, Expect: adaptertest.Expect{Call: m.due}}
		if rep := smbharness.Row(t, f.Runner, f.table, q); rep.Status != m.want {
			t.Errorf("the %s is answered %#x, want %#x", m.name, uint32(rep.Status), uint32(m.want))
		}
	}
	if file, _ := f.stat(t, "file.txt"); file.Size != size {
		t.Errorf("the file has %d bytes, want the %d written", file.Size, size)
	}
}

// A READ, a WRITE and an IOCTL refused for what they ask have named their chain's
// file, an IOCTL that should name none included, and the CLOSE related to each closes
// it (RFC 22 §16.5). Catches a handler that refuses a request before it looks up its
// FileId, and so leaves the file open.
func TestACloseAfterARefusedRequestClosesItsFile(t *testing.T) {
	const credit, validateNegotiateInfo = 64 << 10, 0x00140204
	for name, c := range map[string]struct {
		msg  func(id wire.FileID) []byte
		want core.Status
	}{
		"a READ its credit does not pay for":  {func(id wire.FileID) []byte { return charged(readOf(id, 0, credit+1, 0), credit) }, statusInvalidParameter},
		"a WRITE its credit does not pay for": {func(id wire.FileID) []byte { return charged(writeOf(id, 0, 0, make([]byte, credit+1)), credit) }, statusInvalidParameter},
		"an IOCTL that is no FSCTL": {func(id wire.FileID) []byte {
			msg := ioctlMessage(requestResumeKey, id, nil)
			binary.LittleEndian.PutUint32(msg[flags:], 0)
			return msg
		}, statusNotSupported},
		"an IOCTL about no open": {func(id wire.FileID) []byte { return ioctlMessage(validateNegotiateInfo, id, nil) }, statusInvalidParameter},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			id := f.open(t, "file.txt", readData|writeData, 0)
			f.state.Current = nil // the CREATE was sent alone
			q := smbharness.Request{Msg: c.msg(id), Version: 0x0311, Call: f.call, State: f.state}
			if rep := smbharness.Row(t, f.Runner, f.table, q); rep.Status != c.want {
				t.Fatalf("it is answered %#x, want %#x", uint32(rep.Status), uint32(c.want))
			}
			if status, _ := f.closeOf(t, 0, relatedID, true); status != statusOK {
				t.Errorf("the CLOSE related to it is answered %#x, want success", uint32(status))
			}
		})
	}
}

// The CLOSE related to a request whose FileId names no open is STATUS_FILE_CLOSED, as
// smbtorture's smb2.compound.related5 and invalid3 expect. Catches a chain taken for
// one that named no file, whose status is another.
func TestACloseAfterAFileIDThatNamesNothing(t *testing.T) {
	const createOrGetObjectID, validateNegotiateInfo = 0x000900C0, 0x00140204
	closes := byFileIDMessage(cmdClose, 0, relatedID)
	binary.LittleEndian.PutUint32(closes[headerFlags:], 0) // it starts the chain
	for name, c := range map[string]struct {
		msg  []byte
		want core.Status
	}{
		"an IOCTL":               {ioctlMessage(createOrGetObjectID, relatedID, nil), statusFileClosed},
		"an IOCTL about no open": {ioctlMessage(validateNegotiateInfo, wire.FileID{Persistent: 1, Volatile: 1}, nil), statusInvalidParameter},
		"a CLOSE":                {closes, statusFileClosed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpened(t, 0)
			rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: c.msg, Version: 0x0311, Call: f.call, State: f.state})
			after, _ := f.closeOf(t, 0, relatedID, false)
			if rep.Status != c.want || after != statusFileClosed {
				t.Errorf("it and the CLOSE related to it are answered %#x and %#x, want %#x and STATUS_FILE_CLOSED", uint32(rep.Status), uint32(after), uint32(c.want))
			}
		})
	}
}

// An open the service holds no more leaves the session's table, and one it holds for
// another client stays.
func TestAnOpenTheServiceDropped(t *testing.T) {
	f := newOpenFile(t, pattern(10))
	for _, c := range openErrors {
		for _, m := range []struct {
			op  vfs.Op
			msg func(id wire.FileID) []byte
			due []vfs.Op
		}{
			{vfs.OpRead, func(id wire.FileID) []byte { return readOf(id, 0, 5, 0) }, nil},
			{vfs.OpWrite, func(id wire.FileID) []byte { return writeOf(id, 0, 0, pattern(5)) }, []vfs.Op{vfs.OpWrite}},
			{vfs.OpLock, func(id wire.FileID) []byte { return lockOf(id, 0, element{100, 1, shared}) }, []vfs.Op{vfs.OpLock}},
			{vfs.OpUnlock, func(id wire.FileID) []byte { return lockOf(id, 0, element{100, 1, unlock}) }, []vfs.Op{vfs.OpUnlock}},
		} {
			id := f.opens(t, false)
			f.Faults.Fail(m.op, &vfs.StateError{Kind: c.kind})
			rep := f.sends(t, 0x0311, m.msg(id), m.due...)
			_, held := f.s.Files.Get(f.s.Tree.ID, id)
			if rep.Status == 0 || held == c.gone {
				t.Errorf("%s answered %v: status %#x, in the session's table %t; want %t", m.op, &vfs.StateError{Kind: c.kind}, uint32(rep.Status), held, !c.gone)
			}
		}
	}
}
