package v4

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// confirmArgs is SETCLIENTID_CONFIRM4args as RFC 7530 section 16.34.2 lays it
// out: the client ID, then the 8 confirm bytes with no length word.
func confirmArgs(id vfs.ClientID, confirm [8]byte) []byte {
	return append(binary.BigEndian.AppendUint64(nil, uint64(id)), confirm[:]...)
}

// replyConfirm is the confirm of the reply of a first SETCLIENTID of the
// tests' counter.
var replyConfirm = [8]byte{1, 2, 3, 4, 5, 6, 7, 8}

// connects is a confirm whose one mutating call is Connect.
var connects = adaptertest.Expect{Call: vfs.OpConnect}

// confirm sends SETCLIENTID_CONFIRM as call, to a node of NFSv4.0.
func (e *exchange) confirm(
	t *testing.T,
	call vfs.Call,
	id vfs.ClientID,
	confirm [8]byte,
	x adaptertest.Expect,
) []byte {
	t.Helper()

	return e.run(t, call, 0, opConfirmNo, confirmArgs(id, confirm), x)
}

// proposed is SETCLIENTID of the golden arguments as call, and the client ID
// it answered.
func (e *exchange) proposed(t *testing.T, call vfs.Call) vfs.ClientID {
	t.Helper()

	got := e.set(t, call, golden(t, "rfc-nfs4-setclientid-args"))
	wantStatus(t, got, statusOK)

	return clientID(got)
}

// A confirm of what SETCLIENTID answered writes the record the proposal held,
// in one Connect: NFSv4.0's minor version, the callback and the confirm the
// reply carried, the boot of the verifier under minor version 0, and open
// state's refusal as its recovery kind. The proposal is spent.
func TestSetClientIDConfirmWritesTheRecord(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))

	got := n.confirm(t, plain(rn), id, replyConfirm, connects)
	if want := words(opConfirmNo, statusOK); !bytes.Equal(got, want) {
		t.Fatalf("the result is %x, want %x", got, want)
	}

	rec, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil {
		t.Fatalf("the service holds no record of client %d: %v", id, err)
	}

	if rec.Boot != boot1Minor0 {
		t.Errorf("the record's Boot is %x, want %x", rec.Boot, boot1Minor0)
	}

	if rec.Recovery != recoverRefusal {
		t.Errorf("the record's recovery kind is %v, want refusal", rec.Recovery)
	}

	if rec.Protect {
		t.Error("the record is protected, want an NFSv4.0 client's never to be")
	}

	if string(rec.Name) != "client-a" {
		t.Errorf("the record's name is %q, want the arguments' \"client-a\"", rec.Name)
	}

	body, err := wire.DecodeClientRec(rec.Adapter)
	if err != nil {
		t.Fatal(err)
	}

	cb := body.NFS4.Callback
	if cb == nil || *cb != (wire.CBClient4{
		Program: 0x40000000, NetID: callbackNetID, Addr: callbackAddr, Ident: 99,
	}) {
		t.Errorf("the record's callback is %+v, want the arguments' field by field", cb)
	}

	if body.NFS4.Minor != 0 || body.NFS4.Confirm == nil ||
		body.NFS4.Confirm.Verifier != replyConfirm {
		t.Errorf("the record's body is %+v, want minor 0 and the reply's confirm", body.NFS4)
	}

	if _, ok := n.sessions.Confirm(id); ok {
		t.Error("the table still holds the proposal after the confirm")
	}
}

// A confirm sent again after it was answered is answered again, NFS4_OK, with
// no write: the record holds the confirm.
func TestSetClientIDConfirmRepeated(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)
	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{}), statusOK)

	// The same confirm from another node, which never held the proposal.
	other := newNode(t, rn, 8)
	wantStatus(t, other.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{}), statusOK)
}

