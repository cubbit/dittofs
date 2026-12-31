package ops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

const (
	pipeTransceive = 0x0011C017
	pipePeek       = 0x0011400C
	pipeWait       = 0x00110018

	statusPipeBroken           core.Status = 0xC000014B
	statusInvalidDeviceRequest core.Status = 0xC0000010

	aFragment = 4280 // the bytes the captured client reads and takes an answer in

	ioctlInput = wire.HeaderLen + 56 // where an IOCTL's input lies (MS-SMB2 2.2.31)

	// The bounds of RFC 22 section 5.2.
	pipesOfAConnection = 1024
	keylessPipeBytes   = 128 << 10
)

// onPipes is a session's client on a tree of IPC$, which it connected.
func onPipes(t *testing.T) *opened {
	t.Helper()
	f := newOpened(t, 0)
	f.ipc(t)
	return f
}

// ipc connects another tree of the session, to IPC$, and uses it.
func (f *opened) ipc(t *testing.T) {
	t.Helper()
	f.state.TreeMade = false
	rep, _ := f.run(t, f.state, f.call, connect(t, `\\nas\IPC$`))
	connected(t, rep, f.state)
	f.state.TreeMade = false
}

// row sends msg, due no mutating call, and answers its status and its body.
func (f *opened) row(t *testing.T, msg []byte) (core.Status, []byte) {
	t.Helper()
	return f.rowAt(t, 0x0311, msg)
}

// rowAt is row on a connection of dialect v.
func (f *opened) rowAt(t *testing.T, v core.Version, msg []byte) (core.Status, []byte) {
	t.Helper()
	f.state.Current = nil
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: v, Call: f.call, State: f.state})
	return rep.Status, rep.Msg[wire.HeaderLen:]
}

// pipe opens the pipe of that name.
func (f *opened) pipe(t *testing.T, name string) wire.FileID {
	t.Helper()
	status, res := f.create(t, createMessage{Name: name, DesiredAccess: readData | writeData, CreateDisposition: openOnly}, false)
	if status != 0 {
		t.Fatalf("a CREATE of the pipe %s is answered %#x", name, uint32(status))
	}
	return wire.FileID{Persistent: res.FileIDPersistent, Volatile: res.FileIDVolatile}
}

// everyCall serves f from here on a service whose every call but except fails, and
// answers what says which of them came since. The runner has every fault of its
// own service fire, so this one is another.
func (f *opened) everyCall(except ...vfs.Op) (made func() []vfs.Op) {
	faults := vfstest.Faults(f.calls)
	f.table = Table(&Handlers{VFS: faults})
	var armed []vfs.Op
	for op := vfs.OpPropose; op <= vfs.OpLease; op++ {
		if !slices.Contains(except, op) {
			armed = append(armed, op)
			faults.Fail(op, errors.New("a call no pipe may make"))
		}
	}
	return func() []vfs.Op {
		left := faults.Disarm()
		return slices.DeleteFunc(armed, func(op vfs.Op) bool { return slices.Contains(left, op) })
	}
}

// The captured client's bind and its NetShareEnumAll, as it sent them.
func rpcBind(t *testing.T) []byte {
	return golden(t, "samba-tree-pipetransceive-request")[ioctlInput:]
}
func rpcShares(t *testing.T) []byte { return golden(t, "samba-tree-enumshares-request")[ioctlInput:] }

