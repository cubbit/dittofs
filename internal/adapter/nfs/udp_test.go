package nfs

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
)

// silence is how long a test waits for a reply that must not come. No clock
// can be injected into a socket, so the bounded wait is the assertion: a
// reply sent later than this passes unseen.
const silence = 500 * time.Millisecond

// udpHost is a host's lock manager over UDP: a socket from addr to the rig's
// UDP listener, sending as name.
func (g *nlmRig) udpHost(t *testing.T, addr netip.Addr, name string) *host {
	t.Helper()
	c, err := nfsclient.DialUDP(within(t), addr, g.udp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &host{c: c, name: name, uid: 100}
}

// null sends prog's NULL at vers by c.
func null(t *testing.T, c *nfsclient.Client, prog, vers uint32) (nfsclient.Reply, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), silence)
	defer cancel()
	return c.Do(ctx, nfsclient.Call{Prog: prog, Vers: vers})
}

// answered fails t unless prog's NULL at vers is an accepted success with no
// result.
func answered(t *testing.T, c *nfsclient.Client, what string, prog, vers uint32) {
	t.Helper()
	rep, err := null(t, c, prog, vers)
	if err != nil {
		t.Errorf("%s's NULL over UDP: %v, want a reply", what, err)
		return
	}
	if rep.Denied || rep.Stat != 0 || len(rep.Body) != 0 {
		t.Errorf("%s's NULL over UDP answered %+v, want an accepted success with no result", what, rep)
	}
}

// unanswered fails t if prog's NULL at vers gets any reply within silence.
func unanswered(t *testing.T, c *nfsclient.Client, what string, prog, vers uint32) {
	t.Helper()
	rep, err := null(t, c, prog, vers)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%s's NULL over UDP got %+v, %v; want no reply", what, rep, err)
	}
}

// Over UDP, NLM's and NSM's NULL and an NLM TEST are answered, from the
// address they were sent to, and NFS's and MOUNT's NULL get nothing, never
// PROG_UNAVAIL, nor an NFS call that does not decode GARBAGE_ARGS (R1, R2,
// R51, D14).
func TestUDPServesNLMAndNSMAlone(t *testing.T) {
	g := newNLMRig(t)
	if g.udp.Addr() != floating || g.udp.Port() == 0 {
		t.Fatalf("NLM over UDP is at %v, want a port on %v", g.udp, floating)
	}
	a := g.udpHost(t, addrA, "hostA")

	answered(t, a.c, "NLM", wire.ProgNLM, wire.VersNLM4)
	answered(t, a.c, "NSM", wire.ProgNSM, wire.VersNSM1)
	unanswered(t, a.c, "NFS", wire.ProgNFS, wire.VersNFS3)
	unanswered(t, a.c, "MOUNT", wire.ProgMount, wire.VersMount3)

	// An NFS call whose credential runs past the datagram, which over TCP is
	// answered GARBAGE_ARGS, gets nothing either.
	if err := a.c.Send(words(9, 0, 2, wire.ProgNFS, wire.VersNFS3, 0, authSys, 400)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), silence)
	defer cancel()
	if rec, err := a.c.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("an NFS call with a garbled credential over UDP got %x, %v; want no reply", rec, err)
	}

	if s, _ := a.test(t, lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 1}); s != nlmGrace {
		t.Errorf("TEST over UDP from an unknown host answered %d, want NLM4_DENIED_GRACE_PERIOD", s)
	}
}

