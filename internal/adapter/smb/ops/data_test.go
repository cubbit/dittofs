package ops

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdRead  = 0x0008
	cmdWrite = 0x0009

	protocolSMB        = vfs.Protocol(4)
	recoverByReconnect = vfs.RecoveryKind(3)
)

// transfers passes each call through to the service, keeping what the last Read
// and Write were handed, and the open each of them, a Lock, an Unlock, a Commit
// and a Close was made through and is judged by.
type transfers struct {
	vfs.Service
	reads, writes int
	ref           vfs.OpenRef
	channel       vfs.OpenID // the call's Channel.Open
	bytes         []byte
	stability     vfs.Stability
}

func (s *transfers) Read(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, dst []byte) (vfs.ReadResult, error) {
	s.reads, s.ref, s.channel, s.bytes = s.reads+1, ref, c.Channel.Open, dst
	return s.Service.Read(ctx, c, ref, off, dst)
}

func (s *transfers) Write(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, src []byte, st vfs.Stability) (vfs.WriteResult, error) {
	s.writes, s.ref, s.channel, s.bytes, s.stability = s.writes+1, ref, c.Channel.Open, src, st
	return s.Service.Write(ctx, c, ref, off, src, st)
}

func (s *transfers) Lock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, r vfs.LockReq) (vfs.StateRef, error) {
	s.ref, s.channel = ref, c.Channel.Open
	return s.Service.Lock(ctx, c, ref, r)
}

func (s *transfers) Unlock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o *vfs.LockOwner, rs []vfs.ByteRange, q vfs.Seqs, replay *vfs.LockSequence) (uint32, error) {
	s.ref, s.channel = ref, c.Channel.Open
	return s.Service.Unlock(ctx, c, ref, o, rs, q, replay)
}

func (s *transfers) Commit(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off, length int64) (vfs.Verifier, error) {
	s.ref, s.channel = ref, c.Channel.Open
	return s.Service.Commit(ctx, c, ref, off, length)
}

func (s *transfers) Close(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs) (*vfs.WCC, error) {
	s.ref, s.channel = ref, c.Channel.Open
	return s.Service.Close(ctx, c, ref, q)
}

// openFile is a session with a file open on a tree of the node's share.
type openFile struct {
	*trees
	svc   *transfers
	reads *resources.WaitBudget // what the buffers a READ draws are charged to
	s     *protocol.State
	call  vfs.Call
	file  vfs.Handle
	ref   vfs.OpenRef
	id    wire.FileID
}

