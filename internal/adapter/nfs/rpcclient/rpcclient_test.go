package rpcclient_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/rpcclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// clock is a test's clock, moved only by Advance (kind 1).
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Unix(1_000_000, 0)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// waitFor bounds every wait on an event a test expects: generous, so a
// loaded machine does not fail it, and only ever reached by a test already
// failing.
const waitFor = 30 * time.Second

// procGranted is NLMPROC4_GRANTED, the call these tests make (RFC 1813
// Appendix II).
const procGranted = 5

// conns is the node's connection count a test's client takes from, checked
// for a connection still counted at the test's end with the other leaks.
func conns(t *testing.T) *resources.ConnLimit {
	t.Helper()
	l := resources.NewConnLimit(1000)
	adaptertest.CheckLeaks(t, &resources.Budgets{Conns: l})
	return l
}

// startHost starts a scripted host at a, closed at the test's end.
func startHost(t *testing.T, a string, script nfsclient.Script) *nfsclient.Host {
	t.Helper()
	h, err := nfsclient.NewHost(netip.MustParseAddr(a), script)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// gate is a script holding each NLM call while closed, until it opens: the
// host's answer delayed, not changed. A test opens it at its end, registered
// after the hosts it holds so it opens before they close.
type gate struct {
	closed  atomic.Bool
	release chan struct{}
	once    sync.Once
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func (g *gate) script(r nfsclient.Received) nfsclient.Action {
	if r.Service == nfsclient.ServiceNLM && g.closed.Load() {
		<-g.release
	}
	return nfsclient.Action{}
}

// calls counts h's calls to service.
func calls(h *nfsclient.Host, service string) int {
	n := 0
	for _, c := range h.Calls() {
		if c.Service == service {
			n++
		}
	}
	return n
}

// until waits for cond on h's events, failing the test past waitFor.
func until(t *testing.T, h *nfsclient.Host, what string, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitFor)
	defer cancel()
	if err := h.Until(ctx, cond); err != nil {
		t.Fatalf("%s: never, after %v", what, waitFor)
	}
}

// granted is one GRANTED call to host from from.
func granted(ctx context.Context, c *rpcclient.Client, from, host netip.Addr) error {
	_, err := c.Call(ctx, from, host, wire.ProgNLM, wire.VersNLM4, procGranted, nil)
	return err
}

// A call from a server reached at 127.0.0.3 asks host 127.0.0.2's port mapper
// for NLM version 4 over TCP, then reaches the port it names, both over TCP
// from 127.0.0.3, and returns the host's results. A call from a node's own
// address, a GETPORT over UDP or for another mapping, or a call sent on any
// connection but one to the named port fails here.
func TestACallLeavesFromTheFloatingAddressForThePortGETPORTNames(t *testing.T) {
	l := conns(t)
	h := startHost(t, "127.0.0.2", func(r nfsclient.Received) nfsclient.Action {
		if r.Service == nfsclient.ServiceNLM {
			return nfsclient.Action{Results: []byte{0, 0, 0, 7}}
		}
		return nfsclient.Action{}
	})
	c := rpcclient.New(nfsclient.DialHosts(h), newClock(), l)
	from := netip.MustParseAddr("127.0.0.3")

	res, err := c.Call(t.Context(), from, h.Addr, wire.ProgNLM, wire.VersNLM4, procGranted, []byte{1, 2, 3, 4})
	if err != nil {
		t.Fatalf("Call to a host that answers: %v", err)
	}
	if !bytes.Equal(res, []byte{0, 0, 0, 7}) {
		t.Errorf("Call's results %x, want the host's 00000007", res)
	}

	got := h.Calls()
	if len(got) != 2 {
		t.Fatalf("the host received %d calls, want GETPORT then the call: %+v", len(got), got)
	}
	gp, call := got[0], got[1]
	wantArgs := []byte{0, 1, 0x86, 0xb5, 0, 0, 0, 4, 0, 0, 0, 6, 0, 0, 0, 0} // NLM, version 4, TCP, port 0 (RFC 1833 section 3.1)
	if gp.Service != nfsclient.ServicePortmap || gp.Network != "tcp" || gp.Proc != 3 || !bytes.Equal(gp.Args, wantArgs) {
		t.Errorf("the first call: %s over %s, procedure %d, arguments %x; want the port mapper's GETPORT over tcp, arguments %x", gp.Service, gp.Network, gp.Proc, gp.Args, wantArgs)
	}
	if call.Service != nfsclient.ServiceNLM || call.Network != "tcp" || call.Prog != wire.ProgNLM || call.Vers != wire.VersNLM4 || call.Proc != procGranted || !bytes.Equal(call.Args, []byte{1, 2, 3, 4}) {
		t.Errorf("the second call: %s over %s, %d/%d/%d, arguments %x; want NLM's GRANTED on the port GETPORT named, over tcp, arguments 01020304", call.Service, call.Network, call.Prog, call.Vers, call.Proc, call.Args)
	}
	for _, r := range got {
		if r.From.Addr() != from {
			t.Errorf("%s's call came from %v, want the floating address %v", r.Service, r.From.Addr(), from)
		}
	}
}

// A host whose service is silent, or whose port mapper is, fails the call by
// its context's deadline as ErrUnreachable, and so does one whose port mapper
// names no port. A call that waits past its deadline, or a failure reported
// as anything but ErrUnreachable, fails here.
func TestAHostThatDoesNotAnswerFailsByTheDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script nfsclient.Script
	}{
		{"silent service", func(r nfsclient.Received) nfsclient.Action {
			return nfsclient.Action{Silent: r.Service == nfsclient.ServiceNLM}
		}},
		{"silent port mapper", func(r nfsclient.Received) nfsclient.Action {
			return nfsclient.Action{Silent: r.Service == nfsclient.ServicePortmap}
		}},
		{"port mapper names port 0", func(r nfsclient.Received) nfsclient.Action {
			if r.Service == nfsclient.ServicePortmap {
				return nfsclient.Action{Results: []byte{0, 0, 0, 0}}
			}
			return nfsclient.Action{}
		}},
		{"service closes after reading", func(r nfsclient.Received) nfsclient.Action {
			return nfsclient.Action{Close: r.Service == nfsclient.ServiceNLM}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := conns(t)
			h := startHost(t, "127.0.0.2", tc.script)
			c := rpcclient.New(nfsclient.DialHosts(h), newClock(), l)
			// Only the context bounds the call: its own 2 s per connection
			// is raised past the test.
			rpcclient.SetBound(c, time.Hour)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- granted(ctx, c, netip.MustParseAddr("127.0.0.3"), h.Addr) }()
			// The deadline is a socket's, which no clock drives: this bounded
			// wait past it is the assertion.
			select {
			case err := <-done:
				if !errors.Is(err, rpcclient.ErrUnreachable) {
					t.Errorf("Call to a host that does not answer: %v, want ErrUnreachable", err)
				}
			case <-time.After(waitFor):
				t.Fatalf("Call still waiting %v past its 1 s deadline", waitFor)
			}
		})
	}
}

