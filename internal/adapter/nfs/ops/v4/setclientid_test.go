package v4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The statuses of NFSv4.0 the tests read (RFC 7530 section 13.1), and the
// operation codes of its client operations, written out so no test reads them
// back from the code.
const (
	opSetClientIDNo = 35
	opConfirmNo     = 36
	opRenewNo       = 30
	callbackNetID   = "tcp"
	callbackAddr    = "127.0.0.1.8.1"
	otherAddr       = "10.0.0.9.8.1"
)

// verifier0 is the boot verifier of the golden SETCLIENTID, and boot1Minor0
// its boot under minor version 0.
var verifier0 = verifier1

// setArgs is SETCLIENTID4args as RFC 7530 section 16.33.2 lays it out, built
// by hand from words and opaques.
func setArgs(owner string, verifier [8]byte, netid, addr string, ident uint32) []byte {
	b := append([]byte(nil), verifier[:]...)
	b = append(b, opaque([]byte(owner))...)
	b = append(b, words(0x40000000)...)
	b = append(b, opaque([]byte(netid))...)
	b = append(b, opaque([]byte(addr))...)

	return append(b, words(ident)...)
}

// run sends args to the member op as call at minor version v, under e.
func (e *exchange) run(
	t *testing.T,
	call vfs.Call,
	v core.Version,
	op uint32,
	a []byte,
	x adaptertest.Expect,
) []byte {
	t.Helper()

	r := &core.Request{Call: call, Version: v, State: &protocol.State{}}

	return nfsharness.Member(t, e.rn, e.members, op, r, a, x)
}

// set sends args as call to SETCLIENTID, whose handler runs no mutating call.
func (e *exchange) set(t *testing.T, call vfs.Call, a []byte) []byte {
	t.Helper()

	return e.run(t, call, 0, opSetClientIDNo, a, adaptertest.Expect{})
}

// seed0 confirms owner as an NFSv4.0 client of call's principal, the record
// holding the callback netid and addr (none where netid is empty), and
// protected where protect is set.
func seed0(
	t *testing.T,
	rn *adaptertest.Runner,
	call vfs.Call,
	owner string,
	verifier [8]byte,
	netid, addr string,
	protect bool,
) vfs.ClientID {
	t.Helper()

	rec := wire.ClientRec{
		Kind: wire.ClientRecKindNFS4,
		NFS4: wire.ClientRecNFS4{Confirm: &wire.ClientRecConfirm{Verifier: [8]byte{9, 9}}},
	}

	if netid != "" {
		rec.NFS4.Callback = &wire.CBClient4{Program: 0x40000000, NetID: netid, Addr: addr, Ident: 7}
	}

	b, err := protocol.WriteRecord(rec)
	if err != nil {
		t.Fatal(err)
	}

	info := vfs.ClientInfo{
		Protocol: vfs.ProtocolNFSv4,
		Name:     []byte(owner),
		Boot:     bootOf(verifier, 0),
		Protect:  protect,
		Adapter:  b,
		Recovery: recoverRefusal,
	}

	p, err := rn.Mem.Propose(context.Background(), call, info)
	if err != nil {
		t.Fatalf("seed Propose: %v", err)
	}

	info.Proposal = &p

	id, _, err := rn.Mem.Connect(context.Background(), call, info, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("seed Connect: %v", err)
	}

	return id
}

// holdState gives client id, which call's principal owns, an open of a new
// file, so its client holds state.
func holdState(t *testing.T, rn *adaptertest.Runner, call vfs.Call, id vfs.ClientID) {
	t.Helper()

	f := newFile(t, rn, fmt.Sprintf("held-%d", id), regularFile)
	call.Client = id
	one := uint32(1)

	if _, err := rn.Mem.Open(t.Context(), call, vfs.OpenRequest{
		H: f, Disposition: vfs.OpenExisting, Access: vfs.ReadData,
		Owner: vfs.LockOwner{Client: id, Name: []byte("oo")}, Seqs: vfs.Seqs{Owner: &one},
	}); err != nil {
		t.Fatalf("the seeded client's Open: %v", err)
	}
}

// holds reports whether the node's table holds a proposal for any of the
// first sixteen client IDs, which every test's service hands out from.
func (e *exchange) holds() bool {
	for id := vfs.ClientID(1); id <= 16; id++ {
		if _, ok := e.sessions.Confirm(id); ok {
			return true
		}
	}

	return false
}

