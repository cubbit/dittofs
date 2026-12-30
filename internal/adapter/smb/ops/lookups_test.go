package ops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// What a session's lookups may ask, whichever pipe or command makes them, and what
// each kind of session is told over a pipe.

// The calls of lsarpc made here, their statuses, and where an RPC message's
// fields lie (C706 12.6).
const (
	opnumLookupSids  = 15
	opnumOpenPolicy2 = 44

	policyLookup = 0x00000800
	policyMost   = 0x02000000

	ntAccessDenied  = 0xC0000022
	ntNoneMapped    = 0xC0000073
	ntInternalError = 0xC00000E5

	policyHandleLen = 20
	stubBegins      = 24
	mostLookups     = 1024 // those that find nobody, at once
)

// rpcMessage is a whole PDU of ptype.
func rpcMessage(ptype byte, body []byte) []byte {
	const headerLen, whole = 16, 3
	b := []byte{5, 0, ptype, whole, 0x10, 0, 0, 0}
	b = binary.LittleEndian.AppendUint16(b, uint16(headerLen+len(body)))
	return append(append(b, 0, 0, 1, 0, 0, 0), body...)
}

// authority is a pipe of lsarpc a session of f opened and bound.
type authority struct {
	f  *opened
	id wire.FileID
}

func (f *opened) authority(t *testing.T) authority {
	t.Helper()
	a := authority{f, f.pipe(t, "lsarpc")}
	bind := []byte{0xb8, 0x10, 0xb8, 0x10, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 1, 0, // its fragments, and one context
		0x78, 0x57, 0x34, 0x12, 0x34, 0x12, 0xcd, 0xab, 0xef, 0x00, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0, 0, 0, 0,
		0x04, 0x5d, 0x88, 0x8a, 0xeb, 0x1c, 0xc9, 0x11, 0x9f, 0xe8, 0x08, 0x00, 0x2b, 0x10, 0x48, 0x60, 2, 0, 0, 0}
	const typeBind, typeBindAck, typeAt = 11, 12, 2
	if ack := a.transceive(t, rpcMessage(typeBind, bind)); len(ack) <= typeAt || ack[typeAt] != typeBindAck {
		t.Fatalf("a bind to lsarpc is answered % x", ack)
	}
	return a
}

// transceive sends b on the pipe, whose call may name principals, and reads the
// answer.
func (a authority) transceive(t *testing.T, b []byte) []byte {
	t.Helper()
	msg := ioctlMessage(pipeTransceive, a.id, b)
	binary.LittleEndian.PutUint32(msg[maxOutput:], aFragment)
	a.f.state.Current = nil
	rep := smbharness.Row(t, a.f.Runner, a.f.table, smbharness.Request{Msg: msg, Version: 0x0311, Call: a.f.call, State: a.f.state,
		Expect: adaptertest.Expect{NamesPrincipal: true}})
	var res ioctlResponse
	if _, err := res.DecodeWire(rep.Msg[wire.HeaderLen:], 0x0311); rep.Status != 0 || err != nil {
		t.Fatalf("a transceive is answered %#x (%v)", uint32(rep.Status), err)
	}
	return res.Output
}

// ask makes a call and answers its reply, less its status, and that.
func (a authority) ask(t *testing.T, opnum uint16, stub []byte) ([]byte, uint32) {
	t.Helper()
	const typeRequest, statusLen = 0, 4
	b := append(binary.LittleEndian.AppendUint32(nil, uint32(len(stub))), 0, 0)
	got := a.transceive(t, rpcMessage(typeRequest, append(binary.LittleEndian.AppendUint16(b, opnum), stub...)))
	if len(got) < stubBegins+statusLen {
		t.Fatalf("call %d is answered % x", opnum, got)
	}
	at := len(got) - statusLen
	return got[stubBegins:at], binary.LittleEndian.Uint32(got[at:])
}

