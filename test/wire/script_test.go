package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
)

// A script is a list of requests, sent in this order to each server.
type script struct {
	name string
	// made is what it makes in the share files, a directory with a separator after its name and
	// after what is in it. None of it is there when the script begins.
	made  []string
	steps []send
}

// catalogue is every script.
var catalogue = []script{negotiate(), session(), sealed(), tree(), opens(), leases(), durable(), locks(), notify(), listing(), info(), failures(), refused()}

// A send is a step of a script, with what it does and what the reference server answers.
type send struct {
	step
	// do is nil where the step before sent this one's request too, chained to its own.
	do action
	// answer is the status of the reference's reply, as tshark shows it, or closed, absent or inSMB1.
	answer string
}

// An action sends a step's request on connection c, reads what the step waits for, and answers
// the request's MessageId.
type action func(ctx context.Context, r *client, c *smbclient.Client) (id uint64, err error)

// errUnmet is an action that sent nothing, as an earlier step did not get what it needs.
var errUnmet = errors.New("an earlier step did not get what this one needs")

// What the reference answers.
const (
	success      = "STATUS_SUCCESS (0x00000000)"
	more         = "STATUS_MORE_PROCESSING_REQUIRED (0xc0000016)"
	denied       = "STATUS_ACCESS_DENIED (0xc0000022)"
	noSession    = "STATUS_USER_SESSION_DELETED (0xc0000203)"
	invalid      = "STATUS_INVALID_PARAMETER (0xc000000d)"
	notSupported = "STATUS_NOT_SUPPORTED (0xc00000bb)"
)

// on gives sends connection conn, the conn'th that the script opens.
func on(conn int, sends ...send) []send {
	for i := range sends {
		sends[i].conn = conn
	}

	return sends
}

// apart gives each of sends a connection of its own, the first of them the script's first.
func apart(sends ...send) []send {
	for i := range sends {
		sends[i].conn = i
	}

	return sends
}

// A client is what a run of a script has got so far.
type client struct {
	domain, password string // every user's
	got              map[request]smbclient.Message
	signing          map[string]signing
	sessions         map[string]*smbclient.Session // those signed in, by the script's name for each
	trees            map[string]uint32             // by the session's name and the share's
	files            map[string][]byte
	takes            map[request]func(*client, smbclient.Message) // what each request's success is for
}

// A request is known by its connection and its MessageId.
type request struct {
	conn *smbclient.Client
	id   uint64
}

// keep has r know ms, which came on c. A final response takes its interim one's place.
func (r *client) keep(c *smbclient.Client, ms ...smbclient.Message) {
	for _, m := range ms {
		q := request{c, m.ID}
		r.got[q] = m

		if take := r.takes[q]; take != nil && m.Status == 0 {
			take(r, m)
		}
	}
}

// await reads what comes on c up to a response to id, the final one unless interim is set.
func (r *client) await(ctx context.Context, c *smbclient.Client, id uint64, interim bool) (smbclient.Message, error) {
	for {
		if m, ok := r.got[request{c, id}]; ok && (interim || m.Status != statusPending) {
			return m, nil
		}

		ms, err := c.Read(ctx)
		if err != nil {
			return smbclient.Message{}, err
		}

		r.keep(c, ms...)
	}
}

// raw sends the message that write makes for the connection's next MessageId.
func raw(write func(id uint64) []byte) action {
	return func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		id := c.NextID
		c.NextID++

		if err := c.Send(write(id)); err != nil {
			return id, err
		}

		_, err := r.await(ctx, c, id, false)

		return id, err
	}
}

// A call is one request in a session.
type call struct {
	session string
	cmd     uint16
	tree    string // the one it is on, if any
	file    string // the one its body ends with the FileId of, if any
	body    []byte
	after   []byte // what follows the FileId
	// write is nil for a message signed or encrypted as the session does.
	write func(*smbclient.Session, smbclient.Request) []byte
	// waits is set where the interim response is enough to go on.
	waits bool
	// credits is how many it asks for, if not the one it spends: a chain after it spends more.
	credits uint16
	// keep takes what later steps need out of a success.
	keep func(*client, smbclient.Message)
}