// A confirm that is not the one the proposal holds is NFS4ERR_STALE_CLIENTID
// and writes nothing, with the proposal kept for the right confirm.
func TestSetClientIDConfirmWrongVerifier(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))

	wantStatus(t, n.confirm(t, plain(rn), id, [8]byte{9}, adaptertest.Expect{}), statusStaleClient)

	if !n.holds() {
		t.Error("the proposal is gone after a wrong confirm, want it kept")
	}

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)
}

// A confirm sent to a node that holds no proposal for it, for a client ID no
// record has, is stale.
func TestSetClientIDConfirmOtherNode(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))

	other := newNode(t, rn, 8)
	wantStatus(
		t,
		other.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{}),
		statusStaleClient,
	)
}

// A confirm that comes a lease after the proposal is stale: the proposal
// ended with its lease, on the table's clock.
func TestSetClientIDConfirmLate(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	clk := &clock{}
	n.withClock(clk)
	id := n.proposed(t, plain(rn))

	clk.advance(91 * time.Second)
	wantStatus(
		t,
		n.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{}),
		statusStaleClient,
	)
}

// A principal other than the proposal's owner is refused its name with
// NFS4ERR_CLID_INUSE, after one Connect the service refused, and the proposal
// stays for its owner.
func TestSetClientIDConfirmOtherPrincipal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	other := alice(t, rn)
	id := n.proposed(t, plain(rn))

	wantStatus(t, n.confirm(t, other, id, replyConfirm, connects), statusInUse)

	if !n.holds() {
		t.Error("the proposal is gone after another principal's confirm, want it kept")
	}

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)
}

// The confirm checks the old client again: one that took state after another
// principal's SETCLIENTID was answered a new client ID keeps its name, and the
// other's SETCLIENTID_CONFIRM is NFS4ERR_CLID_INUSE, after one Connect the
// service refused. The proposal stays in the node and in the service, so the
// same confirm again is refused the same way, not NFS4ERR_STALE_CLIENTID, and
// the old client stays known (RFC 21 section 3.5).
func TestSetClientIDConfirmRechecksTheOldClient(t *testing.T) {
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

	holdState(t, rn, plain(rn), old)

	confirm := [8]byte(got[offClientID+wire.XDRHyper : offClientID+2*wire.XDRHyper])
	wantStatus(t, n.confirm(t, other, id, confirm, connects), statusInUse)

	if !n.holds() {
		t.Error("the node's proposal is gone after a refused confirm, want it kept")
	}

	wantStatus(t, n.confirm(t, other, id, confirm, connects), statusInUse)

	if _, err := rn.Mem.Record(t.Context(), plain(rn), old); err != nil {
		t.Errorf("the old client's record after the refused confirms: %v, want it kept", err)
	}
}

// A repeat from a principal other than the record's owner is
// NFS4ERR_CLID_INUSE, with no write.
func TestSetClientIDConfirmRepeatedOtherPrincipal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	other := alice(t, rn)
	id := n.proposed(t, plain(rn))

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)
	wantStatus(t, n.confirm(t, other, id, replyConfirm, adaptertest.Expect{}), statusInUse)
}

// A repeat of a client whose name no confirmed record holds, or one a client
// of another ID holds, is stale as RENEW is, not CLID_INUSE.
func TestSetClientIDConfirmRepeatedOfAReplacedName(t *testing.T) {
	for name, found := range map[string]bool{"no record": false, "another client's": true} {
		t.Run(name, func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			n := newNode(t, rn, 7)
			id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)
			rn.Faults.AnswerClientByName(found, true)

			wantStatus(
				t,
				n.confirm(t, plain(rn), id, [8]byte{9, 9}, adaptertest.Expect{}),
				statusStaleClient,
			)
		})
	}
}

// A confirm naming the client ID of an NLM record is stale, not a server
// fault from reading adapter bytes it does not hold.
func TestSetClientIDConfirmNamingAnNLMRecord(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := seedNLM(t, rn, plain(rn))

	got := n.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{})
	wantStatus(t, got, statusStaleClient)
}

