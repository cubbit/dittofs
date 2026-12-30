// Package smbharness is SMB's handler harness: adaptertest's runner, with
// what SMB adds to it, a request read from the bytes a client sends and a
// reply laid out as a client reads it, and the comparison of a reply with
// one a reference server sent.
package smbharness

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Request is one request: the message a client sends, and what the stages
// before its handler resolve from it, which the test sets up in their place.
type Request struct {
	Msg     []byte             // the message from its SMB2 header on, with no Direct TCP header
	Version core.Version       // the dialect its connection negotiated, 0x0311 for 3.1.1
	Call    vfs.Call           // the call its session makes, which the handler passes to the service
	State   *protocol.State    // its connection, session, tree and opens
	Expect  adaptertest.Expect // the calls it is due to make
}

// Reply is what a row answered: its status, what the request does to state,
// and the message a client reads, from its SMB2 header on, not signed.
type Reply struct {
	Status core.Status
	Role   core.Role
	Msg    []byte
}

// Row runs q on the row of tab its header's command names. The header stage
// a connection is served with reads the header and writes the reply's, from
// the State its router gives the request, so both are the server's own. The
// row finds there what q's State holds, and what it does to it is in q's after.
// It fails t as adaptertest's Run does, and stops it on a malformed header,
// which reaches no row, and on a chain,
// whose members a test runs one by one.
func Row(t testing.TB, rn *adaptertest.Runner, tab *core.OpTable, q Request) Reply {
	t.Helper()
	sessions := protocol.NewRegistry(new(atomic.Uint64), func() uint64 { return 1 }, resources.NewBudget("connection", 1<<20), func(context.Context, *protocol.Session, bool) {})
	stages := protocol.New(tab, sessions).NewConn(nil)
	header := stages.Header
	rec := &resources.Buf{B: q.Msg}
	h, err := header.Decode(rec, 0)
	if err == nil && h.Op() != protocol.OpMultiProtocol {
		_, err = wire.DecodeHeader(q.Msg, 0) // the stage leaves what is malformed to Unwrap
	}
	if err != nil {
		t.Fatalf("smbharness: the request's header: %v", err)
	}
	if h.Next() != 0 {
		t.Fatalf("smbharness: the message is a chain, its next member at %d", h.Next())
	}
	_, r, err := stages.Router.Route(h, nil)
	if err != nil {
		t.Fatalf("smbharness: the request's route: %v", err)
	}
	r = &core.Request{Call: q.Call, Version: q.Version, State: r.State}
	if q.State != nil {
		s := r.State.(*protocol.State)
		move(s, q.State)
		s.Chained = h.Related() // the member before it is the one q.State is left by
		defer move(q.State, s)
	}
	rep := rn.Run(t, tab, h.Op(), r, header.Args(rec, h), q.Expect)
	var out resources.Buf
	if err := header.Encode(h, rep.Status, &out); err != nil {
		t.Fatalf("smbharness: the reply's header: %v", err)
	}
	return Reply{Status: rep.Status, Role: rep.Role, Msg: append(out.B, rep.Body...)}
}

// move gives to what the stages resolved into from: its connection, session,
// tree and opens. The rest of a State is the router's.
func move(to, from *protocol.State) {
	to.Conn, to.Session, to.Files = from.Conn, from.Session, from.Files
	to.Tree, to.TreeMade = from.Tree, from.TreeMade
	to.Current, to.Slot = from.Current, from.Slot
}

// Field is bytes of a reply that Diff leaves out: a value the in-memory
// service and the server a reply was captured from cannot share, such as a
// FileId or a time.
type Field struct {
	Name string
	// Span is where the field lies in msg, a reply from its SMB2 header on.
	// It is asked of each reply Diff compares, so a security blob may be
	// longer in one than in the other.
	Span func(msg []byte) (off, n int)

	flags uint32 // the bits of the header's Flags that go with it
}

// At is the field of n bytes at off, counted from the SMB2 header.
func At(name string, off, n int) Field {
	return Field{Name: name, Span: func([]byte) (int, int) { return off, n }}
}

// The SMB2 header's Flags and Signature (MS-SMB2 2.2.1.2).
const (
	offFlags     = 16
	offSignature = 48
	flagSigned   = 0x00000008
)

// Signature is the header's signature and the SIGNED flag that says there is
// one: a captured reply is signed, and a row's is laid out before the server
// signs it.
func Signature() Field {
	f := At("Signature", offSignature, 16)
	f.flags = flagSigned
	return f
}

// Diff says where got, a row's reply, first differs from want outside the
// fields in except, or "" where it does not. Each reply holds the whole of
// each field.
func Diff(got, want []byte, except ...Field) string {
	g, err := keep(got, except)
	if err != nil {
		return fmt.Sprintf("the reply: %v", err)
	}
	w, err := keep(want, except)
	if err != nil {
		return fmt.Sprintf("the reply wanted: %v", err)
	}
	for i := range min(len(g), len(w)) {
		if g[i].b != w[i].b {
			return fmt.Sprintf("byte %d is %#02x, want byte %d's %#02x\ngot  %x\nwant %x", g[i].off, g[i].b, w[i].off, w[i].b, got, want)
		}
	}
	if len(g) != len(w) {
		return fmt.Sprintf("%d bytes compared, want %d\ngot  %x\nwant %x", len(g), len(w), got, want)
	}
	return ""
}

// kept is one byte of a reply that is compared, and its offset.
type kept struct {
	off int
	b   byte
}

// keep is the bytes of msg outside the fields in except.
func keep(msg []byte, except []Field) ([]kept, error) {
	out := make([]bool, len(msg))
	var flags uint32
	for _, f := range except {
		off, n := f.Span(msg)
		if off < 0 || n < 0 || off > len(msg) || n > len(msg)-off {
			return nil, fmt.Errorf("%s, %d bytes at %d, is not in its %d bytes: %x", f.Name, n, off, len(msg), msg)
		}
		for i := range n {
			out[off+i] = true
		}
		flags |= f.flags
	}
	var mask [4]byte
	binary.LittleEndian.PutUint32(mask[:], flags)
	var in []kept
	for i, b := range msg {
		if i >= offFlags && i < offFlags+len(mask) {
			b &^= mask[i-offFlags]
		}
		if !out[i] {
			in = append(in, kept{i, b})
		}
	}
	return in, nil
}
