package nfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nlm"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// NLM version 4's procedures and statuses the tests below send and read,
// written from RFC 1813 sections 6.1.4 and 6.2.
const (
	nlmTest    = 1
	nlmLock    = 2
	nlmUnlock  = 4
	nlmFreeAll = 23

	nlmGranted  = 0 // NLM4_GRANTED
	nlmDenied   = 1 // NLM4_DENIED
	nlmGrace    = 4 // NLM4_DENIED_GRACE_PERIOD
	nlm4StaleFH = 7 // NLM4_STALE_FH
)

// The addresses the tests below use, each a loopback address of its own: the
// server's floating address, host A's, and another host's, which may name A's
// caller_name.
var (
	floating = netip.MustParseAddr("127.0.0.3")
	addrA    = netip.MustParseAddr("127.0.0.2")
	addrB    = netip.MustParseAddr("127.0.0.4")
)

// nlmRig is the NFS adapter serving on the floating address over the
// filesystem over memory, behind the fault wrapper and the record of the
// mutating calls that reach it, with two regular files of mode 0644 to lock.
// Its callbacks reach the scripted hosts newHost starts, rpcclient keeps
// its records on the filesystem's clock, and the notice table runs its rounds
// on a clock of its own, ticks.
type nlmRig struct {
	mem    *memory.Service
	faults *vfstest.FaultService
	rec    *vfstest.Mutations
	deps   adapter.Deps
	set    settings.NFS
	wiring wiring
	srv    *Server
	ticks  *ticks         // the notice table's clock
	nlm    *nlm.Handlers  // the running adapter's NLM handlers
	addr   netip.AddrPort // NLM's over TCP
	udp    netip.AddrPort // NLM's over UDP
	f, g   []byte         // the files' handles

	mu     sync.Mutex
	hosts  []*nfsclient.Host
	atDial func(to netip.AddrPort) // nil, or run before each dial the adapter makes, to hold it
}

func newNLMRig(t *testing.T) *nlmRig {
	t.Helper()
	return newNLMRigWith(t, nil)
}

// newNLMRigWith is newNLMRig whose adapter runs atWait, when not nil, at the
// head of each NLM host's LockWaitOver.
func newNLMRigWith(t *testing.T, atWait func(*callbacks, vfs.LockWaiter)) *nlmRig {
	t.Helper()
	return newNLMRigWiring(t, wiring{atWait: atWait})
}

// newNLMRigWiring is newNLMRig built over w, its clock the filesystem's.
func newNLMRigWiring(t *testing.T, w wiring) *nlmRig {
	t.Helper()
	b := &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", 8<<20),
		Reply:      resources.NewWaitBudget("reply", 8<<20),
		Connection: resources.NewBudget("connection", 8<<20), // 64 KiB a connection, for up to 128
		Hold:       resources.NewBudget("hold", 1<<20),
		Conns:      resources.NewConnLimit(1024),
	}
	adaptertest.CheckLeaks(t, b)
	g := &nlmRig{mem: memory.New(t)}
	g.faults = vfstest.Faults(g.mem)
	g.rec = vfstest.RecordMutations(g.faults)
	g.set = nfsSettings(allVersions)
	g.set.Addrs = []netip.Addr{floating}
	dial := func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
		g.mu.Lock()
		hosts, at := slices.Clone(g.hosts), g.atDial
		g.mu.Unlock()
		if at != nil {
			// A dial held past its 2 s bound is made once released, as a
			// slow dial that ends would be: the fault is the delay alone.
			at(to)
			ctx = context.WithoutCancel(ctx)
		}
		return nfsclient.DialHosts(hosts...)(ctx, network, from, to)
	}
	g.deps = adapter.Deps{VFS: g.rec, Budgets: b, Metrics: metrics.New("test", "test"), DialClient: dial}
	w.clock = g.mem.Clock
	g.ticks = newTicks()
	// The notice table's timer returns once its table is empty: an hour
	// drops every notice still pending when the test ends.
	t.Cleanup(func() { g.ticks.Advance(time.Hour) })
	w.ticks = g.ticks
	w.built = func(nh *nlm.Handlers) { g.nlm = nh }
	g.wiring = w
	g.serve(t)
	for name, p := range map[string]*[]byte{"f": &g.f, "g": &g.g} {
		r, err := g.mem.Create(t.Context(), g.mem.Admin(), g.mem.Store.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		*p = r.Handle
	}
	return g
}