// A repeat that names the record's confirm of another verifier is stale.
func TestSetClientIDConfirmRepeatedOtherVerifier(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)

	wantStatus(t, n.confirm(t, plain(rn), id, [8]byte{9, 9}, adaptertest.Expect{}), statusOK)
	wantStatus(
		t,
		n.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{}),
		statusStaleClient,
	)
}

// The client ID of an NFSv4.1 client is not a confirmable NFSv4.0 one: its
// record has the minor version 1, so a confirm of it is stale, and writes
// nothing, even where the record holds the very confirm the request carries.
func TestSetClientIDConfirmNFSv41ClientID(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)

	b, err := wire.AppendClientRec(nil, &wire.ClientRec{
		Kind: wire.ClientRecKindNFS4,
		NFS4: wire.ClientRecNFS4{
			Minor:      1,
			SessionSeq: 1,
			Confirm:    &wire.ClientRecConfirm{Verifier: replyConfirm},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	id := seed(t, rn, plain(rn), "client-b", boot2Minor1, b)

	wantStatus(
		t,
		n.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{}),
		statusStaleClient,
	)
}

// A client that ended between SETCLIENTID and its confirm costs one Connect:
// the answer is stale, the proposal is spent, and a resend is stale with no
// call.
func TestSetClientIDConfirmEndedBeforeConfirm(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))

	rn.Faults.Fail(vfs.OpConnect, &vfs.StateError{Kind: vfs.StateStaleClient})
	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusStaleClient)

	if n.holds() {
		t.Error("the proposal is held after STALE_CLIENTID, want it dropped")
	}

	wantStatus(
		t,
		n.confirm(t, plain(rn), id, replyConfirm, adaptertest.Expect{}),
		statusStaleClient,
	)
}

// A Connect the service delays is no end of the proposal: the answer is the
// delay and the resend confirms.
func TestSetClientIDConfirmDelayKeepsTheProposal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))

	rn.Faults.Fail(vfs.OpConnect, &vfs.Delay{Cause: vfs.DelayResources})
	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusDelay)

	if !n.holds() {
		t.Error("the proposal is gone after a delay, want it kept")
	}

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)
}

// An owner confirmed already that asks again with a new callback has it
// written by the confirm, and by nothing before.
func TestSetClientIDConfirmWritesTheNewCallback(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, otherAddr, false)

	if got := n.proposed(t, plain(rn)); got != id {
		t.Fatalf("SETCLIENTID answered client %d, want the confirmed owner's %d", got, id)
	}

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)

	rec, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil {
		t.Fatal(err)
	}

	body, err := wire.DecodeClientRec(rec.Adapter)
	if err != nil {
		t.Fatal(err)
	}

	if cb := body.NFS4.Callback; cb == nil || cb.Addr != callbackAddr {
		t.Errorf("the record's callback is %+v, want the new address %s", cb, callbackAddr)
	}
}

// raceAddr is the callback address of the second proposal of the race test.
const raceAddr = "10.0.0.7.8.1"

