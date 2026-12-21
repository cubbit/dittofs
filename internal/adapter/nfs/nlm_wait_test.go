package nfs

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// NLM's procedures and statuses the tests below add to nlm_host_test.go's,
// from RFC 1813 sections 6.1.4 and 6.2.
const (
	nlmCancel  = 3
	nlmGrantCB = 5 // NLMPROC4_GRANTED, the call the server makes to the host

	nlmBlocked = 3 // NLM4_BLOCKED
)

// addrC is a third host's address.
var addrC = netip.MustParseAddr("127.0.0.5")

// newHost starts a scripted host at addr, which the rig's callbacks reach,
// closed when the test ends.
func (g *nlmRig) newHost(t *testing.T, addr netip.Addr, script nfsclient.Script) *nfsclient.Host {
	t.Helper()
	h, err := nfsclient.NewHost(addr, script)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	g.mu.Lock()
	g.hosts = append(g.hosts, h)
	g.mu.Unlock()
	return h
}

// answering is a host's script answering NLMPROC4_GRANTED with the status
// stat(n) names for the grant's nth arrival, from 1, and as act(n) says;
// every other call as a host does by default.
func answering(stat func(n int) uint32, act func(n int) nfsclient.Action) nfsclient.Script {
	var mu sync.Mutex
	n := 0
	return func(c nfsclient.Received) nfsclient.Action {
		if c.Service != nfsclient.ServiceNLM || c.Proc != nlmGrantCB {
			return nfsclient.Action{}
		}
		mu.Lock()
		n++
		i := n
		mu.Unlock()
		a := nfsclient.Action{}
		if act != nil {
			a = act(i)
		}
		a.Results = append(opaque(cookie), words(stat(i))...)
		return a
	}
}

// acks is a host acknowledging every grant.
func acks() nfsclient.Script {
	return answering(func(int) uint32 { return nlmGranted }, nil)
}

// grants is every NLMPROC4_GRANTED hh received.
func grants(hh *nfsclient.Host) []nfsclient.Received {
	var out []nfsclient.Received
	for _, c := range hh.Calls() {
		if c.Service == nfsclient.ServiceNLM && c.Prog == wire.ProgNLM && c.Vers == wire.VersNLM4 && c.Proc == nlmGrantCB {
			out = append(out, c)
		}
	}
	return out
}

// awaitGrants returns hh's grants once it has received n of them.
func awaitGrants(t *testing.T, hh *nfsclient.Host, n int) []nfsclient.Received {
	t.Helper()
	if err := hh.Until(within(t), func() bool { return len(grants(hh)) >= n }); err != nil {
		t.Fatalf("host %v received %d NLMPROC4_GRANTED, want %d: %v", hh.Addr, len(grants(hh)), n, err)
	}
	return grants(hh)
}

// resendUntil advances the filesystem's clock 10 s at a time until hh has
// received n grants: the service sends an unanswered grant again every 10 s
// on that clock, and rpcclient, on the same clock, holds a host whose call
// failed back for 30 s.
func (g *nlmRig) resendUntil(t *testing.T, hh *nfsclient.Host, n int) {
	t.Helper()
	if !g.advanceUntil(t, hh, func() bool { return len(grants(hh)) >= n }) {
		t.Fatalf("host %v received %d NLMPROC4_GRANTED after 2 minutes on the clock, want %d", hh.Addr, len(grants(hh)), n)
	}
}

// advanceUntil advances the filesystem's clock 10 s at a time, 12 times at
// most, until cond, a condition on what hh received, holds, and reports
// whether it did. Each step waits for cond on hh's events, bounded only by a
// hang guard: a resend can reach a loaded host later than a short budget,
// and advances paced to a budget the resend outlasts run the clock out from
// under it before the grant lands.
func (g *nlmRig) advanceUntil(t *testing.T, hh *nfsclient.Host, cond func() bool) bool {
	t.Helper()
	for range 12 {
		if cond() {
			return true
		}
		g.mem.Clock.Advance(10 * time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), callGuard)
		_ = hh.Until(ctx, cond)
		cancel()
	}
	return cond()
}