// serve starts a new adapter over the rig's service, with a host table of its
// own, as a restart of the adapter does.
func (g *nlmRig) serve(t *testing.T) {
	t.Helper()
	srv, err := build(g.deps, g.set, g.wiring)
	if err != nil {
		t.Fatal(err)
	}
	start(t, srv)
	g.srv = srv
	g.addr = g.srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]
	g.udp = g.srv.Addrs()[adapter.Socket{Service: "nlm", Network: "udp"}][0]
}

// restart stops the adapter and starts another over the same service.
func (g *nlmRig) restart(t *testing.T) {
	t.Helper()
	if err := g.srv.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	g.serve(t)
}

// restartService stops the adapter, restarts the service over its store, as a
// node's restart does, and starts another adapter over the new service.
func (g *nlmRig) restartService(t *testing.T) {
	t.Helper()
	if err := g.srv.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	g.mem = g.mem.Restart(t)
	g.faults = vfstest.Faults(g.mem)
	g.rec = vfstest.RecordMutations(g.faults)
	g.deps.VFS = g.rec
	g.wiring.clock = g.mem.Clock
	g.serve(t)
}

// recorded reports whether the host sending caller from addr has a client
// record, read through the service.
func (g *nlmRig) recorded(t *testing.T, addr netip.Addr, caller string) bool {
	t.Helper()
	name, err := protocol.NLMHostName([]byte(caller), addr)
	if err != nil {
		t.Fatal(err)
	}
	_, found, _, err := g.mem.ClientByName(t.Context(), g.mem.Admin(), vfs.ProtocolNLM, name)
	if err != nil {
		t.Fatalf("ClientByName %s: %v", caller, err)
	}
	return found
}

// host is a host's lock manager: a connection from its address, the
// caller_name it sends, and the AUTH_SYS uid its calls carry, 100 by default,
// the share's administrator's.
type host struct {
	c    *nfsclient.Client
	name string
	uid  uint32
}

// host dials the rig from addr as the host name.
func (g *nlmRig) host(t *testing.T, addr netip.Addr, name string) *host {
	t.Helper()
	c, err := nfsclient.DialFrom(within(t), addr, g.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &host{c: c, name: name, uid: 100}
}

// cookie is the cookie every call below carries, which each reply echoes.
var cookie = []byte("ck01")

// lk is an nlm4_lock: the caller_name, the file, the owner and the range.
type lk struct {
	fh     []byte
	svid   uint32
	oh     string
	off, n uint64
}

// nlm4Lock is l's nlm4_lock as RFC 1813 section 6.1.4 lays it out, from h.
func (h *host) nlm4Lock(l lk) []byte {
	b := opaque([]byte(h.name))
	b = append(b, opaque(l.fh)...)
	b = append(b, opaque([]byte(l.oh))...)
	b = append(b, words(l.svid)...)
	b = binary.BigEndian.AppendUint64(b, l.off)
	return binary.BigEndian.AppendUint64(b, l.n)
}

func boolWord(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// do sends proc with args and answers the status after the echoed cookie,
// and what follows it.
func (h *host) do(t *testing.T, proc uint32, args []byte) (uint32, []byte) {
	t.Helper()
	rep, err := h.c.Do(within(t), nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: proc, Cred: nfsclient.AuthSys(h.uid, h.uid), Args: args})
	if err != nil {
		t.Fatalf("procedure %d: %v", proc, err)
	}
	echo := opaque(cookie)
	if rep.Denied || rep.Stat != 0 || len(rep.Body) < len(echo)+4 || !bytes.Equal(rep.Body[:len(echo)], echo) {
		t.Fatalf("procedure %d answered %+v, want an accepted reply echoing the cookie", proc, rep)
	}
	return binary.BigEndian.Uint32(rep.Body[len(echo):]), rep.Body[len(echo)+4:]
}

// lock sends LOCK of l, exclusive, not blocking, under the NSM state.
func (h *host) lock(t *testing.T, l lk, state uint32, reclaim bool) uint32 {
	t.Helper()
	args := append(opaque(cookie), words(0, 1)...)
	args = append(args, h.nlm4Lock(l)...)
	s, _ := h.do(t, nlmLock, append(args, words(boolWord(reclaim), state)...))
	return s
}

// test sends an exclusive TEST of l and answers its status and the holder's
// bytes, empty unless NLM4_DENIED.
func (h *host) test(t *testing.T, l lk) (uint32, []byte) {
	t.Helper()
	return h.do(t, nlmTest, append(append(opaque(cookie), words(1)...), h.nlm4Lock(l)...))
}

func (h *host) unlock(t *testing.T, l lk) uint32 {
	t.Helper()
	s, _ := h.do(t, nlmUnlock, append(opaque(cookie), h.nlm4Lock(l)...))
	return s
}

// freeAll sends FREE_ALL naming name under state, whose result is void.
func (h *host) freeAll(t *testing.T, name string, state uint32) {
	t.Helper()
	rep, err := h.c.Do(within(t), nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: nlmFreeAll, Cred: nfsclient.AuthSys(h.uid, h.uid), Args: append(opaque([]byte(name)), words(state)...)})
	if err != nil {
		t.Fatalf("FREE_ALL: %v", err)
	}
	if rep.Denied || rep.Stat != 0 || len(rep.Body) != 0 {
		t.Fatalf("FREE_ALL answered %+v, want an accepted void", rep)
	}
}