// afterConnect is the service with its Connect held after the real one
// returned: the window a second SETCLIENTID of the same owner fits in, between
// a confirm's write and its drop of the proposal it read.
type afterConnect struct {
	vfs.Service

	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (a *afterConnect) Connect(
	ctx context.Context,
	c vfs.Call,
	info vfs.ClientInfo,
	cb vfs.Callbacks,
) (vfs.ClientID, uint64, error) {
	id, gen, err := a.Service.Connect(ctx, c, info, cb)

	a.once.Do(func() {
		close(a.reached)
		<-a.release
	})

	return id, gen, err
}

// An owner confirmed already that asks again, while its confirm is between
// the write of the first proposal and the drop of it, keeps the second
// proposal: the first confirm drops only the proposal it read, and the second
// is answered NFS4_OK by its own confirm, with its callback written.
func TestSetClientIDConfirmKeepsARacingProposal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, otherAddr, false)

	if got := n.proposed(t, plain(rn)); got != id {
		t.Fatalf("SETCLIENTID answered client %d, want the confirmed owner's %d", got, id)
	}

	held := &afterConnect{
		Service: rn.Rec,
		reached: make(chan struct{}),
		release: make(chan struct{}),
	}
	n.h.VFS = held

	// The first confirm is called without the runner, whose every request
	// resets the service's record of calls and so would wipe this one's.
	r := &core.Request{Call: plain(rn), Version: 0, State: &protocol.State{}}

	inv, _, err := n.members.Ops[opConfirmNo].Decode(confirmArgs(id, replyConfirm), r.Version)
	if err != nil {
		t.Fatal(err)
	}

	if err := inv.Resolve(r); err != nil {
		t.Fatal(err)
	}

	first := make(chan error)

	go func() {
		first <- inv.Call(t.Context(), r)
	}()

	<-held.reached

	second := n.set(t, plain(rn), setArgs("client-a", verifier0, callbackNetID, raceAddr, 55))
	wantStatus(t, second, statusOK)

	if got := clientID(second); got != id {
		t.Fatalf("the second SETCLIENTID answered client %d, want the same owner's %d", got, id)
	}

	var confirm [8]byte

	copy(confirm[:], second[offClientID+8:])
	close(held.release)

	if err := <-first; err != nil {
		t.Fatalf("the first confirm answered %v, want NFS4_OK", err)
	}

	p, ok := n.sessions.Confirm(id)
	if !ok {
		t.Fatal("the table holds no proposal after the first confirm, want the second one")
	}

	if p.Confirm != confirm {
		t.Fatalf("the held proposal's confirm is %x, want the second's %x", p.Confirm, confirm)
	}

	wantStatus(t, n.confirm(t, plain(rn), id, confirm, connects), statusOK)

	rec, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil {
		t.Fatal(err)
	}

	body, err := wire.DecodeClientRec(rec.Adapter)
	if err != nil {
		t.Fatal(err)
	}

	if cb := body.NFS4.Callback; cb == nil || cb.Addr != raceAddr {
		t.Errorf("the record's callback is %+v, want the second proposal's %s", cb, raceAddr)
	}
}

// A client confirmed by SETCLIENTID and one confirmed by EXCHANGE_ID, of the
// same name and verifier, are the reboot of one another: EXCHANGE_ID is given
// a new client, not the NFSv4.0 one.
func TestSetClientIDConfirmThenExchangeIDIsAReboot(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))
	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)

	got := n.do(t, plain(rn), args("client-a", verifier0, 0, spNone()))
	wantStatus(t, got, statusOK)

	if clientID(got) == id {
		t.Errorf("EXCHANGE_ID answered the NFSv4.0 client's ID %d, want a new client", id)
	}
}

// A SETCLIENTID of the name an NFSv4.1 client confirmed is the reboot of that
// client, the reverse of the test above: a new client ID, whose confirm ends
// the old one.
func TestSetClientIDConfirmThenAnExchangeIDClientIsAReboot(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	old := seed(t, rn, plain(rn), "client-a", bootOf(verifier0, 1), recBytes(t, 1, 1))

	got := n.set(t, plain(rn), setArgs("client-a", verifier0, callbackNetID, callbackAddr, 7))
	wantStatus(t, got, statusOK)

	id := clientID(got)
	if id == old {
		t.Fatalf("SETCLIENTID answered the NFSv4.1 client's ID %d, want a new client", old)
	}

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)
	// RENEW of a 4.1 record is stale with or without the reboot, so the
	// confirm's end of the old client is read from the record itself.
	if _, err := rn.Mem.Record(t.Context(), plain(rn), old); err == nil {
		t.Fatalf("the NFSv4.1 client %d is still held after the confirm of its name", old)
	}
}