// send is k's action.
func (k call) send(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
	return chain(k)(ctx, r, c)
}

// request is k as a request of s.
func (k call) request(r *client, s *smbclient.Session) (smbclient.Request, error) {
	tree, ok := r.trees[k.session+`\`+k.tree]
	if !ok && k.tree != "" {
		return smbclient.Request{}, errUnmet
	}

	file, ok := r.files[k.file]
	if !ok && k.file != "" {
		return smbclient.Request{}, errUnmet
	}

	q := s.Request(k.cmd, bytes.Join([][]byte{k.body, file, k.after}, nil)...)
	q.Tree = tree
	q.Credits = max(q.Credits, k.credits)

	return q, nil
}

// chain sends ks in one message, each after the first related to the one before it: what the
// earlier one opened is what it works on.
func chain(ks ...call) action {
	return func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		s := r.sessions[ks[0].session]
		if s == nil {
			return 0, errUnmet
		}

		var qs []smbclient.Request

		for i, k := range ks {
			q, err := k.request(r, s)
			if err != nil {
				return 0, err
			}

			if i > 0 {
				q.Flags, q.Session, q.Tree = flagRelated, 1<<64-1, 1<<32-1
			}

			qs = append(qs, q)
			r.takes[request{c, q.ID}] = k.keep
		}

		msg := s.Encode(qs...)
		if ks[0].write != nil {
			msg = ks[0].write(s, qs[0])
		}

		if err := c.Send(msg); err != nil {
			return qs[0].ID, err
		}

		for i, k := range ks {
			if _, err := r.await(ctx, c, qs[i].ID, k.waits); err != nil {
				return qs[0].ID, err
			}
		}

		return qs[0].ID, nil
	}
}

// cancel cancels the request that step waits for on c, by the async ID its interim response has,
// and reads that request's final response. A CANCEL has none itself.
func cancel(name string) action {
	return func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		s := r.sessions[name]
		if s == nil {
			return 0, errUnmet
		}

		for q, m := range r.got {
			if q.conn != c || m.Status != statusPending {
				continue
			}

			msg := s.Encode(smbclient.Request{
				Command: cmdCancel, Flags: flagAsync, ID: q.id, Async: m.Async, Session: s.ID, Body: empty,
			})
			if err := c.Send(msg); err != nil {
				return q.id, err
			}

			_, err := r.await(ctx, c, q.id, false)

			return q.id, err
		}

		return 0, errUnmet
	}
}

// The commands of the scripts and the header's flags (MS-SMB2 2.2.1.1, 2.2.1.2).
const (
	cmdNegotiate      = 0x00
	cmdLogoff         = 0x02
	cmdTreeConnect    = 0x03
	cmdTreeDisconnect = 0x04
	cmdCreate         = 0x05
	cmdClose          = 0x06
	cmdFlush          = 0x07
	cmdRead           = 0x08
	cmdWrite          = 0x09
	cmdLock           = 0x0a
	cmdIoctl          = 0x0b
	cmdCancel         = 0x0c
	cmdChangeNotify   = 0x0f
	cmdQueryInfo      = 0x10
	cmdSetInfo        = 0x11

	flagAsync   = 0x2
	flagRelated = 0x4

	smb2HeaderLen = 64
	fileIDLen     = 16
	fileIDAt      = 64 // in the body of a CREATE's response (2.2.14)
)

// previous is the FileId of what the request before it in a chain opened (MS-SMB2 3.2.4.1.4).
const previous = "the one before"

// encode is vs one after the other, as they are on the wire.
//
// decision: a request is a plain struct written by encoding/binary, with no codec of the adapter's:
// a script that shares one with the server it checks can't see what both have wrong. Withdraw it
// for a codec that nothing of the server's uses.
func encode(vs ...any) []byte {
	var b bytes.Buffer
	for _, v := range vs {
		// Only a value of no fixed size is refused, which is a mistake in a script.
		if err := binary.Write(&b, binary.LittleEndian, v); err != nil {
			panic(err)
		}
	}

	return b.Bytes()
}

// empty is the body of a request that says nothing: a LOGOFF, a TREE_DISCONNECT, a CANCEL.
var empty = encode([2]uint16{4, 0})

// connect is a TREE_CONNECT to share (MS-SMB2 2.2.9), whose tree is kept by the share's name. The
// server is given one name whichever it is, so that the request is the same for all.
func connect(session, share string) call {
	path := utf16.Encode([]rune(`\\wire\` + share))
	head := struct{ StructureSize, Flags, PathOffset, PathLength uint16 }{StructureSize: 9}
	head.PathOffset = uint16(smb2HeaderLen + binary.Size(head)) //nolint:gosec // 72
	head.PathLength = uint16(binary.Size(path))                 //nolint:gosec // a short name

	return call{session: session, cmd: cmdTreeConnect, body: encode(head, path), keep: func(r *client, m smbclient.Message) {
		r.trees[session+`\`+share] = m.Tree
	}}
}

// disconnect is a TREE_DISCONNECT (MS-SMB2 2.2.11).
func disconnect(session, share string) call {
	return call{session: session, cmd: cmdTreeDisconnect, tree: share, body: empty}
}

// openRoot is a CREATE of share's root directory (MS-SMB2 2.2.13), whose FileId is kept as the
// share's.
func openRoot(session, share string) call {
	head := struct {
		StructureSize                                   uint16
		SecurityFlags, OplockLevel                      uint8
		Impersonation                                   uint32
		_                                               [2]uint64
		Access, Attributes, Share, Disposition, Options uint32
		NameOffset, NameLength                          uint16
		ContextsOffset, ContextsLength                  uint32
		AtLeastOneByte                                  uint8
	}{
		StructureSize: 57,
		Impersonation: 2,
		Access:        0x00100081, // list, read attributes, synchronize
		Share:         7,          // read, write, delete
		Disposition:   1,          // open
		Options:       1,          // a directory
	}
	head.NameOffset = uint16(smb2HeaderLen + binary.Size(head) - 1) //nolint:gosec // 120

	return call{session: session, cmd: cmdCreate, tree: share, body: encode(head), keep: func(r *client, m smbclient.Message) {
		if len(m.Body) >= fileIDAt+fileIDLen {
			r.files[share] = m.Body[fileIDAt:][:fileIDLen]
		}
	}}
}

// watch is a CHANGE_NOTIFY on share's root for new names (MS-SMB2 2.2.35), which waits.
func watch(session, share string) call {
	return call{
		session: session, cmd: cmdChangeNotify, tree: share, file: share, waits: true,
		body: encode([2]uint16{32, 0}, uint32(4096)), after: encode([2]uint32{3, 0}),
	}
}

// shut is a CLOSE of the open called name (MS-SMB2 2.2.15).
func shut(session, name string) call {
	return call{session: session, cmd: cmdClose, tree: files, file: name, body: encode([2]uint16{24, 0}, uint32(0))}
}

// A step is known by its name, and a connection by its place among those the script opens. Catches
// two steps under one name, whose differences would be told as one's, and a connection numbered
// out of its turn, whose messages would be taken for another's.
func TestScripts(t *testing.T) {
	names := map[string]bool{}

	for _, s := range catalogue {
		if names[s.name] {
			t.Errorf("two scripts are called %s", s.name)
		}

		names[s.name] = true
		steps, conns := map[string]bool{}, 0

		for _, p := range s.steps {
			if steps[p.name] || p.name == "" || strings.ContainsAny(p.name, "/#") {
				t.Errorf("%s: the step's name %q is taken, or is none", s.name, p.name)
			}

			steps[p.name] = true

			if p.conn > conns {
				t.Errorf("%s: %s is on connection %d before there is a connection %d", s.name, p.name, p.conn, conns)
			}

			conns = max(conns, p.conn+1)

			if p.answer == "" {
				t.Errorf("%s: %s has no answer", s.name, p.name)
			}
		}
	}
}