// IPC$ opens the pipes it serves by their names in any case, each with a FileId
// whose persistent half is 0, and no other: a pipe not served, one spelled
// with its path, and none are not found.
func TestAPipeIsOpenedByItsName(t *testing.T) {
	f := onPipes(t)
	for _, name := range []string{"srvsvc", "wkssvc", "lsarpc", "SrvSvc", "LSARPC"} {
		status, res := f.create(t, createMessage{Name: name, CreateDisposition: openOnly}, false)
		// MS-SMB2 2.2.14: opened, a normal file, no oplock, no time and no size.
		want := createResponse{CreateAction: 1, FileAttributes: 0x80, FileIDVolatile: res.FileIDVolatile}
		if status != 0 || res.FileIDVolatile == 0 || res.Contexts != nil {
			t.Fatalf("a CREATE of %s is answered %#x with %+v", name, uint32(status), res)
		}
		if got := res; got.CreateAction != want.CreateAction || got.FileAttributes != want.FileAttributes || got.FileIDPersistent != 0 ||
			got.OplockLevel != 0 || got.CreationTime|got.ChangeTime|got.EndOfFile|got.AllocationSize != 0 {
			t.Errorf("a CREATE of %s is answered %+v, want %+v", name, got, want)
		}
	}
	for _, name := range []string{"samr", "", `pipe\srvsvc`, "srvsvc\x00"} {
		if status, _ := f.create(t, createMessage{Name: name, CreateDisposition: openOnly}, false); status != statusObjectNameNotFound {
			t.Errorf("a CREATE of the pipe %q is answered %#x, want %#x", name, uint32(status), uint32(statusObjectNameNotFound))
		}
	}
}

// The captured client lists the shares over a pipe, from its CREATE to its
// CLOSE, and the service is asked for the shares alone.
func TestSharesAreListedOverAPipe(t *testing.T) {
	f := onPipes(t)
	const (
		pastAnyFile = 1 << 63
		typeAt      = 2 // of a PDU (C706 12.6.1)
		bindAck     = 12
	)
	made := f.everyCall(vfs.OpListShares)
	f.calls.made = nil
	id := f.pipe(t, "srvsvc")
	if status, _ := f.row(t, writeOf(id, 0, 0, rpcBind(t))); status != 0 {
		t.Fatalf("a WRITE of a bind is answered %#x", uint32(status))
	}
	status, body := f.row(t, readOf(id, pastAnyFile, aFragment, aFragment)) // neither its offset nor its least means anything on a pipe
	if status != 0 || len(body) <= readFixed+typeAt || body[readFixed+typeAt] != bindAck {
		t.Fatalf("a READ of a bind's answer is answered %#x with % x", uint32(status), body)
	}
	status, out := f.control(t, pipeTransceive, id, rpcShares(t), aFragment, false)
	if name := utf16le(f.Mem.Store.Share.Name); status != 0 || !bytes.Contains(out, name) {
		t.Errorf("NetShareEnumAll is answered %#x with % x, want the share %s in it", uint32(status), out, f.Mem.Store.Share.Name)
	}
	if !slices.Equal(f.calls.made, []vfs.Op{vfs.OpListShares}) {
		t.Errorf("NetShareEnumAll asked the service %v, want the shares once", f.calls.made)
	}
	if status := f.flushOf(t, id, false); status != 0 {
		t.Errorf("a FLUSH of a pipe is answered %#x, want success", uint32(status))
	}
	if status, res := f.closeOf(t, postQuery, id, false); status != 0 || res != (closeResponse{}) {
		t.Errorf("a CLOSE of a pipe is answered %#x with %+v, want success and no attributes", uint32(status), res)
	}
	if _, ok := f.state.Files.Get(f.state.Tree.ID, id); ok {
		t.Error("a closed pipe keeps its FileId's entry")
	}
	if status, _ := f.closeOf(t, 0, id, false); status != statusFileClosed {
		t.Errorf("a second CLOSE of a pipe is answered %#x, want %#x", uint32(status), uint32(statusFileClosed))
	}
	if got := made(); len(got) != 0 {
		t.Errorf("a pipe made the calls %v", got)
	}
}

// utf16le is s as an RPC string has it.
func utf16le(s string) []byte {
	var b []byte
	for _, c := range []byte(s) {
		b = append(b, c, 0)
	}
	return b
}