// Under a range of NFSv4 alone, NLM and NSM are not served over UDP either:
// their NULLs get nothing, as NFS's does (R3).
func TestUDPUnderOnlyNFSv4ServesNothing(t *testing.T) {
	srv := serve(t, leakChecked(t), nfsSettings(only4))
	c, err := nfsclient.DialUDP(within(t), netip.Addr{}, srv.Addrs()[adapter.Socket{Service: "nlm", Network: "udp"}][0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	unanswered(t, c, "NLM", wire.ProgNLM, wire.VersNLM4)
	unanswered(t, c, "NSM", wire.ProgNSM, wire.VersNSM1)
	unanswered(t, c, "NFS", wire.ProgNFS, wire.VersNFS4)
}

// At a port the settings name, NLM and NSM over UDP are on the port TCP
// binds (R2).
func TestUDPIsOnTheTCPPort(t *testing.T) {
	at := netip.MustParseAddr("127.0.0.5")
	port := freePort(t, at)
	s := nfsSettings(allVersions)
	s.Addrs, s.Port = []netip.Addr{at}, port
	got := serve(t, leakChecked(t), s).Addrs()
	for _, k := range []adapter.Socket{{Service: "nfs", Network: "tcp"}, {Service: "nlm", Network: "udp"}, {Service: "nsm", Network: "udp"}} {
		if a := got[k]; len(a) != 1 || a[0] != netip.AddrPortFrom(at, port) {
			t.Errorf("%s over %s is at %v, want %v", k.Service, k.Network, a, netip.AddrPortFrom(at, port))
		}
	}
}

// freePort is a port the system picked on at for TCP and found free for UDP
// too, both closed again for the server to bind.
func freePort(t *testing.T, at netip.Addr) uint16 {
	t.Helper()
	l, err := net.Listen("tcp4", netip.AddrPortFrom(at, 0).String())
	if err != nil {
		t.Fatal(err)
	}
	ap := l.Addr().(*net.TCPAddr).AddrPort()
	pc, err := net.ListenPacket("udp4", ap.String())
	_ = l.Close()
	if err != nil {
		t.Fatal(err)
	}
	_ = pc.Close()
	return ap.Port()
}

// A LOCK datagram sent twice, as a retransmission, is granted twice and
// leaves the one lock held; an UNLOCK sent twice is granted twice and leaves
// none, so a duplicate is neither refused nor taken as a second owner (R58).
func TestDuplicatedNLMDatagramsLeaveOneDeliverysState(t *testing.T) {
	g := newNLMRig(t)
	a := g.udpHost(t, addrA, "hostA")
	p := g.probe(t)
	l := lk{fh: g.f, svid: 1, oh: "o", off: 0, n: 10}

	lockArgs := append(append(opaque(cookie), words(0, 1)...), a.nlm4Lock(l)...)
	twice(t, a, nlmLock, append(lockArgs, words(0, 1)...))
	if !held(t, p, l) {
		t.Fatal("the range is not held after the duplicated LOCK")
	}
	g.rec.Reset()

	twice(t, a, nlmUnlock, append(opaque(cookie), a.nlm4Lock(l)...))
	if held(t, p, l) {
		t.Error("the range is held after the duplicated UNLOCK")
	}
}

// twice sends proc's call twice under one XID, as a retransmission, before
// reading either reply, and fails t unless both are NLM4_GRANTED.
func twice(t *testing.T, h *host, proc uint32, args []byte) {
	t.Helper()
	b := nfsclient.Encode(77, nfsclient.Call{Prog: wire.ProgNLM, Vers: wire.VersNLM4, Proc: proc, Cred: nfsclient.AuthSys(h.uid, h.uid), Args: args})
	for range 2 {
		if err := h.c.Send(b); err != nil {
			t.Fatal(err)
		}
	}
	echo := opaque(cookie)
	for i := range 2 {
		rec, err := h.c.Read(within(t))
		if err != nil {
			t.Fatalf("procedure %d's reply %d: %v", proc, i+1, err)
		}
		rep, err := nfsclient.Decode(rec)
		if err != nil {
			t.Fatalf("procedure %d's reply %d: %v", proc, i+1, err)
		}
		if rep.XID != 77 || rep.Denied || rep.Stat != 0 || len(rep.Body) != len(echo)+4 || binary.BigEndian.Uint32(rep.Body[len(echo):]) != nlmGranted {
			t.Errorf("procedure %d's reply %d is %+v, want NLM4_GRANTED for XID 77", proc, i+1, rep)
		}
	}
}
