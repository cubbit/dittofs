package smb_test

import (
	"bytes"
	"context"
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

	nextCommandAt = 20 // of a header (MS-SMB2 2.2.1.2)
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

	sessions *protocol.Registry          // the server's
	on       chan *protocol.ConnSessions // takes those of the client's connection
	bare     int64                       // what the connection-state budget holds beside a session's

	call   vfs.Call
	held   atomic.Pointer[protocol.Held] // the session its requests are of
	tree   atomic.Pointer[protocol.Tree] // what the next request is on
	putOff atomic.Pointer[gate]          // where set, what holds each interim before it is encoded
}

// gate holds what reaches it until open is closed, and says so on reached.
type gate struct{ reached, open chan struct{} }

// gatedHold is a server's own codec behind its client's gate.
type gatedHold struct {
	core.HoldCodec
	client *signedIn
}

func (h gatedHold) Interim(hd core.Header, grant bool, after []core.Header, out *resources.Buf) error {
	if g := h.client.putOff.Load(); g != nil {
		g.reached <- struct{}{}
		<-g.open
	}
	return h.HoldCodec.Interim(hd, grant, after, out)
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
	c := &signedIn{t: t, Faults: vfstest.Faults(mem), call: mem.Admin(), on: make(chan *protocol.ConnSessions, 1)}
	d := adapter.Deps{VFS: c.Faults, Budgets: b}
	c.sessions = protocol.NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, b.Connection, func(context.Context, *protocol.Session, bool) {})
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
	c.srv, err = core.NewServer(d, loopback(), core.Listener{Services: []string{"smb"}, Network: "tcp", Protocol: signedInProtocol{connected{protocol.New(table, c.sessions)}, c}})
	if err != nil {
		t.Fatal(err)
	}
	c.conn, _ = established(t, start(t, c.srv), captured(t, "samba-session-negotiate311-request"))
	c.bare = b.Connection.Reserved()
	c.setUp(<-c.on) // its NEGOTIATE was routed
	return c
}

// setUp sets a session up on the client's connection, which the requests after
// it are of.
func (c *signedIn) setUp(on *protocol.ConnSessions) {
	c.t.Helper()
	s, err := on.Start()
	if err != nil {
		c.t.Fatal(err)
	}
	s.Kind = protocol.SessionAuthenticated
	if !on.SetUp(protocol.Held{Session: s}) {
		c.t.Fatal("a session just started is not set up")
	}
	c.held.Store(on.Held(s.ID))
	c.tree.Store(nil)
}

// signedInProtocol is connected whose every request is client's.
type signedInProtocol struct {
	connected
	client *signedIn
}

func (p signedInProtocol) NewConn(c *core.Conn) core.Stages {
	s := p.connected.NewConn(c)
	s.Router = signedInRouter{s.Router, p.client}
	s.Hold = gatedHold{s.Hold, p.client}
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
		select {
		case c.on <- s.Conn.Sessions:
		default:
		}
		if h := c.held.Load(); h != nil {
			s.Session, s.Tree, s.Files = h.Session, c.tree.Load(), h.Files
		}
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
			binary.LittleEndian.PutUint32(b[nextCommandAt:], uint32(len(b)))
		}
		rec = append(rec, b...)
	}
	send(c.t, c.conn, rec)
	return first
}

// ask sends m alone and returns its own reply, past the interim one a slow host may
// send first.
func (c *signedIn) ask(m message) reply {
	c.t.Helper()
	r := c.first(m)
	if r.status == statusPending {
		return c.replyTo(m.cmd, r.id)
	}
	return r
}

// first sends m alone and returns its first reply, which may be the interim one.
func (c *signedIn) first(m message) reply {
	c.t.Helper()
	return c.replyTo(m.cmd, c.chain(m))
}

