package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// route routes a command after prev and returns its request and the State it
// carries.
func route(t *testing.T, r core.Router, cmd uint16, flags uint32, prev *core.Request) (*core.Request, *State) {
	t.Helper()
	h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: request(cmd, flags, 0, 1, 8, 0)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, req, err := r.Route(h, prev)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := req.State.(*State)
	if !ok || s == nil {
		t.Fatalf("command %#x carries a state of type %T, want a *State", cmd, req.State)
	}
	return req, s
}

// An open one request makes current is no other request's, and what the
// connection negotiated is every request's on it and no other connection's.
func TestARequestsStateIsItsOwnOnItsConnectionsConn(t *testing.T) {
	p := New(newRouter().table, noSessions())
	r := p.NewConn(&core.Conn{}).Router
	_, first := route(t, r, cmdCreate, 0, nil)
	first.Slot = Open{Tree: 7}
	first.Current = &first.Slot

	_, second := route(t, r, cmdRead, 0, nil)
	if second.Current != nil {
		t.Errorf("an unrelated request has a current open, on tree %d; want none", second.Current.Tree)
	}
	if first.Conn == nil || second.Conn != first.Conn {
		t.Errorf("two requests of one connection reach Conn %p and %p, want the same one", first.Conn, second.Conn)
	}
	if _, other := route(t, p.NewConn(&core.Conn{}).Router, cmdRead, 0, nil); other.Conn == nil || other.Conn == first.Conn {
		t.Errorf("a second connection's request reaches Conn %p, the first's %p; want one of its own", other.Conn, first.Conn)
	}
}

// A related member reads the open the member before it made current; one with
// no member before it, as after a CANCEL, starts with none.
func TestARelatedMemberTakesTheStateBeforeIt(t *testing.T) {
	r := newRouter()
	req, first := route(t, r, cmdCreate, 0, nil)
	first.Slot = Open{Tree: 7}
	first.Current = &first.Slot

	if _, next := route(t, r, cmdRead, related, req); next.Current == nil || next.Current.Tree != 7 {
		t.Errorf("a related member's current open is %+v, want the one before it's, on tree 7", next.Current)
	}
	_, alone := route(t, r, cmdRead, related, nil)
	if alone.Current != nil {
		t.Errorf("a related member with none before it has a current open, on tree %d; want none", alone.Current.Tree)
	}
	if alone.Conn != r.smb {
		t.Errorf("a related member with none before it is on Conn %p, want the connection's, %p", alone.Conn, r.smb)
	}
}

// A request and its State are one allocation, and a related member, which
// takes the State before it, costs no more.
func TestRouteAllocatesOnce(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	r := newRouter()
	h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: request(cmdRead, 0, 0, 1, 8, 0)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	prev, _ := route(t, r, cmdCreate, 0, nil)
	for name, p := range map[string]*core.Request{"a request": nil, "a related member": prev} {
		if n := testing.AllocsPerRun(100, func() { _, _, _ = r.Route(h, p) }); n != 1 {
			t.Errorf("routing %s allocates %v times, want 1", name, n)
		}
	}
}

// A request pays for 64 KiB with each credit of its own CreditCharge, a
// related member's included, and for 64 KiB with a charge of 0 (MS-SMB2
// 3.3.5.2.5).
func TestARequestPaysWithItsOwnCharge(t *testing.T) {
	r := newRouter()
	charged := func(charge uint16, flags uint32, prev *core.Request) (*core.Request, *State) {
		t.Helper()
		b := request(cmdRead, flags, 0, 1, 8, 0)
		binary.LittleEndian.PutUint16(b[6:], charge) // CreditCharge
		h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: b}, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, req, err := r.Route(h, prev)
		if err != nil {
			t.Fatal(err)
		}
		return req, req.State.(*State)
	}
	first, _ := charged(65535, 0, nil)
	for _, c := range []struct {
		charge uint16
		most   uint64
	}{{0, 65536}, {1, 65536}, {2, 131072}, {128, 8388608}, {65535, 4294901760}} {
		for name, prev := range map[string]*core.Request{"a request": nil, "a related member": first} {
			_, s := charged(c.charge, related, prev)
			if !s.Pays(c.most) || s.Pays(c.most+1) {
				t.Errorf("%s of charge %d pays for %d bytes: %t, for one more: %t; want true, false", name, c.charge, c.most, s.Pays(c.most), s.Pays(c.most+1))
			}
		}
	}
}

