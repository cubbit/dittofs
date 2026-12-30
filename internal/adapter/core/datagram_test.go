package core_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
)

// udpKey is the Socket service is reported under on udp.
func udpKey(service string) adapter.Socket { return adapter.Socket{Service: service, Network: "udp"} }

// udp is a listener of p over udp at port carrying services.
func udp(p core.Protocol, port uint16, services ...string) core.Listener {
	return core.Listener{Services: services, Network: "udp", Port: port, Protocol: p}
}

// datagramClient is a UDP socket on 127.0.0.1, unconnected, so it reads a
// reply from whichever address sent it, and reads that address.
func datagramClient(t *testing.T) *net.UDPConn {
	t.Helper()
	pc, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return pc
}

// echoOf is testproto's Echo of payload, version 1, under id.
func echoOf(id uint64, payload []byte) testproto.Msg {
	return testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: id, Payload: payload}
}

// sendTo writes msgs to to as one datagram.
func sendTo(t *testing.T, pc *net.UDPConn, to netip.AddrPort, msgs ...testproto.Msg) {
	t.Helper()
	if _, err := pc.WriteToUDPAddrPort(testproto.Datagram(msgs...), to); err != nil {
		t.Fatal(err)
	}
}

// recvFrom reads one reply datagram, its source unmapped, failing the test
// where none comes within the backstop.
func recvFrom(t *testing.T, pc *net.UDPConn) (netip.AddrPort, []testproto.Reply) {
	t.Helper()
	buf := make([]byte, 64<<10)
	_ = pc.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, from, err := pc.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("reading a reply datagram: %v", err)
	}
	replies, err := testproto.OpenDatagram(buf[:n])
	if err != nil {
		t.Fatalf("a reply datagram from %v: %v", from, err)
	}
	return netip.AddrPortFrom(from.Addr().Unmap(), from.Port()), replies
}

// nothingMore fails the test where pc holds a datagram. The server is
// stopped, and a reply is in pc's buffer once the server's send returned,
// which Stop waits for, so a read finds any there at once: the deadline is
// only how long an empty socket is read.
func nothingMore(t *testing.T, pc *net.UDPConn, what string) {
	t.Helper()
	buf := make([]byte, 64<<10)
	_ = pc.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	n, from, err := pc.ReadFromUDPAddrPort(buf)
	if err == nil {
		replies, _ := testproto.OpenDatagram(buf[:n])
		t.Errorf("%s: a datagram from %v carrying %+v, want none", what, from, replies)
		return
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("%s: reading the client's socket: %v", what, err)
	}
}

// One datagram is one request, answered once, to its source, from the address
// it reached: on a socket bound to that address, and on one bound to the
// unspecified address, where only the datagram's packet information names it.
// Its connection's Remote is the source and its Local that address. A reply
// from the kernel's pick of source, or a Local read from the bind, fails here
// (RFC 20 sections 3.1 and 4.7).
func TestADatagramIsOneRequestAnsweredFromItsDestination(t *testing.T) {
	reached := netip.MustParseAddr("127.0.0.3")
	for _, bind := range []string{"127.0.0.3", "0.0.0.0"} {
		t.Run(bind, func(t *testing.T) {
			b := budgets()
			adaptertest.CheckLeaks(t, b)
			// The Echo handler waits while the test reads the client list,
			// so the datagram's connection is open as it does.
			running, listed := make(chan struct{}), make(chan struct{})
			seen := func([]byte) { close(running); <-listed }
			p := accepted{Protocol: testproto.New(adapter.Deps{}).WithEchoSeen(seen).Bare(), conns: make(chan *core.Conn, 1)}
			srv, err := core.NewServer(adapter.Deps{Budgets: b}, on(bind), udp(p, 0, "test"))
			if err != nil {
				t.Fatal(err)
			}
			stopAtEnd(t, srv)
			if err := srv.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			to := netip.AddrPortFrom(reached, srv.Addrs()[udpKey("test")][0].Port())
			pc := datagramClient(t)

			sendTo(t, pc, to, echoOf(7, []byte("hi")))
			<-running
			for info := range srv.Connections() {
				t.Errorf("Connections lists %+v, want none: a datagram is no client connection", info)
			}
			close(listed)
			from, replies := recvFrom(t, pc)
			if from != to {
				t.Errorf("the reply came from %v, want %v, the address the datagram reached", from, to)
			}
			if len(replies) != 1 || replies[0].ID != 7 || replies[0].Status != testproto.StatusOK || string(replies[0].Body) != "hi" {
				t.Errorf("the reply carries %+v, want Echo 7's one reply, OK, \"hi\"", replies)
			}
			c := <-p.conns
			if got := c.Local(); got != reached {
				t.Errorf("Local = %v, want %v, the address the datagram reached", got, reached)
			}
			if got, want := c.Remote(), netip.MustParseAddr("127.0.0.1"); got != want {
				t.Errorf("Remote = %v, want %v, the datagram's source", got, want)
			}
			if err := srv.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			nothingMore(t, pc, "after the one reply")
		})
	}
}

