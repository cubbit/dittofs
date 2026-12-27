package protocol

import (
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// signedIn is Protocol whose every connection holds e's sessions and has a
// dialect, as though a client had signed in on it: an input, until SESSION_SETUP
// signs one in.
type signedIn struct {
	*Protocol
	e ends
}

func (p signedIn) NewConn(c *core.Conn) core.Stages {
	st := p.Protocol.NewConn(c)
	conn := st.Security.(security).conn
	conn.Negotiated.Store(p.e.Negotiated.Load())
	conn.Sessions = p.e.Sessions
	conn.credits.grant(8)
	return st
}

func budgets() *resources.Budgets {
	return &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", 16<<20),
		Reply:      resources.NewWaitBudget("reply", 8<<20),
		Connection: resources.NewBudget("connection", 1<<20),
		Hold:       resources.NewBudget("hold", 1<<20),
		Conns:      resources.NewConnLimit(16),
	}
}

// An encrypted chain sent to a server is answered whole in one encrypted record,
// and a plain request on a tree that requires encryption refused under
// encryption, after which a connection serves on. Catches a chain that core cuts
// after its first message, whose next only the opened record tells, and a reply
// buffer with no room for the transform header.
func TestAServerAnswersAnEncryptedChain(t *testing.T) {
	d := adapter.Deps{VFS: memory.New(t), Budgets: budgets()}
	adaptertest.CheckLeaks(t, d.Budgets)
	s := settings.DefaultSMB()
	s.Addrs, s.Port = []netip.Addr{netip.MustParseAddr("127.0.0.1")}, 0
	e := newEnds()
	tb := newRouter().table
	tb.Protocol = "smb"
	srv, err := core.NewServer(d, s, core.Listener{Services: []string{"smb"}, Network: "tcp", Protocol: signedIn{New(tb, noSessions()), e}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	c, err := net.Dial("tcp", srv.Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}][0].String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// answered is the replies to msg, in the encrypted record that is due next.
	answered := func(msg []byte) []*wire.Header {
		t.Helper()
		rec, err := wire.AppendFrame(nil, len(msg))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(append(rec, msg...)); err != nil {
			t.Fatal(err)
		}
		head := make([]byte, wire.FrameHeaderLen)
		if _, err := io.ReadFull(c, head); err != nil {
			t.Fatal(err)
		}
		n, err := wire.FrameLen(head)
		if err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, n)
		if _, err := io.ReadFull(c, reply); err != nil {
			t.Fatal(err)
		}
		reply = unsealed(t, e.sealer, 1, reply)
		var rs []*wire.Header
		for {
			r := (*wire.Header)(reply)
			rs = append(rs, r)
			if r.NextCommand() == 0 {
				return rs
			}
			reply = reply[r.NextCommand():]
		}
	}
	rs := answered(sealed(t, e.sealer, 1, slices.Concat(
		asks(cmdCreate, 0, 72, 0, encryptingTree),
		asks(cmdRead, 0, 72, 1, plainTree),
		asks(cmdClose, 0, 0, 2, encryptingTree),
	)))
	if len(rs) != 3 {
		t.Fatalf("an encrypted chain of 3 is answered %d replies", len(rs))
	}
	for i, r := range rs {
		if r.MessageID() != uint64(i) || r.Status() == 0 {
			t.Errorf("reply %d is under message ID %d with status %#x; want ID %d and the refusal of a command that no row serves", i, r.MessageID(), r.Status(), i)
		}
	}
	if rs := answered(e.signs(asks(cmdRead, 0, 0, 3, encryptingTree))); len(rs) != 1 || rs[0].MessageID() != 3 {
		t.Errorf("a plain request on a tree that requires encryption is answered %d replies, the first under %d; want one, under 3", len(rs), rs[0].MessageID())
	}
	if rs := answered(sealed(t, e.sealer, 1, asks(cmdRead, 0, 0, 4, encryptingTree))); len(rs) != 1 || rs[0].MessageID() != 4 {
		t.Errorf("the request after is answered %d replies, the first under %d; want one, under 4", len(rs), rs[0].MessageID())
	}
}