// grantOf is the nlm4_testargs a GRANTED of l carries as RFC 1813 lays it
// out: the request's cookie and mode, and its lock as sent under the
// floating address as caller_name.
func grantOf(l lk, excl bool) []byte {
	return append(append(opaque(cookie), words(boolWord(excl))...), (&host{name: floating.String()}).nlm4Lock(l)...)
}

// lockBlocking sends LOCK of l, exclusive and blocking, under the NSM state.
func (h *host) lockBlocking(t *testing.T, l lk, state uint32) uint32 {
	t.Helper()
	args := append(opaque(cookie), words(1, 1)...)
	args = append(args, h.nlm4Lock(l)...)
	s, _ := h.do(t, nlmLock, append(args, words(0, state)...))
	return s
}

// cancel sends CANCEL of l, exclusive and blocking, as the request it
// cancels was.
func (h *host) cancel(t *testing.T, l lk) uint32 {
	t.Helper()
	s, _ := h.do(t, nlmCancel, append(append(opaque(cookie), words(1, 1)...), h.nlm4Lock(l)...))
	return s
}

// A blocking LOCK that conflicts is answered NLM4_BLOCKED at once; at the
// holder's UNLOCK the host's NLM service receives NLMPROC4_GRANTED, on a
// connection the server opened from the floating address, naming the
// request's cookie, handle, owner and range as sent, a range to end of file
// as length 0; acknowledged, the lock is the host's.
func TestABlockedLockIsGrantedByACallToTheHost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		off, n uint64
	}{
		{"a range", 100, 10},
		{"to end of file", 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newNLMRig(t)
			a := g.host(t, addrA, "hostA")
			b := g.host(t, addrB, "hostB")
			hb := g.newHost(t, addrB, acks())
			held := lk{fh: g.f, svid: 1, oh: "a", off: 0, n: 0}
			want := lk{fh: g.f, svid: 7, oh: "bob", off: tc.off, n: tc.n}

			if s := a.lock(t, held, 1, false); s != nlmGranted {
				t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
			}
			if s := b.lockBlocking(t, want, 1); s != nlmBlocked {
				t.Fatalf("B's blocking LOCK answered %d, want NLM4_BLOCKED", s)
			}
			if n := len(grants(hb)); n != 0 {
				t.Fatalf("B received %d grants before the conflict ended, want none", n)
			}
			if s := a.unlock(t, held); s != nlmGranted {
				t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
			}
			got := awaitGrants(t, hb, 1)[0]
			if got.From.Addr() != floating || got.Network != "tcp" {
				t.Errorf("GRANTED came over %s from %v, want tcp from the floating address %v", got.Network, got.From, floating)
			}
			if w := grantOf(want, true); !bytes.Equal(got.Args, w) {
				t.Errorf("GRANTED carried %x, want %x", got.Args, w)
			}
			if s, _ := a.test(t, lk{fh: g.f, svid: 2, oh: "a2", off: tc.off, n: 1}); s != nlmDenied {
				t.Errorf("A's TEST of the granted range answered %d, want NLM4_DENIED: the lock is B's", s)
			}
		})
	}
}

