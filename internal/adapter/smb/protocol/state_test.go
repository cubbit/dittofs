package protocol

import (
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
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
	p := New(newRouter().table)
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
