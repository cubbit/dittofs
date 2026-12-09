package v4

import (
	"bytes"
	"context"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The status of NFS4ERR_CB_PATH_DOWN (RFC 7530 section 13.1).
const statusCBPathDown = 10048

// renewsOnce is a RENEW whose one mutating call is Renew.
var renewsOnce = adaptertest.Expect{Call: vfs.OpRenew}

// renew sends RENEW as call at minor version 0, naming client id.
func (e *exchange) renew(
	t *testing.T,
	call vfs.Call,
	id vfs.ClientID,
	x adaptertest.Expect,
) []byte {
	t.Helper()

	return e.run(t, call, 0, opRenewNo, words(uint32(id>>32), uint32(id)), x)
}

// RENEW of an NFSv4.0 client the service holds is NFS4_OK, in one Renew.
func TestRenewGood(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)

	got := e.renew(t, plain(rn), id, renewsOnce)
	if want := words(opRenewNo, statusOK); !bytes.Equal(got, want) {
		t.Errorf("the result is %x, want %x", got, want)
	}

	e.sawOps(t, vfs.OpRenew)
}

// RENEW right after the client's confirm is NFS4_OK and writes no record: the
// lease is renewed, and the record's bytes are what the confirm wrote.
func TestRenewUnderConfirm(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := n.proposed(t, plain(rn))
	wantStatus(t, n.confirm(t, plain(rn), id, replyConfirm, connects), statusOK)

	before, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil {
		t.Fatal(err)
	}

	wantStatus(t, n.renew(t, plain(rn), id, renewsOnce), statusOK)

	after, err := rn.Mem.Record(t.Context(), plain(rn), id)
	if err != nil || !bytes.Equal(after.Adapter, before.Adapter) || after.Boot != before.Boot {
		t.Errorf("the record is %+v, %v after RENEW, want %+v", after, err, before)
	}
}

// A client that sent SETCLIENTID with a new verifier is renewed under its old
// client ID until the confirm: the proposal is not a record.
func TestRenewWhileANewVerifierIsProposed(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier2, callbackNetID, otherAddr, false)

	if got := n.proposed(t, plain(rn)); got == id {
		t.Fatalf("SETCLIENTID answered the old client ID %d, want a new one", id)
	}

	wantStatus(t, n.renew(t, plain(rn), id, renewsOnce), statusOK)
}

// RENEW of a client EXCHANGE_ID confirmed is NFS4ERR_STALE_CLIENTID and the
// service is asked no Renew: the record is read first. A client ID no record
// has is stale too.
func TestRenewStaleNFSv41ClientID(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed(t, rn, plain(rn), "client-b", boot2Minor1, recBytes(t, 1, 1))

	wantStatus(t, e.renew(t, plain(rn), id, adaptertest.Expect{}), statusStaleClient)
	e.sawOps(t)
	wantStatus(t, e.renew(t, plain(rn), id+100, adaptertest.Expect{}), statusStaleClient)
}

// RENEW from another principal than the client's owner is
// NFS4ERR_ACCESS (RFC 7530 section 16.28.5) and the service is asked no
// Renew: the lease of a client is kept by its owner alone.
func TestRenewFromAnotherPrincipal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)

	wantStatus(t, e.renew(t, alice(t, rn), id, adaptertest.Expect{}), statusAccess)
	e.sawOps(t)
}

// RENEW of a client whose name has no confirmed record is
// NFS4ERR_STALE_CLIENTID, not NFS4ERR_ACCESS, and no Renew: the client then
// recovers (RFC 21 section 5.4) instead of retrying another credential.
func TestRenewOfALapsedClientIsStale(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)
	rn.Faults.AnswerClientByName(false, false)

	wantStatus(t, e.renew(t, plain(rn), id, adaptertest.Expect{}), statusStaleClient)
	e.sawOps(t)
}

// RENEW of a client whose name another client's record now holds, the name
// taken between the two reads, is stale too: the old ID is not the name's.
func TestRenewOfAReplacedClientIsStale(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)
	rn.Faults.AnswerClientByName(true, false)

	wantStatus(t, e.renew(t, plain(rn), id, adaptertest.Expect{}), statusStaleClient)
	e.sawOps(t)
}

// seedNLM confirms an NLM host as a client of call's principal and answers its
// client ID.
func seedNLM(t *testing.T, rn *adaptertest.Runner, call vfs.Call) vfs.ClientID {
	t.Helper()

	info := vfs.ClientInfo{
		Protocol: vfs.ProtocolNLM,
		Name:     []byte("host-a"),
		Recovery: vfs.RecoverStatus,
	}

	p, err := rn.Mem.Propose(context.Background(), call, info)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}

	info.Proposal = &p

	id, _, err := rn.Mem.Connect(context.Background(), call, info, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	return id
}

// RENEW naming the client ID of an NLM record is NFS4ERR_STALE_CLIENTID, not
// a server fault from reading adapter bytes it does not hold, and no Renew.
func TestRenewNamingAnNLMRecord(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	call := plain(rn)
	id := seedNLM(t, rn, call)

	wantStatus(t, e.renew(t, call, id, adaptertest.Expect{}), statusStaleClient)
	e.sawOps(t)
}

// A Renew the service answers stale is NFS4ERR_STALE_CLIENTID, never
// NFS4ERR_CB_PATH_DOWN.
func TestRenewStaleFromTheService(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)

	rn.Faults.Fail(vfs.OpRenew, &vfs.StateError{Kind: vfs.StateStaleClient})

	got := e.renew(t, plain(rn), id, renewsOnce)
	if len(got) >= headLen && status(got) == statusCBPathDown {
		t.Fatalf("RENEW answered CB_PATH_DOWN, want STALE_CLIENTID")
	}

	wantStatus(t, got, statusStaleClient)
}