// A datagram past 4 KiB is dropped unread, and one at 4 KiB is served: the
// queue holds the small class alone (D13's 4 KiB check).
func TestADatagramPastFourKiBIsDropped(t *testing.T) {
	b := budgets()
	adaptertest.CheckLeaks(t, b)
	srv, err := core.NewServer(adapter.Deps{Budgets: b}, on("127.0.0.1"), udp(testproto.New(adapter.Deps{}).Bare(), 0, "test"))
	if err != nil {
		t.Fatal(err)
	}
	drops := make(chan struct{}, 8)
	core.SetDatagramHooks(srv, nil, func() { drops <- struct{}{} })
	stopAtEnd(t, srv)
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	to := srv.Addrs()[udpKey("test")][0]
	pc := datagramClient(t)

	at := len(testproto.Datagram(echoOf(1, nil)))
	sendTo(t, pc, to, echoOf(1, bytes.Repeat([]byte{'a'}, 4<<10-at+1)))
	select {
	case <-drops:
	case <-time.After(10 * time.Second):
		t.Fatal("a datagram of 4 KiB and a byte was never dropped")
	}
	sendTo(t, pc, to, echoOf(2, bytes.Repeat([]byte{'a'}, 4<<10-at)))
	if _, replies := recvFrom(t, pc); len(replies) != 1 || replies[0].ID != 2 {
		t.Errorf("the reply carries %+v, want Echo 2's, the datagram of 4 KiB", replies)
	}
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	nothingMore(t, pc, "after the 4 KiB datagram's reply")
}

// The queue is bounded, and each datagram in it holds its charge: with the
// worker paused, the datagrams it took and those queued behind it are held
// until the queue's 256 or the receive pool runs out, whichever comes first;
// the next is dropped and never answered, every earlier one is answered once
// the worker resumes, and the server serves after. Under adaptertest's 8 MiB
// pool the queue binds first: 3 MiB of 12 KiB charges. Under a pool of 64
// charges the pool does. An unbounded queue, or one that takes a datagram
// without its charge, fails here (RFC 20 section 3.1, D13).
func TestTheDatagramQueueIsBoundedAndCharged(t *testing.T) {
	charge := resources.NewBufPool(resources.NewWaitBudget("probe", 1<<20)).Charge(1 << 10)
	for _, tc := range []struct {
		name string
		pool int64 // the receive pool's ceiling; 0: adaptertest's
		held int   // the datagrams held before the first drop: taken and queued
	}{
		{"the queue's bound", 0, 1 + 256},
		{"the receive pool's", 64 * charge, 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := budgets()
			if tc.pool != 0 {
				b.Receive = resources.NewWaitBudget("receive", tc.pool)
			}
			adaptertest.CheckLeaks(t, b)
			srv, err := core.NewServer(adapter.Deps{Budgets: b}, on("127.0.0.1"), udp(testproto.New(adapter.Deps{}).Bare(), 0, "test"))
			if err != nil {
				t.Fatal(err)
			}
			// The worker pauses on each datagram it takes until the test hands
			// it a step, or for good once the test ends.
			taken, step, ended, drops := make(chan struct{}, 1024), make(chan struct{}), make(chan struct{}), make(chan struct{}, 8)
			core.SetDatagramHooks(srv, func() {
				taken <- struct{}{}
				select {
				case <-step:
				case <-ended:
				}
			}, func() { drops <- struct{}{} })
			stopAtEnd(t, srv)
			t.Cleanup(func() { close(ended) }) // before the Stop: a paused worker would hold it
			if err := srv.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			to := srv.Addrs()[udpKey("test")][0]
			pc := datagramClient(t)
			payload := bytes.Repeat([]byte{'p'}, 1<<10-len(testproto.Datagram(echoOf(0, nil))))

			// The worker takes the first and pauses; the hook counts what the
			// paused worker took.
			sendTo(t, pc, to, echoOf(1, payload))
			select {
			case <-taken:
			case <-time.After(10 * time.Second):
				t.Fatal("the worker never took the first datagram")
			}
			took := 1 + len(taken)
			// Each one sent is read and charged before the next, so the
			// socket's own buffer never overflows.
			for id := took + 1; id <= tc.held; id++ {
				sendTo(t, pc, to, echoOf(uint64(id), payload))
				waitsFor(t, "the datagram's charge", func() bool { return b.Receive.Reserved() == int64(id)*charge })
			}
			sendTo(t, pc, to, echoOf(uint64(tc.held+1), payload))
			select {
			case <-drops:
			case <-time.After(10 * time.Second):
				t.Fatalf("datagram %d, past the %d held, was never dropped", tc.held+1, tc.held)
			}
			if got, want := b.Receive.Reserved(), int64(tc.held)*charge; got != want {
				t.Errorf("the receive pool holds %d bytes with %d datagrams held, want %d", got, tc.held, want)
			}

			// The worker resumes one datagram at a time, each reply read before
			// the next, so the client's own socket buffer never overflows.
			var ids []uint64
			for range tc.held {
				step <- struct{}{}
				_, replies := recvFrom(t, pc)
				for _, r := range replies {
					ids = append(ids, r.ID)
				}
			}
			slices.Sort(ids)
			want := make([]uint64, tc.held)
			for i := range want {
				want[i] = uint64(i + 1)
			}
			if !slices.Equal(ids, want) {
				t.Errorf("answered %d replies %v, want each of 1 to %d once", len(ids), ids, tc.held)
			}
			sendTo(t, pc, to, echoOf(9999, payload))
			step <- struct{}{}
			if _, replies := recvFrom(t, pc); len(replies) != 1 || replies[0].ID != 9999 {
				t.Errorf("after the drain the reply carries %+v, want Echo 9999's", replies)
			}
			if err := srv.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			nothingMore(t, pc, "the dropped datagram")
		})
	}
}

