package nfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	v4 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v4"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// What the lease expiry test sends and reads: OP_OPEN, OPEN4_SHARE_ACCESS_READ,
// NFS4ERR_STALE_CLIENTID (RFC 7530 sections 13 and 16.16), open state's
// lease and RecoverRefusal, an NFSv4.0 client's recovery kind.
const (
	opOpen4          = 18
	shareAccessRead  = 1
	nfs4StaleClient  = 10022
	leaseFor         = 90 * time.Second
	recoverByRefusal = vfs.RecoveryKind(2)
)

// openArgs40 is OPEN4args by hand: seqid, OPEN4_SHARE_ACCESS_READ denying
// nothing, the open owner owner of client cl, OPEN4_NOCREATE and CLAIM_NULL
// of name.
func openArgs40(seqid uint32, cl vfs.ClientID, owner, name string) []byte {
	b := binary.BigEndian.AppendUint32(nil, seqid)
	b = binary.BigEndian.AppendUint32(b, shareAccessRead)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint64(b, uint64(cl))
	b = appendOpaque(b, []byte(owner))
	b = binary.BigEndian.AppendUint32(b, 0) // OPEN4_NOCREATE
	b = binary.BigEndian.AppendUint32(b, 0) // CLAIM_NULL
	return appendOpaque(b, []byte(name))
}

// appendOpaque appends body as XDR's variable-length opaque: its length,
// then its bytes padded to the unit.
func appendOpaque(b, body []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(body)))
	b = append(b, body...)
	return append(b, make([]byte, (wire.XDRUnit-len(body)%wire.XDRUnit)%wire.XDRUnit)...)
}

// An NFSv4.0 client's kept OPEN answers its retransmission until the
// client's lease runs out on the service's clock: the callbacks value the
// handlers register then drops the replies kept under its open owners, so
// the OPEN retransmitted is answered by the service, NFS4ERR_STALE_CLIENTID,
// not the reply kept for it, and the kept reply's charge leaves the
// connection-state budget (RFC 21 section 4.2). So it does for a client that
// proposed itself again before its lease ran out, whose confirm then keeps its
// ID: the same OPEN is sent to the service again after it.
func TestALeaseExpiryDropsTheClientsKeptReplies(t *testing.T) {
	for name, proposed := range map[string]bool{"silent": false, "proposed again": true} {
		t.Run(name, func(t *testing.T) { dropsKeptReplies(t, proposed) })
	}
}

func dropsKeptReplies(t *testing.T, proposed bool) {
	rn := adaptertest.NewRunner(t)
	d := adapter.Deps{VFS: rn.Rec, Budgets: adaptertest.Budgets()}
	h := handlers(d)
	members := v4.Table(h).Ops[wire.ProcCompound].Members
	admin := rn.Mem.Admin()
	if _, err := rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)}); err != nil {
		t.Fatal(err)
	}
	rec, err := protocol.WriteRecord(wire.ClientRec{Kind: wire.ClientRecKindNFS4, NFS4: wire.ClientRecNFS4{Minor: 0}})
	if err != nil {
		t.Fatal(err)
	}
	info := vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: []byte("c40"), Boot: [8]byte{4}, Adapter: rec, Recovery: recoverByRefusal}
	p, err := rn.Mem.Propose(t.Context(), admin, info)
	if err != nil {
		t.Fatal(err)
	}
	info.Proposal = &p

	cl, _, err := rn.Mem.Connect(
		t.Context(),
		admin,
		info,
		h.Callbacks(p.Client, vfs.ProtocolNFSv4, 0),
	)
	if err != nil {
		t.Fatal(err)
	}
	open := openArgs40(1, cl, "oo", "f")
	send := func(e adaptertest.Expect) []byte {
		t.Helper()
		r := &core.Request{Call: admin, Version: 0, Level: core.NeedsFH, State: &protocol.State{Cur: protocol.Current{FH: rn.Mem.Store.Root}}}
		return nfsharness.Member(t, rn, members, opOpen4, r, open, e)
	}
	first := send(adaptertest.Expect{Call: vfs.OpOpen})
	if binary.BigEndian.Uint32(first[wire.XDRUnit:]) != 0 {
		t.Fatalf("the OPEN answered %x, want NFS4_OK", first)
	}
	if again := send(adaptertest.Expect{}); !bytes.Equal(again, first) {
		t.Fatalf("the OPEN retransmitted answered %x, want %x from the table", again, first)
	}
	if d.Budgets.Connection.Reserved() == 0 {
		t.Fatal("the kept OPEN charged nothing to the connection-state budget")
	}

	info.Proposal = nil
	if proposed {
		const left = time.Second          // of the lease, as the client proposes itself again
		swept := rn.Mem.Clock.Armed(left) // the sweep's next wait, for the lease's end
		rn.Mem.Clock.Advance(leaseFor - left)
		<-swept
		if p, err = rn.Mem.Propose(t.Context(), admin, info); err != nil || p.Client != cl {
			t.Fatalf("the client proposed again: %d, %v; want %d", p.Client, err, cl)
		}
		swept = rn.Mem.Clock.Armed(memory.SweepEvery)
		rn.Mem.Clock.Advance(left)
		<-swept
	} else {
		leaseRunOut(t, rn.Mem)
	}
	// The revocation reaches the callbacks value on its own goroutine: wait
	// for the kept reply's charge to leave the budget.
	bound := time.Now().Add(time.Minute)
	for d.Budgets.Connection.Reserved() != 0 {
		if time.Now().After(bound) {
			t.Fatalf("the budget still holds %d bytes after the lease ran out, want the kept reply dropped", d.Budgets.Connection.Reserved())
		}
		runtime.Gosched()
	}
	got := send(adaptertest.Expect{})
	if want := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, opOpen4), nfs4StaleClient); !bytes.Equal(got, want) {
		t.Errorf("the OPEN retransmitted after the lease answered %x, want %x, the service's NFS4ERR_STALE_CLIENTID", got, want)
	}
	if !proposed {
		return
	}
	info.Proposal = &p
	if got, _, err := rn.Mem.Connect(t.Context(), admin, info, h.Callbacks(cl, vfs.ProtocolNFSv4, 0)); err != nil || got != cl {
		t.Fatalf("the confirm after the lease ran out: %d, %v; want %d", got, err, cl)
	}
	if again := send(adaptertest.Expect{Call: vfs.OpOpen}); bytes.Equal(again, first) || binary.BigEndian.Uint32(again[wire.XDRUnit:]) != 0 {
		t.Errorf("the same OPEN after the confirm answered %x, want NFS4_OK for a new open, not the old one's %x", again, first)
	}
}