// A request runs on the session and the tree its header names, with the
// session's opens, and reaches no further than those go. Catches a request
// routed with no session, and one let past a session or a tree it lacks.
func TestARequestReachesItsSessionAndTree(t *testing.T) {
	for _, c := range []struct {
		name    string
		msg     []byte
		session uint64
		tree    uint32
		level   core.Needs
	}{
		{"on a tree", asks(cmdRead, 0, 0, 0, plainTree), 1, plainTree, core.NeedsTree},
		{"on no tree of its session's", asks(cmdRead, 0, 0, 0, 77), 1, 0, core.NeedsSession},
		{"on no session of its connection's", asked(cmdRead, 0, 0, 0, 9, nil), 0, 0, core.NeedsNegotiated},
	} {
		e := newEnds()
		if c.session != 0 {
			e.signs(c.msg)
		}
		h, err := e.takes(t, &resources.Buf{B: c.msg})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, req, err := (&router{table: newRouter().table, conn: &core.Conn{}, smb: e.Conn}).Route(h, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		s := req.State.(*State)
		if session, tree := s.where(); session != c.session || tree != c.tree || (s.Files != nil) != (c.session != 0) || req.Level != c.level {
			t.Errorf("%s: it runs on session %d, with opens: %v, tree %d, at level %d; want %d and %d, at %d", c.name, session, s.Files != nil, tree, req.Level, c.session, c.tree, c.level)
		}
	}
}

// where is the IDs of the session and the tree s holds, 0 for none.
func (s *State) where() (session uint64, tree uint32) {
	if s.Session != nil {
		session = s.Session.ID
	}
	if s.Tree != nil {
		tree = s.Tree.ID
	}
	return session, tree
}

// A related member runs under what the one before it left only where that is
// what its signature and encryption were checked against, or a tree the chain
// connected (RFC 20 §5.5). Each case is a chain of a first command and a related
// one, with what the first left in the state they share; a refused one's message
// ID is spent. Catches a state taken unchecked, a tree connected in the chain
// refused, or taken by a plain request where it requires encryption, and a
// missing session or tree taken for a mismatch.
func TestARelatedMemberRunsWhereItWasChecked(t *testing.T) {
	treeOf := func(id uint32, made bool) func(ends, *State) {
		return func(e ends, s *State) { s.Tree, s.TreeMade = e.held(1).tree(id), made }
	}
	for _, c := range []struct {
		name         string
		first, then  uint16
		on, names    uint32 // the trees the headers of the two name
		encrypted    bool
		left         func(ends, *State)
		noneBefore   bool // as after a CANCEL, core hands the router no member before the second
		refused      bool
		session      uint64
		tree         uint32
		level        core.Needs
		stillFromTC  bool // the state's tree is still one the chain connected
		disconnected uint32
	}{
		{name: "nothing changed", first: cmdCreate, then: cmdRead, on: plainTree, session: 1, tree: plainTree, level: core.NeedsTree},
		{name: "a tree connected in the chain", first: wire.CommandTreeConnect, then: cmdCreate, left: treeOf(plainTree, true), session: 1, tree: plainTree, level: core.NeedsTree, stillFromTC: true},
		{name: "an encrypting one, in an encrypted record", first: wire.CommandTreeConnect, then: cmdCreate, encrypted: true, left: treeOf(encryptingTree, true), session: 1, tree: encryptingTree, level: core.NeedsTree, stillFromTC: true},
		{name: "an encrypting one, in a plain record", first: wire.CommandTreeConnect, then: cmdCreate, left: treeOf(encryptingTree, true), refused: true},
		{name: "an encrypting one, in a plain record, that the header names", first: wire.CommandTreeConnect, then: cmdCreate, names: encryptingTree, left: treeOf(encryptingTree, true), refused: true},
		{name: "an encrypting one, in a plain record, and a second TREE_CONNECT", first: wire.CommandTreeConnect, then: wire.CommandTreeConnect, left: treeOf(encryptingTree, true), session: 1, tree: encryptingTree, level: core.NeedsTree, stillFromTC: true},
		{name: "another session", first: cmdCreate, then: cmdRead, on: plainTree, left: func(e ends, s *State) { s.Session = e.held(2).Session }, refused: true},
		{name: "another tree", first: cmdCreate, then: cmdRead, on: plainTree, left: treeOf(encryptingTree, false), refused: true},
		{name: "a tree where the first named none", first: wire.CommandTreeConnect, then: cmdRead, left: treeOf(plainTree, false), refused: true},
		{name: "no tree", first: cmdCreate, then: cmdRead, on: plainTree, left: func(_ ends, s *State) { s.Tree = nil }, session: 1, level: core.NeedsSession},
		{name: "a tree disconnected since", first: cmdCreate, then: cmdRead, on: plainTree, disconnected: plainTree, session: 1, level: core.NeedsSession},
		{name: "a tree connected in the chain and disconnected since", first: wire.CommandTreeConnect, then: cmdRead, left: treeOf(encryptingTree, true), disconnected: encryptingTree, session: 1, level: core.NeedsSession},
		{name: "no session", first: cmdCreate, then: cmdRead, on: plainTree, left: func(_ ends, s *State) { *s = State{Conn: s.Conn} }, session: 1, tree: plainTree, level: core.NeedsTree},
		{name: "no member before it", first: cmdCancel, then: cmdRead, on: plainTree, names: plainTree, noneBefore: true, session: 1, tree: plainTree, level: core.NeedsTree},
	} {
		e := newEnds()
		e.grants(8)
		first, then := asks(c.first, 0, 72, 0, c.on), asks(c.then, related, 0, 1, c.names)
		rec := &resources.Buf{B: append(e.signs(bytes.Clone(first)), e.signs(bytes.Clone(then))...)}
		if c.encrypted {
			rec.B = sealed(t, e.sealer, 1, slices.Concat(first, then))
		}
		h, err := e.takes(t, rec)
		if err != nil {
			t.Fatalf("%s: the first: %v", c.name, err)
		}
		r := &router{table: newRouter().table, conn: &core.Conn{}, smb: e.Conn}
		_, before, err := r.Route(h, nil)
		if err != nil {
			t.Fatalf("%s: the first: %v", c.name, err)
		}
		next, err := headerStage{e.Conn}.Decode(rec, h.Next())
		if err != nil {
			t.Fatal(err)
		}
		if c.noneBefore {
			before = nil
		}
		if next, err = (security{e.Conn}).Unwrap(next, rec, h); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.left != nil {
			c.left(e, before.State.(*State))
		}
		if c.disconnected != 0 {
			e.held(1).Session.Trees.Remove(c.disconnected)
		}
		_, req, err := r.Route(next, before)
		if (err != nil) != c.refused || err != nil && !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s: error %v; want it refused vfs.ErrAccess: %v", c.name, err, c.refused)
			continue
		}
		if e.credits.take(1, 1) {
			t.Errorf("%s: its message ID is left in the window", c.name)
		}
		if c.refused {
			continue
		}
		s := req.State.(*State)
		if session, tree := s.where(); session != c.session || tree != c.tree || s.Files == nil || s.TreeMade != c.stillFromTC || req.Level != c.level {
			t.Errorf("%s: it runs on session %d, with opens: %v, tree %d, from the chain: %v, at level %d; want %d and %d, %v, at %d", c.name, session, s.Files != nil, tree, s.TreeMade, req.Level, c.session, c.tree, c.stillFromTC, c.level)
		}
	}
}