func rpcWords(vs ...uint32) []byte {
	var b []byte
	for _, v := range vs {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

// lookup opens the policy for desired and looks sid up, the bytes of one, on it.
func (a authority) lookup(t *testing.T, desired uint32, sid []byte) uint32 {
	t.Helper()
	const attributesLen, level = 24, 1
	h, status := a.ask(t, opnumOpenPolicy2, rpcWords(0, attributesLen, 0, 0, 0, 0, 0, desired))
	if status != 0 {
		t.Fatalf("an open of the policy for %#x is answered %#x", desired, status)
	}
	q := append(bytes.Clone(h[:policyHandleLen]), rpcWords(1, 1, 1, 1, uint32(sid[1]))...)
	_, status = a.ask(t, opnumLookupSids, append(append(q, sid...), rpcWords(0, 0, level, 0)...))
	return status
}

// The kind of a pipe's session is what its policy grants by: the most allowed
// holds the right to look a SID up for a guest, and not for a null session, whose
// identity is the same.
func TestLookupsByTheSessionsKind(t *testing.T) {
	f := onPipes(t)
	gone := sidBytes(5, 21, 1, 2, 3, 4040)
	for kind, want := range map[protocol.SessionKind]uint32{
		protocol.SessionAuthenticated: ntNoneMapped, protocol.SessionGuest: ntNoneMapped, protocol.SessionNull: ntAccessDenied,
	} {
		g := &opened{trees: f.trees, call: keyless(), state: f.trees.state(kind, nil)}
		if kind == protocol.SessionAuthenticated {
			g.call = f.call
		}
		g.ipc(t)
		if got := g.authority(t).lookup(t, policyMost, gone); got != want {
			t.Errorf("a lookup on a session of kind %d is answered %#x, want %#x", kind, got, want)
		}
	}
}

// A session's lookups that find nobody keep to one bound over its pipes and its
// security descriptors, and past it ask the directory nothing: a pipe's call
// fails whole, and says of no SID that it is unknown, and a CREATE is refused.
// Another session is served.
func TestASessionsLookupsKeepToOneBound(t *testing.T) { synctest.Test(t, keepsToOneBound) }

// keepsToOneBound runs in a bubble, whose clock does not move while it works, so
// no lookup wears off meanwhile.
func keepsToOneBound(t *testing.T) {
	var domain *memory.Directory
	f := &opened{trees: newTrees(t, func(t *testing.T) *memory.Service {
		s, d := memory.WithDirectory(t)
		domain = d
		return s
	})}
	f.call = f.signedIn()
	f.call.Session = vfs.SessionRef{ID: 1}
	f.connectClient(t)
	f.state = f.trees.state(protocol.SessionAuthenticated, sealed())
	f.ipc(t)
	pipes := f.state.Tree
	rep, _ := f.run(t, f.state, f.call, connect(t, f.share()))
	connected(t, rep, f.state)
	files := f.state.Tree

	sid := domain.SID(4040) // of the domain, and of no account of it
	create := func() core.Status {
		t.Helper()
		f.state.Tree, f.state.TreeMade = files, false
		m := createMessage{Name: "new", CreateDisposition: makeNew}
		status, _ := f.describes(t, m, sdBytes(0, sid, nil, nil, nil), false)
		return status
	}
	lookup := func(g *opened) uint32 {
		t.Helper()
		g.state.Tree, g.state.TreeMade = pipes, false
		return g.authority(t).lookup(t, policyLookup, sid)
	}
	if got := create(); got != statusInvalidOwner {
		t.Fatalf("a CREATE with an owner nobody is, is answered %#x, want %#x", uint32(got), uint32(statusInvalidOwner))
	}
	asked := domain.Asked()
	if asked == 0 {
		t.Fatal("the directory was asked nothing")
	}
	if got := lookup(f); got != ntNoneMapped {
		t.Fatalf("a lookup within the bound is answered %#x, want %#x", got, uint32(ntNoneMapped))
	}

	const those = 2 // the CREATE's and the pipe's
	nobody := errors.New("nobody")
	for range mostLookups - those {
		if err := f.state.Session.Lookups.Do(func() error { return nobody }); !errors.Is(err, nobody) {
			t.Fatalf("a lookup within the bound is answered %v", err)
		}
	}
	sid = domain.SID(4041) // which the directory was not asked for yet
	asked = domain.Asked()
	if got := lookup(f); got != ntInternalError {
		t.Errorf("a lookup past the bound is answered %#x, want %#x", got, uint32(ntInternalError))
	}
	if got := create(); got != statusInsufficientResources {
		t.Errorf("a CREATE whose owner is past the bound is answered %#x, want %#x", uint32(got), uint32(statusInsufficientResources))
	}
	if now := domain.Asked(); now != asked {
		t.Errorf("lookups past the bound asked the directory %d times", now-asked)
	}

	other := &opened{trees: f.trees, call: f.call, state: f.trees.state(protocol.SessionAuthenticated, sealed())}
	other.ipc(t)
	pipes = other.state.Tree
	if got := lookup(other); got != ntNoneMapped {
		t.Errorf("another session's lookup is answered %#x, want %#x", got, uint32(ntNoneMapped))
	}
	if now := domain.Asked(); now == asked {
		t.Error("another session's lookup did not reach the directory")
	}
}