// Two calls to one host in flight share one connection and one slot of
// connection_limit, and once neither is in flight the connection closes and
// the slot is given back. A connection per call, or one kept with nothing
// pending, fails here.
func TestCallsToOneHostShareOneConnectionClosedAfter(t *testing.T) {
	l := conns(t)
	g := &gate{release: make(chan struct{})}
	h := startHost(t, "127.0.0.2", g.script)
	t.Cleanup(g.open)
	c := rpcclient.New(nfsclient.DialHosts(h), newClock(), l)
	from := netip.MustParseAddr("127.0.0.3")

	g.closed.Store(true)
	errs := make(chan error, 2)
	go func() { errs <- granted(t.Context(), c, from, h.Addr) }()
	until(t, h, "the first call reaching the host", func() bool { return calls(h, nfsclient.ServiceNLM) == 1 })
	go func() { errs <- granted(t.Context(), c, from, h.Addr) }()
	deadline := time.Now().Add(waitFor)
	for rpcclient.InFlight(c, h.Addr) != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the second call never joined the first: %d in flight", rpcclient.InFlight(c, h.Addr))
		}
		time.Sleep(time.Millisecond)
	}
	if n := l.InUse(); n != 1 {
		t.Errorf("connection_limit counts %d with two calls to one host in flight, want 1", n)
	}

	g.open()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("a call to a host that answers: %v", err)
		}
	}
	if n, m := h.Accepted(nfsclient.ServiceNLM), h.Accepted(nfsclient.ServicePortmap); n != 1 || m != 1 {
		t.Errorf("two calls in flight opened %d NLM and %d port mapper connections, want one of each", n, m)
	}
	until(t, h, "the host's connections closed once no call is in flight", func() bool { return h.Open() == 0 })
	if n := l.InUse(); n != 0 {
		t.Errorf("connection_limit counts %d once no call is in flight, want 0", n)
	}
}