// A CANCEL is answered only once CancelLock returns: with it held, no reply
// leaves; released, the waiter is gone, and the holder's UNLOCK grants
// nothing.
func TestACancelIsAnsweredOnlyOnceCancelLockReturns(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	hb := g.newHost(t, addrB, acks())
	l := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("B's blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	hold := g.faults.Hold(vfs.OpCancelLock)
	answered := make(chan uint32, 1)
	go func() { answered <- b.cancel(t, l) }()
	select {
	case <-hold.Reached():
	case <-within(t).Done():
		t.Fatal("CANCEL never reached CancelLock")
	}
	// A bounded wait: no clock can show a reply's absence.
	select {
	case s := <-answered:
		t.Fatalf("CANCEL answered %d while CancelLock was held, want no reply until it returns", s)
	case <-time.After(200 * time.Millisecond):
	}
	hold.Release()
	if s := <-answered; s != nlmGranted {
		t.Fatalf("CANCEL answered %d, want NLM4_GRANTED", s)
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	if s, _ := a.test(t, l); s != nlmGranted {
		t.Errorf("A's TEST after the cancel and the UNLOCK answered %d, want NLM4_GRANTED: the cancelled waiter took the lock", s)
	}
	if n := len(grants(hb)); n != 0 {
		t.Errorf("B received %d grants after its CANCEL, want none", n)
	}
}

// A CANCEL that finds the lock granted first is answered NLM4_GRANTED, and
// the grant, held at the head of the adapter's LockWaitOver until after that
// reply, still names the request's handle and cookie.
func TestACancelAfterTheGrantLeavesTheGrantItsRequest(t *testing.T) {
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	g := newNLMRigWith(t, func(*callbacks, vfs.LockWaiter) {
		once.Do(func() {
			close(reached)
			<-release
		})
	})
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	hb := g.newHost(t, addrB, acks())
	l := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("B's blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	select {
	case <-reached:
	case <-within(t).Done():
		t.Fatal("the grant never reached the adapter's LockWaitOver")
	}
	if s := b.cancel(t, l); s != nlmGranted {
		t.Fatalf("CANCEL after the grant answered %d, want NLM4_GRANTED", s)
	}
	close(release)
	got := awaitGrants(t, hb, 1)[0]
	if w := grantOf(l, true); !bytes.Equal(got.Args, w) {
		t.Errorf("GRANTED after the CANCEL carried %x, want %x", got.Args, w)
	}
}

// A host's answer to GRANTED: NLM4_DENIED releases the lock to the next
// waiter; NLM4_DENIED_GRACE_PERIOD, and a connection closed after the call is
// read, keep the lock, the next waiter still blocked, and the grant is sent
// again on the service's clock.
func TestAHostsAnswerToAGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stat    uint32
		act     nfsclient.Action
		refused bool
	}{
		{name: "NLM4_DENIED", stat: nlmDenied, refused: true},
		{name: "NLM4_DENIED_GRACE_PERIOD", stat: nlmGrace},
		{name: "closed unanswered", stat: nlmGranted, act: nfsclient.Action{Close: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newNLMRig(t)
			a := g.host(t, addrA, "hostA")
			b := g.host(t, addrB, "hostB")
			c := g.host(t, addrC, "hostC")
			hb := g.newHost(t, addrB, answering(
				func(n int) uint32 {
					if n == 1 {
						return tc.stat
					}
					return nlmGranted
				},
				func(n int) nfsclient.Action {
					if n == 1 {
						return tc.act
					}
					return nfsclient.Action{}
				}))
			hc := g.newHost(t, addrC, acks())
			l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

			if s := a.lock(t, l, 1, false); s != nlmGranted {
				t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
			}
			if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
				t.Fatalf("B's blocking LOCK answered %d, want NLM4_BLOCKED", s)
			}
			if s := c.lockBlocking(t, l, 1); s != nlmBlocked {
				t.Fatalf("C's blocking LOCK answered %d, want NLM4_BLOCKED", s)
			}
			if s := a.unlock(t, l); s != nlmGranted {
				t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
			}
			awaitGrants(t, hb, 1)
			if tc.refused {
				awaitGrants(t, hc, 1)
				return
			}
			if s, _ := a.test(t, l); s != nlmDenied {
				t.Errorf("A's TEST after B's %s answered %d, want NLM4_DENIED: B keeps the lock", tc.name, s)
			}
			g.resendUntil(t, hb, 2)
			if n := len(grants(hc)); n != 0 {
				t.Errorf("C received %d grants while B kept the lock, want none", n)
			}
			if s, _ := a.test(t, l); s != nlmDenied {
				t.Errorf("A's TEST after B acknowledged answered %d, want NLM4_DENIED: the lock is B's", s)
			}
		})
	}
}