// newOpenFile opens a file that holds content.
func newOpenFile(t *testing.T, content []byte) *openFile {
	t.Helper()
	f := &openFile{trees: newTrees(t, memory.New), reads: resources.NewWaitBudget("read", math.MaxInt64)}
	f.svc = &transfers{Service: f.Rec}
	f.table = Table(&Handlers{VFS: f.svc, Reads: resources.NewBufPool(f.reads)})
	admin, share := f.Mem.Admin(), f.Mem.Store.Share.ID

	made, err := f.Mem.Create(t.Context(), admin, f.Mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	f.file = made.Handle
	if _, err := f.Mem.Write(t.Context(), admin, vfs.Anonymous(f.file), 0, content, vfs.Unstable); err != nil {
		t.Fatal(err)
	}

	f.call = f.signedIn()
	f.call.Session = vfs.SessionRef{ID: 1}
	info := vfs.ClientInfo{Protocol: protocolSMB, Name: []byte("pc"), Recovery: recoverByReconnect}
	if f.call.Client, _, err = f.Mem.Connect(t.Context(), f.call, info, &vfstest.Callbacks{}); err != nil {
		t.Fatal(err)
	}
	f.s = f.state(protocol.SessionAuthenticated, sealed())
	if f.s.Tree, err = f.s.Session.Trees.Add(protocol.Tree{Share: share, Root: f.Mem.Store.Root}); err != nil {
		t.Fatal(err)
	}
	f.id = f.opens(t, false)
	return f
}

// opens opens the file for reading and writing, as a CREATE does.
func (f *openFile) opens(t *testing.T, writeThrough bool) wire.FileID {
	t.Helper()
	return f.adds(t, vfs.ReadData|vfs.WriteData, writeThrough)
}

// grants opens the file with access and nothing more.
func (f *openFile) grants(t *testing.T, access vfs.Access) wire.FileID {
	t.Helper()
	return f.adds(t, access, false)
}

func (f *openFile) adds(t *testing.T, access vfs.Access, writeThrough bool) wire.FileID {
	t.Helper()
	res, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{H: f.file, Disposition: vfs.OpenExisting, Access: access})
	if err != nil {
		t.Fatal(err)
	}
	f.ref = res.Ref
	id, err := f.s.Files.Add(protocol.Open{Tree: f.s.Tree.ID, Ref: res.Ref, Access: res.Granted, WriteThrough: writeThrough})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// sends runs msg on the session at dialect v, due the mutating calls due.
func (f *openFile) sends(t *testing.T, v core.Version, msg []byte, due ...vfs.Op) smbharness.Reply {
	t.Helper()
	f.svc.reads, f.svc.writes = 0, 0
	var e adaptertest.Expect
	if len(due) > 0 {
		e.Call = due[0]
	}
	return smbharness.Row(t, f.Runner, f.table, smbharness.Request{Msg: msg, Version: v, Call: f.call, State: f.s, Expect: e})
}

// charged is msg paying for n bytes.
func charged(msg []byte, n uint64) []byte {
	const credit = 64 << 10
	binary.LittleEndian.PutUint16(msg[6:], uint16(min((n+credit-1)/credit, math.MaxUint16)))
	return msg
}

// readOf is a READ of length bytes at offset, of least at the least, paid for.
func readOf(id wire.FileID, offset uint64, length, least uint32) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{49, 0, 0, 0}, length)
	b = binary.LittleEndian.AppendUint64(b, offset)
	b = binary.LittleEndian.AppendUint64(b, id.Persistent)
	b = binary.LittleEndian.AppendUint64(b, id.Volatile)
	b = binary.LittleEndian.AppendUint32(b, least)
	b = append(b, make([]byte, 13)...) // Channel, RemainingBytes, the channel information's place, and Buffer
	return charged(command(cmdRead, b...), uint64(length))
}

// writeOf is a WRITE of data at offset, paid for.
func writeOf(id wire.FileID, offset uint64, flags uint32, data []byte) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{49, 0, 0x70, 0}, uint32(len(data)))
	b = binary.LittleEndian.AppendUint64(b, offset)
	b = binary.LittleEndian.AppendUint64(b, id.Persistent)
	b = binary.LittleEndian.AppendUint64(b, id.Volatile)
	b = append(b, make([]byte, 12)...) // Channel, RemainingBytes and the channel information's place
	b = binary.LittleEndian.AppendUint32(b, flags)
	return charged(command(cmdWrite, append(b, data...)...), uint64(len(data)))
}

// readBody is the body of a READ's reply of data (MS-SMB2 2.2.20).
func readBody(data []byte) []byte {
	b := []byte{17, 0, 0x50, 0}
	if len(data) == 0 {
		b[2], data = 0, []byte{0}
		return append(append(b, make([]byte, 12)...), data...)
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	return append(append(b, make([]byte, 8)...), data...)
}

// pattern is n bytes that differ from their neighbours.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251 + 1)
	}
	return b
}

// A READ is answered the bytes at its offset, those the file has left where it
// asks for more, and a WRITE's bytes are the file's after it, its Count theirs.
// Each reaches the service through the open its FileId names.
func TestReadAndWriteMoveTheFilesBytes(t *testing.T) {
	content := pattern(100)
	f := newOpenFile(t, content)
	for _, c := range []struct {
		name   string
		offset uint64
		length uint32
		want   []byte
	}{
		{"from the start", 0, 10, content[:10]},
		{"from the middle", 33, 10, content[33:43]},
		{"of more than is left", 90, 60, content[90:]},
		{"of a file whole", 0, 100, content},
	} {
		rep := f.sends(t, 0x0311, readOf(f.id, c.offset, c.length, 0))
		if rep.Status != 0 || !bytes.Equal(rep.Msg[wire.HeaderLen:], readBody(c.want)) || f.svc.ref.Open != f.ref.Open {
			t.Errorf("a READ %s: status %#x and % x, through %+v; want % x through %+v", c.name, uint32(rep.Status), rep.Msg[wire.HeaderLen:], f.svc.ref, readBody(c.want), f.ref)
		}
	}

	rep := f.sends(t, 0x0311, writeOf(f.id, 98, 0, []byte("tail")), vfs.OpWrite)
	if want := append([]byte{17, 0, 0, 0, 4}, make([]byte, 11)...); rep.Status != 0 || !bytes.Equal(rep.Msg[wire.HeaderLen:], want) || f.svc.ref.Open != f.ref.Open {
		t.Errorf("a WRITE of 4 bytes: status %#x and % x, through %+v; want % x through %+v", uint32(rep.Status), rep.Msg[wire.HeaderLen:], f.svc.ref, want, f.ref)
	}
	got := make([]byte, 200)
	rd, err := f.Mem.Read(t.Context(), f.Mem.Admin(), vfs.Anonymous(f.file), 0, got)
	if want := append(bytes.Clone(content[:98]), "tail"...); err != nil || !bytes.Equal(got[:rd.N], want) {
		t.Errorf("after the WRITE the file holds % x, %v; want % x", got[:rd.N], err, want)
	}
}

