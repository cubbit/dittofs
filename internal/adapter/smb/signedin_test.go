package smb_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdCreate = 0x0005
	cmdClose  = 0x0006
	cmdRead   = 0x0008

	statusOK = 0
)

// signedIn is a client of a server of its own over a memory filesystem, as if
// it had signed in as the share's administrator: its every request is of one
// session, on the tree it uses.
type signedIn struct {
	t      *testing.T
	srv    *core.Server
	conn   net.Conn
	last   uint64 // the message ID sent last
	Faults *vfstest.FaultService

	call    vfs.Call
	session *protocol.Session
	Files   *protocol.FileIDs
	tree    atomic.Pointer[protocol.Tree] // what the next request is on
}

// watched is a memory filesystem and the budgets of the servers over it, whose
// leaks are checked once it has stopped.
func watched(t *testing.T) (*memory.Service, *resources.Budgets) {
	t.Helper()
	b := newBudgets()
	adaptertest.CheckLeaks(t, b)
	return memory.New(t), b
}

// signIn starts a server over mem and signs a client in on it.
func signIn(t *testing.T, mem *memory.Service, b *resources.Budgets) *signedIn {
	t.Helper()
	c := &signedIn{t: t, Faults: vfstest.Faults(mem), call: mem.Admin(), Files: &protocol.FileIDs{}}
	d := adapter.Deps{VFS: c.Faults, Budgets: b}
	c.session = &protocol.Session{ID: 1, Kind: protocol.SessionAuthenticated, Trees: protocol.NewTrees(b.Connection, c.Files)}
	t.Cleanup(c.session.Trees.RemoveAll)
	c.call.Caps, c.call.Session = vfs.SMBCaps, vfs.SessionRef{ID: 1}
	info := vfs.ClientInfo{Name: []byte("pc"), Boot: [8]byte{1}}
	if err := errors.Join(info.Protocol.UnmarshalText([]byte("smb")), info.Recovery.UnmarshalText([]byte("reconnect"))); err != nil {
		t.Fatal(err)
	}
	var err error
	if c.call.Client, _, err = mem.Connect(t.Context(), c.call, info, &vfstest.Callbacks{}); err != nil {
		t.Fatal(err)
	}
	table := ops.Table(&ops.Handlers{VFS: d.VFS, Now: time.Now, Reads: protocol.NewReadPool()})
	c.srv, err = core.NewServer(d, loopback(), core.Listener{Services: []string{"smb"}, Network: "tcp", Protocol: signedInProtocol{connected{protocol.New(table)}, c}})
	if err != nil {
		t.Fatal(err)
	}
	c.conn, _ = established(t, start(t, c.srv), captured(t, "samba-session-negotiate311-request"))
	return c
}

// signedInProtocol is connected whose every request is client's.
type signedInProtocol struct {
	connected
	client *signedIn
}

func (p signedInProtocol) NewConn(c *core.Conn) core.Stages {
	s := p.connected.NewConn(c)
	s.Router = signedInRouter{s.Router, p.client}
	return s
}

type signedInRouter struct {
	core.Router
	client *signedIn
}

func (r signedInRouter) Route(h core.Header, prev *core.Request) (*core.OpTable, *core.Request, error) {
	if prev != nil { // so the router judges a related member by what it resolved itself
		s := prev.State.(*protocol.State)
		s.Session, s.Tree, s.Files = nil, nil, nil
	}
	t, q, err := r.Router.Route(h, prev)
	if q != nil {
		s, c := q.State.(*protocol.State), r.client
		s.Session, s.Tree, s.Files = c.session, c.tree.Load(), c.Files
		q.Call.Identity, q.Call.Caps, q.Call.Client, q.Call.Session = c.call.Identity, c.call.Caps, c.call.Client, c.call.Session
	}
	return t, q, err
}

// chain sends one record of requests, each after the first related to the one
// before it, and returns the message ID of the first.
func (c *signedIn) chain(ms ...message) uint64 {
	c.t.Helper()
	first := c.last + 1
	var rec []byte
	for i, m := range ms {
		c.last++
		flags := uint32(0)
		if i > 0 {
			flags = flagRelated
		}
		b := request(m.cmd, flags, 0, c.last, m.body...)
		if i < len(ms)-1 {
			b = append(b, make([]byte, -len(b)&7)...)
			binary.LittleEndian.PutUint32(b[20:], uint32(len(b))) // NextCommand
		}
		rec = append(rec, b...)
	}
	send(c.t, c.conn, rec)
	return first
}

// ask sends m alone and returns its one reply.
func (c *signedIn) ask(m message) reply {
	c.t.Helper()
	id := c.chain(m)
	rs := recv(c.t, c.conn)
	if len(rs) != 1 || rs[0].id != id {
		c.t.Fatalf("command %#x under message ID %d is answered %+v, want one reply", m.cmd, id, rs)
	}
	return rs[0]
}

// message is a request's command and body.
type message struct {
	cmd  uint16
	body []byte
}

// fileID is an open's FileId as the wire has it.
type fileID [16]byte