// LockWaitOver on an NLM host's callbacks value, with a 1 s context, against
// a host that never answers, returns an error by that deadline, never a
// refusal.
func TestAGrantToASilentHostIsAnErrorByItsDeadline(t *testing.T) {
	type wait struct {
		cb *callbacks
		w  vfs.LockWaiter
	}
	first := make(chan wait, 1)
	g := newNLMRigWith(t, func(cb *callbacks, w vfs.LockWaiter) {
		select {
		case first <- wait{cb, w}:
		default:
		}
	})
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	g.newHost(t, addrB, answering(func(int) uint32 { return nlmGranted },
		func(int) nfsclient.Action { return nfsclient.Action{Silent: true} }))
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("B's blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	var got wait
	select {
	case got = <-first:
	case <-within(t).Done():
		t.Fatal("the grant never reached the adapter's LockWaitOver")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	began := time.Now()
	refused, err := got.cb.LockWaitOver(ctx, got.w, true)
	if took := time.Since(began); refused || err == nil || took > 1900*time.Millisecond {
		t.Errorf("LockWaitOver against a silent host answered refused %v, %v after %v; want an error by its 1 s deadline, never refused", refused, err, took)
	}
}

// A waiter the service ends unanswered, here replaced by the owner's
// blocking LOCK of another range, has its entry dropped and nothing sent;
// the one that replaced it is granted alone.
func TestAWaiterEndedUngrantedIsSentNothing(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	hb := g.newHost(t, addrB, acks())
	first := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}
	second := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 20}

	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "a", off: 0, n: 100}, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lockBlocking(t, first, 1); s != nlmBlocked {
		t.Fatalf("B's first blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	if s := b.lockBlocking(t, second, 1); s != nlmBlocked {
		t.Fatalf("B's second blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	if s := a.unlock(t, lk{fh: g.f, svid: 1, oh: "a", off: 0, n: 100}); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	awaitGrants(t, hb, 1)
	// A bounded wait: no clock can show a second grant's absence.
	time.Sleep(200 * time.Millisecond)
	got := grants(hb)
	if len(got) != 1 || !bytes.Equal(got[0].Args, grantOf(second, true)) {
		t.Errorf("B received %d grants, the first %x; want one, %x", len(got), got[0].Args, grantOf(second, true))
	}
}

// A blocking LOCK sent twice before its grant keeps one waiter and one
// entry: the host receives one GRANTED.
func TestABlockingLockSentTwiceIsGrantedOnce(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	hb := g.newHost(t, addrB, acks())
	l := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	for i := range 2 {
		if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
			t.Fatalf("B's blocking LOCK #%d answered %d, want NLM4_BLOCKED", i+1, s)
		}
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	awaitGrants(t, hb, 1)
	// A bounded wait: no clock can show a second grant's absence.
	time.Sleep(200 * time.Millisecond)
	if n := len(grants(hb)); n != 1 {
		t.Errorf("B received %d grants for one request sent twice, want 1", n)
	}
}

// On a file an NFSv4 client holds a delegation of, while its recall runs, a
// blocking LOCK is NLM4_BLOCKED and granted once the delegation is
// returned; a LOCK that does not block, and a TEST, are
// NLM4_DENIED_GRACE_PERIOD, never NLM4_DENIED or NLM4_GRANTED.
func TestALockOnADelegatedFileWaitsForTheRecall(t *testing.T) {
	g := newNLMRig(t)
	ctx := t.Context()
	v4 := g.mem.Admin()
	info := vfs.ClientInfo{
		Protocol: vfs.ProtocolNFSv4,
		Name:     []byte("v4"),
		Boot:     [8]byte{1},
		Recovery: vfs.RecoverStatus,
	}
	p, err := g.mem.Propose(ctx, v4, info)
	if err != nil {
		t.Fatal(err)
	}
	info.Proposal = &p
	cb := &vfstest.Callbacks{}
	id, _, err := g.mem.Connect(ctx, v4, info, cb)
	if err != nil {
		t.Fatal(err)
	}
	v4.Client, v4.Session = id, vfs.SessionRef{ID: 1}
	r, err := g.mem.Open(ctx, v4, vfs.OpenRequest{H: g.f, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Want: vfs.GrantRead})
	if err != nil || r.Grant == nil {
		t.Fatalf("the NFSv4 open was answered %+v, %v; want a read delegation", r.Grant, err)
	}
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	hb := g.newHost(t, addrB, acks())
	if s := a.lock(t, lk{fh: g.g, svid: 1, oh: "a", off: 0, n: 1}, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK of the other file answered %d, want NLM4_GRANTED", s)
	}

	l := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}
	if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("a blocking LOCK on the delegated file answered %d, want NLM4_BLOCKED", s)
	}
	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "a", off: 50, n: 10}, 1, false); s != nlmGrace {
		t.Errorf("a LOCK that does not block, while the recall runs, answered %d, want NLM4_DENIED_GRACE_PERIOD", s)
	}
	if s, _ := a.test(t, lk{fh: g.f, svid: 1, oh: "a", off: 50, n: 10}); s != nlmGrace {
		t.Errorf("A's TEST, while the recall runs, answered %d, want NLM4_DENIED_GRACE_PERIOD", s)
	}
	if n := len(grants(hb)); n != 0 {
		t.Fatalf("B received %d grants before the delegation was returned, want none", n)
	}
	if err := g.mem.AckRecall(ctx, v4, r.Grant.ID, vfs.GrantNone); err != nil {
		t.Fatal(err)
	}
	got := awaitGrants(t, hb, 1)[0]
	if w := grantOf(l, true); !bytes.Equal(got.Args, w) {
		t.Errorf("GRANTED after the recall carried %x, want %x", got.Args, w)
	}
}