// What a file takes and a pipe does not is refused with no service call: a LOCK,
// a QUERY_INFO, a SET_INFO, a QUERY_DIRECTORY, and every control code of a file.
func TestAPipeIsNoFile(t *testing.T) {
	f := onPipes(t)
	id := f.pipe(t, "srvsvc")
	made := f.everyCall()
	query := append([]byte{41, 0, 1, 5}, make([]byte, 20)...) // QUERY_INFO of FileStandardInformation (MS-SMB2 2.2.37)
	binary.LittleEndian.PutUint32(query[4:], 1024)
	query = binary.LittleEndian.AppendUint64(query, id.Persistent)
	query = append(binary.LittleEndian.AppendUint64(query, id.Volatile), 0)
	for name, msg := range map[string][]byte{
		"a LOCK":            lockOf(id, 0, element{0, 1, exclusive | failNow}),
		"an unlock":         lockOf(id, 0, element{0, 1, unlock}),
		"a LOCK of nothing": lockOf(id, 0),
		"a QUERY_INFO":      command(uint16(wire.CommandQueryInfo), query...),
		"a SET_INFO":        sets{ofFile, setBasic, basicOf(0, 0, 1, 0, 0)}.of(id),
	} {
		if status, _ := f.row(t, msg); status != statusNotSupported {
			t.Errorf("%s on a pipe is answered %#x, want %#x", name, uint32(status), uint32(statusNotSupported))
		}
	}
	if status, _ := f.row(t, search{pattern: "*"}.of(id)); status != statusInvalidParameter { // as any open of no directory (MS-SMB2 3.3.5.18)
		t.Errorf("a QUERY_DIRECTORY on a pipe is answered %#x, want %#x", uint32(status), uint32(statusInvalidParameter))
	}
	for code, row := range ioctl.Table(&ioctl.Handlers{}) {
		if row.Names != ioctl.File && row.Names != ioctl.Any {
			continue
		}
		want := statusNotSupported
		if code == copychunk || code == copychunkWrite {
			want = statusInvalidParameter // the limits (MS-SMB2 3.3.5.15.6)
		}
		if status, _ := f.control(t, code, id, nil, 4096, false); status != want {
			t.Errorf("control code %#x on a pipe is answered %#x, want %#x", code, uint32(status), uint32(want))
		}
	}
	if got := made(); len(got) != 0 {
		t.Errorf("requests on a pipe made the calls %v", got)
	}
}

func TestAFileTakesNoPipesControlCode(t *testing.T) {
	f := newOpened(t, 0)
	f.put(t, "f", nil)
	file := f.open(t, "f", readData|writeData, 0)
	for _, code := range []uint32{pipeTransceive, pipePeek} {
		if status, _ := f.control(t, code, file, nil, 4096, false); status != statusNotSupported {
			t.Errorf("a pipe's control code %#x on a file is answered %#x, want %#x", code, uint32(status), uint32(statusNotSupported))
		}
	}
}

// A pipe is no source of a copy or a clone from another tree: its FileId names no
// open there, and no call is made.
func TestAPipeIsNoSourceOfACopy(t *testing.T) {
	f := newOpened(t, 0)
	f.put(t, "dst", nil)
	files, dst := f.state.Tree, f.open(t, "dst", readData|writeData, 0)
	f.ipc(t)
	pipe := f.pipe(t, "srvsvc")
	f.state.Tree = files
	key := f.key(t, dst) // names dst; its first 16 bytes are the FileId
	binary.LittleEndian.PutUint64(key, pipe.Persistent)
	binary.LittleEndian.PutUint64(key[8:], pipe.Volatile)
	made := f.everyCall()
	for _, code := range []uint32{copychunk, copychunkWrite} {
		if status, _ := f.control(t, code, dst, copyInput(key, 1, chunk{0, 0, 1}), 12, false); status != statusObjectNameNotFound {
			t.Errorf("a copy, %#x, from a pipe is answered %#x, want %#x", code, uint32(status), uint32(statusObjectNameNotFound))
		}
	}
	f.clones(t, "from a pipe", pipe, dst, span{0, 0, 1}, false, statusInvalidHandle)
	if got := made(); len(got) != 0 {
		t.Errorf("copies from a pipe made the calls %v", got)
	}
}

