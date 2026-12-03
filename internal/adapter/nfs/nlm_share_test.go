package nfs

import (
	"errors"
	"fmt"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// NLM's share procedures and the fsh4_mode and fsh4_access values the tests
// below send, written from RFC 1813 sections 6.1.4 and 6.2.
const (
	nlmShare   = 20
	nlmUnshare = 21

	denyNone  = 0 // fsm_DN
	denyWrite = 2 // fsm_DW
	accNone   = 0 // fsa_NONE
	accRead   = 1 // fsa_R
	accWrite  = 2 // fsa_W
	accRW     = 3 // fsa_RW

	nlmNoLocks = 2 // NLM4_DENIED_NOLOCKS
	nlmStaleFH = 7 // NLM4_STALE_FH
	nlmFailed  = 9 // NLM4_FAILED
)

// shareArgs is an nlm4_shareargs from h: the cookie, the nlm4_share of fh, oh,
// mode and access, and reclaim false.
func (h *host) shareArgs(fh []byte, oh string, mode, access uint32) []byte {
	return h.shareArgsReclaim(fh, oh, mode, access, false)
}

func (h *host) shareArgsReclaim(fh []byte, oh string, mode, access uint32, reclaim bool) []byte {
	b := opaque(cookie)
	b = append(b, opaque([]byte(h.name))...)
	b = append(b, opaque(fh)...)
	b = append(b, opaque([]byte(oh))...)
	return append(b, words(mode, access, boolWord(reclaim))...)
}

// shareCall sends SHARE or UNSHARE and answers its status, failing t unless
// the nlm4_shareres carries its sequence after it.
func (h *host) shareCall(t *testing.T, proc uint32, fh []byte, oh string, mode, access uint32) uint32 {
	t.Helper()
	s, rest := h.do(t, proc, h.shareArgs(fh, oh, mode, access))
	if len(rest) != 4 {
		t.Fatalf("procedure %d answered %x after its status, want the sequence word alone", proc, rest)
	}
	return s
}

func (h *host) share(t *testing.T, fh []byte, oh string, mode, access uint32) uint32 {
	t.Helper()
	return h.shareCall(t, nlmShare, fh, oh, mode, access)
}

func (h *host) unshare(t *testing.T, fh []byte, oh string, mode, access uint32) uint32 {
	t.Helper()
	return h.shareCall(t, nlmUnshare, fh, oh, mode, access)
}

// smb is a call of an SMB client connected on the rig's service, made on the
// service directly, as the SMB adapter makes its opens.
func (g *nlmRig) smb(t *testing.T) vfs.Call {
	t.Helper()
	var proto vfs.Protocol
	var recovery vfs.RecoveryKind
	if err := proto.UnmarshalText([]byte("smb")); err != nil {
		t.Fatal(err)
	}
	if err := recovery.UnmarshalText([]byte("reconnect")); err != nil {
		t.Fatal(err)
	}
	c := g.mem.Admin()
	c.Caps = vfs.SMBCaps
	c.Session = vfs.SessionRef{ID: 1}
	id, _, err := g.mem.Connect(t.Context(), c, vfs.ClientInfo{Protocol: proto, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: recovery}, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("the SMB client's Connect: %v", err)
	}
	c.Client = id
	return c
}

// smbOpen opens fh as c with access and deny, and closes it again when
// granted: it answers whether the open was granted, failing t on any refusal
// but a deny mode's.
func (g *nlmRig) smbOpen(t *testing.T, c vfs.Call, fh []byte, access, deny vfs.Access) bool {
	t.Helper()
	r, err := g.mem.Open(t.Context(), c, vfs.OpenRequest{H: fh, Disposition: vfs.OpenExisting, Access: access, Deny: deny})
	if errors.Is(err, vfs.ErrShareViolation) {
		return false
	}
	if err != nil {
		t.Fatalf("the SMB open: %v", err)
	}
	if _, err := g.mem.Close(t.Context(), c, r.Ref, vfs.Seqs{}); err != nil {
		t.Fatalf("the SMB close: %v", err)
	}
	return true
}

// A SHARE denying write refuses an SMB open for write and lets one for read
// through, and its UNSHARE lifts it. A repeated SHARE is one open, which one
// UNSHARE closes, and the host then keeps no record.
func TestAShareConflictsWithAnotherProtocolsDenyMode(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)

	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE denying write answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "SHARE", vfs.OpConnect, vfs.OpOpen)
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("the repeated SHARE answered %d, want NLM4_GRANTED", s)
	}
	if g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was granted against the SHARE denying write")
	}
	if !g.smbOpen(t, smb, g.f, vfs.ReadData, 0) {
		t.Error("an SMB open for read was refused by a SHARE denying only write")
	}
	g.rec.Reset()
	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNSHARE", vfs.OpClose)
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after the UNSHARE")
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("the host keeps a record after the UNSHARE of all it held")
	}
}