// holderBytes is an nlm4_holder as RFC 1813 lays it out.
func holderBytes(excl bool, svid uint32, oh string, off, n uint64) []byte {
	b := append(words(boolWord(excl), svid), opaque([]byte(oh))...)
	b = binary.BigEndian.AppendUint64(b, off)
	return binary.BigEndian.AppendUint64(b, n)
}

// ops is the mutating calls the last request made, in order.
func (g *nlmRig) ops() []vfs.Op {
	defer g.rec.Reset()
	return g.rec.Ops()
}

// expectOps fails t unless the calls since the last read are want.
func (g *nlmRig) expectOps(t *testing.T, what string, want ...vfs.Op) {
	t.Helper()
	if got := g.ops(); !slices.Equal(got, want) {
		t.Errorf("%s made %v, want %v", what, got, want)
	}
}

// probe is another host, at addrB, which takes a lock of its own on g's
// second file so it is a host the node knows, and then tests ranges of the
// first for the locks they hold.
func (g *nlmRig) probe(t *testing.T) *host {
	t.Helper()
	p := g.host(t, addrB, "probe")
	if s := p.lock(t, lk{fh: g.g, svid: 9, oh: "p", off: 1 << 40, n: 1}, 1, false); s != nlmGranted {
		t.Fatalf("the probe's own LOCK answered %d, want NLM4_GRANTED", s)
	}
	g.rec.Reset()
	return p
}

// held reports whether the probe's TEST of l is refused.
func held(t *testing.T, p *host, l lk) bool {
	t.Helper()
	s, _ := p.test(t, l)
	if s != nlmGranted && s != nlmDenied {
		t.Fatalf("the probe's TEST of %+v answered %d, want NLM4_GRANTED or NLM4_DENIED", l, s)
	}
	return s == nlmDenied
}

// A LOCK is one Lock besides its Connect, of the request's one range on the
// request's file: another host's TEST meets it over that range and not just
// past it, nor on another file (R23, R24). An UNLOCK is one Unlock, and a
// FREE_ALL one HostRestarted, besides no Connect.
func TestALockIsOneRangeOnTheRequestsFile(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	p := g.probe(t)

	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 100, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "LOCK", vfs.OpConnect, vfs.OpLock)

	for _, tc := range []struct {
		name string
		l    lk
		want bool
	}{
		{"its range", lk{fh: g.f, off: 100, n: 10}, true},
		{"its last byte", lk{fh: g.f, off: 109, n: 1}, true},
		{"just past it", lk{fh: g.f, off: 110, n: 5}, false},
		{"just before it", lk{fh: g.f, off: 95, n: 5}, false},
		{"the other file", lk{fh: g.g, off: 100, n: 10}, false},
	} {
		if got := held(t, p, tc.l); got != tc.want {
			t.Errorf("%s: held %v, want %v", tc.name, got, tc.want)
		}
	}
	g.rec.Reset()

	if s := a.unlock(t, lk{fh: g.f, svid: 1, oh: "o", off: 100, n: 10}); s != nlmGranted {
		t.Fatalf("UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNLOCK", vfs.OpUnlock)
	if held(t, p, lk{fh: g.f, off: 100, n: 10}) {
		t.Error("the range is held after its UNLOCK")
	}

	a.freeAll(t, "hostA", 2)
	g.expectOps(t, "FREE_ALL", vfs.OpHostRestarted)
}

