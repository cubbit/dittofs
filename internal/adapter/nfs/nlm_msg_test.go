package nfs

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// NLM's asynchronous procedures and the results the server sends back, from
// RFC 1813 section 6.2.
const (
	nlmTestMsg   = 6
	nlmLockMsg   = 7
	nlmCancelMsg = 8
	nlmUnlockMsg = 9
	nlmTestRes   = 11
	nlmLockRes   = 12
	nlmCancelRes = 13
	nlmUnlockRes = 14
)

// msg sends the asynchronous proc with args and fails t unless it is
// answered with an accepted, empty reply.
func (h *host) msg(t *testing.T, proc uint32, args []byte) {
	t.Helper()
	rep, err := h.c.Do(within(t), nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: proc, Cred: nfsclient.AuthSys(h.uid, h.uid), Args: args})
	if err != nil {
		t.Fatalf("procedure %d got no reply: %v", proc, err)
	}
	if rep.Denied || rep.Stat != 0 || len(rep.Body) != 0 {
		t.Fatalf("procedure %d answered %+v, want an accepted, empty reply", proc, rep)
	}
}

// testMsgArgs is an exclusive TEST_MSG's nlm4_testargs of l, under ck.
func (h *host) testMsgArgs(ck string, l lk) []byte {
	return append(append(opaque([]byte(ck)), words(1)...), h.nlm4Lock(l)...)
}

// lockMsgArgs is an exclusive LOCK_MSG's nlm4_lockargs of l, under ck,
// blocking as block says, under NSM state 1.
func (h *host) lockMsgArgs(ck string, l lk, block bool) []byte {
	args := append(opaque([]byte(ck)), words(boolWord(block), 1)...)
	return append(append(args, h.nlm4Lock(l)...), words(0, 1)...)
}

// results is every call of proc hh's NLM service received.
func results(hh *nfsclient.Host, proc uint32) []nfsclient.Received {
	var out []nfsclient.Received
	for _, c := range hh.Calls() {
		if c.Service == nfsclient.ServiceNLM && c.Prog == wire.ProgNLM && c.Vers == wire.VersNLM4 && c.Proc == proc {
			out = append(out, c)
		}
	}
	return out
}

// awaitResult returns the first call of proc hh receives.
func awaitResult(t *testing.T, hh *nfsclient.Host, proc uint32) nfsclient.Received {
	t.Helper()
	if err := hh.Until(within(t), func() bool { return len(results(hh, proc)) > 0 }); err != nil {
		t.Fatalf("host %v received no procedure %d: %v", hh.Addr, proc, err)
	}
	return results(hh, proc)[0]
}

// fromFloating fails t unless c came over TCP from the floating address, on
// a connection the server opened.
func fromFloating(t *testing.T, c nfsclient.Received) {
	t.Helper()
	if c.From.Addr() != floating || c.Network != "tcp" {
		t.Errorf("procedure %d came over %s from %v, want tcp from the floating address %v", c.Proc, c.Network, c.From, floating)
	}
}

// Each *_MSG is answered with an empty reply, and its *_RES reaches the host's
// NLM service from the floating address, carrying the request's own cookie
// and the result its synchronous form answers: LOCK_MSG's grant, TEST_MSG's
// refusal with its holder, as TEST reports it, UNLOCK_MSG's release and
// CANCEL_MSG's NLM4_GRANTED. Each *_MSG after a host's first is resent until
// answered, as the host's timer would: its result is dropped while the host's
// previous one is still in flight.
func TestEachMsgGetsItsResultAtTheHost(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	ha, hb := g.newHost(t, addrA, nil), g.newHost(t, addrB, nil)
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}
	if s := b.lock(t, lk{fh: g.g, svid: 9, oh: "b", off: 0, n: 1}, 1, false); s != nlmGranted {
		t.Fatalf("B's own LOCK answered %d, want NLM4_GRANTED", s)
	}

	a.msg(t, nlmLockMsg, a.lockMsgArgs("lck1", l, false))
	got := awaitResult(t, ha, nlmLockRes)
	fromFloating(t, got)
	if want := append(opaque([]byte("lck1")), words(nlmGranted)...); !bytes.Equal(got.Args, want) {
		t.Errorf("LOCK_RES carried %x, want %x", got.Args, want)
	}

	got = resend(t, b, hb, nlmTestMsg, nlmTestRes, "tst1", b.testMsgArgs("tst1", lk{fh: g.f, svid: 4, oh: "x", off: 5, n: 1}))
	fromFloating(t, got)
	s, holder := b.test(t, lk{fh: g.f, svid: 4, oh: "x", off: 5, n: 1})
	if want := append(append(opaque([]byte("tst1")), words(s)...), holder...); s != nlmDenied || !bytes.Equal(got.Args, want) {
		t.Errorf("TEST_RES carried %x, want TEST's own answer, status %d, as %x", got.Args, s, want)
	}

	got = resend(t, a, ha, nlmUnlockMsg, nlmUnlockRes, "unl1", append(opaque([]byte("unl1")), a.nlm4Lock(l)...))
	fromFloating(t, got)
	if want := append(opaque([]byte("unl1")), words(nlmGranted)...); !bytes.Equal(got.Args, want) {
		t.Errorf("UNLOCK_RES carried %x, want %x", got.Args, want)
	}
	if s, _ := b.test(t, l); s != nlmGranted {
		t.Errorf("B's TEST after A's UNLOCK_MSG answered %d, want NLM4_GRANTED: the lock is released", s)
	}

	got = resend(t, a, ha, nlmCancelMsg, nlmCancelRes, "can1", append(append(opaque([]byte("can1")), words(1, 1)...), a.nlm4Lock(l)...))
	fromFloating(t, got)
	if want := append(opaque([]byte("can1")), words(nlmGranted)...); !bytes.Equal(got.Args, want) {
		t.Errorf("CANCEL_RES carried %x, want %x", got.Args, want)
	}
}