// replyTo reads the one reply to cmd under message ID id.
func (c *signedIn) replyTo(cmd uint16, id uint64) reply {
	c.t.Helper()
	rs := recv(c.t, c.conn)
	if len(rs) != 1 || rs[0].id != id {
		c.t.Fatalf("command %#x under message ID %d is answered %+v, want one reply", cmd, id, rs)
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

// treeConnect is a TREE_CONNECT to share, written from MS-SMB2 2.2.9.
func treeConnect(share string) message {
	const (
		structureSize = 9
		pathOffsetAt  = 4
		pathLengthAt  = 6
		fixed         = 8
	)
	path := utf16le(`\\nas\` + share)
	b := make([]byte, fixed)
	binary.LittleEndian.PutUint16(b, structureSize)
	binary.LittleEndian.PutUint16(b[pathOffsetAt:], headerLen+fixed)
	binary.LittleEndian.PutUint16(b[pathLengthAt:], uint16(len(path)))
	return message{cmdTreeConnect, append(b, path...)}
}

// connect connects a tree to share, which the requests after it are on.
func (c *signedIn) connect(share string) *protocol.Tree {
	c.t.Helper()
	r := c.ask(treeConnect(share))
	tree, ok := c.held.Load().Session.Trees.Get(uint32(r.async >> 32)) // the sync form's TreeId
	if r.status != statusOK || !ok {
		c.t.Fatalf("a TREE_CONNECT to %s is answered %#x on tree %d", share, r.status, r.async>>32)
	}
	c.tree.Store(tree)
	return tree
}

// A create context's fields (MS-SMB2 2.2.13.2), and what QFid's answer holds
// (2.2.14.2.9).
const (
	contextNameOffsetAt = 4
	contextNameLengthAt = 6
	contextNameAt       = 16
	contextDataAt       = 24 // past a name of four bytes and its padding

	diskIDLen = 32 // the file's number, its volume's and 16 reserved bytes
)

// create is a CREATE that opens name for access, written from MS-SMB2 2.2.13,
// with a QFid context.
func create(name string, access uint32) message {
	const (
		structureSize    = 57
		impersonationAt  = 4
		accessAt         = 24
		shareAccessAt    = 32
		dispositionAt    = 36
		nameOffsetAt     = 44
		nameLengthAt     = 46
		contextsOffsetAt = 48
		contextsLengthAt = 52
		fixed            = 56 // the fields before the name

		impersonation = 2
		shareAll      = 7
		openOnly      = 1
	)
	n := utf16le(name)
	b := make([]byte, fixed)
	binary.LittleEndian.PutUint16(b, structureSize)
	binary.LittleEndian.PutUint32(b[impersonationAt:], impersonation)
	binary.LittleEndian.PutUint32(b[accessAt:], access)
	binary.LittleEndian.PutUint32(b[shareAccessAt:], shareAll)
	binary.LittleEndian.PutUint32(b[dispositionAt:], openOnly)
	binary.LittleEndian.PutUint16(b[nameOffsetAt:], headerLen+fixed)
	binary.LittleEndian.PutUint16(b[nameLengthAt:], uint16(len(n)))
	b = append(b, n...)
	b = append(b, make([]byte, -len(b)&7)...)
	binary.LittleEndian.PutUint32(b[contextsOffsetAt:], uint32(headerLen+len(b)))
	qfid := make([]byte, contextNameAt, contextNameAt+8) // 2.2.13.2: the last context, with no data, padded to 8
	binary.LittleEndian.PutUint16(qfid[contextNameOffsetAt:], contextNameAt)
	binary.LittleEndian.PutUint16(qfid[contextNameLengthAt:], uint16(len("QFid")))
	qfid = append(qfid, "QFid\x00\x00\x00\x00"...)
	binary.LittleEndian.PutUint32(b[contextsLengthAt:], uint32(len(qfid)))
	return message{cmdCreate, append(b, qfid...)}
}

// created reads a CREATE's reply (MS-SMB2 2.2.14): the open's FileId, and
// QFid's answer.
func (c *signedIn) created(r reply) (id fileID, disk []byte) {
	c.t.Helper()
	const idAt, contextsOffsetAt, fixed = 64, 80, 88
	if r.status != statusOK || len(r.body) < fixed {
		c.t.Fatalf("a CREATE is answered %#x with % x", r.status, r.body)
	}
	at := int(binary.LittleEndian.Uint32(r.body[contextsOffsetAt:])) - headerLen
	if at < 0 || at+contextDataAt+diskIDLen > len(r.body) || string(r.body[at+contextNameAt:][:len("QFid")]) != "QFid" {
		c.t.Fatalf("a CREATE that asks QFid is answered % x", r.body)
	}
	return fileID(r.body[idAt:]), r.body[at+contextDataAt:][:diskIDLen]
}

// open opens name for access on the tree in use.
func (c *signedIn) open(name string, access uint32) fileID {
	c.t.Helper()
	id, _ := c.created(c.ask(create(name, access)))
	return id
}

// control is an IOCTL of an FSCTL on id.
func control(code uint32, id fileID, room uint32, input []byte) message {
	const fileIDAt = 8 // MS-SMB2 2.2.31
	b := ioctl(code, 0, room, 1, input)
	copy(b[fileIDAt:], id[:])
	return message{cmdIoctl, b}
}

// closing is a CLOSE of id (MS-SMB2 2.2.15).
func closing(id fileID) message {
	const structureSize, fileIDAt = 24, 8
	b := make([]byte, structureSize)
	binary.LittleEndian.PutUint16(b, structureSize)
	copy(b[fileIDAt:], id[:])
	return message{cmdClose, b}
}

// read is the first n bytes of id's file.
func (c *signedIn) read(id fileID, n uint32) []byte {
	c.t.Helper()
	const (
		structureSize = 49 // MS-SMB2 2.2.19, the one byte of its buffer in it
		lengthAt      = 4
		fileIDAt      = 16
		fixed         = 16 // the fields before a READ response's data (2.2.20)
	)
	b := make([]byte, structureSize)
	binary.LittleEndian.PutUint16(b, structureSize)
	binary.LittleEndian.PutUint32(b[lengthAt:], n)
	copy(b[fileIDAt:], id[:])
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