// UNLOCK and FREE_ALL naming host A's caller_name from another address name
// another client, and leave A's lock held; A's own FREE_ALL, under a new
// state, frees it (R16, R17).
func TestAnotherAddressNamesAnotherHost(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	p := g.probe(t)
	forger := g.host(t, addrB, "hostA")
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}
	_ = forger.unlock(t, l)
	if !held(t, p, l) {
		t.Fatalf("an UNLOCK naming A from another address freed A's lock")
	}
	forger.freeAll(t, "hostA", 2)
	if !held(t, p, l) {
		t.Fatalf("a FREE_ALL naming A from another address freed A's lock")
	}
	a.freeAll(t, "hostA", 2)
	if held(t, p, l) {
		t.Error("A's own FREE_ALL under a new state left its lock held")
	}
}

// A FREE_ALL under the state the host's locks were taken under ends nothing,
// and leaves the host able to unlock them: its table entry is kept with the
// record it names, so an UNLOCK after it is NLM4_GRANTED, never
// NLM4_DENIED_GRACE_PERIOD (R19).
func TestAFreeAllUnderTheSameStateKeepsTheHostsLocks(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	p := g.probe(t)
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

	if s := a.lock(t, l, 5, false); s != nlmGranted {
		t.Fatalf("LOCK under state 5 answered %d, want NLM4_GRANTED", s)
	}
	a.freeAll(t, "hostA", 5)
	if !held(t, p, l) {
		t.Fatalf("a FREE_ALL under the lock's own state 5 freed it")
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("UNLOCK after a FREE_ALL under the same state answered %d, want NLM4_GRANTED", s)
	}
	if held(t, p, l) {
		t.Error("the lock is held after the host's UNLOCK")
	}
}

// A LOCK under a new NSM state is the host rebooted: its old client ends, and
// with it the locks taken under the old state (R19).
func TestALockUnderANewStateEndsTheOldClient(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	p := g.probe(t)
	old := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

	if s := a.lock(t, old, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 50, n: 10}, 2, false); s != nlmGranted {
		t.Fatalf("LOCK under state 2 answered %d, want NLM4_GRANTED", s)
	}
	if held(t, p, old) {
		t.Error("the lock taken under state 1 is held after a LOCK under state 2")
	}
	if !held(t, p, lk{fh: g.f, off: 50, n: 10}) {
		t.Error("the lock taken under state 2 is not held")
	}
}

// A StaleClient refusal connects the host again and sends the request once
// more: once, the LOCK is granted; twice, it is NLM4_DENIED_GRACE_PERIOD,
// never NLM4_DENIED (R21).
func TestAStaleClientConnectsAgain(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	stale := &vfs.StateError{Kind: vfs.StateStaleClient}

	g.faults.Fail(vfs.OpLock, stale)
	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}, 1, false); s != nlmGranted {
		t.Errorf("LOCK after one StaleClient answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "LOCK after one StaleClient", vfs.OpConnect, vfs.OpLock, vfs.OpConnect, vfs.OpLock)

	g.faults.Fail(vfs.OpLock, stale)
	g.faults.Fail(vfs.OpLock, stale)
	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 20, n: 10}, 1, false); s != nlmGrace {
		t.Errorf("LOCK after two StaleClients answered %d, want NLM4_DENIED_GRACE_PERIOD", s)
	}
	g.expectOps(t, "LOCK after two StaleClients", vfs.OpConnect, vfs.OpLock, vfs.OpConnect, vfs.OpLock)

	g.faults.Fail(vfs.OpUnlock, stale)
	if s := a.unlock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}); s != nlmGranted {
		t.Errorf("UNLOCK after one StaleClient answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNLOCK after one StaleClient", vfs.OpUnlock, vfs.OpConnect, vfs.OpUnlock)
}

