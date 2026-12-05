package nfs

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// NSM version 1's procedures the tests below send and read (X/Open XNFS's
// status monitor protocol).
const (
	smMon    = 2
	smUnmon  = 3
	smNotify = 6
)

// sendBound is the bound on one notice's send, its GETPORT included.
const sendBound = 2 * time.Second

// ticks is a notice table's clock a test moves with Advance alone (kind 1):
// After's channel closes once Advance reaches its deadline.
type ticks struct {
	mu    sync.Mutex
	at    time.Duration
	waits []tickWait
}

type tickWait struct {
	due time.Duration
	ch  chan struct{}
}

func newTicks() *ticks { return &ticks{} }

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

// notify sends SM_NOTIFY naming name under state, whose result is void.
func (h *host) notify(t *testing.T, name string, state uint32) {
	t.Helper()
	rep, err := h.c.Do(within(t), nfsclient.Call{Prog: wire.ProgNSM, Vers: wire.VersNSM1, Proc: smNotify, Cred: nfsclient.AuthSys(h.uid, h.uid), Args: append(opaque([]byte(name)), words(state)...)})
	if err != nil {
		t.Fatalf("SM_NOTIFY: %v", err)
	}
	if rep.Denied || rep.Stat != 0 || len(rep.Body) != 0 {
		t.Fatalf("SM_NOTIFY answered %+v, want an accepted void", rep)
	}
}

