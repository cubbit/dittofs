package smb_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// statusStale is STATUS_FILE_NOT_AVAILABLE, a stale request's (MS-SMB2 3.3.5.2.10).
const statusStale = 0xC0000467

// sequenced is a client with the file f open for reading and writing under a batch oplock,
// which says under which channel sequence each request goes, as one that lost a channel
// does.
type sequenced struct {
	*client
	tree uint32
	id   []byte // of the open, as its CREATE's reply has it
}

func moves(t *testing.T, c *client, svc *memory.Service) *sequenced {
	t.Helper()
	const batch, fileID = 0x09, 64 // of the reply's body (MS-SMB2 2.2.14)
	m := &sequenced{client: c, tree: c.connects(t, svc.Store.Share.Name)}
	durable := append(make([]byte, 16), bytes.Repeat([]byte{7}, 16)...) // for the server's time, under a CreateGuid
	r := c.asks(t, cmdCreate, m.tree, createsAt("f", readData|writeData, batch, "DH2Q", durable))
	if r.Status != 0 || r.Body[2] != batch {
		t.Fatalf("the CREATE was answered %+v, want an open under a batch oplock", r)
	}
	m.id = r.Body[fileID : fileID+16]
	return m
}

// sendsUnder sends a request of cmd under the channel sequence seq, and returns its ID.
func (m *sequenced) sendsUnder(t *testing.T, seq uint16, flags uint32, cmd uint16, body []byte) uint64 {
	t.Helper()
	ask := m.Request(cmd, body...)
	ask.Tree, ask.Channel, ask.Flags = m.tree, seq, flags
	send(t, m.Client, m.Encode(ask))
	return ask.ID
}

// answer is the next reply, which has to be the one to the request id.
func (m *sequenced) answer(t *testing.T, id uint64) reply {
	t.Helper()
	rs := recv(t, m.Client)
	if len(rs) != 1 || rs[0].ID != id {
		t.Fatalf("the client was sent %+v, want the reply to request %d alone", rs, id)
	}
	return rs[0]
}

// writesUnder writes data at the file's start under seq, and returns the status.
func (m *sequenced) writesUnder(t *testing.T, seq uint16, flags uint32, data string) uint32 {
	t.Helper()
	return m.answer(t, m.sendsUnder(t, seq, flags, wire.CommandWrite, m.writing(data))).Status
}

// writing is the body of a WRITE of data at the file's start (MS-SMB2 2.2.21).
func (m *sequenced) writing(data string) []byte {
	const fixed, dataAt = 48, 64 + 48
	b := make([]byte, fixed)
	binary.LittleEndian.PutUint16(b, fixed+1)
	binary.LittleEndian.PutUint16(b[2:], dataAt)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(data)))
	copy(b[16:], m.id)
	return append(b, data...)
}

// readsUnder fails the test unless a READ under seq is served the file, which holds
// want.
func (m *sequenced) readsUnder(t *testing.T, seq uint16, want string) {
	t.Helper()
	const fixed, dataAt = 48, 16 // of the request's body and of the reply's (MS-SMB2 2.2.19, 2.2.20)
	b := make([]byte, fixed+1)
	binary.LittleEndian.PutUint16(b, fixed+1)
	binary.LittleEndian.PutUint32(b[4:], 64) // Length, past the file's end
	copy(b[16:], m.id)
	r := m.answer(t, m.sendsUnder(t, seq, 0, wire.CommandRead, b))
	if r.Status != 0 || len(r.Body) < dataAt+len(want) || string(r.Body[dataAt:dataAt+len(want)]) != want {
		t.Errorf("a READ under the sequence %d was answered %#x with % x, want %q", seq, r.Status, r.Body, want)
	}
}

// A request counts in the channel of the open its FileId names (RFC 22 §6.5): whatever
// command first carries a newer sequence raises it, and a WRITE under the older one is
// refused from then on and writes nothing, while a READ under it is served. Catches a
// stale WRITE that runs, a READ refused, and an acknowledgement that names an open and
// raises nothing.
func TestAWriteUnderAnOlderSequenceIsRefused(t *testing.T) {
	for name, raise := range map[string]func(*testing.T, *sequenced, *memory.Service, vfs.Call, vfs.Handle){
		"raised by a READ": func(t *testing.T, m *sequenced, _ *memory.Service, _ vfs.Call, _ vfs.Handle) {
			m.readsUnder(t, 1, "first")
		},
		"raised by an oplock's acknowledgement": func(t *testing.T, m *sequenced, svc *memory.Service, other vfs.Call, f vfs.Handle) {
			delayed(t, svc, other, f, vfs.ReadData)
			m.notified(t)
			ack := oplockAck(wire.FileID{Persistent: binary.LittleEndian.Uint64(m.id), Volatile: binary.LittleEndian.Uint64(m.id[8:])}, oplockII)
			if r := m.answer(t, m.sendsUnder(t, 1, 0, cmdOplockBreak, ack)); r.Status != 0 {
				t.Fatalf("the acknowledgement was answered %+v, want a success", r)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, svc := withPassword(t)
			_, at := serve(t, d)
			f, other := file(t, svc), elsewhere(t, svc)
			m := moves(t, signedIn(t, at), svc)
			if s := m.writesUnder(t, 0, 0, "first"); s != 0 {
				t.Fatalf("the first WRITE was answered %#x, want a success", s)
			}
			raise(t, m, svc, other, f)
			if s := m.writesUnder(t, 0, 0, "stale"); s != statusStale {
				t.Errorf("a WRITE under the older sequence was answered %#x, want %#x", s, uint32(statusStale))
			}
			m.readsUnder(t, 0, "first")
			if s := m.writesUnder(t, 1, 0, "later"); s != 0 {
				t.Errorf("a WRITE under the newer sequence was answered %#x, want a success", s)
			}
			m.readsUnder(t, 1, "later")
		})
	}
}

// A WRITE held up on its way to the service, sent again under a newer sequence and
// followed by another of the same bytes, is refused when it gets there, and the later
// bytes stay (RFC 22 §6.5). Catches a WRITE that runs after its replay and undoes what
// the client wrote since.
func TestAWriteOvertakenByItsReplayIsRefused(t *testing.T) {
	d, svc := withPassword(t)
	faults := vfstest.Faults(svc)
	d.VFS = faults
	_, at := serve(t, d)
	file(t, svc)
	m := moves(t, signedIn(t, at), svc)

	held := faults.Hold(vfs.OpWrite)
	t.Cleanup(held.Release)
	original := m.sendsUnder(t, 0, 0, wire.CommandWrite, m.writing("first"))
	<-held.Reached()
	if s := m.writesUnder(t, 1, wire.FlagReplayOperation, "first"); s != 0 {
		t.Fatalf("the replay was answered %#x, want a success", s)
	}
	if s := m.writesUnder(t, 1, 0, "later"); s != 0 {
		t.Fatalf("the WRITE after it was answered %#x, want a success", s)
	}
	held.Release()
	if r := m.answer(t, original); r.Status != statusStale {
		t.Errorf("the original was answered %#x, want %#x", r.Status, uint32(statusStale))
	}
	m.readsUnder(t, 1, "later")
}