// A LOCK_MSG that conflicts and blocks gets LOCK_RES NLM4_BLOCKED, and at the
// holder's UNLOCK its grant, NLMPROC4_GRANTED carrying the LOCK_MSG's cookie,
// both calls to the host's NLM service from the floating address.
func TestABlockedLockMsgIsGranted(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	hb := g.newHost(t, addrB, acks())
	held := lk{fh: g.f, svid: 1, oh: "a", off: 0, n: 0}
	want := lk{fh: g.f, svid: 7, oh: "bob", off: 100, n: 10}

	if s := a.lock(t, held, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	b.msg(t, nlmLockMsg, b.lockMsgArgs(string(cookie), want, true))
	got := awaitResult(t, hb, nlmLockRes)
	fromFloating(t, got)
	if w := append(opaque(cookie), words(nlmBlocked)...); !bytes.Equal(got.Args, w) {
		t.Errorf("LOCK_RES carried %x, want %x", got.Args, w)
	}
	if s := a.unlock(t, held); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	grant := awaitGrants(t, hb, 1)[0]
	fromFloating(t, grant)
	if w := grantOf(want, true); !bytes.Equal(grant.Args, w) {
		t.Errorf("GRANTED carried %x, want %x", grant.Args, w)
	}
}

// heldDials holds every GETPORT dial the adapter makes until release, and
// sends each one's host to reached as it arrives.
func (g *nlmRig) heldDials(t *testing.T) (reached <-chan netip.Addr, release func()) {
	t.Helper()
	r, stop := make(chan netip.Addr, 64), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(stop) }) }
	g.mu.Lock()
	g.atDial = func(to netip.AddrPort) {
		if to.Port() != 111 {
			return
		}
		r <- to.Addr()
		<-stop
	}
	g.mu.Unlock()
	t.Cleanup(release)
	return r, release
}

// awaitHeld waits for n held dials.
func awaitHeld(t *testing.T, reached <-chan netip.Addr, n int) {
	t.Helper()
	ctx := within(t)
	for i := range n {
		select {
		case <-reached:
		case <-ctx.Done():
			t.Fatalf("%d of %d sends reached their dial", i, n)
		}
	}
}

// baseline is the process's goroutines once the adapter serves datagrams: the
// datagram socket's loop starts its worker only after Start has returned, so
// a count taken before that worker runs would see it appear later. An NLM
// NULL answered over UDP is served by that worker.
func (g *nlmRig) baseline(t *testing.T) int {
	t.Helper()
	p := g.udpHost(t, addrC, "probe")
	if rep, err := p.c.Do(within(t), nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: 0}); err != nil || rep.Denied || rep.Stat != 0 {
		t.Fatalf("a NULL over UDP answered %+v, %v; want an accepted reply", rep, err)
	}
	return runtime.NumGoroutine()
}

// goroutinesAtMost waits for the process's goroutines to number at most want, and
// fails t if they never do: a goroutine per pending result would stay.
func goroutinesAtMost(t *testing.T, what string, want int) {
	t.Helper()
	ctx := within(t)
	for runtime.NumGoroutine() > want {
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %d goroutines, want at most %d, as before", what, runtime.NumGoroutine(), want)
		case <-time.After(time.Millisecond):
		}
	}
}

// cookiesOf is the cookie each TEST_RES hh received carries, in order.
func cookiesOf(t *testing.T, hh *nfsclient.Host) []string {
	t.Helper()
	var out []string
	for _, c := range results(hh, nlmTestRes) {
		if len(c.Args) < 4 {
			t.Fatalf("a TEST_RES of %d bytes", len(c.Args))
		}
		n := int(c.Args[3])
		out = append(out, string(c.Args[4:4+n]))
	}
	return out
}

