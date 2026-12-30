package smb_test

import (
	"bytes"
	"encoding/binary"
	"testing"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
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

// signedIn is the share's administrator, signed in to a server of its own over a
// memory filesystem, whose every request is on the tree it uses.
type signedIn struct {
	*client
	t      *testing.T
	srv    *core.Server
	Faults *vfstest.FaultService
	tree   uint32 // what the next request is on
}

// signIn starts a server over mem and signs a client in on it.
func signIn(t *testing.T, mem *memory.Service, b *resources.Budgets) *signedIn {
	t.Helper()
	faults := vfstest.Faults(mem)
	srv, a := serve(t, adapter.Deps{VFS: faults, Budgets: b})
	return &signedIn{client: adminOn(t, a), t: t, srv: srv, Faults: faults}
}

// chain sends one record of requests, each after the first related to the one
// before it, and returns the reply to each.
func (c *signedIn) chain(ms ...message) []reply {
	c.t.Helper()
	return c.client.chain(c.t, c.requests(ms...)...)
}

// requests is ms as chain sends them.
func (c *signedIn) requests(ms ...message) []smbclient.Request {
	rs := make([]smbclient.Request, len(ms))
	for i, m := range ms {
		rs[i] = c.Request(m.cmd, m.body...)
		rs[i].Tree = c.tree
		if i > 0 { // on the session and the tree of the one before it (MS-SMB2 3.3.5.2.7.2)
			rs[i].Flags, rs[i].Session, rs[i].Tree = flagRelated, ^uint64(0), ^uint32(0)
		}
	}
	return rs
}

// ask sends m alone and returns its one reply.
func (c *signedIn) ask(m message) reply {
	c.t.Helper()
	return c.asks(c.t, m.cmd, c.tree, m.body)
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

// connect connects a tree to share, which the requests after it are on, and
// returns its ID.
func (c *signedIn) connect(share string) uint32 {
	c.t.Helper()
	c.tree = c.connects(c.t, share)
	return c.tree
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
	if r.Status != statusOK || len(r.Body) < fixed {
		c.t.Fatalf("a CREATE is answered %#x with % x", r.Status, r.Body)
	}
	at := int(binary.LittleEndian.Uint32(r.Body[contextsOffsetAt:])) - headerLen
	if at < 0 || at+contextDataAt+diskIDLen > len(r.Body) || string(r.Body[at+contextNameAt:][:len("QFid")]) != "QFid" {
		c.t.Fatalf("a CREATE that asks QFid is answered % x", r.Body)
	}
	return fileID(r.Body[idAt:]), r.Body[at+contextDataAt:][:diskIDLen]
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
	if r.Status != statusOK || len(r.Body) < fixed+int(n) {
		c.t.Fatalf("a READ of %d bytes is answered %#x with % x", n, r.Status, r.Body)
	}
	return r.Body[fixed:][:n]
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
