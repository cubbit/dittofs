package nfs

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// RFC 21 section 13's NLM rows, and RFC 19's "locks outside an open" over
// NLM, run over loopback against the filesystem over memory. The restart row
// and the waiter's hold run on the composed node, in internal/node.

// "§6.1 host binding": FREE_ALL and UNLOCK naming host A's caller_name from
// another address leave A's lock held; A's grant comes from the floating
// address A used; and with the connection that carried A's blocking LOCK
// closed, the grant still arrives, on a connection the server opened to
// A's NLM service.
func TestHostBindingRow(t *testing.T) {
	g := newNLMRig(t)
	ha := g.newHost(t, addrA, acks())
	a := g.host(t, addrA, "hostA")
	forger := g.host(t, addrB, "hostA")
	c := g.host(t, addrC, "hostC")
	p := g.probe(t)

	l := lk{fh: g.f, svid: 1, oh: "a", off: 0, n: 10}
	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	forger.freeAll(t, "hostA", 2)
	if s := forger.unlock(t, l); s != nlmGranted {
		t.Fatalf("the UNLOCK naming A from another address answered %d, want NLM4_GRANTED", s)
	}
	if !held(t, p, l) {
		t.Error("A's lock is not held after FREE_ALL and UNLOCK naming A from another address")
	}

	m := lk{fh: g.f, svid: 1, oh: "a", off: 100, n: 10}
	if s := c.lock(t, m, 1, false); s != nlmGranted {
		t.Fatalf("C's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := a.lockBlocking(t, m, 1); s != nlmBlocked {
		t.Fatalf("A's blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	if s := c.unlock(t, m); s != nlmGranted {
		t.Fatalf("C's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	if got := awaitGrants(t, ha, 1)[0]; got.From.Addr() != floating {
		t.Errorf("A's GRANTED came from %v, want the floating address %v A sent its LOCK to", got.From, floating)
	}
	// The server keeps a host's connection while a call to it is in flight
	// and lets a later call share it: once A has the first grant, its
	// acknowledgement may not yet have been read, and a second grant sent
	// before then would reuse that connection. Wait for it to close, so the
	// second grant must open one of its own.
	if err := ha.Until(within(t), func() bool { return ha.Open() == 0 }); err != nil {
		t.Fatalf("the connection carrying A's first GRANTED is still open, %d connections to A: %v", ha.Open(), err)
	}

	n := lk{fh: g.f, svid: 1, oh: "a", off: 200, n: 10}
	if s := c.lock(t, n, 1, false); s != nlmGranted {
		t.Fatalf("C's second LOCK answered %d, want NLM4_GRANTED", s)
	}
	carrier := g.host(t, addrA, "hostA")
	if s := carrier.lockBlocking(t, n, 1); s != nlmBlocked {
		t.Fatalf("A's second blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	if err := carrier.c.Close(); err != nil {
		t.Fatal(err)
	}
	opened := ha.Accepted(nfsclient.ServiceNLM)
	if s := c.unlock(t, n); s != nlmGranted {
		t.Fatalf("C's second UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	got := awaitGrants(t, ha, 2)[1]
	if got.From.Addr() != floating || !bytes.Equal(got.Args, grantOf(n, true)) {
		t.Errorf("A's second GRANTED came from %v carrying %x, want from %v carrying %x", got.From, got.Args, floating, grantOf(n, true))
	}
	if now := ha.Accepted(nfsclient.ServiceNLM); now <= opened {
		t.Errorf("A's NLM service accepted %d connections by the second grant, %d before it: want a connection the server opened", now, opened)
	}
}

// grantMode is how a host's script answers NLMPROC4_GRANTED: acknowledged,
// dropped by closing the connection once the call is read, or refused.
type grantMode int32

const (
	grantAck grantMode = iota
	grantDrop
	grantRefuse
)

// switching is a host's script answering each grant as mode holds it when
// the script runs, one reading deciding the whole answer, and counting in
// acked each grant it acknowledged. The host counts a call among its Calls
// before its script runs, so a grant already counted may still be answered
// under a mode set after it was.
func switching(mode, acked *atomic.Int32) nfsclient.Script {
	return func(c nfsclient.Received) nfsclient.Action {
		if c.Service != nfsclient.ServiceNLM || c.Proc != nlmGrantCB {
			return nfsclient.Action{}
		}
		stat := uint32(nlmGranted)
		switch grantMode(mode.Load()) {
		case grantDrop:
			return nfsclient.Action{Close: true}
		case grantRefuse:
			stat = nlmDenied
		default:
			acked.Add(1)
		}
		return nfsclient.Action{Results: append(opaque(cookie), words(stat)...)}
	}
}

// "§6.1 waiter lifetime", its resends: B's acknowledgements of its grant are
// dropped for 5 minutes on the clock that paces the service's resends and
// rpcclient's back-off; the grant reaches B again in every 40 s of them, B
// keeps the lock and host C's conflicting lock stays blocked, granted
// nothing; acknowledged, the resending stops. Then B refuses a grant: the
// lock is released and C is granted. Last, B unlocks the first range and C,
// blocked on it through those 5 minutes on the adapter's clock, is granted
// it: a waiter is never dropped on a timer.
//
// These steps run here rather than on the composed node: a grant whose
// connection closes arms rpcclient's 30 s back-off, which on a node runs on
// the host's clock, adapters taking none, so there a dropped acknowledgement
// would hold every resend back in real time.
func TestWaiterLifetimeRowResends(t *testing.T) {
	g := newNLMRig(t)
	var bMode, bAcked atomic.Int32
	hb := g.newHost(t, addrB, switching(&bMode, &bAcked))
	hc := g.newHost(t, addrC, acks())
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	c := g.host(t, addrC, "hostC")
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("B's blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	bMode.Store(int32(grantDrop))
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	awaitGrants(t, hb, 1)
	if s := c.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("C's blocking LOCK while B's grant goes unacknowledged answered %d, want NLM4_BLOCKED", s)
	}
	last, lastAt := 1, time.Duration(0)
	for at := 10 * time.Second; at <= 5*time.Minute; at += 10 * time.Second {
		g.mem.Clock.Advance(10 * time.Second)
		// A bounded wait for the resend each step may bring: the service's
		// timer may be armed after the advance, which the next step reaches.
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		_ = hb.Until(ctx, func() bool { return len(grants(hb)) > last })
		cancel()
		if n := len(grants(hb)); n > last {
			last, lastAt = n, at
		}
		if at-lastAt > 40*time.Second {
			t.Fatalf("B received no GRANTED from %v to %v on the clock while its acknowledgements were dropped, want one every 40 s at most", lastAt, at)
		}
	}
	if s, _ := a.test(t, l); s != nlmDenied {
		t.Errorf("A's TEST after 5 minutes of dropped acknowledgements answered %d, want NLM4_DENIED: B keeps the lock", s)
	}
	if n := len(grants(hc)); n != 0 {
		t.Errorf("C received %d grants while B kept the lock, want none", n)
	}

	bMode.Store(int32(grantAck))
	// The grant B acknowledges may be the one counted last above, still
	// unanswered when acknowledgements are switched on, or a later resend:
	// wait for the acknowledgement itself, not for one more grant.
	if !g.advanceUntil(t, hb, func() bool { return bAcked.Load() > 0 }) {
		t.Fatalf("host %v acknowledged none of its %d NLMPROC4_GRANTED in 2 minutes on the clock with acknowledgements switched on, want one", hb.Addr, len(grants(hb)))
	}
	acked := len(grants(hb))
	for range 6 {
		g.mem.Clock.Advance(10 * time.Second)
		// A bounded wait each step: no clock can show a further grant's
		// absence, and a resend's timer is armed only after the last send.
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		_ = hb.Until(ctx, func() bool { return len(grants(hb)) > acked })
		cancel()
	}
	if n := len(grants(hb)); n != acked {
		t.Errorf("B received %d grants in the minute after it acknowledged, want none: the resending did not stop", n-acked)
	}

	// The second range is under a second owner: an owner's next request on a
	// file replaces its waiter there, and C still waits on the first range.
	m := lk{fh: g.f, svid: 2, oh: "p", off: 100, n: 10}
	if s := a.lock(t, m, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK of a second range answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lockBlocking(t, m, 1); s != nlmBlocked {
		t.Fatalf("B's blocking LOCK of the second range answered %d, want NLM4_BLOCKED", s)
	}
	if s := c.lockBlocking(t, m, 1); s != nlmBlocked {
		t.Fatalf("C's blocking LOCK of the second range answered %d, want NLM4_BLOCKED", s)
	}
	bMode.Store(int32(grantRefuse))
	if s := a.unlock(t, m); s != nlmGranted {
		t.Fatalf("A's UNLOCK of the second range answered %d, want NLM4_GRANTED", s)
	}
	if got := awaitGrants(t, hc, 1)[0]; !bytes.Equal(got.Args, grantOf(m, true)) {
		t.Errorf("C's GRANTED after B refused carried %x, want %x", got.Args, grantOf(m, true))
	}

	if s := b.unlock(t, l); s != nlmGranted {
		t.Fatalf("B's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	if got := awaitGrants(t, hc, 2)[1]; !bytes.Equal(got.Args, grantOf(l, true)) {
		t.Errorf("C's GRANTED of the range it waited on through 5 minutes carried %x, want %x: its waiter was dropped", got.Args, grantOf(l, true))
	}
}

// "§6.1 waiter lifetime", its race: B's CANCEL racing A's UNLOCK, 10³
// times, leaves either B holding nothing or B holding the lock and told so
// by a GRANTED, never a lock B was not told of nor a grant of a lock B does
// not hold.
func TestWaiterLifetimeRowCancelRace(t *testing.T) {
	g := newNLMRig(t)
	hb := g.newHost(t, addrB, acks())
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")
	l := lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}

	told := 0
	for i := range 1000 {
		if s := a.lock(t, l, 1, false); s != nlmGranted {
			t.Fatalf("round %d: A's LOCK answered %d, want NLM4_GRANTED", i, s)
		}
		if s := b.lockBlocking(t, l, 1); s != nlmBlocked {
			t.Fatalf("round %d: B's blocking LOCK answered %d, want NLM4_BLOCKED", i, s)
		}
		cancelled := make(chan uint32, 1)
		go func() {
			s, _ := b.do(t, nlmCancel, append(append(opaque(cookie), words(1, 1)...), b.nlm4Lock(l)...))
			cancelled <- s
		}()
		if s := a.unlock(t, l); s != nlmGranted {
			t.Fatalf("round %d: A's UNLOCK answered %d, want NLM4_GRANTED", i, s)
		}
		if s := <-cancelled; s != nlmGranted {
			t.Fatalf("round %d: B's CANCEL answered %d, want NLM4_GRANTED", i, s)
		}
		s, _ := a.test(t, l)
		if s != nlmGranted && s != nlmDenied {
			t.Fatalf("round %d: A's TEST answered %d, want NLM4_GRANTED or NLM4_DENIED", i, s)
		}
		if s == nlmGranted {
			continue
		}
		told++
		if err := hb.Until(within(t), func() bool { return len(grants(hb)) >= told }); err != nil {
			t.Fatalf("round %d: B holds the lock after its CANCEL raced the UNLOCK but was sent %d grants, want %d: %v", i, len(grants(hb)), told, err)
		}
		if s := b.unlock(t, l); s != nlmGranted {
			t.Fatalf("round %d: B's UNLOCK answered %d, want NLM4_GRANTED", i, s)
		}
	}
	// A bounded wait: no clock can show a late grant's absence.
	time.Sleep(200 * time.Millisecond)
	if n := len(grants(hb)); n != told {
		t.Errorf("B was sent %d grants in 1000 races, want %d, one for each lock it held", n, told)
	}
	t.Logf("B held the lock in %d of 1000 races", told)
}

// "§6.1 waiter lifetime", the share's removal: C waits on a lock in a share
// that is then removed; its waiter is ended and sent nothing, and its next
// request on the share's file is NLM4_STALE_FH.
func TestWaiterLifetimeRowShareRemoved(t *testing.T) {
	g := newNLMRig(t)
	share, root := g.mem.AddShare(t, "gone", "/gone")
	r, err := g.mem.Create(t.Context(), g.mem.Admin(), root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	hc := g.newHost(t, addrC, acks())
	a := g.host(t, addrA, "hostA")
	c := g.host(t, addrC, "hostC")
	l := lk{fh: r.Handle, svid: 3, oh: "c", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := c.lockBlocking(t, l, 1); s != nlmBlocked {
		t.Fatalf("C's blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	g.mem.RemoveShare(t, share)
	if s := c.lockBlocking(t, l, 1); s != nlmStaleFH {
		t.Errorf("C's LOCK after the share's removal answered %d, want NLM4_STALE_FH", s)
	}
	// A bounded wait: no clock can show a grant's absence.
	time.Sleep(200 * time.Millisecond)
	if n := len(grants(hc)); n != 0 {
		t.Errorf("C was sent %d grants after its share was removed, want none", n)
	}
}

// "§6.1 NLM on a Kerberos-only share": on a share whose MinProof is
// Ticket, every NLM procedure and *_MSG form over AUTH_SYS is admitted at
// Claimed, the route stating HostCall; a lock by a uid that can read the
// file is granted, and one on a 0600 file it neither reads nor owns refused;
// uid 0 locks as the share's squashed identity; and a store error resolving
// the caller refuses the lock, never granting it as anonymous.
func TestNLMOnATicketShareRow(t *testing.T) {
	g := newNLMRig(t)
	share := g.mem.Store.Share.ID
	g.mem.Admit(t, share, memory.Policy{MinProof: "ticket"})
	reader := g.mem.AddUser(t, "reader", 1001)
	g.mem.Grant(t, share, reader)
	g.mem.OpenToEveryone(t)
	secret, err := g.mem.Create(t.Context(), g.mem.Admin(), g.mem.Store.Root, []byte("secret"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	if err != nil {
		t.Fatal(err)
	}
	ha := g.newHost(t, addrA, acks())
	a := g.host(t, addrA, "hostA")
	a.uid = 1001

	l := lk{fh: g.f, svid: 1, oh: "r", off: 0, n: 10}
	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Errorf("LOCK by a uid that reads the file answered %d, want NLM4_GRANTED", s)
	}
	if s := a.lock(t, lk{fh: secret.Handle, svid: 1, oh: "r", off: 0, n: 10}, 1, false); s != nlmFailed {
		t.Errorf("LOCK of a 0600 file the uid neither reads nor owns answered %d, want NLM4_FAILED", s)
	}
	if s, _ := a.test(t, lk{fh: g.f, svid: 2, oh: "t", off: 0, n: 10}); s != nlmDenied {
		t.Errorf("TEST answered %d, want NLM4_DENIED, the uid's own other owner holding the range", s)
	}
	if s := a.cancel(t, lk{fh: g.f, svid: 1, oh: "r", off: 50, n: 10}); s != nlmGranted {
		t.Errorf("CANCEL answered %d, want NLM4_GRANTED", s)
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Errorf("UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := a.share(t, g.g, "r", 0, 1); s != nlmGranted {
		t.Errorf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	if s := a.unshare(t, g.g, "r", 0, 1); s != nlmGranted {
		t.Errorf("UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	msgs := []struct {
		name, ck  string
		proc, res uint32
		args      []byte
	}{
		{"TEST_MSG", "m1", nlmTestMsg, nlmTestRes, a.testMsgArgs("m1", l)},
		{"LOCK_MSG", "m2", nlmLockMsg, nlmLockRes, a.lockMsgArgs("m2", l, false)},
		{"CANCEL_MSG", "m3", nlmCancelMsg, nlmCancelRes, append(append(opaque([]byte("m3")), words(0, 1)...), a.nlm4Lock(lk{fh: g.f, svid: 1, oh: "r", off: 50, n: 10})...)},
		{"UNLOCK_MSG", "m4", nlmUnlockMsg, nlmUnlockRes, append(opaque([]byte("m4")), a.nlm4Lock(l)...)},
	}
	for _, m := range msgs {
		// Resent until answered: a result is dropped while the previous
		// one to the host is still in flight.
		got := resend(t, a, ha, m.proc, m.res, m.ck, m.args)
		if want := append(opaque([]byte(m.ck)), words(nlmGranted)...); !bytes.Equal(got.Args, want) {
			t.Errorf("%s's result carried %x, want %x", m.name, got.Args, want)
		}
	}

	root := g.host(t, addrC, "hostC")
	root.uid = 0
	if s := root.lock(t, lk{fh: g.f, svid: 1, oh: "z", off: 100, n: 10}, 1, false); s != nlmGranted {
		t.Errorf("uid 0's LOCK of a 0644 file answered %d, want NLM4_GRANTED as the squashed identity", s)
	}
	if s := root.lock(t, lk{fh: secret.Handle, svid: 1, oh: "z", off: 0, n: 10}, 1, false); s != nlmFailed {
		t.Errorf("uid 0's LOCK of a 0600 file answered %d, want NLM4_FAILED: root is squashed to the anonymous principal", s)
	}

	g.mem.FailUserReads(t)
	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "r", off: 200, n: 10}, 1, false); s == nlmGranted {
		t.Errorf("LOCK with the caller's resolution failing on a store error answered NLM4_GRANTED, want it refused")
	}
}

// "§5.5, §6.1 conflict holder", its NLM step: a TEST against an NFSv4
// client's lock reports the holder as svid 0 and an oh of length 0.
func TestConflictHolderRowNLMStep(t *testing.T) {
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
	id, _, err := g.mem.Connect(ctx, v4, info, &vfstest.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	v4.Client, v4.Session = id, vfs.SessionRef{ID: 1}
	o, err := g.mem.Open(ctx, v4, vfs.OpenRequest{H: g.f, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData})
	if err != nil {
		t.Fatal(err)
	}
	owner := vfs.LockOwner{Client: id, Name: []byte("v4owner")}
	if _, err := g.mem.Lock(ctx, v4, o.Ref, vfs.LockReq{Owner: owner, Ranges: []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: 0, Length: 10}, Exclusive: true}}}); err != nil {
		t.Fatalf("the NFSv4 client's LOCK: %v", err)
	}
	a := g.host(t, addrA, "hostA")
	s, h := a.test(t, lk{fh: g.f, svid: 4, oh: "amy", off: 5, n: 1})
	if want := holderBytes(true, 0, "", 0, 10); s != nlmDenied || !bytes.Equal(h, want) {
		t.Errorf("TEST against the NFSv4 lock answered %d, holder %x; want NLM4_DENIED, holder %x: svid 0, oh of length 0", s, h, want)
	}
}

// RFC 19's "§3.8 locks outside an open" over NLM: bob's read and write
// locks on alice's 0600 file are refused, both are granted on her 0644 file,
// and alice's write lock on her own 0200 file is granted, by ownership.
func TestLocksOutsideAnOpenRow(t *testing.T) {
	g := newNLMRig(t)
	share := g.mem.Store.Share.ID
	alice := g.mem.AddUser(t, "alice", 1000)
	bob := g.mem.AddUser(t, "bob", 1002)
	g.mem.Grant(t, share, alice)
	g.mem.Grant(t, share, bob)
	file := func(name string, mode uint32) []byte {
		r, err := g.mem.Create(t.Context(), g.mem.Admin(), g.mem.Store.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(mode).WithOwner(alice)})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return r.Handle
	}
	private, public, writeOnly := file("private", 0o600), file("public", 0o644), file("writeonly", 0o200)
	ab := g.host(t, addrA, "hostA")
	ab.uid = 1002
	aa := g.host(t, addrB, "hostB")
	aa.uid = 1000

	for i, tc := range []struct {
		name string
		h    *host
		fh   []byte
		excl bool
		want uint32
	}{
		{"bob's read lock on alice's 0600 file", ab, private, false, nlmFailed},
		{"bob's write lock on alice's 0600 file", ab, private, true, nlmFailed},
		{"bob's read lock on alice's 0644 file", ab, public, false, nlmGranted},
		{"bob's write lock on alice's 0644 file", ab, public, true, nlmGranted},
		{"alice's write lock on her own 0200 file", aa, writeOnly, true, nlmGranted},
	} {
		args := append(opaque(cookie), words(0, boolWord(tc.excl))...)
		args = append(args, tc.h.nlm4Lock(lk{fh: tc.fh, svid: 1, oh: tc.name, off: uint64(i) * 100, n: 10})...)
		if s, _ := tc.h.do(t, nlmLock, append(args, words(0, 1)...)); s != tc.want {
			t.Errorf("%s answered %d, want %d", tc.name, s, tc.want)
		}
	}
}