// Ten thousand proposals under a random source are each given a confirm of
// their own, which confirms its own client.
func TestSetClientIDConfirmsAreDistinct(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	n.sessions = protocol.NewSessions(adaptertest.Budgets(), &clock{}, rand.NewChaCha8([32]byte{1}))
	n.h.Sessions = n.sessions

	seen := make(map[[8]byte]bool)

	for i := range 10000 {
		var v [8]byte
		binary.BigEndian.PutUint64(v[:], uint64(i)+1)

		got := n.set(t, plain(rn), setArgs(fmt.Sprint("c", i), v, callbackNetID, callbackAddr, 1))
		wantStatus(t, got, statusOK)

		var c [8]byte
		copy(c[:], got[offClientID+8:])

		if seen[c] {
			t.Fatalf("confirm %x was given twice, the second time at proposal %d", c, i)
		}

		seen[c] = true

		wantStatus(t, n.confirm(t, plain(rn), clientID(got), c, connects), statusOK)
	}
}

// One client ID and one verifier, asked ten thousand times with no confirm in
// between, are each given a confirm of their own: a confirm worked out from
// the client ID or the verifier would be given twice, and anyone who knew the
// two could confirm a client that is not theirs.
func TestSetClientIDConfirmIsDrawnOnEveryCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	n.sessions = protocol.NewSessions(adaptertest.Budgets(), &clock{}, rand.NewChaCha8([32]byte{2}))
	n.h.Sessions = n.sessions

	seen := make(map[[8]byte]bool)
	a := setArgs("client-a", verifier0, callbackNetID, callbackAddr, 1)

	for i := range 10000 {
		got := n.set(t, plain(rn), a)
		wantStatus(t, got, statusOK)

		var c [8]byte
		copy(c[:], got[offClientID+8:])

		if seen[c] {
			t.Fatalf("confirm %x was given twice, the second time at call %d", c, i)
		}

		seen[c] = true
	}
}

// A confirm that names a client ID EXCHANGE_ID proposed and holds, with the
// confirm that proposal carries, is NFS4ERR_STALE_CLIENTID, writes nothing and
// leaves the proposal for the CREATE_SESSION that confirms it.
func TestSetClientIDConfirmOfAnExchangeIDProposal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)

	got := n.do(t, plain(rn), args("client-a", verifier0, 0, spNone()))
	wantStatus(t, got, statusOK)

	id := clientID(got)

	held, ok := n.sessions.Confirm(id)
	if !ok || held.Minor != 1 {
		t.Fatalf("EXCHANGE_ID holds %+v (held %v), want a proposal of minor version 1", held, ok)
	}

	wantStatus(
		t,
		n.confirm(t, plain(rn), id, held.Confirm, adaptertest.Expect{}),
		statusStaleClient,
	)

	if _, ok := n.sessions.Confirm(id); !ok {
		t.Error("the proposal of EXCHANGE_ID is gone after a SETCLIENTID_CONFIRM, want it kept")
	}
}

// A confirm whose proposal the table still holds, for a client the service
// connected already (two confirms of one proposal raced), is answered by the
// record: NFS4_OK, after the one Connect the service answered stale, with the
// proposal dropped and nothing written twice.
func TestSetClientIDConfirmReadsBackAConnectedClient(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))

	held, ok := n.sessions.Confirm(id)
	if !ok {
		t.Fatal("the table holds no proposal after SETCLIENTID")
	}

	info := held.Info
	info.Proposal = &held.Proposal

	if _, _, err := rn.Mem.Connect(t.Context(), plain(rn), info, &vfstest.Callbacks{}); err != nil {
		t.Fatalf("the first confirm's Connect: %v", err)
	}

	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)

	if n.holds() {
		t.Error("the proposal is held after the answered repeat, want it dropped")
	}
}