// A host's repeated SHARE under one oh is judged against the other opens
// alone, never its own, as NLM replies are not cached and a resent SHARE runs
// again: the same SHARE for read and write denying write, twice, and a SHARE
// for write after one for read denying write, are each granted, and the
// host's one open still denies write to an SMB open.
func TestAHostsRepeatedShareIsNotJudgedAgainstItsOwn(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)
	for _, c := range []struct {
		name         string
		fh           []byte
		first, again [2]uint32 // fsh4_mode, fsh4_access
	}{
		{"the same SHARE, resent", g.f, [2]uint32{denyWrite, accRW}, [2]uint32{denyWrite, accRW}},
		{"a SHARE for write after one for read denying write", g.g, [2]uint32{denyWrite, accRead}, [2]uint32{denyNone, accWrite}},
	} {
		if s := a.share(t, c.fh, "oh", c.first[0], c.first[1]); s != nlmGranted {
			t.Fatalf("%s: the first SHARE answered %d, want NLM4_GRANTED", c.name, s)
		}
		if s := a.share(t, c.fh, "oh", c.again[0], c.again[1]); s != nlmGranted {
			t.Errorf("%s: the second SHARE answered %d, want NLM4_GRANTED", c.name, s)
		}
		if g.smbOpen(t, smb, c.fh, vfs.WriteData, 0) {
			t.Errorf("%s: an SMB open for write was granted against the host's open denying write", c.name)
		}
	}
}

// An unknown host's SHARE refused by an SMB open denying write is
// NLM4_DENIED and leaves the host no record: it holds nothing.
func TestARefusedFirstShareWritesNoRecord(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)
	r, err := g.mem.Open(t.Context(), smb, vfs.OpenRequest{H: g.f, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Deny: vfs.WriteData})
	if err != nil {
		t.Fatalf("the SMB open denying write: %v", err)
	}
	if s := a.share(t, g.f, "oh", denyNone, accWrite); s != nlmDenied {
		t.Errorf("SHARE asking write against an SMB open denying write answered %d, want NLM4_DENIED", s)
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("a host's first SHARE, refused, left it a record")
	}
	if _, err := g.mem.Close(t.Context(), smb, r.Ref, vfs.Seqs{}); err != nil {
		t.Fatal(err)
	}
}

// An unknown host's first SHARE refused before open state, for a handle
// naming nothing or for the rights it asks, leaves the host no record.
func TestAFirstShareRefusedBeforeOpenStateWritesNoRecord(t *testing.T) {
	g := newNLMRig(t)
	if _, err := g.mem.Unlink(t.Context(), g.mem.Admin(), vfs.Target{H: g.mem.Store.Root}, []byte("g")); err != nil {
		t.Fatalf("unlink g: %v", err)
	}
	a := g.host(t, addrA, "hostA")
	if s := a.share(t, g.g, "oh", denyNone, accRead); s != nlmStaleFH {
		t.Errorf("SHARE of a removed file answered %d, want NLM4_STALE_FH", s)
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("a host's first SHARE, of a removed file, left it a record")
	}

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
	b := g.host(t, addrB, "hostB")
	b.uid = 1001
	if s := b.share(t, g.f, "oh", denyNone, accWrite); s != nlmFailed {
		t.Errorf("uid 1001's SHARE asking write of a file of mode 0644 answered %d, want NLM4_FAILED", s)
	}
	if g.recorded(t, addrB, "hostB") {
		t.Error("a host's first SHARE, refused its rights, left it a record")
	}
}