// A transceive is answered as much of the reply as its client takes, and says
// where that is not all of it; a peek says how much there is and takes none. The
// READs after them have the rest, in order, as successes.
func TestAReplyIsReadInParts(t *testing.T) {
	const peekHead, room = 16, 20 // MS-FSCC 2.3.46's fields before its data
	f := onPipes(t)
	want := func(name string, status core.Status, got []byte, wantStatus core.Status, want []byte) {
		t.Helper()
		if status != wantStatus || !bytes.Equal(got, want) {
			t.Errorf("%s is answered %#x with % x, want %#x with % x", name, uint32(status), got, uint32(wantStatus), want)
		}
	}
	peeked := func(held int, data []byte) []byte {
		b := binary.LittleEndian.AppendUint32([]byte{3, 0, 0, 0}, uint32(held)) // connected
		return append(append(b, make([]byte, 8)...), data...)
	}

	id := f.pipe(t, "srvsvc")
	status, out := f.control(t, pipePeek, id, nil, 100, false)
	want("a peek of an empty pipe", status, out, statusOK, peeked(0, nil))

	status, whole := f.control(t, pipeTransceive, id, rpcBind(t), aFragment, false)
	if status != 0 || len(whole) < 2*room {
		t.Fatalf("a bind is answered %#x with % x", uint32(status), whole)
	}
	status, out = f.control(t, pipePeek, id, nil, 100, false)
	want("a peek of a pipe read empty", status, out, statusOK, peeked(0, nil))

	// Another pipe's bind has the same answer but for its association group.
	id = f.pipe(t, "srvsvc")
	const groupAt, groupLen = 20, 4 // of a bind_ack (C706 12.6.4.4)
	const pastGroup = groupAt + groupLen
	status, first := f.control(t, pipeTransceive, id, rpcBind(t), room, false)
	want("a transceive with room for less", status, first, statusBufferOverflow, whole[:room])
	left := len(whole) - room
	status, out = f.control(t, pipePeek, id, nil, peekHead+groupAt, false)
	if status != statusBufferOverflow || len(out) != peekHead+groupAt || !bytes.Equal(out[:peekHead], peeked(left, nil)) || !bytes.Equal(out[peekHead+groupLen:], whole[pastGroup:][:groupAt-groupLen]) {
		t.Errorf("a peek with room for less is answered %#x with % x, want %d bytes waiting", uint32(status), out, left)
	}
	status, all := f.control(t, pipePeek, id, nil, uint32(peekHead+left), false)
	if status != 0 || !bytes.Equal(all, peeked(left, append(bytes.Clone(out[peekHead:][:groupLen]), whole[pastGroup:]...))) {
		t.Errorf("a peek with room for all is answered %#x with % x", uint32(status), all)
	}
	if status, _ := f.control(t, pipePeek, id, nil, peekHead-1, false); status != statusBufferTooSmall {
		t.Errorf("a peek with no room for its fields is answered %#x, want %#x", uint32(status), uint32(statusBufferTooSmall))
	}
	status, out = f.control(t, pipePeek, id, nil, 0, false)
	want("a peek with no room at all", status, out, statusOK, nil)
	got, body := f.row(t, readOf(id, 0, 10, 0))
	want("a READ of a part", got, body, statusOK, readBody(all[peekHead:][:10]))
	got, body = f.row(t, readOf(id, 0, 0, 0))
	want("a READ of nothing", got, body, statusOK, readBody(nil))
	got, body = f.row(t, readOf(id, 0, aFragment, 0))
	want("a READ of more than is left", got, body, statusOK, readBody(all[peekHead+10:]))
	status, out = f.control(t, pipePeek, id, nil, 0, false)
	want("a peek of an empty pipe with no room at all", status, out, statusOK, nil)

	bind := rpcBind(t)
	status, out = f.control(t, pipeTransceive, id, bind[:len(bind)/2], aFragment, false)
	want("a transceive of half a request", status, out, statusOK, nil)
}