// resend sends h's proc with args, whose cookie is ck, as the host's own timer
// would, until hh receives a res carrying ck, and returns the first: a result
// is dropped while the host's previous one is still in flight, which ends only
// after its reply reaches the adapter. Each wait is bounded only to send again.
func resend(t *testing.T, h *host, hh *nfsclient.Host, proc, res uint32, ck string, args []byte) nfsclient.Received {
	t.Helper()
	echo := opaque([]byte(ck))
	answered := func() (nfsclient.Received, bool) {
		for _, c := range results(hh, res) {
			if bytes.HasPrefix(c.Args, echo) {
				return c, true
			}
		}
		return nfsclient.Received{}, false
	}
	for range 50 {
		h.msg(t, proc, args)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_ = hh.Until(ctx, func() bool { _, ok := answered(); return ok })
		cancel()
		if c, ok := answered(); ok {
			return c
		}
	}
	t.Fatalf("host %v never received the procedure %d carrying %q", hh.Addr, res, ck)
	return nfsclient.Received{}
}

// resendUntilAnswered resends h's TEST_MSG of l under ck until hh receives its
// TEST_RES.
func resendUntilAnswered(t *testing.T, h *host, hh *nfsclient.Host, ck string, l lk) {
	t.Helper()
	resend(t, h, hh, nlmTestMsg, nlmTestRes, ck, h.testMsgArgs(ck, l))
}

// With the 4 workers held and the queue, of length 4, full with 4 other
// hosts' results, a fifth host's TEST_MSG is answered and its result dropped,
// and so is a queued host's second, sent while a place was free; the goroutines do not grow with the
// calls. Released, each queued result reaches its host, and the dropped ones
// never do.
func TestTheResultsQueueDropsPastItsLengthAndAHostsSecond(t *testing.T) {
	g := newNLMRigWiring(t, wiring{results: 4})
	reached, release := g.heldDials(t)
	hs := make([]*host, 9)
	hh := make([]*nfsclient.Host, 9)
	for i := range hs {
		addr := netip.AddrFrom4([4]byte{127, 0, 0, byte(10 + i)})
		hs[i], hh[i] = g.host(t, addr, fmt.Sprintf("host%d", i)), g.newHost(t, addr, nil)
		// A NULL answered proves the adapter serves the host's connection
		// before the goroutines are counted: it accepts connections one at a
		// time, after their dial has returned, and one still being set up
		// would start its goroutines after the count.
		if rep, err := hs[i].c.Do(within(t), nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: 0}); err != nil || rep.Denied || rep.Stat != 0 {
			t.Fatalf("host %d's NULL answered %+v, %v; want an accepted reply", i, rep, err)
		}
	}
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 1}

	for i := range 4 {
		hs[i].msg(t, nlmTestMsg, hs[i].testMsgArgs(fmt.Sprintf("h%d-1", i), l))
	}
	awaitHeld(t, reached, 4)
	before := g.baseline(t)
	for i := 4; i < 7; i++ {
		hs[i].msg(t, nlmTestMsg, hs[i].testMsgArgs(fmt.Sprintf("h%d-1", i), l))
	}
	// Host 4's second, with a place still free: dropped for its first alone.
	hs[4].msg(t, nlmTestMsg, hs[4].testMsgArgs("h4-2", l))
	for i := 7; i < 9; i++ {
		hs[i].msg(t, nlmTestMsg, hs[i].testMsgArgs(fmt.Sprintf("h%d-1", i), l))
	}
	goroutinesAtMost(t, "with the workers held and the queue full", before)

	release()
	for i := range 8 {
		if err := hh[i].Until(within(t), func() bool { return len(results(hh[i], nlmTestRes)) > 0 }); err != nil {
			t.Errorf("host %d's queued result never reached it: %v", i, err)
			continue
		}
		fromFloating(t, results(hh[i], nlmTestRes)[0])
	}
	resendUntilAnswered(t, hs[4], hh[4], "h4-late", l)
	resendUntilAnswered(t, hs[8], hh[8], "h8-late", l)
	for i, want := range map[int]string{4: "h4-1", 8: "h8-late"} {
		if got := cookiesOf(t, hh[i]); got[0] != want {
			t.Errorf("host %d's first TEST_RES carried %q, want %q: its earlier result was not dropped (all: %q)", i, got[0], want, got)
		}
	}
	for _, c := range cookiesOf(t, hh[4]) {
		if c == "h4-2" {
			t.Errorf("host 4 received the result of its second TEST_MSG, sent while its first was queued")
		}
	}
}