// A datagram never goes ahead of a request waiting on the receive pool: with
// a Get waiting there, a datagram is dropped though the pool has room for it,
// and the client's retry is answered once the waiter is served. A datagram
// charged ahead of the waiter fails here (D13).
func TestADatagramIsDroppedBehindAWaitingRequest(t *testing.T) {
	b := budgets()
	charge := resources.NewBufPool(b.Receive).Charge(1)
	b.Receive = resources.NewWaitBudget("receive", 4*charge)
	adaptertest.CheckLeaks(t, b)
	srv, err := core.NewServer(adapter.Deps{Budgets: b}, on("127.0.0.1"), udp(testproto.New(adapter.Deps{}).Bare(), 0, "test"))
	if err != nil {
		t.Fatal(err)
	}
	drops := make(chan struct{}, 8)
	core.SetDatagramHooks(srv, nil, func() { drops <- struct{}{} })
	stopAtEnd(t, srv)
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	to := srv.Addrs()[udpKey("test")][0]
	pc := datagramClient(t)
	key := netip.MustParseAddr("127.0.0.9")

	// Two charges held, and a request waiting for three: two are free.
	held, err := b.Receive.Reserve(t.Context(), key, 2*charge)
	if err != nil {
		t.Fatal(err)
	}
	granted := make(chan resources.Reservation, 1)
	go func() {
		r, err := b.Receive.Reserve(context.Background(), key, 3*charge)
		if err != nil {
			t.Error(err)
		}
		granted <- r
	}()
	// The waiter is queued once a one-charge try, which fits, is refused: a
	// Reserve under an ended context tries once.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	waitsFor(t, "the request to wait on the pool", func() bool {
		r, err := b.Receive.Reserve(ended, key, charge)
		if err == nil {
			r.Release()
		}
		return err != nil
	})

	sendTo(t, pc, to, echoOf(1, []byte("x")))
	select {
	case <-drops:
	case <-time.After(10 * time.Second):
		t.Fatal("the datagram was never dropped while a request waited on the pool")
	}

	held.Release()
	r := <-granted
	sendTo(t, pc, to, echoOf(1, []byte("x")))
	if _, replies := recvFrom(t, pc); len(replies) != 1 || replies[0].ID != 1 {
		t.Errorf("the retry's reply carries %+v, want Echo 1's", replies)
	}
	r.Release()
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	nothingMore(t, pc, "after the retry's reply")
}

// A taken UDP port fails Start whole: the TCP listener bound before it is
// closed again, and the server stays configured, bound nowhere. A Start that
// leaves the earlier bind open fails here (RFC 20 section 3.1).
func TestATakenDatagramPortFailsStart(t *testing.T) {
	b := budgets()
	adaptertest.CheckLeaks(t, b)
	taken, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	port := taken.LocalAddr().(*net.UDPAddr).AddrPort().Port()

	p := testproto.New(adapter.Deps{}).Bare()
	srv, err := core.NewServer(adapter.Deps{Budgets: b}, on("127.0.0.1"), tcp(p, 0, "a"), udp(p, port, "a"))
	if err != nil {
		t.Fatal(err)
	}
	// The real opener, its listeners kept so the test can read whether each
	// was closed.
	var opened []net.Listener
	core.SetListen(srv, func(ctx context.Context, network, addr string) (net.Listener, error) {
		ln, err := lcListen(ctx, network, addr)
		if err == nil {
			opened = append(opened, ln)
		}
		return ln, err
	})
	stopAtEnd(t, srv)

	err = srv.Start(t.Context())
	if err == nil || !strings.Contains(err.Error(), "listener") {
		t.Fatalf("Start with the UDP port taken = %v, want refused naming the listener", err)
	}
	if len(opened) != 1 {
		t.Fatalf("Start opened %d TCP listeners, want the one before the UDP bind", len(opened))
	}
	_ = opened[0].(*net.TCPListener).SetDeadline(time.Now().Add(-time.Second))
	if _, err := opened[0].Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("the TCP listener after the failed Start: Accept = %v, want net.ErrClosed, the listener closed again", err)
	}
	if got := srv.Health().State; got != adapter.StateConfigured {
		t.Errorf("the server after the failed Start is %s, want configured", got)
	}
	if got := srv.Addrs(); len(got) != 0 {
		t.Errorf("Addrs after the failed Start = %v, want none", got)
	}
}