// Two users' locks from one host are its one client's: the record names no
// owner, so both are granted under one ClientID (R22). The second user is
// adaptertest.OtherUser, uid 1001, granted the share as the administrator is.
func TestTwoUsersOfOneHostLockAsOneClient(t *testing.T) {
	g := newNLMRig(t)
	alice := adaptertest.OtherUser(t, g.mem)
	cp := g.mem.Store.Store.ControlPlane()
	gr, _, err := cp.ShareGrant(t.Context(), g.mem.Store.Share.ID, g.mem.Store.Admin.Principal)
	if err != nil {
		t.Fatal(err)
	}
	gr.Principal = alice.Identity.Evidence.Principal
	if _, err := cp.SetGrant(t.Context(), gr, 0); err != nil {
		t.Fatal(err)
	}
	a := g.host(t, addrA, "hostA")

	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o1", off: 0, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("uid 100's LOCK answered %d, want NLM4_GRANTED", s)
	}
	first := g.rec.Calls()
	g.rec.Reset()
	a.uid = 1001
	if s := a.lock(t, lk{fh: g.f, svid: 2, oh: "o2", off: 100, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("uid 1001's LOCK answered %d, want NLM4_GRANTED", s)
	}
	second := g.rec.Calls()
	if len(first) != 2 || len(second) != 2 || first[1].Owner.Client == 0 || first[1].Owner.Client != second[1].Owner.Client {
		t.Errorf("the two users' locks were taken as %+v and %+v, want one client's", first, second)
	}
}

// An UNLOCK of a range held in part releases the part held and is answered
// NLM4_GRANTED, never ErrRangeNotLocked's status (R27).
func TestAnUnlockOfARangeHeldInPartReleasesThatPart(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	p := g.probe(t)

	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 100}, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := a.unlock(t, lk{fh: g.f, svid: 1, oh: "o", off: 50, n: 100}); s != nlmGranted {
		t.Errorf("UNLOCK of a range held in part answered %d, want NLM4_GRANTED", s)
	}
	if !held(t, p, lk{fh: g.f, off: 0, n: 50}) {
		t.Error("the part the UNLOCK did not name is not held")
	}
	if held(t, p, lk{fh: g.f, off: 50, n: 50}) {
		t.Error("the part the UNLOCK named is still held")
	}
}

