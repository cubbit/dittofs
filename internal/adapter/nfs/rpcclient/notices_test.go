package rpcclient_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/rpcclient"
)

// round is the notice table's resend period.
const round = 10 * time.Second

// noticeFrom is the floating address the tests' notices leave from.
var noticeFrom = netip.MustParseAddr("127.0.0.3")

// dials records each dial a notice makes, by network, and passes it through
// to the hosts: the sends a notice makes are what these tests count.
type dials struct {
	mu  sync.Mutex
	n   map[string]int
	via rpcclient.DialFunc
}

func newDials(hosts ...*nfsclient.Host) *dials {
	return &dials{n: map[string]int{}, via: nfsclient.DialHosts(hosts...)}
}

func (d *dials) dial(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
	d.mu.Lock()
	d.n[network]++
	d.mu.Unlock()
	return d.via(ctx, network, from, to)
}

func (d *dials) count(network string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n[network]
}

// idle waits until n's notice to host has no send handed out or in flight,
// polling that state, failing t past waitFor.
func idle(t *testing.T, n *rpcclient.Notices, host netip.Addr) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitFor)
	defer cancel()
	for !rpcclient.NoticeIdle(n, noticeFrom, host) {
		if rpcclient.NoticesPending(n) == 0 {
			t.Fatalf("the notice to %v is no longer pending", host)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the notice to %v never went idle", host)
		case <-time.After(time.Millisecond):
		}
	}
}

// step advances clk one round and returns once the table's timer has run it
// and armed the next, or has stopped with n empty.
func step(t *testing.T, clk *ticks, n *rpcclient.Notices) {
	t.Helper()
	armed := clk.nextAfter()
	clk.Advance(round)
	ctx, cancel := context.WithTimeout(t.Context(), waitFor)
	defer cancel()
	for {
		select {
		case <-armed:
			return
		case <-ctx.Done():
			t.Fatal("the notice table's timer never armed its next round")
		case <-time.After(time.Millisecond):
			if rpcclient.NoticesPending(n) == 0 {
				return
			}
		}
	}
}

// startTicks is a notice table's clock, advanced past every notice's 15
// minutes when the test ends, so the table's timer drops what is pending and
// returns.
func startTicks(t *testing.T) *ticks {
	clk := newTicks()
	t.Cleanup(func() { clk.Advance(time.Hour) })
	return clk
}

// ticks is a notice table's clock a test moves with Advance alone (kind 1):
// After's channel closes once Advance reaches its deadline, and armed is
// closed by the next After.
type ticks struct {
	mu    sync.Mutex
	at    time.Duration
	waits []tickWait
	armed chan struct{}
}

type tickWait struct {
	due time.Duration
	ch  chan struct{}
}

func newTicks() *ticks { return &ticks{armed: make(chan struct{})} }

func (c *ticks) Elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *ticks) After(d time.Duration) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan struct{})
	c.waits = append(c.waits, tickWait{c.at + d, ch})
	close(c.armed)
	c.armed = make(chan struct{})
	return ch
}

// Advance moves the clock by d and closes each channel it reaches.
func (c *ticks) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at += d
	c.waits = slices.DeleteFunc(c.waits, func(w tickWait) bool {
		if w.due <= c.at {
			close(w.ch)
			return true
		}
		return false
	})
}

// nextAfter is a channel closed by the next After.
func (c *ticks) nextAfter() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.armed
}

// nsmCalls counts the SM_NOTIFY calls h's NSM service received.
func nsmCalls(h *nfsclient.Host) int { return calls(h, nfsclient.ServiceNSM) }