// Stop closes the adapter's owners' last replies: a reply kept in the table
// its NFSv4.0 handlers answer from leaves the connection-state budget as the
// adapter stops, which holds again what it held before (RFC 24 section 2.7).
func TestStopReturnsTheKeptRepliesCharges(t *testing.T) {
	d := leakChecked(t)
	before := d.Budgets.Connection.Reserved()
	srv := serve(t, d, nfsSettings(only4))
	k := protocol.OwnerKey{Client: 1, Owner: "oo"}
	if _, hit, err := srv.owners.Last(t.Context(), k, 1, 1, protocol.Sender{}); hit || err != nil {
		t.Fatalf("Last of an empty table answered %v, %v; want a miss", hit, err)
	}
	srv.owners.Keep(k, 1, 1, protocol.Sender{}, "kept", 64, false)
	if d.Budgets.Connection.Reserved() == before {
		t.Fatal("the kept reply charged nothing to the connection-state budget")
	}
	if err := srv.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := d.Budgets.Connection.Reserved(); got != before {
		t.Errorf("after Stop the budget holds %d bytes, want the %d it held before the adapter", got, before)
	}
}

// Stop closes the adapter's held proposals and sessions: an EXCHANGE_ID's
// proposal and a session each charged to the connection-state budget leave it
// as the adapter stops, the session off the connection it was bound to, and a
// proposal or a session asked for after Stop is refused, charging nothing
// (RFC 24 section 2.7).
func TestStopReturnsTheProposalsAndSessionsCharges(t *testing.T) {
	const (
		cachedReply = 1024 // a fore channel slot's cached reply, charged with it
		record      = 4096 // the fore channel's largest request and reply
	)
	spec := protocol.Spec{Fore: protocol.Channel{Slots: 2, MaxRequest: record, MaxResponse: record, MaxCached: cachedReply, MaxOps: 1}}
	propose := func(srv *Server, cl vfs.ClientID, name string) error {
		return srv.sessions.Propose([]byte(name), protocol.Pending{Proposal: vfs.Proposal{Client: cl}, Minor: 1})
	}

	d := leakChecked(t)
	before := d.Budgets.Connection.Reserved()
	srv := serve(t, d, nfsSettings(only4))
	if err := propose(srv, 1, "proposed"); err != nil {
		t.Fatalf("Propose before Stop: %v", err)
	}
	held := d.Budgets.Connection.Reserved()
	if held == before {
		t.Fatal("the held proposal charged nothing to the connection-state budget")
	}
	sess, err := srv.sessions.Create(2, spec)
	if err != nil {
		t.Fatalf("Create before Stop: %v", err)
	}
	if d.Budgets.Connection.Reserved() == held {
		t.Fatal("the session charged nothing to the connection-state budget")
	}
	var conn protocol.Bound
	if !srv.sessions.Bind(sess, &conn) {
		t.Fatal("Bind before Stop bound nothing")
	}

	if err := srv.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := d.Budgets.Connection.Reserved(); got != before {
		t.Errorf("after Stop the budget holds %d bytes, want the %d it held before the adapter", got, before)
	}
	if _, ok := srv.sessions.Get(sess.ID); ok {
		t.Error("the session is held after Stop, want it ended")
	}
	if ids := conn.IDs(); len(ids) != 0 {
		t.Errorf("the connection lists sessions %x after Stop, want none", ids)
	}

	if err := propose(srv, 3, "late"); err == nil {
		t.Error("Propose after Stop held the proposal, want it refused")
	}
	if _, err := srv.sessions.Create(4, spec); err == nil {
		t.Error("Create after Stop made a session, want it refused")
	}
	if got := d.Budgets.Connection.Reserved(); got != before {
		t.Errorf("after the refused Propose and Create the budget holds %d bytes, want %d", got, before)
	}
}