// A host's SHARE past its bound on opens is NLM4_DENIED_NOLOCKS and leaves
// no open, and an UNSHARE makes room for the next.
func TestAHostsSharesAreBounded(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)

	const bound = 256
	for i := range bound {
		if s := a.share(t, g.f, fmt.Sprint("oh", i), denyNone, accRead); s != nlmGranted {
			t.Fatalf("SHARE %d of %d answered %d, want NLM4_GRANTED", i+1, bound, s)
		}
	}
	if s := a.share(t, g.g, "past", denyWrite, accRead); s != nlmNoLocks {
		t.Fatalf("the SHARE past the host's %d answered %d, want NLM4_DENIED_NOLOCKS", bound, s)
	}
	if !g.smbOpen(t, smb, g.g, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused by the SHARE refused past the bound")
	}
	if s := a.unshare(t, g.f, "oh0", denyNone, accRead); s != nlmGranted {
		t.Fatalf("UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	if s := a.share(t, g.g, "past", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("the SHARE after an UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	if g.smbOpen(t, smb, g.g, vfs.WriteData, 0) {
		t.Error("an SMB open for write was granted against the SHARE denying write")
	}
}

// A second SHARE that the first denies, from another host, is NLM4_DENIED.
func TestASecondShareTheFirstDeniesIsDenied(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	b := g.host(t, addrB, "hostB")

	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("A's SHARE answered %d, want NLM4_GRANTED", s)
	}
	if s := b.share(t, g.f, "oh", denyNone, accWrite); s != nlmDenied {
		t.Errorf("B's SHARE asking write against A's denying it answered %d, want NLM4_DENIED", s)
	}
}

// A SHARE from a host that has locked nothing, then its LOCK under its real
// state: the LOCK adopts the record the SHARE made, so the deny mode is
// still held, and the UNSHARE after it lifts it through the share table,
// whose entry goes with it, so a repeated UNSHARE takes the miss's path.
func TestAShareOutlivesTheHostsFirstLock(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)

	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	if s := a.lock(t, lk{fh: g.g, svid: 1, oh: "o", off: 0, n: 10}, 7, false); s != nlmGranted {
		t.Fatalf("LOCK under state 7 answered %d, want NLM4_GRANTED", s)
	}
	if g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Fatal("an SMB open for write was granted after the host's first LOCK ended its SHARE")
	}
	g.rec.Reset()
	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNSHARE after the LOCK", vfs.OpClose)
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after the UNSHARE")
	}
	g.rec.Reset()
	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("a repeated UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "a repeated UNSHARE, its entry gone", vfs.OpOpen, vfs.OpClose)
}

// A FREE_ALL under a state other than the record's ends the host's share
// reservations with its record.
func TestAFreeAllEndsTheHostsShares(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)

	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	a.freeAll(t, "hostA", 3)
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after the host's FREE_ALL")
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("the host keeps a record after its FREE_ALL")
	}
}

// After the adapter is stopped and started over the same service, the
// host's UNSHARE, a miss in the new adapter's tables, finds the open its
// SHARE took through the service and closes it.
func TestAnUnshareAfterAnAdapterRestartLiftsTheDenyMode(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}

	g.restart(t)
	a = g.host(t, addrA, "hostA")
	if g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Fatal("an SMB open for write was granted after the adapter restart, before the UNSHARE")
	}
	g.rec.Reset()
	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("UNSHARE after the adapter restart answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNSHARE after the adapter restart", vfs.OpConnect, vfs.OpOpen, vfs.OpClose)
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after the UNSHARE through the restarted adapter")
	}
}

// A restart notice under the record's own state, here a FREE_ALL, keeps the
// record and the host's share table entry, so its UNSHARE after it closes
// the open through the entry.
func TestAnUnshareAfterANoticeUnderTheSameStateLiftsTheDenyMode(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	if s := a.lock(t, lk{fh: g.g, svid: 1, oh: "o", off: 0, n: 10}, 5, false); s != nlmGranted {
		t.Fatalf("LOCK under state 5 answered %d, want NLM4_GRANTED", s)
	}
	a.freeAll(t, "hostA", 5)
	if g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Fatal("an SMB open for write was granted after a FREE_ALL under the record's own state")
	}
	g.rec.Reset()
	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNSHARE after the notice", vfs.OpClose)
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after the UNSHARE")
	}
}