// inUseBody is the result of SETCLIENTID that is NFS4ERR_CLID_INUSE with the
// client_using address netid and addr, by hand (RFC 7530 section 16.33.3).
func inUseBody(netid, addr string) []byte {
	b := words(opSetClientIDNo, statusInUse)
	b = append(b, opaque([]byte(netid))...)

	return append(b, opaque([]byte(addr))...)
}

// A new owner is answered the client ID the service proposed and the adapter's
// confirm, byte for byte as RFC 7530 section 16.33.3 lays it out, and the
// proposal is held for SETCLIENTID_CONFIRM with the record the confirm will
// write: NFSv4.0's minor version, the callback of the arguments field by field,
// and the confirm; nothing was written (the member's one-call check).
func TestSetClientIDNewOwner(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)

	got := e.set(t, plain(rn), golden(t, "rfc-nfs4-setclientid-args"))
	wantStatus(t, got, statusOK)

	id := clientID(got)

	want := golden(t, "rfc-nfs4-setclientid-new")
	binary.BigEndian.PutUint64(want[offClientID:], uint64(id))

	if !bytes.Equal(got, want) {
		t.Errorf("the result is %x, want %x", got, want)
	}

	held, ok := e.sessions.Confirm(id)
	if !ok {
		t.Fatalf("the table holds no proposal for client %d", id)
	}

	rec, err := wire.DecodeClientRec(held.Info.Adapter)
	if err != nil {
		t.Fatal(err)
	}

	cb := rec.NFS4.Callback
	if cb == nil || *cb != (wire.CBClient4{
		Program: 0x40000000, NetID: callbackNetID, Addr: callbackAddr, Ident: 99,
	}) {
		t.Errorf("the held record's callback is %+v, want the arguments' field by field", cb)
	}

	if rec.NFS4.Confirm == nil || rec.NFS4.Confirm.Verifier != held.Confirm ||
		held.Confirm != [8]byte{1, 2, 3, 4, 5, 6, 7, 8} {
		t.Errorf(
			"the held record's confirm is %+v, want the reply's 0102030405060708",
			rec.NFS4.Confirm,
		)
	}

	if rec.NFS4.Minor != 0 || held.Minor != 0 {
		t.Errorf(
			"the held minor version is %d and the record's %d, want 0",
			held.Minor,
			rec.NFS4.Minor,
		)
	}

	if held.Info.Boot != boot1Minor0 {
		t.Errorf("the held Boot is %x, want %x", held.Info.Boot, boot1Minor0)
	}

	if held.Info.Recovery != recoverRefusal {
		t.Errorf("the held recovery kind is %v, want refusal", held.Info.Recovery)
	}

	if held.Info.Protect {
		t.Error("the held proposal is protected, want an NFSv4.0 client's never to be")
	}
}

// The recovery kind of an NFSv4.0 client is open state's refusal, by the
// name open state gives it.
func TestRecoverRefusalIsOpenStates(t *testing.T) {
	if got := recoverRefusal.String(); got != "refusal" {
		t.Errorf("recoverRefusal is named %q, want open state's \"refusal\"", got)
	}
}

// A confirmed owner that asks again, with its own verifier and principal, is
// answered its client ID again, and its record, callback included, is what it
// was: the new callback is written by the confirm alone.
func TestSetClientIDConfirmedKeepsItsRecord(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, "tcp", otherAddr, false)

	before, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil {
		t.Fatal(err)
	}

	got := e.set(t, plain(rn), golden(t, "rfc-nfs4-setclientid-args"))
	wantStatus(t, got, statusOK)

	if clientID(got) != id {
		t.Errorf("the client ID is %d, want the confirmed owner's %d", clientID(got), id)
	}

	after, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil || !bytes.Equal(after.Adapter, before.Adapter) {
		t.Errorf(
			"the record's bytes are %x, %v; want %x unchanged",
			after.Adapter,
			err,
			before.Adapter,
		)
	}
}