// A wait for a pipe served is answered at once, whatever its timeout says, and
// for any other name, a malformed one included, not found. One that names an open
// is refused.
func TestAPipeWaitNeverWaits(t *testing.T) {
	f := onPipes(t)
	id := f.pipe(t, "srvsvc")
	// A wait with no timeout stated, which means the server's (MS-FSCC 2.3.49).
	wait := func(name string, length int) []byte {
		b := binary.LittleEndian.AppendUint32(make([]byte, 8), uint32(length))
		return append(append(b, 0, 0), utf16le(name)...)
	}
	for _, c := range []struct {
		name  string
		id    wire.FileID
		input []byte
		want  core.Status
	}{
		{"srvsvc", relatedID, wait("srvsvc", 12), statusOK},
		{"WKSSVC", relatedID, wait("WKSSVC", 12), statusOK},
		{"lsarpc", relatedID, wait("lsarpc", 12), statusOK},
		{"an unknown name", relatedID, wait("spoolss", 14), statusObjectNameNotFound},
		{"a name cut short", relatedID, wait("srvsvc", 14), statusObjectNameNotFound},
		{"a name of half a character", relatedID, wait("srvsvc", 11), statusObjectNameNotFound},
		{"no name", relatedID, nil, statusObjectNameNotFound},
		{"an open's FileId", id, wait("srvsvc", 12), statusInvalidParameter},
	} {
		if status, out := f.control(t, pipeWait, c.id, c.input, 0, false); status != c.want || len(out) != 0 {
			t.Errorf("a wait for %s is answered %#x with % x, want %#x", c.name, uint32(status), out, uint32(c.want))
		}
	}
}

// A pipe removed between two members of a chain is closed to the next, and so is
// one of a tree that was disconnected, which makes no service call.
func TestARemovedPipeIsClosed(t *testing.T) {
	f := onPipes(t)
	id := f.pipe(t, "srvsvc")
	f.state.Current = nil
	related := func() core.Status {
		return smbharness.Row(t, f.Runner, f.table, smbharness.Request{
			Msg: byFileIDMessage(cmdFlush, 0, relatedID), Version: 0x0311, Call: f.call, State: f.state,
		}).Status
	}
	if status := f.flushOf(t, id, false); status != 0 {
		t.Fatalf("a FLUSH is answered %#x", uint32(status))
	}
	if status := related(); status != 0 {
		t.Fatalf("a related FLUSH is answered %#x", uint32(status))
	}
	was, _ := f.state.Files.Get(f.state.Tree.ID, id)
	was.Pipe.Close() // as another request's CLOSE does
	f.state.Files.Remove(id)
	if status := related(); status != statusFileClosed {
		t.Errorf("a related member after its pipe was removed is answered %#x, want %#x", uint32(status), uint32(statusFileClosed))
	}

	id = f.pipe(t, "srvsvc")
	tree := f.state.Tree
	open, _ := f.state.Files.Get(tree.ID, id)
	made := f.everyCall()
	f.disconnect(t, "IPC$")
	if got := made(); len(got) != 0 {
		t.Errorf("a disconnect of IPC$ made the calls %v", got)
	}
	if err := open.Pipe.Write(t.Context(), f.call, rpcBind(t)); !errors.Is(err, protocol.ErrPipeClosed) {
		t.Errorf("a pipe of a disconnected tree answers a write %v, want %v", err, protocol.ErrPipeClosed)
	}
	// Each CREATE that was on its way as the tree went gives its place back.
	for i := range pipesOfAConnection + 1 {
		f.state.Tree = tree
		if status, _ := f.create(t, createMessage{Name: "srvsvc", CreateDisposition: openOnly}, false); status != statusNetworkNameDeleted {
			t.Fatalf("CREATE %d on a disconnected tree is answered %#x, want %#x", i+1, uint32(status), uint32(statusNetworkNameDeleted))
		}
	}
}

// Bytes that are no RPC are answered a fault, and the pipe takes nothing after,
// nor has anything to read once the fault is.
func TestAPipeOfNoRPCIsBroken(t *testing.T) {
	f := onPipes(t)
	id := f.pipe(t, "srvsvc")
	for i, want := range []core.Status{statusOK, statusPipeBroken} {
		if status, _ := f.row(t, writeOf(id, 0, 0, bytes.Repeat([]byte("no RPC"), 4))); status != want {
			t.Errorf("WRITE %d of bytes that are no RPC is answered %#x, want %#x", i+1, uint32(status), uint32(want))
		}
	}
	for i, want := range []core.Status{statusOK, statusPipeBroken} {
		if status, _ := f.row(t, readOf(id, 0, aFragment, 0)); status != want {
			t.Errorf("READ %d after them is answered %#x, want %#x", i+1, uint32(status), uint32(want))
		}
	}
}