// An UNSHARE from a host with no record is NLM4_GRANTED with no call past
// the lookup, and writes no record.
func TestAnUnshareFromAnUnknownHostWritesNoRecord(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")

	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Errorf("UNSHARE from an unknown host answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNSHARE from an unknown host", vfs.OpConnect)
	if g.recorded(t, addrA, "hostA") {
		t.Error("UNSHARE from an unknown host wrote a record")
	}
}

// A reclaiming SHARE reaches the service as one: with no grace running it is
// refused NoGrace, NLM4_DENIED, where the same SHARE not reclaiming is granted.
func TestAReclaimingShareIsSentAsOne(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")

	if s, _ := a.do(t, nlmShare, a.shareArgsReclaim(g.f, "oh", denyWrite, accRead, true)); s != nlmDenied {
		t.Errorf("a reclaiming SHARE with no grace running answered %d, want NLM4_DENIED", s)
	}
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Errorf("the same SHARE not reclaiming answered %d, want NLM4_GRANTED", s)
	}
}

// A SHARE or UNSHARE with an empty oh is NLM4_FAILED and holds nothing: the
// file stays open to writers and the host keeps no record.
func TestAShareWithAnEmptyOwnerIsRefused(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)

	if s := a.share(t, g.f, "", denyWrite, accRead); s != nlmFailed {
		t.Errorf("SHARE with an empty oh answered %d, want NLM4_FAILED", s)
	}
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after a SHARE with an empty oh")
	}
	if g.recorded(t, addrA, "hostA") {
		t.Error("a SHARE with an empty oh left the host a record")
	}
	if s := a.unshare(t, g.f, "", denyWrite, accRead); s != nlmFailed {
		t.Errorf("UNSHARE with an empty oh answered %d, want NLM4_FAILED", s)
	}
}

// After an adapter restart, an UNSHARE whose own mode another client's later
// deny mode would refuse still closes the host's open: once the SMB client
// closes its own, the file is open to writers again.
func TestAnUnshareAfterARestartIsNotRefusedByAnotherDenyMode(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	r, err := g.mem.Open(t.Context(), smb, vfs.OpenRequest{H: g.f, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Deny: vfs.WriteData})
	if err != nil {
		t.Fatalf("the SMB open for read denying write: %v", err)
	}

	g.restart(t)
	a = g.host(t, addrA, "hostA")
	if s := a.unshare(t, g.f, "oh", denyWrite, accRW); s != nlmGranted {
		t.Fatalf("UNSHARE asking read and write against the SMB open denying write answered %d, want NLM4_GRANTED", s)
	}
	if _, err := g.mem.Close(t.Context(), smb, r.Ref, vfs.Seqs{}); err != nil {
		t.Fatalf("the SMB close: %v", err)
	}
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after the UNSHARE: the host's open denying write is still held")
	}
}

// A SHARE asking no access holds no deny mode, whatever fsh4_mode names: an
// SMB open for write is granted beside it.
func TestAShareOfNoAccessHoldsNoDenyMode(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)

	if s := a.share(t, g.f, "oh", denyWrite, accNone); s != nlmGranted {
		t.Fatalf("SHARE of fsa_NONE denying write answered %d, want NLM4_GRANTED", s)
	}
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused by a SHARE of fsa_NONE")
	}
}