// An owner that comes back with a new verifier is answered a new client ID,
// and the old one keeps its record until the confirm.
func TestSetClientIDNewVerifierKeepsTheOldRecord(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier2, "tcp", otherAddr, false)

	got := e.set(t, plain(rn), golden(t, "rfc-nfs4-setclientid-args"))
	wantStatus(t, got, statusOK)

	if clientID(got) == id {
		t.Errorf("a new verifier was answered the old client ID %d", id)
	}

	if held, ok := e.sessions.Confirm(clientID(got)); !ok || held.Info.Boot != boot1Minor0 {
		t.Errorf("the table holds %+v, %v, want the new proposal", held, ok)
	}

	rec, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil || rec.Boot != bootOf(verifier2, 0) {
		t.Errorf("the old record is %+v, %v; want it kept with its boot", rec, err)
	}
}

// A name another principal holds while its client holds state is
// NFS4ERR_CLID_INUSE, whatever the verifier; one whose client holds none is
// proposed under a new client ID (RFC 7530 section 9.1.2).
func TestSetClientIDOtherPrincipal(t *testing.T) {
	for name, v := range map[string][8]byte{"same verifier": verifier0, "new verifier": verifier2} {
		t.Run(name, func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			e := newExchange(t, rn, 7)
			id := seed0(t, rn, plain(rn), "client-a", verifier0, "tcp", otherAddr, false)
			other := alice(t, rn)

			got := e.set(t, other, setArgs("client-a", v, callbackNetID, callbackAddr, 99))
			wantStatus(t, got, statusOK)

			if clientID(got) == id {
				t.Errorf("another principal was answered the stateless owner's client ID %d, want a new one", id)
			}

			holdState(t, rn, plain(rn), id)

			got = e.set(t, other, setArgs("client-a", v, callbackNetID, callbackAddr, 99))
			wantStatus(t, got, statusInUse)
		})
	}
}

// A name another principal confirmed passes to the caller when that client
// holds no state: SETCLIENTID answers a new client ID, and the caller's
// SETCLIENTID_CONFIRM confirms it, ending the old client ID (RFC 7530
// section 9.1.2).
func TestSetClientIDOtherPrincipalTakesANameHoldingNoState(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	old := seed0(t, rn, plain(rn), "client-a", verifier0, "tcp", otherAddr, false)
	other := alice(t, rn)

	got := n.set(t, other, setArgs("client-a", verifier0, callbackNetID, callbackAddr, 99))
	wantStatus(t, got, statusOK)

	id := clientID(got)
	if id == old {
		t.Fatalf("the other principal was answered the old client ID %d, want a new one", id)
	}

	confirm := [8]byte(got[offClientID+8 : offClientID+16])
	wantStatus(t, n.confirm(t, other, id, confirm, connects), statusOK)

	if _, err := rn.Mem.Record(t.Context(), plain(rn), old); !errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
		t.Errorf("the old client's record after the confirm: %v, want StaleClient", err)
	}

	cur, found, same, err := rn.Mem.ClientByName(t.Context(), other, vfs.ProtocolNFSv4, []byte("client-a"))
	if err != nil || !found || !same || cur.ID != id {
		t.Errorf("the name holds client %d (found %v, the caller's %v, %v), want %d of the caller", cur.ID, found, same, err, id)
	}
}

// A name whose client's lease has lapsed passes to another principal even
// while the client still holds an open, the state an NFSv4.0 client takes:
// SETCLIENTID answers a new client ID, not NFS4ERR_CLID_INUSE (RFC 21 section
// 3.5). The sweep that the lease's end wakes is refused the record's delete,
// so the call finds the old client known with its lease ended, not gone: the
// last check fails the test if the sweep did end the record.
func TestSetClientIDOtherPrincipalTakesALapsedName(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	old := seed0(t, rn, plain(rn), "client-a", verifier0, "tcp", otherAddr, false)
	holdState(t, rn, plain(rn), old)
	leaseRunOut(t, rn)

	got := e.set(t, alice(t, rn), setArgs("client-a", verifier0, callbackNetID, callbackAddr, 99))
	wantStatus(t, got, statusOK)

	if id := clientID(got); id == old {
		t.Errorf("the other principal was answered the lapsed client ID %d, want a new one", id)
	}

	if _, err := rn.Mem.Record(t.Context(), plain(rn), old); err != nil {
		t.Errorf("the lapsed client's record: %v, want it still known", err)
	}
}