// A notice is sent at once and resent every round while the host's NSM port
// is closed, each send refused at once so only the clock paces them, asking
// the port mapper once; once the port opens the next round's send is
// answered, and no later round sends again.
func TestANoticeIsResentUntilTheHostAnswers(t *testing.T) {
	h := startHost(t, "127.0.0.2", nil)
	if err := h.StopNSM(); err != nil {
		t.Fatal(err)
	}
	d := newDials(h)
	clk := startTicks(t)
	n := rpcclient.NewNotices(d.dial, clk)

	armed := clk.nextAfter()
	n.Report(noticeFrom, h.Addr, []byte{0, 0, 0, 0, 0, 0, 0, 7})
	<-armed
	idle(t, n, h.Addr)
	for range 2 {
		step(t, clk, n)
		idle(t, n, h.Addr)
	}
	if got := d.count("udp"); got != 3 {
		t.Errorf("a notice to a closed port was sent %d times over two rounds, want 3", got)
	}

	if err := h.StartNSM(); err != nil {
		t.Fatal(err)
	}
	clk.Advance(round)
	until(t, h, "the notice answered", func() bool { return nsmCalls(h) == 1 })
	ctx, cancel := context.WithTimeout(t.Context(), waitFor)
	defer cancel()
	for rpcclient.NoticesPending(n) != 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond) // polls the table's own state
	}
	if p := rpcclient.NoticesPending(n); p != 0 {
		t.Fatalf("an answered notice is still pending (%d)", p)
	}
	clk.Advance(round)
	clk.Advance(round)
	if got := d.count("udp"); got != 4 {
		t.Errorf("the notice was sent %d times in all, want 4: none after its answer", got)
	}
	if got := d.count("tcp"); got != 1 || calls(h, nfsclient.ServicePortmap) != 1 {
		t.Errorf("the notice asked GETPORT over %d dials, %d received, want once for all its sends", got, calls(h, nfsclient.ServicePortmap))
	}
}

// held is a dialler holding each GETPORT dial until the test releases it,
// failing it then, and handing the test each held dial's host in the order
// they arrive: a fault that delays each send's start on cue.
type held struct {
	reached chan heldDial
	via     rpcclient.DialFunc
}

type heldDial struct {
	host    netip.Addr
	release chan struct{}
}

var errHeld = errors.New("a held dial, failed on release")

func (h *held) dial(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
	if to.Port() != 111 {
		return h.via(ctx, network, from, to)
	}
	hd := heldDial{host: to.Addr(), release: make(chan struct{})}
	h.reached <- hd
	<-hd.release
	return nil, errHeld
}

// next is the next held dial, failing t past waitFor.
func (h *held) next(t *testing.T) heldDial {
	t.Helper()
	select {
	case hd := <-h.reached:
		return hd
	case <-time.After(waitFor):
		t.Fatal("no send reached its dial")
	}
	return heldDial{}
}

func hostN(i int) netip.Addr { return netip.AddrFrom4([4]byte{127, 0, 1, byte(i)}) }

// With four hosts' notices failed once and four more in flight, a round
// hands the four idle ones to the workers as resends and passes over the four
// in flight; a host reported after it is sent by the first worker freed,
// ahead of every resend, and no host ever has two sends in flight.
func TestARoundPassesOverSendsInFlightAndFirstNoticesGoFirst(t *testing.T) {
	h := &held{reached: make(chan heldDial, 64), via: nfsclient.DialHosts()}
	clk := startTicks(t)
	n := rpcclient.NewNotices(h.dial, clk)
	args := []byte{0, 0, 0, 0, 0, 0, 0, 1}

	armed := clk.nextAfter()
	for i := 1; i <= 4; i++ {
		n.Report(noticeFrom, hostN(i), args)
	}
	<-armed
	for range 4 {
		close(h.next(t).release)
	}
	for i := 1; i <= 4; i++ {
		idle(t, n, hostN(i))
	}

	var inFlight []heldDial
	for i := 5; i <= 8; i++ {
		n.Report(noticeFrom, hostN(i), args)
	}
	for range 4 {
		inFlight = append(inFlight, h.next(t))
	}
	step(t, clk, n)
	late := hostN(9)
	n.Report(noticeFrom, late, args)

	close(inFlight[0].release)
	if got := h.next(t); got.host != late {
		t.Errorf("the first worker freed after the round sent to %v, want the host reported after it, %v, ahead of the resends", got.host, late)
	} else {
		inFlight = append(inFlight, got)
	}
	for _, hd := range inFlight[1:] {
		close(hd.release)
	}
	seen := map[netip.Addr]int{}
	for range 4 {
		hd := h.next(t)
		seen[hd.host]++
		close(hd.release)
	}
	for i := 1; i <= 4; i++ {
		if seen[hostN(i)] != 1 {
			t.Errorf("host %v was resent %d times after the round, want once", hostN(i), seen[hostN(i)])
		}
	}
	for i := 5; i <= 8; i++ {
		if seen[hostN(i)] != 0 {
			t.Errorf("host %v, in flight at the round, was handed a second send %d times", hostN(i), seen[hostN(i)])
		}
	}
}