// A thousand TEST_MSGs from one host, its first result's send held: each is
// answered, the goroutines are as many after as before the other 999, and
// once released the host receives the first result and none of the 999,
// each dropped while the first was in flight; the host's connections are one
// per result sent.
func TestAThousandTestMsgsHoldOneSend(t *testing.T) {
	g := newNLMRig(t)
	reached, release := g.heldDials(t)
	a := g.host(t, addrA, "hostA")
	ha := g.newHost(t, addrA, nil)
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 1}

	a.msg(t, nlmTestMsg, a.testMsgArgs("first", l))
	awaitHeld(t, reached, 1)
	before := g.baseline(t)
	for i := range 999 {
		a.msg(t, nlmTestMsg, a.testMsgArgs(fmt.Sprintf("f%03d", i), l))
	}
	goroutinesAtMost(t, "after 1,000 TEST_MSGs", before)

	release()
	awaitResult(t, ha, nlmTestRes)
	resendUntilAnswered(t, a, ha, "sentinel", l)
	got := cookiesOf(t, ha)
	if got[0] != "first" {
		t.Errorf("the first TEST_RES carried %q, want \"first\"", got[0])
	}
	for _, c := range got[1:] {
		if c != "sentinel" {
			t.Errorf("the host received the TEST_RES of %q, one of the 999 sent while the first was in flight", c)
		}
	}
	if n := ha.Accepted(nfsclient.ServiceNLM); n != len(got) {
		t.Errorf("the host's NLM service accepted %d connections for %d results, want one each", n, len(got))
	}
}

// While draining, LOCK_MSG is refused with no reply and makes no call, and
// UNLOCK_MSG runs as the release it is: an empty reply, its Unlock, and its
// UNLOCK_RES at the host.
func TestWhileDrainingUnlockMsgRunsAndLockMsgDoesNot(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	p := g.host(t, addrB, "probe")
	ha := g.newHost(t, addrA, nil)
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}
	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := p.lock(t, lk{fh: g.g, svid: 9, oh: "p", off: 0, n: 1}, 1, false); s != nlmGranted {
		t.Fatalf("the probe's LOCK answered %d, want NLM4_GRANTED", s)
	}

	// A TEST held in the service keeps the server draining until the end.
	hold := g.faults.Hold(vfs.OpTestLock)
	defer hold.Release()
	tested := make(chan struct{})
	go func() {
		defer close(tested)
		_, _ = p.c.Do(context.Background(), nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: nlmTest, Cred: nfsclient.AuthSys(100, 100),
			Args: append(append(opaque(cookie), words(1)...), p.nlm4Lock(l)...)})
	}()
	<-hold.Reached()
	stopped := make(chan error, 1)
	go func() { stopped <- g.srv.Stop(context.Background()) }()
	ctx := within(t)
	for g.srv.Health().State != adapter.StateDraining {
		select {
		case <-ctx.Done():
			t.Fatal("the server never began to drain")
		case <-time.After(time.Millisecond):
		}
	}
	g.rec.Reset()

	sctx, cancel := context.WithTimeout(t.Context(), silence)
	defer cancel()
	call := nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: nlmLockMsg, Cred: nfsclient.AuthSys(100, 100), Args: a.lockMsgArgs("lck9", lk{fh: g.f, svid: 1, oh: "o", off: 50, n: 10}, false)}
	if rep, err := a.c.Do(sctx, call); err == nil {
		t.Errorf("LOCK_MSG while draining answered %+v, want no reply", rep)
	}
	g.expectOps(t, "LOCK_MSG while draining")

	a.msg(t, nlmUnlockMsg, append(opaque([]byte("unl9")), a.nlm4Lock(l)...))
	got := awaitResult(t, ha, nlmUnlockRes)
	if want := append(opaque([]byte("unl9")), words(nlmGranted)...); !bytes.Equal(got.Args, want) {
		t.Errorf("UNLOCK_RES while draining carried %x, want %x", got.Args, want)
	}
	g.expectOps(t, "UNLOCK_MSG while draining", vfs.OpUnlock)

	hold.Release()
	<-tested
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// A TEST_MSG datagram is answered over UDP, and its TEST_RES reaches the
// host's NLM service over TCP from the floating address, carrying the
// unknown host's TEST answer, NLM4_GRANTED on a file no one locks.
func TestATestMsgDatagramGetsItsResultOverTCP(t *testing.T) {
	g := newNLMRig(t)
	a := g.udpHost(t, addrA, "hostA")
	ha := g.newHost(t, addrA, nil)

	a.msg(t, nlmTestMsg, a.testMsgArgs("udp1", lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 1}))
	got := awaitResult(t, ha, nlmTestRes)
	fromFloating(t, got)
	if want := append(opaque([]byte("udp1")), words(nlmGranted)...); !bytes.Equal(got.Args, want) {
		t.Errorf("TEST_RES carried %x, want %x, an unknown host's TEST answer", got.Args, want)
	}
}