// A TEST refused by another host's lock reports its holder as svid 0 and an
// empty oh, and one refused by the asking host's own other owner reports
// that owner's svid and oh; a range to end of file is reported length 0
// (R32).
func TestATestReportsAnotherClientsHolderAsNoOwner(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")

	if s := b.lock(t, lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("B's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := a.lock(t, lk{fh: g.f, svid: 3, oh: "ann", off: 100, n: 0}, 1, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}

	s, h := a.test(t, lk{fh: g.f, svid: 4, oh: "amy", off: 5, n: 1})
	if want := holderBytes(true, 0, "", 0, 10); s != nlmDenied || !bytes.Equal(h, want) {
		t.Errorf("A's TEST against B's lock answered %d, holder %x; want NLM4_DENIED, holder %x", s, h, want)
	}
	s, h = a.test(t, lk{fh: g.f, svid: 4, oh: "amy", off: 200, n: 1})
	if want := holderBytes(true, 3, "ann", 100, 0); s != nlmDenied || !bytes.Equal(h, want) {
		t.Errorf("A's TEST against its own other owner answered %d, holder %x; want NLM4_DENIED, holder %x", s, h, want)
	}
}

// A TEST under a name the node has never seen, against another host's lock,
// reports the conflict and writes no record, and its UNLOCK is NLM4_GRANTED
// with no Unlock: the miss finds the host has no record and runs as a caller
// that holds nothing (D5).
func TestACallWithNoStateFromAnUnknownHostWritesNoRecord(t *testing.T) {
	g := newNLMRig(t)
	b := g.host(t, addrB, "hostB")
	if s := b.lock(t, lk{fh: g.f, svid: 7, oh: "bob", off: 0, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("B's LOCK answered %d, want NLM4_GRANTED", s)
	}
	a := g.host(t, addrA, "hostA")
	g.rec.Reset()

	s, h := a.test(t, lk{fh: g.f, svid: 1, oh: "o", off: 5, n: 1})
	if want := holderBytes(true, 0, "", 0, 10); s != nlmDenied || !bytes.Equal(h, want) {
		t.Errorf("TEST from an unknown host answered %d, holder %x; want NLM4_DENIED, holder %x", s, h, want)
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("TEST from an unknown host wrote a record")
	}
	if s := a.unlock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 1}); s != nlmGranted {
		t.Errorf("UNLOCK from an unknown host answered %d, want NLM4_GRANTED", s)
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("UNLOCK from an unknown host wrote a record")
	}
	g.expectOps(t, "TEST and UNLOCK from an unknown host", vfs.OpConnect, vfs.OpConnect)
}

// A host whose UNLOCK leaves it holding nothing keeps no record, and its TEST
// after, whose table entry names the ID the unlock ended, writes none: its
// retry finds the host has no record (R21, D5).
func TestAHostHoldingNothingKeepsNoRecord(t *testing.T) {
	g := newNLMRig(t)
	b := g.host(t, addrB, "hostB")
	if s := b.lock(t, lk{fh: g.f, svid: 7, oh: "bob", off: 100, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("B's LOCK answered %d, want NLM4_GRANTED", s)
	}
	a := g.host(t, addrA, "hostA")
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

	if s := a.lock(t, l, 3, false); s != nlmGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if !g.recorded(t, addrA, "hostA") {
		t.Fatal("A has no record after its LOCK")
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("A's UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("A has a record after the UNLOCK of all it held")
	}
	if s, _ := a.test(t, lk{fh: g.f, svid: 1, oh: "o", off: 105, n: 1}); s != nlmDenied {
		t.Errorf("A's TEST against B's lock answered %d, want NLM4_DENIED", s)
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("A has a record after its TEST")
	}
}

// After the adapter is stopped and started over the same service, the host's
// UNLOCK, a miss in the new adapter's table, finds its record and releases
// the lock it took before (D5).
func TestAnUnlockAfterAnAdapterRestartReleasesTheLock(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}
	if s := a.lock(t, l, 3, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}

	g.restart(t)
	a = g.host(t, addrA, "hostA")
	p := g.probe(t)
	if !held(t, p, l) {
		t.Fatal("the lock is not held after the adapter restart")
	}
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("UNLOCK after the adapter restart answered %d, want NLM4_GRANTED", s)
	}
	if held(t, p, l) {
		t.Error("the lock is held after the host's UNLOCK through the restarted adapter")
	}
}

// A reclaim reaches the service as one: with no grace running it is refused
// NoGrace, NLM4_DENIED, where the same LOCK not reclaiming is granted (R31).
func TestAReclaimIsSentAsOne(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")

	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}, 1, true); s != nlmDenied {
		t.Errorf("a reclaim with no grace running answered %d, want NLM4_DENIED", s)
	}
	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}, 1, false); s != nlmGranted {
		t.Errorf("the same LOCK not reclaiming answered %d, want NLM4_GRANTED", s)
	}
}

// The record a LOCK connects holds the host's caller_name as its monitor
// name, the host's address and the floating address the call reached, from
// which a notice leaves (R18, R11).
func TestALocksRecordHoldsTheNoticeAddresses(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")

	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}
	calls := g.rec.Calls()
	if len(calls) != 2 || calls[1].Owner.Client == 0 {
		t.Fatalf("LOCK made %+v, want a Connect and a Lock under its client", calls)
	}
	rec, err := g.mem.Record(t.Context(), g.mem.Admin(), calls[1].Owner.Client)
	if err != nil {
		t.Fatal(err)
	}
	got, err := wire.DecodeClientRec(rec.Adapter)
	if err != nil {
		t.Fatalf("the record's Adapter bytes: %v", err)
	}
	want := wire.ClientRec{Kind: wire.ClientRecKindNLM, NLM: wire.ClientRecNLM{
		MonName: "hostA", Host: addrA.AsSlice(), Server: floating.AsSlice(),
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the record's Adapter bytes hold %+v, want %+v", got, want)
	}
}

// noticePerSource is how many NLM records open state holds from one source
// address.
const noticePerSource = 64