// Addrs reports each service of a udp listener over udp, apart from the same
// services over tcp, at the port each socket bound; an address Reconfigure
// adds binds the port the udp listener holds and serves datagrams from it, a
// taken one is a refusal that leaves the server as it was, and a removed one
// is reported no more (RFC 20 sections 3.4 and 3.6).
func TestDatagramAddrsAndReconfigure(t *testing.T) {
	b := budgets()
	adaptertest.CheckLeaks(t, b)
	p := testproto.New(adapter.Deps{}).Bare()
	var srv *core.Server
	var addrs map[adapter.Socket][]netip.AddrPort // before the change
	onFreePort(t, func() error {
		var err error
		if srv, err = core.NewServer(adapter.Deps{Budgets: b}, on("127.0.0.1"), tcp(p, 0, "nlm", "nsm"), udp(p, 0, "nlm", "nsm")); err != nil {
			t.Fatal(err)
		}
		stopAtEnd(t, srv)
		if err := srv.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		addrs = srv.Addrs()
		if err = srv.Reconfigure(t.Context(), on("127.0.0.1", "127.0.0.2")); err != nil {
			_ = srv.Stop(context.Background())
		}
		return err
	})
	if len(addrs) != 4 {
		t.Fatalf("Addrs = %v, want nlm and nsm over tcp and over udp", addrs)
	}
	port := addrs[udpKey("nlm")][0].Port()
	at := func(as ...string) []netip.AddrPort {
		var out []netip.AddrPort
		for _, a := range as {
			out = append(out, netip.AddrPortFrom(netip.MustParseAddr(a), port))
		}
		return out
	}
	for _, svc := range []string{"nlm", "nsm"} {
		if got := addrs[udpKey(svc)]; !slices.Equal(got, at("127.0.0.1")) {
			t.Errorf("Addrs[%s over udp] = %v, want %v", svc, got, at("127.0.0.1"))
		}
		if got := addrs[key(svc)]; len(got) != 1 {
			t.Errorf("Addrs[%s over tcp] = %v, want its one address", svc, got)
		}
	}

	if got := srv.Addrs()[udpKey("nlm")]; !slices.Equal(got, at("127.0.0.1", "127.0.0.2")) {
		t.Errorf("Addrs[nlm over udp] after adding 127.0.0.2 = %v, want %v, at the port the listener holds", got, at("127.0.0.1", "127.0.0.2"))
	}
	pc := datagramClient(t)
	sendTo(t, pc, at("127.0.0.2")[0], echoOf(1, []byte("x")))
	if from, replies := recvFrom(t, pc); from != at("127.0.0.2")[0] || len(replies) != 1 || replies[0].ID != 1 {
		t.Errorf("the added address answered %+v from %v, want Echo 1's from %v", replies, from, at("127.0.0.2")[0])
	}

	hold, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(at("127.0.0.3")[0]))
	if err == nil {
		t.Cleanup(func() { _ = hold.Close() })
	} else if !errors.Is(err, syscall.EADDRINUSE) { // held by another process, it is taken all the same
		t.Fatal(err)
	}
	if err := srv.Reconfigure(t.Context(), on("127.0.0.1", "127.0.0.2", "127.0.0.3")); err == nil {
		t.Error("Reconfigure adding 127.0.0.3, its UDP port taken, succeeded; want refused")
	}
	if got := srv.Addrs()[udpKey("nlm")]; !slices.Equal(got, at("127.0.0.1", "127.0.0.2")) {
		t.Errorf("Addrs[nlm over udp] after the refused Reconfigure = %v, want %v as before", got, at("127.0.0.1", "127.0.0.2"))
	}

	if err := srv.Reconfigure(t.Context(), on("127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	if got := srv.Addrs()[udpKey("nlm")]; !slices.Equal(got, at("127.0.0.1")) {
		t.Errorf("Addrs[nlm over udp] after removing 127.0.0.2 = %v, want %v", got, at("127.0.0.1"))
	}
}
