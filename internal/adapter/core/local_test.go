package core_test

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
)

// accepted is testproto's protocol handing each accepted connection it builds
// stages for to conns, but for NewServer's probe with none: an input to the
// server, not a double.
type accepted struct {
	core.Protocol
	conns chan *core.Conn
}

func (p accepted) NewConn(c *core.Conn) core.Stages {
	if c != nil {
		p.conns <- c
	}
	return p.Protocol.NewConn(c)
}

// Local is the address the client reached, for a listener bound to it and for
// one bound to the unspecified address, where only the accepted socket knows
// it. A Local read from the listener's bind, or left unset, fails here.
func TestLocalIsTheAddressTheClientReached(t *testing.T) {
	reached := netip.MustParseAddr("127.0.0.3")
	for _, bind := range []string{"127.0.0.3", "0.0.0.0"} {
		t.Run(bind, func(t *testing.T) {
			b := budgets()
			adaptertest.CheckLeaks(t, b)
			p := accepted{Protocol: testproto.New(adapter.Deps{}).Bare(), conns: make(chan *core.Conn, 1)}
			srv, err := core.NewServer(adapter.Deps{Budgets: b}, on(bind), core.Listener{Services: []string{"test"}, Network: "tcp", Protocol: p})
			if err != nil {
				t.Fatal(err)
			}
			stopAtEnd(t, srv)
			if err := srv.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			port := srv.Addrs()[key("test")][0].Port()

			nc, err := net.DialTimeout("tcp", netip.AddrPortFrom(reached, port).String(), 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = nc.Close() })

			select {
			case c := <-p.conns:
				if got := c.Local(); got != reached {
					t.Errorf("Local on a listener bound to %s = %v, want %v, the address the client reached", bind, got, reached)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the connection was never accepted")
			}
		})
	}
}