// A protected owner whose client holds state is another principal to a caller
// that does not prove the machine credential, an AUTH_SYS one. It is answered
// NFS4ERR_CLID_INUSE for the owner's own verifier and for a new one, no
// proposal held, and the record as it was.
func TestSetClientIDProtectedOwner(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	owner := protected(rn, vfs.ProtectionIntegrity)
	id := seed0(t, rn, owner, "client-a", verifier0, "tcp", otherAddr, true)
	holdState(t, rn, owner, id)

	before, err := rn.Mem.Record(t.Context(), owner, id)
	if err != nil {
		t.Fatal(err)
	}

	for name, v := range map[string][8]byte{"same verifier": verifier0, "new verifier": verifier2} {
		got := e.set(t, plain(rn), setArgs("client-a", v, callbackNetID, callbackAddr, 99))
		wantStatus(t, got, statusInUse)

		if e.holds() {
			t.Errorf("%s: the table holds a proposal, want none", name)
		}
	}

	after, err := rn.Mem.Record(t.Context(), owner, id)
	if err != nil || !bytes.Equal(after.Adapter, before.Adapter) || after.Pending != nil {
		t.Errorf("the record is %+v, %v; want it unchanged with no proposal", after, err)
	}

	// The service refuses a protected name itself, so the handler's own check
	// is shown by a Propose that would answer stale: the refusal comes first,
	// and the armed fault is never reached. Called directly, since the
	// runner fails a request that leaves a fault armed.
	rn.Faults.Fail(vfs.OpPropose, &vfs.StateError{Kind: vfs.StateStaleClient})

	r := &core.Request{Call: plain(rn), State: &protocol.State{}}
	args := setClientIDArgs{
		Client:   clientOwner{Verifier: verifier2, OwnerID: []byte("client-a")},
		Callback: cbClient{Location: clientAddr{NetID: callbackNetID, Addr: callbackAddr}},
	}

	_, err = e.h.SetClientID(t.Context(), r, args)
	if !errors.Is(err, &vfs.StateError{Kind: vfs.StateClientInUse}) {
		t.Errorf("a protected owner proposed over answered %v, want CLID_INUSE, no Propose", err)
	}

	if ops := rn.Faults.Disarm(); len(ops) != 1 {
		t.Errorf("Propose of a protected owner was reached: faults left %v, want the one", ops)
	}
}

// The body of NFS4ERR_CLID_INUSE is a clientaddr4 (RFC 7530 section 16.33.3),
// compared with the bytes written by hand, the owner's client holding an open:
// the stored callback's netid and address where the owner is unprotected and
// another principal asks, and none where the owner is protected, whether the
// caller fails the machine proof or passes it, so another client's callback
// address is never read, or where the record holds no callback.
func TestSetClientIDInUseBody(t *testing.T) {
	proved := func(rn *adaptertest.Runner) vfs.Call {
		c := protected(rn, vfs.ProtectionIntegrity)
		c.Identity.Proof = vfs.ProofTicket

		return c
	}

	for name, c := range map[string]struct {
		seedAs  func(t *testing.T, rn *adaptertest.Runner) vfs.Call
		callAs  func(t *testing.T, rn *adaptertest.Runner) vfs.Call
		netid   string
		protect bool
		want    []byte
	}{
		"a protected owner, an AUTH_SYS caller": {
			seedAs:  func(t *testing.T, rn *adaptertest.Runner) vfs.Call { return proved(rn) },
			callAs:  func(t *testing.T, rn *adaptertest.Runner) vfs.Call { return plain(rn) },
			netid:   "tcp",
			protect: true,
			want:    inUseBody("", ""),
		},
		"an unprotected owner, another principal": {
			seedAs: func(t *testing.T, rn *adaptertest.Runner) vfs.Call { return plain(rn) },
			callAs: func(t *testing.T, rn *adaptertest.Runner) vfs.Call { return alice(t, rn) },
			netid:  "tcp",
			want:   inUseBody("tcp", otherAddr),
		},
		"a record with no callback": {
			seedAs: func(t *testing.T, rn *adaptertest.Runner) vfs.Call { return plain(rn) },
			callAs: func(t *testing.T, rn *adaptertest.Runner) vfs.Call { return alice(t, rn) },
			want:   inUseBody("", ""),
		},
		"a protected owner, another principal that proves the machine": {
			seedAs: func(t *testing.T, rn *adaptertest.Runner) vfs.Call {
				c := alice(t, rn)
				c.Identity.Protection = vfs.ProtectionIntegrity
				c.Identity.Proof = vfs.ProofTicket

				return c
			},
			callAs:  func(t *testing.T, rn *adaptertest.Runner) vfs.Call { return proved(rn) },
			netid:   "tcp",
			protect: true,
			want:    inUseBody("", ""),
		},
	} {
		t.Run(name, func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			e := newExchange(t, rn, 7)
			id := seed0(t, rn, c.seedAs(t, rn), "client-a", verifier0, c.netid, otherAddr, c.protect)
			holdState(t, rn, rn.Mem.Admin(), id)

			got := e.set(
				t,
				c.callAs(t, rn),
				setArgs("client-a", verifier0, "tcp", callbackAddr, 99),
			)
			if !bytes.Equal(got, c.want) {
				t.Errorf("the result is %x, want %x", got, c.want)
			}
		})
	}
}