// A host's later SHARE that arrives on another of the server's addresses
// writes that address into the host's record as the one its notices leave.
func TestALaterShareRewritesTheRecordsServerAddress(t *testing.T) {
	other := netip.MustParseAddr("127.0.0.6")
	g := newNLMRig(t)
	g.set.Addrs = []netip.Addr{floating, other}
	g.restart(t)
	var to netip.AddrPort
	for _, ap := range g.srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}] {
		if ap.Addr() == other {
			to = ap
		}
	}
	if !to.IsValid() {
		t.Fatalf("the adapter serves %v, want %v among them", g.srv.Addrs(), other)
	}
	a := g.host(t, addrA, "hostA")
	c, err := nfsclient.DialFrom(within(t), addrA, to)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	b := &host{c: c, name: "hostA", uid: 100}

	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE on %v answered %d, want NLM4_GRANTED", floating, s)
	}
	if s := b.share(t, g.g, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE on %v answered %d, want NLM4_GRANTED", other, s)
	}
	name, err := protocol.NLMHostName([]byte("hostA"), addrA)
	if err != nil {
		t.Fatal(err)
	}
	rec, found, _, err := g.mem.ClientByName(t.Context(), g.mem.Admin(), vfs.ProtocolNLM, name)
	if err != nil || !found {
		t.Fatalf("the host's record: found %v, %v; want it found", found, err)
	}
	got, err := wire.DecodeClientRec(rec.Adapter)
	if err != nil {
		t.Fatalf("the record's Adapter bytes: %v", err)
	}
	if netip.AddrFrom4([4]byte(got.NLM.Server)) != other {
		t.Errorf("the record's server address is %v after a SHARE on %v, want %v", got.NLM.Server, other, other)
	}
}

// An UNSHARE whose Close fails keeps the share table's entry, so its resend
// closes the open through the entry, with no Open of its own.
func TestAnUnshareWhoseCloseFailsKeepsTheEntry(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	smb := g.smb(t)
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	g.faults.Fail(vfs.OpClose, vfs.ErrDelay)
	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGrace {
		t.Fatalf("UNSHARE whose Close is delayed answered %d, want NLM4_DENIED_GRACE_PERIOD", s)
	}
	g.rec.Reset()
	if s := a.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("the resent UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "the resent UNSHARE", vfs.OpClose)
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after the resent UNSHARE")
	}
}

// Two copies of one UNSHARE, the first held at its Close while the second
// closes the open: the first's Close then finds the open gone, and it is
// answered NLM4_GRANTED, as an UNSHARE with nothing left to close is.
func TestAnUnshareWhoseOpenAnotherCopyClosedIsGranted(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	a2 := g.host(t, addrA, "hostA")
	smb := g.smb(t)
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	hold := g.faults.Hold(vfs.OpClose)
	answered := make(chan uint32, 1)
	go func() { answered <- a.unshare(t, g.f, "oh", denyWrite, accRead) }()
	select {
	case <-hold.Reached():
	case <-within(t).Done():
		t.Fatal("the first UNSHARE never reached Close")
	}
	if s := a2.unshare(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("the second UNSHARE answered %d, want NLM4_GRANTED", s)
	}
	hold.Release()
	if s := <-answered; s != nlmGranted {
		t.Fatalf("the first UNSHARE, whose open the second closed, answered %d, want NLM4_GRANTED", s)
	}
	if !g.smbOpen(t, smb, g.f, vfs.WriteData, 0) {
		t.Error("an SMB open for write was refused after both UNSHAREs")
	}
}

// A SHARE after the host's LOCK under its real state connects under state
// 0 and finds the same client, so the host's entry keeps the LOCK's state:
// a FREE_ALL under it ends nothing and keeps the entry, and the UNLOCK after
// it needs no Connect.
func TestAShareKeepsTheHostEntrysLockState(t *testing.T) {
	g := newNLMRig(t)
	a := g.host(t, addrA, "hostA")
	l := lk{fh: g.g, svid: 1, oh: "o", off: 0, n: 10}
	if s := a.lock(t, l, 7, false); s != nlmGranted {
		t.Fatalf("LOCK under state 7 answered %d, want NLM4_GRANTED", s)
	}
	if s := a.share(t, g.f, "oh", denyWrite, accRead); s != nlmGranted {
		t.Fatalf("SHARE answered %d, want NLM4_GRANTED", s)
	}
	a.freeAll(t, "hostA", 7)
	g.rec.Reset()
	if s := a.unlock(t, l); s != nlmGranted {
		t.Fatalf("UNLOCK answered %d, want NLM4_GRANTED", s)
	}
	g.expectOps(t, "UNLOCK after a FREE_ALL under the LOCK's state", vfs.OpUnlock)
}