// With no connection_limit slot free, a call fails as an unreachable host and
// dials nothing, its GETPORT included; so it does with 32 calls held open to
// 32 proven hosts. An outbound connection left uncounted, or a slot taken
// after GETPORT, fails here.
func TestACallWithNoSlotDialsNothing(t *testing.T) {
	t.Run("connection_limit spent", func(t *testing.T) {
		l := conns(t)
		h := startHost(t, "127.0.0.2", nil)
		c := rpcclient.New(nfsclient.DialHosts(h), newClock(), l)
		l.SetLimit(l.InUse())

		err := granted(t.Context(), c, netip.MustParseAddr("127.0.0.3"), h.Addr)
		if !errors.Is(err, rpcclient.ErrUnreachable) {
			t.Errorf("Call with connection_limit spent: %v, want ErrUnreachable", err)
		}
		if n := h.Accepted(nfsclient.ServicePortmap) + h.Accepted(nfsclient.ServiceNLM); n != 0 {
			t.Errorf("Call with connection_limit spent opened %d connections at the host, want none", n)
		}
	})

	t.Run("32 open", func(t *testing.T) {
		l := conns(t)
		g := &gate{release: make(chan struct{})}
		hosts := make([]*nfsclient.Host, 33)
		for i := range hosts {
			hosts[i] = startHost(t, fmt.Sprintf("127.0.0.%d", 10+i), g.script)
		}
		t.Cleanup(g.open)
		c := rpcclient.New(nfsclient.DialHosts(hosts...), newClock(), l)
		rpcclient.SetBound(c, time.Hour)
		from := netip.MustParseAddr("127.0.0.3")
		for _, h := range hosts {
			if err := granted(t.Context(), c, from, h.Addr); err != nil {
				t.Fatalf("proving %v: %v", h.Addr, err)
			}
		}

		g.closed.Store(true)
		errs := make(chan error, 32)
		for _, h := range hosts[:32] {
			go func() { errs <- granted(t.Context(), c, from, h.Addr) }()
		}
		for _, h := range hosts[:32] {
			until(t, h, "a held call reaching "+h.Addr.String(), func() bool { return calls(h, nfsclient.ServiceNLM) == 2 })
		}
		last := hosts[32]
		// A refused call returns at once; the short context only ends a
		// call wrongly let through, held by the gate, so the count below
		// reports it.
		short, stop := context.WithTimeout(t.Context(), 2*time.Second)
		err := granted(short, c, from, last.Addr)
		stop()
		if !errors.Is(err, rpcclient.ErrUnreachable) {
			t.Errorf("Call with 32 connections open: %v, want ErrUnreachable", err)
		}
		if n := last.Accepted(nfsclient.ServicePortmap); n != 1 {
			t.Errorf("Call with 32 connections open reached the host's port mapper: %d connections, want only the proving call's 1", n)
		}

		g.open()
		for range 32 {
			if err := <-errs; err != nil {
				t.Errorf("a held call: %v", err)
			}
		}
	})
}