// A notice whose host never answers is dropped and counted 15 minutes on the
// table's clock after its report, not before; a later report for the host
// starts its 15 minutes again.
func TestANoticeIsDroppedFifteenMinutesAfterItsReport(t *testing.T) {
	h := startHost(t, "127.0.0.2", nil)
	if err := h.StopNSM(); err != nil {
		t.Fatal(err)
	}
	clk := startTicks(t)
	n := rpcclient.NewNotices(newDials(h).dial, clk)

	armed := clk.nextAfter()
	n.Report(noticeFrom, h.Addr, []byte{0, 0, 0, 0, 0, 0, 0, 1})
	<-armed
	idle(t, n, h.Addr)
	for range 59 { // 590 s
		step(t, clk, n)
		idle(t, n, h.Addr)
	}
	n.Report(noticeFrom, h.Addr, []byte{0, 0, 0, 0, 0, 0, 0, 2})
	idle(t, n, h.Addr)
	for range 89 { // 590 s + 890 s
		step(t, clk, n)
		idle(t, n, h.Addr)
	}
	if d, p := rpcclient.NoticesDropped(n), rpcclient.NoticesPending(n); d != 0 || p != 1 {
		t.Fatalf("890 s after its second report the notice is dropped %d, pending %d; want kept", d, p)
	}
	clk.Advance(round)
	ctx, cancel := context.WithTimeout(t.Context(), waitFor)
	defer cancel()
	for rpcclient.NoticesDropped(n) == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond) // polls the table's own count
	}
	if d, p := rpcclient.NoticesDropped(n), rpcclient.NoticesPending(n); d != 1 || p != 0 {
		t.Errorf("15 minutes after its last report the notice is dropped %d, pending %d; want dropped once", d, p)
	}
}

// A report replacing the state of a notice whose send is in flight has the
// notice sent again as soon as that send ends, ahead of any round: the host
// has yet to be told the new state.
func TestAReportDuringASendIsSentWhenItEnds(t *testing.T) {
	h := &held{reached: make(chan heldDial, 64), via: nfsclient.DialHosts()}
	clk := startTicks(t)
	n := rpcclient.NewNotices(h.dial, clk)

	n.Report(noticeFrom, hostN(1), []byte{0, 0, 0, 0, 0, 0, 0, 1})
	first := h.next(t)
	n.Report(noticeFrom, hostN(1), []byte{0, 0, 0, 0, 0, 0, 0, 2})
	close(first.release)
	again := h.next(t)
	if again.host != hostN(1) {
		t.Errorf("the send after the first went to %v, want %v again", again.host, hostN(1))
	}
	close(again.release)
}

// Report arms the table's first round on its clock before it returns, so the
// round falls 10 s after the report however late the timer's goroutine
// starts, and a clock moved as soon as Report returns still reaches it.
func TestReportArmsTheFirstRoundBeforeItReturns(t *testing.T) {
	h := startHost(t, "127.0.0.2", nil)
	if err := h.StopNSM(); err != nil {
		t.Fatal(err)
	}
	clk := startTicks(t)
	n := rpcclient.NewNotices(newDials(h).dial, clk)

	armed := clk.nextAfter()
	n.Report(noticeFrom, h.Addr, []byte{0, 0, 0, 0, 0, 0, 0, 1})
	select {
	case <-armed:
	default:
		t.Fatal("Report returned before the table's first round was armed on its clock")
	}
}
