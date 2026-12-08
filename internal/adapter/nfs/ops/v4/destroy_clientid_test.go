package v4

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A client ID the service does not hold is NFS4ERR_STALE_CLIENTID, and no
// call that changes anything reaches the service.
func TestDestroyClientIDOfAnUnknownClient(t *testing.T) {
	s := newSeqNode(t, 1, false)

	got := s.member(
		t,
		opDestroyClientID,
		s.lone(s.call, new(protocol.Bound)),
		clientArg(s.cl+1),
		refuse,
	)
	if len(got) < headLen || status(got) != statusStaleClient {
		t.Errorf("answered %x, want status %d", got, statusStaleClient)
	}
}

// DESTROY_CLIENTID is the only operation of its COMPOUND, or follows a SEQUENCE
// alone: one after it is NFS4ERR_NOT_ONLY_OP, and one after a SEQUENCE of its
// own client is NFS4ERR_CLIENTID_BUSY, never NOT_ONLY_OP, with the client
// intact (RFC 8881 section 18.50.3).
func TestDestroyClientIDMustBeAlone(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := new(protocol.Bound)

	got := s.member(
		t,
		opDestroyClientID,
		s.behind(s.call, b),
		clientArg(s.cl),
		refuse,
	)
	wantStatus(t, got, statusNotOnlyOp)

	got = s.member(t, opDestroyClientID, s.named(s.call, b, s.sess), clientArg(s.cl), refuse)
	wantStatus(t, got, statusClientBusy)

	if _, err := s.rn.Mem.Record(t.Context(), s.call, s.cl); err != nil {
		t.Errorf("the client's record answered %v, want it held", err)
	}
}

// After a SEQUENCE of another client, DESTROY_CLIENTID is processed as it is
// alone: the client that holds no session here is destroyed (RFC 8881 section
// 18.50.3).
func TestDestroyClientIDAfterASequenceOfAnotherClient(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := s.bound(t, s.sess)

	got := s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	r := s.named(s.call, new(protocol.Bound), s.sess)
	r.Call.Client = s.cl + 1

	got = s.member(t, opDestroyClientID, r, clientArg(s.cl), destroys)
	wantStatus(t, got, statusOK)
}

// Under SP4_MACH_CRED only the machine that made the client destroys it:
// another principal, and the owner's call that does not prove the machine, are
// NFS4ERR_WRONG_CRED, with the client intact.
func TestDestroyClientIDUnderMachineCredentials(t *testing.T) {
	s := newSeqNode(t, 1, true)
	s.sessions.EndClient(s.cl)

	other := alice(t, s.rn)
	other.Identity.Protection = vfs.ProtectionIntegrity

	unproved := s.call
	unproved.Identity.Proof = vfs.ProofNone

	for who, call := range map[string]vfs.Call{"another principal": other, "no proof": unproved} {
		got := s.member(
			t,
			opDestroyClientID,
			s.lone(call, new(protocol.Bound)),
			clientArg(s.cl),
			refuse,
		)
		if len(got) < headLen || status(got) != statusWrongCred {
			t.Errorf("%s: answered %x, want status %d", who, got, statusWrongCred)
		}
	}

	if _, err := s.rn.Mem.Record(t.Context(), s.call, s.cl); err != nil {
		t.Errorf("the client's record answered %v, want it held", err)
	}
}

// A node that holds no session of the client while the service still lists it
// answers what the service does: the node's entry is not gone yet, so the
// client is busy (NFS4ERR_CLIENTID_BUSY), the service's own refusal passed on.
func TestDestroyClientIDPassesOnTheServicesBusy(t *testing.T) {
	s := newSeqNode(t, 1, false)
	s.sessions.EndClient(s.cl)

	got := s.member(
		t,
		opDestroyClientID,
		s.lone(s.call, new(protocol.Bound)),
		clientArg(s.cl),
		destroys,
	)
	wantStatus(t, got, statusClientBusy)
}

// A client that has sent EXCHANGE_ID but no CREATE_SESSION is held only as the
// node's proposal and holds nothing: DESTROY_CLIENTID drops it, NFS4_OK, and a
// second destroy finds neither record nor proposal, NFS4ERR_STALE_CLIENTID
// (RFC 8881 section 18.50.3).
func TestDestroyClientIDOfAnUnconfirmedClient(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	cl, _ := n.propose(t, plain(rn), "c1")

	lone := func() *core.Request {
		r := request(plain(rn), new(protocol.Bound))
		r.Level = core.NeedsNegotiated
		r.State.(*protocol.State).Sole = true

		return r
	}

	got := nfsharness.Member(t, rn, n.members, opDestroyClientID, lone(), clientArg(cl), refuse)
	wantStatus(t, got, statusOK)

	if _, ok := n.sessions.Confirm(cl); ok {
		t.Error("the proposal is held after DESTROY_CLIENTID, want it dropped")
	}

	got = nfsharness.Member(t, rn, n.members, opDestroyClientID, lone(), clientArg(cl), refuse)
	wantStatus(t, got, statusStaleClient)
}