// A tree the chain connected serves every member after it, not the next alone.
// Catches one known only from the member just before.
func TestATreeConnectedInAChainServesTheRestOfIt(t *testing.T) {
	e := newEnds()
	e.grants(8)
	rec := &resources.Buf{B: slices.Concat(
		e.signs(asks(wire.CommandTreeConnect, 0, 72, 0, 0)),
		e.signs(asks(cmdCreate, related, 72, 1, 0)),
		e.signs(asks(cmdRead, related, 0, 2, 0)),
	)}
	ms, closed := e.walk(rec)
	if closed != nil || len(ms) != 3 {
		t.Fatalf("%d messages are taken, and then %v; want 3", len(ms), closed)
	}
	r := &router{table: newRouter().table, conn: &core.Conn{}, smb: e.Conn}
	var before *core.Request
	for i, m := range ms {
		_, req, err := r.Route(m.h, before)
		if m.err != nil || err != nil {
			t.Fatalf("message %d: errors %v and %v", i, m.err, err)
		}
		if s := req.State.(*State); i == 0 {
			s.Tree, s.TreeMade = e.held(1).tree(plainTree), true
		} else if s.Tree == nil || s.Tree.ID != plainTree {
			t.Errorf("message %d runs on tree %+v, want %d", i, s.Tree, plainTree)
		}
		before = req
	}
}