// A connection opens 1,024 pipes over all its sessions, and its guest and null
// sessions hold 128 KiB between them, beside a signed-in one that is served. Each
// is refused past that, and served again once a pipe closes.
func TestPipesAreBoundedForTheConnection(t *testing.T) {
	f := onPipes(t)
	signedIn := f.pipe(t, "srvsvc")
	of := func(kind protocol.SessionKind) *opened { // another session of f's connection
		g := &opened{trees: f.trees, call: keyless(), state: f.trees.state(kind, nil)}
		g.state.Conn = f.state.Conn
		g.ipc(t)
		return g
	}
	guest, null := of(protocol.SessionGuest), of(protocol.SessionNull)
	// A request's first fragment, whose bytes are held for a last that never comes.
	const (
		fragment        = 0xFFF8 // the longest, a multiple of 8
		header          = 24     // a request's, its common fields first (C706 12.6.4.9)
		flagsAt         = 3
		lengthAt        = 8
		firstNotTheLast = 0x01
	)
	unfinished := make([]byte, fragment)
	copy(unfinished, rpcShares(t)[:header])
	unfinished[flagsAt] = firstNotTheLast
	binary.LittleEndian.PutUint16(unfinished[lengthAt:], fragment)
	hold := func(s *opened) (core.Status, wire.FileID) {
		id := s.pipe(t, "srvsvc")
		if status, _ := s.row(t, writeOf(id, 0, 0, rpcBind(t))); status != 0 {
			return status, id
		}
		if status, _ := s.row(t, readOf(id, 0, aFragment, 0)); status != 0 {
			t.Fatalf("a READ of a bind's answer is answered %#x", uint32(status))
		}
		status, _ := s.row(t, writeOf(id, 0, 0, unfinished))
		return status, id
	}
	status, first := hold(guest)
	if status != 0 {
		t.Fatalf("a guest's request of 64 KiB is answered %#x", uint32(status))
	}
	if status, _ := hold(null); status != 0 {
		t.Fatalf("a null session's request of 64 KiB is answered %#x", uint32(status))
	}
	if status, _ := hold(guest); status != statusInsufficientResources {
		t.Errorf("a keyless request past %d bytes is answered %#x, want %#x", keylessPipeBytes, uint32(status), uint32(statusInsufficientResources))
	}
	if status, _ := f.row(t, writeOf(signedIn, 0, 0, rpcBind(t))); status != 0 {
		t.Errorf("beside them a signed-in session's bind is answered %#x, want success", uint32(status))
	}
	if status, _ := guest.closeOf(t, 0, first, false); status != 0 {
		t.Fatalf("a CLOSE is answered %#x", uint32(status))
	}
	if status, _ := hold(guest); status != 0 {
		t.Errorf("a guest's request once one closed is answered %#x, want success", uint32(status))
	}

	for range pipesOfAConnection - 4 { // beside the signed-in session's, the null one's and the guest's two
		null.pipe(t, "wkssvc")
	}
	open := createMessage{Name: "srvsvc", CreateDisposition: openOnly}
	if status, _ := f.create(t, open, false); status != statusInsufficientResources {
		t.Errorf("pipe %d is answered %#x, want %#x", pipesOfAConnection+1, uint32(status), uint32(statusInsufficientResources))
	}
	null.disconnect(t, "a null session's IPC$")
	if status, _ := f.create(t, open, false); status != 0 {
		t.Errorf("a pipe once others closed is answered %#x, want success", uint32(status))
	}
	for _, s := range []*opened{f, guest, null} {
		s.state.Session.Trees.RemoveAll()
	}
	if got := f.pool.Reserved(); got != 0 {
		t.Errorf("the ended sessions leave %d bytes charged, want none", got)
	}
}