// chained is the FileId of the member before, which a related request names.
var chained = fileID(bytes.Repeat([]byte{0xFF}, 16))

// connect connects a tree to share, which the requests after it are on.
func (c *signedIn) connect(share string) *protocol.Tree {
	c.t.Helper()
	path := utf16le(`\\nas\` + share)
	b := []byte{9, 0, 0, 0, headerLen + 8, 0, 0, 0} // MS-SMB2 2.2.9
	binary.LittleEndian.PutUint16(b[6:], uint16(len(path)))
	r := c.ask(message{cmdTreeConnect, append(b, path...)})
	tree, ok := c.session.Trees.Get(uint32(r.async >> 32)) // the sync form's TreeId
	if r.status != statusOK || !ok {
		c.t.Fatalf("a TREE_CONNECT to %s is answered %#x on tree %d", share, r.status, r.async>>32)
	}
	c.tree.Store(tree)
	return tree
}

// create is a CREATE that opens name for access, written from MS-SMB2 2.2.13,
// with a QFid context.
func create(name string, access uint32) message {
	const (
		fixed     = 56 // the fields before the name
		shareAll  = 7
		openOnly  = 1
		nameField = headerLen + fixed
	)
	n := utf16le(name)
	b := make([]byte, fixed)
	binary.LittleEndian.PutUint16(b, 57)
	binary.LittleEndian.PutUint32(b[4:], 2) // Impersonation
	binary.LittleEndian.PutUint32(b[24:], access)
	binary.LittleEndian.PutUint32(b[32:], shareAll)
	binary.LittleEndian.PutUint32(b[36:], openOnly)
	binary.LittleEndian.PutUint16(b[44:], nameField)
	binary.LittleEndian.PutUint16(b[46:], uint16(len(n)))
	b = append(b, n...)
	b = append(b, make([]byte, -len(b)&7)...)
	binary.LittleEndian.PutUint32(b[48:], uint32(headerLen+len(b)))
	qfid := []byte{0, 0, 0, 0, 16, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 'Q', 'F', 'i', 'd', 0, 0, 0, 0} // 2.2.13.2: its name at 16, no data
	binary.LittleEndian.PutUint32(b[52:], uint32(len(qfid)))
	return message{cmdCreate, append(b, qfid...)}
}

// created reads a CREATE's reply: the open's FileId, and QFid's first 16
// bytes, the file's number and its volume's (MS-SMB2 2.2.14, 2.2.14.2.9).
func (c *signedIn) created(r reply) (id fileID, disk []byte) {
	c.t.Helper()
	const idAt, contextsAt, dataAt = 64, 80, 24
	if r.status != statusOK || len(r.body) < contextsAt+4 {
		c.t.Fatalf("a CREATE is answered %#x with % x", r.status, r.body)
	}
	at := int(binary.LittleEndian.Uint32(r.body[contextsAt:])) - headerLen
	if at < 0 || at+dataAt+16 > len(r.body) || string(r.body[at+16:][:4]) != "QFid" {
		c.t.Fatalf("a CREATE that asks QFid is answered % x", r.body)
	}
	return fileID(r.body[idAt:]), r.body[at+dataAt:][:16]
}

// open opens name for access on the tree in use.
func (c *signedIn) open(name string, access uint32) fileID {
	c.t.Helper()
	id, _ := c.created(c.ask(create(name, access)))
	return id
}

// control is an IOCTL of an FSCTL on id.
func control(code uint32, id fileID, room uint32, input []byte) message {
	b := ioctl(code, 0, room, 1, input)
	copy(b[8:], id[:])
	return message{cmdIoctl, b}
}

// closing is a CLOSE of id (MS-SMB2 2.2.15).
func closing(id fileID) message {
	return message{cmdClose, append([]byte{24, 0, 0, 0, 0, 0, 0, 0}, id[:]...)}
}

// read is the first n bytes of id's file.
func (c *signedIn) read(id fileID, n uint32) []byte {
	c.t.Helper()
	const fixed = 16 // the fields before a READ response's data
	b := make([]byte, 49)
	b[0] = 49 // MS-SMB2 2.2.19
	binary.LittleEndian.PutUint32(b[4:], n)
	copy(b[16:], id[:])
	r := c.ask(message{cmdRead, b})
	if r.status != statusOK || len(r.body) < fixed+int(n) {
		c.t.Fatalf("a READ of %d bytes is answered %#x with % x", n, r.status, r.body)
	}
	return r.body[fixed:][:n]
}

// put makes a file name of data in the directory dir.
func put(t *testing.T, mem *memory.Service, dir vfs.Handle, name string, data []byte) vfs.Handle {
	t.Helper()
	made, err := mem.Create(t.Context(), mem.Admin(), dir, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 0 {
		if _, err := mem.Write(t.Context(), mem.Admin(), vfs.Anonymous(made.Handle), 0, data, vfs.Unstable); err != nil {
			t.Fatal(err)
		}
	}
	return made.Handle
}

func utf16le(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}