// Hosts never seen before, each silent, hold at most 16 slots: a 17th new
// host's call fails with nothing dialled, while a proven host's call still
// reaches it. Never-seen hosts served from the ordinary slots fail here.
func TestHostsNotProvenHoldAtMostHalfTheSlots(t *testing.T) {
	l := conns(t)
	silent := func(r nfsclient.Received) nfsclient.Action {
		return nfsclient.Action{Silent: r.Service == nfsclient.ServiceNLM}
	}
	proven := startHost(t, "127.0.0.9", nil)
	hosts := []*nfsclient.Host{proven}
	for i := range 20 {
		hosts = append(hosts, startHost(t, fmt.Sprintf("127.0.0.%d", 10+i), silent))
	}
	c := rpcclient.New(nfsclient.DialHosts(hosts...), newClock(), l)
	rpcclient.SetBound(c, time.Hour)
	from := netip.MustParseAddr("127.0.0.3")
	if err := granted(t.Context(), c, from, proven.Addr); err != nil {
		t.Fatalf("proving %v: %v", proven.Addr, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errs := make(chan error, 16)
	for _, h := range hosts[1:17] {
		go func() { errs <- granted(ctx, c, from, h.Addr) }()
	}
	for _, h := range hosts[1:17] {
		until(t, h, "a call reaching silent "+h.Addr.String(), func() bool { return calls(h, nfsclient.ServiceNLM) == 1 })
	}
	for _, h := range hosts[17:] {
		// A refused call returns at once; the short context only ends a
		// call wrongly let through to a silent host, so the count below
		// reports it.
		short, stop := context.WithTimeout(t.Context(), 2*time.Second)
		err := granted(short, c, from, h.Addr)
		stop()
		if !errors.Is(err, rpcclient.ErrUnreachable) {
			t.Errorf("Call to new host %v with 16 held by hosts not proven: %v, want ErrUnreachable", h.Addr, err)
		}
		if n := h.Accepted(nfsclient.ServicePortmap); n != 0 {
			t.Errorf("Call to new host %v with 16 held by hosts not proven opened %d connections there, want none", h.Addr, n)
		}
	}
	if err := granted(t.Context(), c, from, proven.Addr); err != nil {
		t.Errorf("Call to a proven host with 16 held by hosts not proven: %v, want its answer", err)
	}
	if n := calls(proven, nfsclient.ServiceNLM); n != 2 {
		t.Errorf("the proven host received %d calls, want 2", n)
	}

	cancel()
	for range 16 {
		if err := <-errs; !errors.Is(err, rpcclient.ErrUnreachable) {
			t.Errorf("a call to a silent host cancelled: %v, want ErrUnreachable", err)
		}
	}
}

// A host whose call failed has its next calls fail with nothing dialled for
// 30 s on the clock, and a call refused so re-arms nothing: after one
// failure, calls at 10 s and 20 s dial nothing and the call at 30 s dials.
// The back-off skipped, or re-armed by a refusal, which under the service's
// 10 s resends would never dial again, fails here.
func TestAFailedHostIsBackedOffFor30sAndOnlyByItsFailure(t *testing.T) {
	l := conns(t)
	h := startHost(t, "127.0.0.2", func(r nfsclient.Received) nfsclient.Action {
		return nfsclient.Action{Silent: r.Service == nfsclient.ServicePortmap}
	})
	clk := newClock()
	c := rpcclient.New(nfsclient.DialHosts(h), clk, l)
	from := netip.MustParseAddr("127.0.0.3")
	short := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		return granted(ctx, c, from, h.Addr)
	}

	if err := short(); !errors.Is(err, rpcclient.ErrUnreachable) {
		t.Fatalf("Call to a silent host: %v, want ErrUnreachable", err)
	}
	for _, at := range []time.Duration{10 * time.Second, 20 * time.Second, 30 * time.Second} {
		clk.Advance(10 * time.Second)
		if err := short(); !errors.Is(err, rpcclient.ErrUnreachable) {
			t.Fatalf("Call at %v: %v, want ErrUnreachable", at, err)
		}
		want := 1
		if at == 30*time.Second {
			want = 2
		}
		if n := h.Accepted(nfsclient.ServicePortmap); n != want {
			t.Errorf("after the call at %v, the host's port mapper accepted %d connections, want %d", at, n, want)
		}
	}
}

// 5,000 hosts failing at once keep 4,096 back-off records, and every record,
// a proven host's too, is gone once its 30 s or 10 minutes pass on the clock.
// Records with no expiry or no bound fail here.
func TestRecordsExpireAndBackOffsAreBounded(t *testing.T) {
	l := conns(t)
	h := startHost(t, "127.0.0.2", nil)
	toHost := nfsclient.DialHosts(h)
	// Every host but h has its port mapper's dial refused (kind 3): the
	// wrapper fails it with the error a refused connection returns, dialling
	// nothing. A real port closed for the purpose would not stay closed: any
	// listener on the machine may bind it once freed and answer in its place.
	dial := func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
		if to.Addr() != h.Addr {
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		return toHost(ctx, network, from, to)
	}
	clk := newClock()
	c := rpcclient.New(dial, clk, l)
	from := netip.MustParseAddr("127.0.0.1")
	if err := granted(t.Context(), c, from, h.Addr); err != nil {
		t.Fatalf("proving %v: %v", h.Addr, err)
	}
	for i := range 5000 {
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], 0x7f010000+uint32(i)) // 127.1.0.0 upward
		if err := granted(t.Context(), c, from, netip.AddrFrom4(a)); !errors.Is(err, rpcclient.ErrUnreachable) {
			t.Fatalf("Call to %v, its dial refused: %v, want ErrUnreachable", netip.AddrFrom4(a), err)
		}
	}

	if b, p := rpcclient.Records(c); b != 4096 || p != 1 {
		t.Errorf("after 5,000 failures: %d back-off and %d proven records, want 4096 and 1", b, p)
	}
	clk.Advance(30 * time.Second)
	if b, p := rpcclient.Records(c); b != 0 || p != 1 {
		t.Errorf("30 s on: %d back-off and %d proven records, want 0 and 1", b, p)
	}
	clk.Advance(10 * time.Minute)
	if b, p := rpcclient.Records(c); b != 0 || p != 0 {
		t.Errorf("10 minutes on: %d back-off and %d proven records, want none", b, p)
	}
}