// A CREATE of a pipe at an impersonation level of Delegate, or past it, is
// refused (MS-SMB2 3.3.5.9), and so is one with an option a file's is refused
// for (2.2.13). Every other option, and none of its rights, changes nothing.
func TestWhatACreateOfAPipeRefuses(t *testing.T) {
	const statusBadImpersonation core.Status = 0xC00000A5
	const (
		identification, impersonation, delegate = 1, 2, 3 // MS-SMB2 2.2.13

		reserveOpfilter, undefined = 0x100000, 0x80000000
		sequential, synchronous    = 0x4, 0x10 | 0x20
		hints                      = writeThrough | sequential | synchronous | noEAKnowledge | nonDirectoryFile
	)
	f := onPipes(t)
	for _, c := range []struct {
		name           string
		level, options uint32
		want           core.Status
	}{
		{"at Anonymous", 0, 0, statusOK},
		{"at Identification", identification, 0, statusOK},
		{"at Impersonation", impersonation, 0, statusOK},
		{"at Delegate", delegate, 0, statusBadImpersonation},
		{"past Delegate", delegate + 1, 0, statusBadImpersonation},
		{"by a file's number", impersonation, byFileID, statusNotSupported},
		{"with FILE_RESERVE_OPFILTER", impersonation, reserveOpfilter, statusNotSupported},
		{"as a directory and none", impersonation, directoryFile | nonDirectoryFile, statusInvalidParameter},
		{"with an option there is none of", impersonation, undefined, statusInvalidParameter},
		{"with the options that change nothing", impersonation, hints, statusOK},
	} {
		msg := createMessage{Name: "srvsvc", ImpersonationLevel: c.level, CreateOptions: c.options}
		if status, _ := f.send(t, msg, false, adaptertest.Expect{}); status != c.want {
			t.Errorf("a CREATE of a pipe %s is answered %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
	}
}

// The flags a READ and a WRITE of a file may carry are refused on a pipe, by the
// dialects that have them, with no byte moved, and mean nothing on the others
// (MS-SMB2 3.3.5.12, 3.3.5.13).
func TestAPipeTakesNoFlags(t *testing.T) {
	const (
		readFlagsAt              = wire.HeaderLen + 3 // MS-SMB2 2.2.19
		readUnbuffered           = 0x01
		writeThrough, unbuffered = 0x1, 0x2 // 2.2.21
		undefined                = 0x80
	)
	f := onPipes(t)
	for _, v := range []core.Version{0x0210, 0x0300, 0x0302, 0x0311} {
		for _, flags := range []uint32{writeThrough, unbuffered, writeThrough | unbuffered, undefined} {
			id := f.pipe(t, "srvsvc")
			want := statusOK
			if v >= 0x0300 && flags != undefined {
				want = statusInvalidParameter
			}
			if status, _ := f.rowAt(t, v, writeOf(id, 0, flags, rpcBind(t))); status != want {
				t.Errorf("at %#x a WRITE to a pipe with flags %#x is answered %#x, want %#x", v, flags, uint32(status), uint32(want))
			}
			p, _ := f.state.Files.Get(f.state.Tree.ID, id)
			if _, held, _ := p.Pipe.Peek(nil); (held > 0) != (want == statusOK) {
				t.Errorf("at %#x a WRITE with flags %#x, answered %#x, leaves %d bytes to read", v, flags, uint32(want), held)
			}
		}

		id := f.pipe(t, "srvsvc")
		if status, _ := f.row(t, writeOf(id, 0, 0, rpcBind(t))); status != 0 {
			t.Fatalf("a WRITE of a bind is answered %#x", uint32(status))
		}
		for _, flags := range []byte{readUnbuffered, undefined} {
			msg := readOf(id, 0, 1, 0)
			msg[readFlagsAt] = flags
			want := statusOK
			if v >= 0x0302 && flags == readUnbuffered {
				want = statusInvalidParameter
			}
			p, _ := f.state.Files.Get(f.state.Tree.ID, id)
			_, before, _ := p.Pipe.Peek(nil)
			if status, _ := f.rowAt(t, v, msg); status != want {
				t.Errorf("at %#x a READ of a pipe with flags %#x is answered %#x, want %#x", v, flags, uint32(status), uint32(want))
			}
			if _, held, _ := p.Pipe.Peek(nil); (held < before) != (want == statusOK) {
				t.Errorf("at %#x a READ of a byte with flags %#x, answered %#x, leaves %d of %d bytes", v, flags, uint32(want), held, before)
			}
		}
	}
}