// LOCKs from one source address under many caller_names each make a host
// with a record until the source holds noticePerSource, after which a LOCK
// from a new name is NLM4_DENIED_GRACE_PERIOD and writes none; a host at
// another address still locks and is recorded.
func TestOneSourcesHostRecordsAreBounded(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "")
	const names = 10000
	granted := 0
	for i := range names {
		a.name = fmt.Sprintf("host%05d", i)
		switch s := a.lock(t, lk{fh: g.f, svid: uint32(i), oh: "o", off: uint64(i), n: 1}, 1, false); s {
		case nlmGranted:
			granted++
		case nlmGrace:
		default:
			t.Fatalf("LOCK under caller_name %s answered %d, want NLM4_GRANTED or NLM4_DENIED_GRACE_PERIOD", a.name, s)
		}
	}
	if granted != noticePerSource {
		t.Errorf("%d LOCKs from one source under distinct caller_names were granted, want %d", granted, noticePerSource)
	}
	records := 0
	for i := range names {
		if g.recorded(t, addrA, fmt.Sprintf("host%05d", i)) {
			records++
		}
	}
	if records > noticePerSource {
		t.Errorf("one source holds %d host records, want at most %d", records, noticePerSource)
	}

	b := g.host(t, addrB, "hostB")
	if s := b.lock(t, lk{fh: g.g, svid: 1, oh: "o", off: 0, n: 1}, 1, false); s != nlmGranted {
		t.Errorf("a LOCK from another source answered %d, want NLM4_GRANTED", s)
	}
	if !g.recorded(t, addrB, "hostB") {
		t.Error("the host at another source has no record after its LOCK")
	}
}

// SHAREs from one source address under many caller_names each make a host
// with a record until the source holds noticePerSource, after which a SHARE
// from a new name is NLM4_DENIED_NOLOCKS and writes none; a host at another
// address still shares and is recorded.
func TestOneSourcesSharesAreBoundedPerSource(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "")
	const names = 10000
	granted := 0
	for i := range names {
		a.name = fmt.Sprintf("host%05d", i)
		switch s := a.share(t, g.f, "oh", denyNone, accRead); s {
		case nlmGranted:
			granted++
		case nlmNoLocks:
		default:
			t.Fatalf("SHARE under caller_name %s answered %d, want NLM4_GRANTED or NLM4_DENIED_NOLOCKS", a.name, s)
		}
	}
	if granted > noticePerSource {
		t.Errorf("%d SHAREs from one source under distinct caller_names were granted, want at most %d", granted, noticePerSource)
	}
	records := 0
	for i := range names {
		if g.recorded(t, addrA, fmt.Sprintf("host%05d", i)) {
			records++
		}
	}
	if records > noticePerSource {
		t.Errorf("one source holds %d host records after its SHAREs, want at most %d", records, noticePerSource)
	}

	b := g.host(t, addrB, "hostB")
	if s := b.share(t, g.g, "oh", denyNone, accRead); s != nlmGranted {
		t.Errorf("a SHARE from another source answered %d, want NLM4_GRANTED", s)
	}
	if !g.recorded(t, addrB, "hostB") {
		t.Error("the host at another source has no record after its SHARE")
	}
}

// A host's first LOCK, on a handle whose file is gone, is refused before open
// state and leaves the host no record.
func TestAFirstLockOnAStaleHandleWritesNoRecord(t *testing.T) {
	g := newNLMRig(t)
	r, err := g.mem.Create(t.Context(), g.mem.Admin(), g.mem.Store.Root, []byte("gone"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatalf("create gone: %v", err)
	}
	if _, err := g.mem.Unlink(t.Context(), g.mem.Admin(), vfs.Target{H: g.mem.Store.Root}, []byte("gone")); err != nil {
		t.Fatalf("unlink gone: %v", err)
	}
	a := g.host(t, addrA, "hostA")
	if s := a.lock(t, lk{fh: r.Handle, svid: 1, oh: "o", off: 0, n: 1}, 1, false); s != nlm4StaleFH {
		t.Fatalf("LOCK on a stale handle answered %d, want NLM4_STALE_FH", s)
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("a first LOCK refused on a stale handle left the host a record")
	}
}