// tell calls Revoked for a lost shard on an NLM host's callbacks value, the
// record's adapter bytes written by its codec naming the host at addr and
// the floating address, under state, and answers how long Revoked took.
func (g *nlmRig) tell(t *testing.T, addr netip.Addr, state uint32) time.Duration {
	t.Helper()
	rec, err := protocol.WriteRecord(wire.ClientRec{Kind: wire.ClientRecKindNLM, NLM: wire.ClientRecNLM{
		MonName: "host", Host: addr.AsSlice(), Server: floating.AsSlice(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()

	g.nlm.Callbacks(0, vfs.ProtocolNLM, 0).Revoked(t.Context(), vfs.Revocation{
		Reason:  vfs.RevokedShardState,
		Adapter: rec,
		State:   state,
	})
	return time.Since(at)
}

// notices is every SM_NOTIFY hh's NSM service received.
func notices(hh *nfsclient.Host) []nfsclient.Received {
	var out []nfsclient.Received
	for _, c := range hh.Calls() {
		if c.Service == nfsclient.ServiceNSM && c.Prog == wire.ProgNSM && c.Vers == wire.VersNSM1 && c.Proc == smNotify {
			out = append(out, c)
		}
	}
	return out
}

// statChge decodes a stat_chge: the name and the state.
func statChge(t *testing.T, b []byte) (string, uint32) {
	t.Helper()
	if len(b) < 4 {
		t.Fatalf("a stat_chge of %d bytes", len(b))
	}
	n := int(binary.BigEndian.Uint32(b))
	pad := (n + 3) &^ 3
	if len(b) != 4+pad+4 {
		t.Fatalf("a stat_chge of %d bytes naming %d", len(b), n)
	}
	return string(b[4 : 4+n]), binary.BigEndian.Uint32(b[4+pad:])
}

// silent is a host's script whose port mapper and NSM service read each call
// and never answer it.
func silent(c nfsclient.Received) nfsclient.Action {
	return nfsclient.Action{Silent: c.Service != nfsclient.ServiceNLM}
}

// A received SM_NOTIFY frees the host's locks only when it comes from the
// host's own address and carries a state other than the one it locked under:
// the same notice from another address frees nothing, and one under the
// host's own state keeps its record.
func TestAnSMNotifyEndsItsHostsClientOnlyFromItsAddress(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	p := g.probe(t)
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}
	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}

	p.notify(t, "hostA", 2)
	if !held(t, p, l) {
		t.Error("an SM_NOTIFY naming hostA from another address freed its lock")
	}
	a.notify(t, "hostA", 1)
	if !held(t, p, l) {
		t.Error("an SM_NOTIFY from hostA under the state it locked under freed its lock")
	}
	a.notify(t, "hostA", 2)
	if held(t, p, l) {
		t.Error("an SM_NOTIFY from hostA under a new state left its lock held")
	}
}

// An SM_NOTIFY naming a host that never locked here calls HostRestarted
// alone, which writes no record for it; one whose name is too long to be a
// host's is answered as one matching none, with no call.
func TestAnSMNotifyForAHostThatNeverLockedWritesNoRecord(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	if g.recorded(t, addrA, "ghost") {
		t.Fatal("ghost has a record before any call")
	}
	a.notify(t, "ghost", 3)
	g.expectOps(t, "SM_NOTIFY for a host with no record", vfs.OpHostRestarted)
	if g.recorded(t, addrA, "ghost") {
		t.Error("an SM_NOTIFY for a host with no record wrote one")
	}
	a.notify(t, strings.Repeat("x", 1010), 3)
	g.expectOps(t, "SM_NOTIFY naming 1,010 bytes")
}

// SM_MON and SM_UNMON are never served to a peer: each is PROC_UNAVAIL.
func TestSMMonAndSMUnmonArePROCUnavail(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	for _, proc := range []uint32{smMon, smUnmon} {
		rep, err := a.c.Do(within(t), nfsclient.Call{Prog: wire.ProgNSM, Vers: wire.VersNSM1, Proc: proc, Cred: nfsclient.AuthSys(a.uid, a.uid)})
		if err != nil {
			t.Fatalf("NSM procedure %d: %v", proc, err)
		}
		if rep.Denied || rep.Stat != wire.AcceptProcUnavail {
			t.Errorf("NSM procedure %d answered %+v, want PROC_UNAVAIL", proc, rep)
		}
	}
	g.expectOps(t, "SM_MON and SM_UNMON")
}

// A lost shard's Revoked has the host the record names sent one SM_NOTIFY by
// UDP from the floating address, naming that address in text form and
// carrying the state the revocation carries, after a GETPORT from there too.
func TestALostShardIsToldToTheHostFromTheFloatingAddress(t *testing.T) {
	g := newNLMRig(t)
	hh := g.newHost(t, addrA, nil)

	g.tell(t, addrA, 7)
	if err := hh.Until(within(t), func() bool { return len(notices(hh)) == 1 }); err != nil {
		t.Fatalf("the host received %d SM_NOTIFY, want 1: %v", len(notices(hh)), err)
	}
	n := notices(hh)[0]
	if n.Network != "udp" || n.From.Addr() != floating {
		t.Errorf("SM_NOTIFY came over %s from %v, want udp from the floating address %v", n.Network, n.From, floating)
	}
	if name, state := statChge(t, n.Args); name != floating.String() || state != 7 {
		t.Errorf("SM_NOTIFY named %q under state %d, want %q under 7", name, state, floating.String())
	}
	for _, c := range hh.Calls() {
		if c.Service == nfsclient.ServicePortmap && (c.From.Addr() != floating || c.Network != "tcp") {
			t.Errorf("GETPORT came over %s from %v, want tcp from the floating address", c.Network, c.From)
		}
	}
}

// Nine silent hosts, more than twice the four notice workers, then one that
// answers, are told of a lost shard in that order: each Revoked returns well
// inside one send's bound; while the first four sends wait, a TEST_MSG's
// result reaches its host before any of them ends; and the answering host is
// sent its notice within three send bounds, four sends at a time.
func TestSilentHostsHoldOnlyTheNoticeWorkers(t *testing.T) {
	g := newNLMRig(t)
	var quiet []*nfsclient.Host
	for i := range 9 {
		quiet = append(quiet, g.newHost(t, netip.AddrFrom4([4]byte{127, 0, 1, byte(i + 1)}), silent))
	}
	answers := g.newHost(t, netip.AddrFrom4([4]byte{127, 0, 1, 10}), nil)
	c := g.host(t, addrC, "hostC")
	hc := g.newHost(t, addrC, nil)

	start := time.Now()
	for _, hh := range append(quiet, answers) {
		if took := g.tell(t, hh.Addr, 1); took >= sendBound {
			t.Errorf("Revoked for %v returned after %v, want before its send's bound", hh.Addr, took)
		}
	}

	for _, hh := range quiet[:4] {
		if err := hh.Until(within(t), func() bool { return hh.Accepted(nfsclient.ServicePortmap) == 1 }); err != nil {
			t.Fatalf("host %v's port mapper was never reached: %v", hh.Addr, err)
		}
	}
	c.msg(t, nlmTestMsg, c.testMsgArgs("r1", lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 1}))
	awaitResult(t, hc, nlmTestRes)
	for _, hh := range quiet[:4] {
		if hh.Open() != 1 {
			t.Errorf("host %v's send ended before the TEST_RES reached its host", hh.Addr)
		}
	}

	// The bound is a socket deadline no clock drives, so this wait is the
	// assertion: three rounds of four sends, and a margin for a loaded host.
	ctx, cancel := context.WithDeadline(t.Context(), start.Add(3*sendBound+time.Second))
	defer cancel()
	if err := answers.Until(ctx, func() bool { return len(notices(answers)) == 1 }); err != nil {
		t.Errorf("the answering host behind nine silent ones had no notice %v after the reports, want within three send bounds", time.Since(start))
	}
}

// toldOnce waits for hh's first SM_NOTIFY and answers it, failing unless it
// is the one hh received, from the floating address naming that address.
func toldOnce(t *testing.T, hh *nfsclient.Host) uint32 {
	t.Helper()
	if err := hh.Until(within(t), func() bool { return len(notices(hh)) > 0 }); err != nil {
		t.Fatalf("the host received no SM_NOTIFY: %v", err)
	}
	got := notices(hh)
	if len(got) != 1 {
		t.Fatalf("the host received %d SM_NOTIFY, want 1", len(got))
	}
	name, state := statChge(t, got[0].Args)
	if got[0].From.Addr() != floating || name != floating.String() {
		t.Errorf("SM_NOTIFY came from %v naming %q, want from and naming the floating address %v", got[0].From, name, floating)
	}
	return state
}

// After the service restarts over its store, a host that held a lock is sent
// one SM_NOTIFY by the adapter started after, carrying the number the restart
// raised: the service holds its report until the adapter registers.
func TestARestartIsToldToAHostHoldingALock(t *testing.T) {
	g := newNLMRig(t)
	hh := g.newHost(t, addrA, nil)
	a := g.host(t, addrA, "hostA")
	if s := a.lock(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}

	g.restartService(t)
	raised, err := g.mem.Store.Store.NSMState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state := toldOnce(t, hh); state != raised || raised == 0 {
		t.Errorf("SM_NOTIFY carried state %d, want the raised %d", state, raised)
	}
}

// A host's own SM_NOTIFY, then its LOCK under the state the notice carried:
// the notice leaves the host no record, and the LOCK's record, the host's
// only one, holds the address the restart's SM_NOTIFY is sent to.
func TestARestartIsToldToTheRecordALockAfterANoticeMade(t *testing.T) {
	g := newNLMRig(t)
	hh := g.newHost(t, addrA, nil)
	a := g.host(t, addrA, "hostA")
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}
	if s := a.lock(t, l, 1, false); s != nlmGranted {
		t.Fatalf("LOCK answered %d, want NLM4_GRANTED", s)
	}
	a.notify(t, "hostA", 2)
	if g.recorded(t, addrA, "hostA") {
		t.Error("the host has a record between its SM_NOTIFY and its next LOCK")
	}
	if s := a.lock(t, l, 2, false); s != nlmGranted {
		t.Fatalf("LOCK under the notice's state answered %d, want NLM4_GRANTED", s)
	}

	g.restartService(t)
	raised, err := g.mem.Store.Store.NSMState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state := toldOnce(t, hh); state != raised || raised == 0 {
		t.Errorf("SM_NOTIFY carried state %d, want the raised %d", state, raised)
	}
	if !g.recorded(t, addrA, "hostA") {
		t.Error("the host has no record after the restart")
	}
}

// A Start whose notice registration fails returns the failure and leaves
// nothing serving: what core bound is released again.
func TestAStartWhoseNoticeRegistrationFailsServesNothing(t *testing.T) {
	d := leakChecked(t)
	faults := vfstest.Faults(d.VFS)
	faults.Fail(vfs.OpNoticeCallbacks, vfs.ErrIO)
	d.VFS = faults
	srv, err := New(d, nfsSettings(allVersions))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); !errors.Is(err, vfs.ErrIO) {
		t.Fatalf("Start with NoticeCallbacks failing: %v, want ErrIO", err)
	}
	if addrs := srv.Addrs(); len(addrs) != 0 {
		t.Errorf("after the failed Start the adapter still serves %v, want nothing bound", addrs)
	}
}