// A caller that proves the machine credential and is the protected owner
// itself proposes as any owner does.
func TestSetClientIDProtectedOwnerItself(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	owner := protected(rn, vfs.ProtectionIntegrity)
	id := seed0(t, rn, owner, "client-a", verifier0, "tcp", otherAddr, true)

	got := e.set(t, owner, setArgs("client-a", verifier0, callbackNetID, callbackAddr, 99))
	wantStatus(t, got, statusOK)

	if clientID(got) != id {
		t.Errorf("the client ID is %d, want the owner's %d", clientID(got), id)
	}
}

// A name that changes hands between the read and the proposal is
// NFS4ERR_CLID_INUSE with the union's arm, an empty address.
func TestSetClientIDOwnerChangedHands(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	rn.Faults.Fail(vfs.OpPropose, &vfs.StateError{Kind: vfs.StateClientInUse})

	got := e.set(t, plain(rn), golden(t, "rfc-nfs4-setclientid-args"))
	if want := inUseBody("", ""); !bytes.Equal(got, want) {
		t.Errorf("the result is %x, want %x", got, want)
	}
}

// Every SETCLIENTID reads the owner with ClientByName before it proposes: a
// failure of that read is the answer, where a Propose alone would have
// succeeded.
func TestSetClientIDReadsTheOwnerFirst(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	rn.Faults.Fail(vfs.OpClientByName, &vfs.StateError{Kind: vfs.StateStaleClient})

	wantStatus(
		t,
		e.set(t, plain(rn), golden(t, "rfc-nfs4-setclientid-args")),
		statusStaleClient,
	)
}

// The name a proposal holds is the handler's own copy: the request's buffer
// is reused once the call returns (RFC 20 section 5.3).
func TestSetClientIDKeepsItsOwnName(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)
	a := golden(t, "rfc-nfs4-setclientid-args")

	got := e.set(t, plain(rn), a)
	wantStatus(t, got, statusOK)

	for i := range a {
		a[i] = 0xff
	}

	held, ok := e.sessions.Confirm(clientID(got))
	if !ok || string(held.Info.Name) != "client-a" {
		t.Errorf("the held name is %q, %v, want %q", held.Info.Name, ok, "client-a")
	}
}

// SETCLIENTID is an NFSv4.0 operation: its row serves minor version 0 alone,
// later ones answering its version refusal NFS4ERR_NOTSUPP
// (TestRetiredNFSv40OperationsAreNotSuppFromNFSv41), and has no role, so a
// draining node refuses it whole.
func TestSetClientIDMinorVersions(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)

	op := e.members.Ops[opSetClientIDNo]
	if op.Role != core.RoleNone || op.Versions != (core.Range{First: 0, Last: 0}) {
		t.Errorf("the row's role is %v and versions %v, want none and 0 alone", op.Role, op.Versions)
	}
}

// A SETCLIENTID with an empty co_ownerid is NFS4ERR_INVAL, as EXCHANGE_ID's is,
// and holds no proposal.
func TestSetClientIDEmptyOwner(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newExchange(t, rn, 7)

	got := e.set(t, plain(rn), setArgs("", verifier0, callbackNetID, callbackAddr, 99))
	wantStatus(t, got, statusInval)

	if e.holds() {
		t.Error("the table holds a proposal, want none")
	}
}