// On a share whose MinProof is Ticket, an AUTH_SYS blocking LOCK, admitted
// at Claimed as every NLM call is, is answered NLM4_BLOCKED, not refused at
// the GetAttr it makes first, and is granted at the holder's UNLOCK.
func TestABlockingLockOnATicketShareIsGranted(t *testing.T) {
	g := newNLMRig(t)
	ctx, cp := t.Context(), g.mem.Store.Store.ControlPlane()
	pol, err := cp.ExportPolicy(ctx, g.mem.Store.Share.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := pol.MinProof.UnmarshalText([]byte("ticket")); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.PutExportPolicy(ctx, pol, pol.Version); err != nil {
		t.Fatal(err)
	}
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	hb := g.newHost(t, addrB, acks())
	l := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK on the Ticket share answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("B's blocking LOCK on the Ticket share answered %d, want NLM4_BLOCKED", s)
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	awaitGrants(t, hb, 1)
}

// 64 hosts block on one range and are granted in turn, each unlocking once
// its grant arrives, under -race. A profile run reports the waiting-request
// table's contention (rule 4):
//
//	go test -run TestSixtyFourHostsBlockingOnOneRange -mutexprofile m.out \
//	  -blockprofile b.out ./internal/adapter/nfs/
func TestSixtyFourHostsBlockingOnOneRange(t *testing.T) {
	const hosts = 64
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}
	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	waiters := make([]*host, hosts)
	granted := make(chan int, hosts)
	for i := range hosts {
		addr := netip.AddrFrom4([4]byte{127, 0, 1, byte(i + 1)})
		ack := acks()
		g.newHost(t, addr, func(c nfsclient.Received) nfsclient.Action {
			act := ack(c)
			if c.Service == nfsclient.ServiceNLM && c.Proc == nlmGrantCB {
				granted <- i
			}
			return act
		})
		waiters[i] = g.host(t, addr, fmt.Sprintf("host%d", i))
		if s := waiters[i].lockBlocking(t, l, 1); s != nlmBlocked {
			t.Fatalf("host %d's blocking LOCK answered %d, want NLM4_BLOCKED", i, s)
		}
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	seen := make([]bool, hosts)
	for n := range hosts {
		var i int
		select {
		case i = <-granted:
		case <-within(t).Done():
			t.Fatalf("%d of %d hosts granted, then none", n, hosts)
		}
		if seen[i] {
			t.Fatalf("host %d was granted twice", i)
		}
		seen[i] = true
		if s := waiters[i].unlock(t, l); s != nlmGranted {
			t.Fatalf("host %d's UNLOCK answered %d, want NLM4_GRANTED", i, s)
		}
	}
}
