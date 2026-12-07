package node_test

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// RFC 21 section 13's NLM rows that need the composed node: the waiter's
// hold on the node's clock and the revoke across a restart. NLM's numbers
// are RFC 1813 section 6's.
const (
	nlmProcTest   = 1
	nlmProcLock   = 2
	nlmProcUnlock = 4
	nlmProcGrant  = 5 // NLMPROC4_GRANTED, the call the node makes to the host
	smProcNotify  = 6 // SM_NOTIFY

	nlmStatGranted = 0 // NLM4_GRANTED
	nlmStatDenied  = 1 // NLM4_DENIED
	nlmStatBlocked = 3 // NLM4_BLOCKED
	nlmStatGrace   = 4 // NLM4_DENIED_GRACE_PERIOD
)

// nlmCookie is the cookie every NLM call below carries.
var nlmCookie = []byte("ck01")

// nlmNode is a node serving NFS, and NLM with it, on loopback over Badger on
// disk, so it restarts; its adapters dial back only the scripted hosts the
// test starts. Its one share lets everyone read and write and squashes
// nobody, and holds two files of mode 0666.
type nlmNode struct {
	h     *nodetest.Harness
	addr  netip.AddrPort
	sh    entity.Share
	root  vfs.Handle
	f, g  []byte
	mu    sync.Mutex
	hosts []*nfsclient.Host
}

func newNLMNode(t *testing.T) *nlmNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	n := &nlmNode{}
	dial := func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
		n.mu.Lock()
		hosts := slices.Clone(n.hosts)
		n.mu.Unlock()
		return nfsclient.DialHosts(hosts...)(ctx, network, from, to)
	}
	n.h = nodetest.New(t, nodetest.WithNew(node.NewWithDialClient(dial)))
	port := freePort(t)
	putSettings(t, n.h, adapterRows("adapters.nfs", true, port))
	configure(t, n.h, storeA)
	sh := createShare(t, n.h, "locks", storeA)
	cp := n.h.Store().ControlPlane()
	if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatalf("grant everyone the share: %v", err)
	}
	pol, err := cp.ExportPolicy(t.Context(), sh.ID)
	if err != nil {
		t.Fatal(err)
	}
	pol.Squash = entity.SquashNone
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatal(err)
	}
	started(t, n.h)
	caughtUp(t, n.h)
	n.addr = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
	root := entity.NewHandle(sh.ID, sh.Root)
	n.sh, n.root = sh, root
	for name, p := range map[string]*[]byte{"f": &n.f, "g": &n.g} {
		r, err := n.h.Node().Service().Create(t.Context(), rootCall(), root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		*p = r.Handle
	}
	return n
}

// restart stops the node and starts it again over its installation, and
// waits for it to reconcile, its adapters serving again on the same port.
func (n *nlmNode) restart(t *testing.T) {
	t.Helper()
	n.h.Restart(t)
	if err := n.h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start after the restart: %v", err)
	}
	caughtUp(t, n.h)
}

// newHost starts a scripted host at addr, which the node's callbacks reach.
func (n *nlmNode) newHost(t *testing.T, addr netip.Addr, script nfsclient.Script) *nfsclient.Host {
	t.Helper()
	hh, err := nfsclient.NewHost(addr, script)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hh.Close() })
	n.mu.Lock()
	n.hosts = append(n.hosts, hh)
	n.mu.Unlock()
	return hh
}

// lockMgr is a host's lock manager: a connection from its address and the
// caller_name it sends, as uid 0.
type lockMgr struct {
	c    *nfsclient.Client
	name string
}

func (n *nlmNode) lockMgr(t *testing.T, from netip.Addr, name string) *lockMgr {
	t.Helper()
	return &lockMgr{c: n.dialFrom(t, from), name: name}
}