// The service writes a READ's bytes where the reply sends them from, and is
// handed a WRITE's where the client's message has them: neither is copied.
func TestNoByteOfAFileIsCopied(t *testing.T) {
	f := newOpenFile(t, pattern(4096))
	msg := writeOf(f.id, 0, 0, pattern(4096))
	if f.sends(t, 0x0311, msg, vfs.OpWrite); len(f.svc.bytes) != 4096 || &f.svc.bytes[0] != &msg[0x70] {
		t.Errorf("Write was handed %d bytes, not the message's own 4096", len(f.svc.bytes))
	}

	op := f.table.Ops[cmdRead]
	inv, _, err := op.Decode(readOf(f.id, 0, 4096, 0)[wire.HeaderLen:], 0x0311)
	if err != nil {
		t.Fatal(err)
	}
	if err := inv.Call(t.Context(), &core.Request{Call: f.call, Version: 0x0311, State: f.s}); err != nil {
		t.Fatal(err)
	}
	var out resources.Buf
	if err := inv.Encode(&out, 0x0311); err != nil {
		t.Fatal(err)
	}
	parts := out.AppendBuffers(nil)
	if last := parts[len(parts)-1]; len(last) != 4096 || &last[0] != &f.svc.bytes[0] {
		t.Errorf("the reply sends its data from %d bytes of its own, not the 4096 Read was handed", len(last))
	}
	out.Release()
}

// On 3.x a request's call names the open its FileId does, a related member's the one
// before it used, so that open's channel sequence judges it, and before 3.0 none
// (RFC 22 §6.5). Catches a command whose stale request runs, one judged by another
// open, and a 2.1 client refused for a field it does not send.
func TestARequestsCallNamesItsOpen(t *testing.T) {
	f := newOpenFile(t, pattern(8))
	related := readOf(relatedID, 0, 4, 0)
	related[16] |= wire.FlagRelatedOperations
	const elsewhere = vfs.OpenID(1) << 40
	for _, v := range []core.Version{wire.Dialect311, wire.Dialect300, wire.Dialect210} {
		id := f.opens(t, false)
		want := f.ref.Open
		if v < wire.Dialect300 {
			want = 0
		}
		f.opens(t, false) // which nothing here names
		for _, r := range []struct {
			name    string
			msg     []byte
			due     []vfs.Op
			chained bool
		}{
			{name: "READ", msg: readOf(id, 0, 4, 0)},
			{name: "related READ", msg: related, chained: true},
			{name: "WRITE", msg: writeOf(id, 0, 0, pattern(4)), due: []vfs.Op{vfs.OpWrite}},
			{name: "LOCK", msg: lockOf(id, 0, one(0, 1, exclusive|failNow)...), due: []vfs.Op{vfs.OpLock}},
			{name: "LOCK that unlocks", msg: lockOf(id, 0, one(0, 1, unlock)...), due: []vfs.Op{vfs.OpUnlock}},
			{name: "FLUSH", msg: byFileIDMessage(cmdFlush, 0, id), due: []vfs.Op{vfs.OpCommit}},
			{name: "CLOSE", msg: byFileIDMessage(cmdClose, 0, id), due: []vfs.Op{vfs.OpClose}},
		} {
			f.svc.channel, f.s.Chained = elsewhere, r.chained
			rep := f.sends(t, v, r.msg, r.due...)
			if rep.Status != 0 || f.svc.channel != want {
				t.Errorf("a %s on %#x: status %#x, judged by open %d; want a success, by %d", r.name, uint32(v), uint32(rep.Status), f.svc.channel, want)
			}
		}
	}
}