// Notify sends SM_NOTIFY by UDP to the port the host's port mapper names for
// NSM version 1 over UDP, asked over TCP, both from the floating address. A
// notice over TCP, a GETPORT over UDP or for another mapping, or a notice
// from a node's own address fails here.
func TestNotifyReachesTheHostByUDPFromTheFloatingAddress(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	h := startHost(t, "127.0.0.2", nil)
	from := netip.MustParseAddr("127.0.0.3")
	args := []byte{0, 0, 0, 3, 'f', 'o', 'o', 0, 0, 0, 0, 9}

	port, err := rpcclient.Notify(t.Context(), nfsclient.DialHosts(h), from, h.Addr, 0, args)
	if err != nil {
		t.Fatalf("Notify to a host that answers: %v", err)
	}
	if want := h.Port(nfsclient.ServiceNSM); port != want {
		t.Errorf("Notify answered port %d, want the NSM port %d GETPORT named", port, want)
	}
	got := h.Calls()
	if len(got) != 2 {
		t.Fatalf("the host received %d calls, want GETPORT then SM_NOTIFY: %+v", len(got), got)
	}
	wantArgs := []byte{0, 1, 0x86, 0xb8, 0, 0, 0, 1, 0, 0, 0, 17, 0, 0, 0, 0} // NSM, version 1, UDP, port 0
	if gp := got[0]; gp.Service != nfsclient.ServicePortmap || gp.Network != "tcp" || gp.Proc != 3 || !bytes.Equal(gp.Args, wantArgs) {
		t.Errorf("the first call: %s over %s, procedure %d, arguments %x; want GETPORT over tcp, arguments %x", gp.Service, gp.Network, gp.Proc, gp.Args, wantArgs)
	}
	if n := got[1]; n.Service != nfsclient.ServiceNSM || n.Network != "udp" || n.Prog != wire.ProgNSM || n.Vers != wire.VersNSM1 || n.Proc != 6 || !bytes.Equal(n.Args, args) {
		t.Errorf("the second call: %s over %s, %d/%d/%d, arguments %x; want SM_NOTIFY to NSM over udp, arguments %x", n.Service, n.Network, n.Prog, n.Vers, n.Proc, n.Args, args)
	}
	for _, r := range got {
		if r.From.Addr() != from {
			t.Errorf("%s's call came from %v, want the floating address %v", r.Service, r.From.Addr(), from)
		}
	}
}

// DialClient's nil, the dialer New and Notify fall back to, dials the network
// it is given from the address it is given: a datagram reaches the host's NSM
// service over UDP from 127.0.0.3, and a TCP call its NLM service from there
// too. A default that ignores the network or the address fails here.
func TestTheDefaultDialerUsesTheNetworkAndTheAddress(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	h := startHost(t, "127.0.0.2", nil)
	from := netip.MustParseAddr("127.0.0.3")
	ctx, cancel := context.WithTimeout(t.Context(), waitFor)
	defer cancel()

	for _, tc := range []struct{ network, service string }{{"udp", nfsclient.ServiceNSM}, {"tcp", nfsclient.ServiceNLM}} {
		nc, err := rpcclient.DialDefault(ctx, tc.network, from, netip.AddrPortFrom(h.Addr, h.Port(tc.service)))
		if err != nil {
			t.Fatalf("dial %s: %v", tc.network, err)
		}
		prog, vers := wire.ProgNSM, wire.VersNSM1
		if tc.network == "tcp" {
			prog, vers = wire.ProgNLM, wire.VersNLM4
		}
		call := wire.AppendCall(nil, 1, prog, vers, 0, wire.Auth{}, wire.Auth{})
		if tc.network == "tcp" {
			call = append(wire.AppendRecordMark(nil, len(call)), call...)
		}
		if _, err := nc.Write(call); err != nil {
			t.Fatalf("write over %s: %v", tc.network, err)
		}
		until(t, h, "the "+tc.service+" call received", func() bool { return calls(h, tc.service) == 1 })
		_ = nc.Close()
	}
	for _, r := range h.Calls() {
		want := map[string]string{nfsclient.ServiceNSM: "udp", nfsclient.ServiceNLM: "tcp"}[r.Service]
		if r.Network != want || r.From.Addr() != from {
			t.Errorf("%s's call came over %s from %v, want over %s from %v", r.Service, r.Network, r.From.Addr(), want, from)
		}
	}
}