func (n *nlmNode) dialFrom(t *testing.T, from netip.Addr) *nfsclient.Client {
	t.Helper()
	c, err := nfsclient.DialFrom(gssWithin(t), from, n.addr)
	if err != nil {
		t.Fatalf("dial the node's NFS port from %v: %v", from, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// nlmRange is an nlm4_lock's file, owner and range.
type nlmRange struct {
	fh     []byte
	svid   uint32
	oh     string
	off, n uint64
}

func xdrWords(ws ...uint32) []byte {
	var b []byte
	for _, w := range ws {
		b = binary.BigEndian.AppendUint32(b, w)
	}
	return b
}

// lockArg is l's nlm4_lock from m, as RFC 1813 section 6.1.4 lays it out.
func (m *lockMgr) lockArg(l nlmRange) []byte {
	b := append(xdrOpaque([]byte(m.name)), xdrOpaque(l.fh)...)
	b = append(b, xdrOpaque([]byte(l.oh))...)
	b = append(b, xdrWords(l.svid)...)
	b = binary.BigEndian.AppendUint64(b, l.off)
	return binary.BigEndian.AppendUint64(b, l.n)
}

// do sends proc with args and answers the status after the echoed cookie.
func (m *lockMgr) do(t *testing.T, proc uint32, args []byte) uint32 {
	t.Helper()
	rep, err := m.c.Do(gssWithin(t), nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: proc, Cred: nfsclient.AuthSys(0, 0), Args: args})
	echo := xdrOpaque(nlmCookie)
	if err != nil || rep.Denied || rep.Stat != 0 || len(rep.Body) < len(echo)+4 {
		t.Fatalf("NLM procedure %d = %+v, %v; want an accepted reply carrying a status", proc, rep, err)
	}
	return binary.BigEndian.Uint32(rep.Body[len(echo):])
}

// lock sends an exclusive LOCK of l under NSM state 1, blocking and
// reclaiming as asked.
func (m *lockMgr) lock(t *testing.T, l nlmRange, block, reclaim bool) uint32 {
	t.Helper()
	b := func(v bool) uint32 {
		if v {
			return 1
		}
		return 0
	}
	args := append(xdrOpaque(nlmCookie), xdrWords(b(block), 1)...)
	args = append(args, m.lockArg(l)...)
	return m.do(t, nlmProcLock, append(args, xdrWords(b(reclaim), 1)...))
}

func (m *lockMgr) unlock(t *testing.T, l nlmRange) uint32 {
	t.Helper()
	return m.do(t, nlmProcUnlock, append(xdrOpaque(nlmCookie), m.lockArg(l)...))
}

// test sends an exclusive TEST of l.
func (m *lockMgr) test(t *testing.T, l nlmRange) uint32 {
	t.Helper()
	return m.do(t, nlmProcTest, append(append(xdrOpaque(nlmCookie), xdrWords(1)...), m.lockArg(l)...))
}

// calls is every call of prog's proc hh's service received.
func calls(hh *nfsclient.Host, service string, prog, proc uint32) []nfsclient.Received {
	var out []nfsclient.Received
	for _, c := range hh.Calls() {
		if c.Service == service && c.Prog == prog && c.Proc == proc {
			out = append(out, c)
		}
	}
	return out
}

// acked is a host's script acknowledging every grant NLM4_GRANTED, and
// answering every other call as a host does by default.
func acked(c nfsclient.Received) nfsclient.Action {
	if c.Service != nfsclient.ServiceNLM || c.Proc != nlmProcGrant {
		return nfsclient.Action{}
	}
	return nfsclient.Action{Results: append(xdrOpaque(nlmCookie), xdrWords(nlmStatGranted)...)}
}

// "§6.1 waiter lifetime", its hold, on the composed node: host B blocks on
// host A's lock, held 5 minutes on the node's clock, which paces open state,
// its leases included; at A's UNLOCK, B is sent NLMPROC4_GRANTED and holds
// the lock. The adapter on a node runs on the host's clock, so this catches
// a waiter dropped by open state's clock, not by a timer of the adapter's
// own: TestWaiterLifetimeRowResends, on the adapter's clock, catches that.
func TestWaiterLifetimeRowHoldOnTheNode(t *testing.T) {
	n := newNLMNode(t)
	hb := n.newHost(t, host(4), acked)
	a := n.lockMgr(t, host(2), "hostA")
	b := n.lockMgr(t, host(4), "hostB")
	l := nlmRange{fh: n.f, svid: 1, oh: "o", off: 0, n: 10}

	if s := a.lock(t, l, false, false); s != nlmStatGranted {
		t.Fatalf("A's LOCK answered %d, want NLM4_GRANTED", s)
	}
	if s := b.lock(t, l, true, false); s != nlmStatBlocked {
		t.Fatalf("B's blocking LOCK answered %d, want NLM4_BLOCKED", s)
	}
	for range 30 {
		n.h.Clock().Advance(10 * time.Second)
	}
	if got := calls(hb, nfsclient.ServiceNLM, wire.ProgNLM, nlmProcGrant); len(got) != 0 {
		t.Fatalf("B received %d grants while A held the lock, want none", len(got))
	}
	if s := a.unlock(t, l); s != nlmStatGranted {
		t.Fatalf("A's UNLOCK after 5 minutes answered %d, want NLM4_GRANTED", s)
	}
	if err := hb.Until(gssWithin(t), func() bool { return len(calls(hb, nfsclient.ServiceNLM, wire.ProgNLM, nlmProcGrant)) > 0 }); err != nil {
		t.Fatalf("B received no NLMPROC4_GRANTED after A's lock was held 5 minutes and released: %v", err)
	}
	if s := a.test(t, nlmRange{fh: n.f, svid: 2, oh: "p", off: 0, n: 10}); s != nlmStatDenied {
		t.Errorf("A's TEST after B's grant answered %d, want NLM4_DENIED: the lock is B's", s)
	}
}

// "§5.1 revoke across a restart", its NLM steps, on the composed node: host
// H's lock revoked by the administrator and taken by host B, the node
// restarted: B is sent SM_NOTIFY with the state the restart raised and H
// none; H's reclaim from its name and address is NLM4_DENIED in grace and
// after; and H's ordinary lock on a free range is granted under a new client
// record.
func TestRevokeAcrossARestartRowNLMSteps(t *testing.T) {
	n := newNLMNode(t)
	ctx := t.Context()
	hh := n.newHost(t, host(2), nil)
	hb := n.newHost(t, host(4), nil)
	h := n.lockMgr(t, host(2), "hostH")
	b := n.lockMgr(t, host(4), "hostB")
	l := nlmRange{fh: n.f, svid: 1, oh: "o", off: 0, n: 10}
	hName, err := protocol.NLMHostName([]byte("hostH"), host(2))
	if err != nil {
		t.Fatal(err)
	}
	record := func(what string) (vfs.ClientRecord, bool) {
		t.Helper()
		rec, found, _, err := n.h.Node().Service().ClientByName(ctx, rootCall(), vfs.ProtocolNLM, hName)
		if err != nil {
			t.Fatalf("H's record %s: %v", what, err)
		}
		return rec, found
	}

	if s := h.lock(t, l, false, false); s != nlmStatGranted {
		t.Fatalf("H's LOCK answered %d, want NLM4_GRANTED", s)
	}
	old, found := record("after its LOCK")
	if !found {
		t.Fatal("H has no record after its LOCK")
	}
	if err := n.h.Node().OpenState().Clients().Revoke(ctx, old.ID); err != nil {
		t.Fatalf("revoke H: %v", err)
	}
	if s := b.lock(t, l, false, false); s != nlmStatGranted {
		t.Fatalf("B's LOCK of H's revoked range answered %d, want NLM4_GRANTED", s)
	}

	n.restart(t)
	raised, err := n.h.Store().NSMState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := hb.Until(gssWithin(t), func() bool { return len(calls(hb, nfsclient.ServiceNSM, wire.ProgNSM, smProcNotify)) > 0 }); err != nil {
		t.Fatalf("B, which holds a lock, was sent no SM_NOTIFY after the restart: %v", err)
	}
	got := calls(hb, nfsclient.ServiceNSM, wire.ProgNSM, smProcNotify)[0]
	if st := binary.BigEndian.Uint32(got.Args[len(got.Args)-4:]); st != raised || raised == 0 {
		t.Errorf("B's SM_NOTIFY carried state %d, want the raised %d", st, raised)
	}
	// A bounded wait: no clock can show a notice's absence; B's notice,
	// sent by the same round, has arrived.
	time.Sleep(200 * time.Millisecond)
	if got := calls(hh, nfsclient.ServiceNSM, wire.ProgNSM, smProcNotify); len(got) != 0 {
		t.Errorf("H, revoked before the restart, was sent %d SM_NOTIFY, want none", len(got))
	}

	h = n.lockMgr(t, host(2), "hostH")
	b = n.lockMgr(t, host(4), "hostB")
	if s := h.lock(t, l, false, true); s != nlmStatDenied {
		t.Errorf("H's reclaim in grace answered %d, want NLM4_DENIED", s)
	}
	probe := nlmRange{fh: n.g, svid: 9, oh: "p", off: 0, n: 1}
	for i := 0; ; i++ {
		s := b.lock(t, probe, false, false)
		if s == nlmStatGranted {
			break
		}
		if s != nlmStatGrace || i == 30 {
			t.Fatalf("B's ordinary LOCK %v after the restart answered %d, want NLM4_DENIED_GRACE_PERIOD until the grace ends, then NLM4_GRANTED", time.Duration(i)*10*time.Second, s)
		}
		n.h.Clock().Advance(10 * time.Second)
	}
	if s := h.lock(t, l, false, true); s != nlmStatDenied {
		t.Errorf("H's reclaim after grace answered %d, want NLM4_DENIED", s)
	}
	if s := h.lock(t, nlmRange{fh: n.f, svid: 1, oh: "o", off: 100, n: 10}, false, false); s != nlmStatGranted {
		t.Fatalf("H's ordinary LOCK of a free range after grace answered %d, want NLM4_GRANTED", s)
	}
	if rec, found := record("after its new LOCK"); !found || rec.ID == old.ID {
		t.Errorf("H's lock after the restart is under record %d (found %v), want a new record, not the revoked %d", rec.ID, found, old.ID)
	}
	noticesEnded(t)
}

// noticesEnded waits for the notice table's round timer to end, which it
// does at its first round, on the host's clock, after the table empties, up
// to 10 s after B answered; the leak check would otherwise find it. It polls
// the goroutines themselves, with a backstop past that round.
func noticesEnded(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	buf := make([]byte, 1<<20)
	for strings.Contains(string(buf[:runtime.Stack(buf, true)]), "rpcclient.(*Notices).tick") {
		if time.Now().After(deadline) {
			t.Fatal("the notice table's timer still runs 15 s after every notice was answered")
		}
		time.Sleep(50 * time.Millisecond) // polls the timer's goroutine, which ends on the host's clock
	}
}