// A client whose renewal shows a reclaim it owes, a shard the service lost, is
// NFS4ERR_STALE_CLIENTID with its one Renew made: it must reclaim before its
// lease counts (RFC 21 section 5.4).
func TestRenewOwingAReclaimIsStale(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)

	rn.Faults.AnswerRenew(vfs.ClientStatus{ReclaimNeeded: true})

	wantStatus(t, e.renew(t, plain(rn), id, renewsOnce), statusStaleClient)
}

// Each of the three NFSv4.0 rows serves minor version 0 alone, and RENEW alone
// is served while the node drains.
func TestNFSv40ClientRows(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	rows := Table(e.h).Ops[1].Members.Ops

	for _, c := range []struct {
		code uint32
		name string
		role core.Role
	}{
		{opSetClientIDNo, "SETCLIENTID", core.RoleNone},
		{opConfirmNo, "SETCLIENTID_CONFIRM", core.RoleNone},
		{opRenewNo, "RENEW", core.RoleContext},
	} {
		row := rows[c.code]
		if row == nil || row.Name != c.name {
			t.Fatalf("the row at %d is %+v, want %s", c.code, row, c.name)
		}

		if row.Role != c.role {
			t.Errorf("%s has role %v, want %v", c.name, row.Role, c.role)
		}

		if row.Versions != (core.Range{First: 0, Last: 0}) {
			t.Errorf("%s serves minors %+v, want 0 alone", c.name, row.Versions)
		}
	}
}

// Each NFSv4.0 operation NFSv4.1 retired is refused for its version, before
// it decodes or reaches Resolve, from minor version 1 on, and that refusal is
// NFS4ERR_NOTSUPP, not NFS4ERR_OP_ILLEGAL (RFC 8881 sections 8.8 and 15.2,
// RFC 7862 section 13); an operation NFSv4.0 never defined stays OP_ILLEGAL
// there.
func TestRetiredNFSv40OperationsAreNotSuppFromNFSv41(t *testing.T) {
	members := Table(&Handlers{}).Ops[1].Members
	for _, code := range retired40 {
		op := members.Ops[code]
		for _, minor := range []core.Version{1, lastMinor} {
			if minor <= op.Versions.Last {
				t.Errorf("%s serves minor %d, want it refused for its version", op.Name, minor)
			}
			if s, _, _, _ := members.Errors.Map(core.ErrVersion, op, minor); s != core.Status(wire.NFS4ErrNotSupp) {
				t.Errorf("%s refused at minor %d answers %d, want NFS4ERR_NOTSUPP", op.Name, minor, s)
			}
		}
	}
	seq := members.Ops[opSequence]
	if s, _, _, _ := members.Errors.Map(core.ErrVersion, seq, 0); s != core.Status(wire.NFS4ErrOpIllegal) {
		t.Errorf("SEQUENCE refused at minor 0 answers %d, want NFS4ERR_OP_ILLEGAL", s)
	}
}

// The member of RENEW allocates nothing of its own: what it takes is what the
// service's Record, the record's decode, ClientByName and Renew take.
func TestRenewAllocatesWhatItsCallsDo(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}

	rn := adaptertest.NewRunner(t)
	e := newNode(t, rn, 7)
	id := seed0(t, rn, plain(rn), "client-a", verifier0, callbackNetID, callbackAddr, false)
	ctx := context.Background()
	call := plain(rn)
	r := &core.Request{Call: call, Version: 0, State: &protocol.State{}}

	floor := testing.AllocsPerRun(200, func() {
		stored, err := rn.Rec.Record(ctx, call, id)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := protocol.ReadRecord(id, stored.Adapter); err != nil {
			t.Fatal(err)
		}

		_, _, _, err = rn.Rec.ClientByName(ctx, call, vfs.ProtocolNFSv4, stored.Name)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := rn.Rec.Renew(ctx, call, id); err != nil {
			t.Fatal(err)
		}
	})

	seen := len(rn.Rec.Ops())

	if _, err := e.h.Renew(ctx, r, renewArgs{ClientID: uint64(id)}); err != nil {
		t.Fatal(err)
	}

	if len(rn.Rec.Ops()) != seen+1 {
		t.Fatalf("RENEW made %d mutating calls, want one Renew", len(rn.Rec.Ops())-seen)
	}

	got := testing.AllocsPerRun(200, func() {
		if _, err := e.h.Renew(ctx, r, renewArgs{ClientID: uint64(id)}); err != nil {
			t.Fatal(err)
		}
	})

	if got > floor {
		t.Errorf("RENEW allocates %v per call, want at most its calls' %v", got, floor)
	}
}

// The row of a stale client allocates nothing, for either minor version: it
// is on every operation that names a client ID.
func TestStaleClientRowAllocatesNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}

	table := memberErrors()
	stale := &vfs.StateError{Kind: vfs.StateStaleClient}
	op := &core.Op{Code: opRenewNo}

	for _, v := range []core.Version{0, 1} {
		s, reply, _, _ := table.Map(stale, op, v)
		if !reply || s != core.Status(statusStaleClient) {
			t.Errorf("minor %d: the row answered %d, reply %v, want STALE_CLIENTID", v, s, reply)
		}

		if n := testing.AllocsPerRun(200, func() { table.Map(stale, op, v) }); n != 0 {
			t.Errorf("minor %d: the row allocates %v per call, want none", v, n)
		}
	}
}
