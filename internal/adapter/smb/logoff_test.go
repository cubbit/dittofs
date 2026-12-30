package smb_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdLogoff = 0x0002

	statusSharingViolation = 0xC0000043
)

// connects connects c's session to share, and returns the tree's ID.
func (c *client) connects(t *testing.T, share string) uint32 {
	t.Helper()
	send(t, c.Client, c.Encode(c.Request(cmdTreeConnect, treeConnect(`\\nas\`+share)...)))
	rs := recv(t, c.Client)
	if len(rs) != 1 || rs[0].Status != 0 || rs[0].Tree == 0 {
		t.Fatalf("a TREE_CONNECT was answered %+v, want a success that names a tree", rs)
	}
	return rs[0].Tree
}

// asks sends a request of cmd on tree and returns its reply.
func (c *client) asks(t *testing.T, cmd uint16, tree uint32, body []byte) reply {
	t.Helper()
	ask := c.Request(cmd, body...)
	ask.Tree = tree
	send(t, c.Client, c.Encode(ask))
	rs := recv(t, c.Client)
	if len(rs) != 1 || rs[0].ID != ask.ID {
		t.Fatalf("command %#x was answered %+v, want one reply", cmd, rs)
	}
	return rs[0]
}

// opensAlone is the body of a CREATE that opens the file name to read, and shares
// it with no other open (MS-SMB2 2.2.13).
func opensAlone(name string) []byte {
	const (
		header, fixed = 64, 56
		nameAt        = header + fixed
	)
	b := make([]byte, fixed)
	le := binary.LittleEndian
	le.PutUint16(b, fixed+1)
	le.PutUint32(b[4:], 2)  // impersonation
	le.PutUint32(b[24:], 1) // FILE_READ_DATA
	le.PutUint32(b[36:], 1) // FILE_OPEN
	path := utf16.Encode([]rune(name))
	le.PutUint16(b[44:], nameAt)
	le.PutUint16(b[46:], uint16(2*len(path)))
	for _, u := range path {
		b = le.AppendUint16(b, u)
	}
	return b
}

// adminOn is admin, signed in on a connection of its own from the captured
// client's machine.
func adminOn(t *testing.T, a netip.AddrPort) *client {
	t.Helper()
	c := on311(t, a)
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Fatalf("the sign-in was answered %+v, want a success", r)
	}
	return c
}

// asGuest is a guest's sign-in.
func asGuest() gsstest.Initiator { return gsstest.NTLM("Guest", "", "") }

// asNobody is an anonymous one.
func asNobody() gsstest.Initiator {
	n := gsstest.NTLM("", "", "")
	n.Edit = noResponse
	return n
}

// machineOf is the name the captured client's machine has a record under.
func machineOf(t *testing.T) []byte {
	return guidOf(captured(t, "samba-session-negotiate311-request"))
}

// ends is what the service was told of the ends of sessions since svc's last Reset.
func ends(svc *memory.Service) []vfstest.Mutation {
	return slices.DeleteFunc(svc.Calls(), func(m vfstest.Mutation) bool { return m.Op != vfs.OpDisconnect })
}

// A LOGOFF is answered once the service has ended its session, in a reply that
// session signs, and nothing is served on it again. It ends no other session of the
// machine, whose record goes with the last one. Catches a client told its files are
// closed while they are not, a reply it drops for its signature, and a LOGOFF that
// ends the machine's other users.
func TestALogoffEndsItsSession(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
	first, second := adminOn(t, a), adminOn(t, a)
	if _, ok := recordOf(t, svc, machineOf(t)); !ok {
		t.Fatal("the machine has no record with two of its users signed in")
	}
	svc.Reset()
	for i, c := range []*client{first, second} {
		last := i == 1
		r := c.sends(t, cmdLogoff, c.Signer)
		if r.Status != 0 || r.Session != c.ID || !c.Signed(r) || !bytes.Equal(r.Body, empty) {
			t.Errorf("LOGOFF %d was answered %+v, want a signed success on session %d", i+1, r, c.ID)
		}
		if got := ends(svc); len(got) != i+1 || got[i].Session.ID != c.ID || !got[i].End.Logoff || got[i].End.Last != last {
			t.Errorf("by LOGOFF %d's answer the service was told of the ends %+v, want session %d's, as a LOGOFF, the last: %v", i+1, got, c.ID, last)
		}
		for _, cmd := range []uint16{cmdEcho, cmdLogoff} {
			if r := c.sends(t, cmd, c.Signer); r.Status != statusSessionDeleted {
				t.Errorf("command %#x after LOGOFF %d was answered %+v, want STATUS_USER_SESSION_DELETED", cmd, i+1, r)
			}
		}
		if _, ok := recordOf(t, svc, machineOf(t)); ok == last {
			t.Errorf("after LOGOFF %d the machine has a record: %v, want %v", i+1, ok, !last)
		}
		if last {
			break
		}
		if r := second.echoes(t, second.Signer); r.Status != 0 {
			t.Errorf("the other user's request was answered %+v, want a success", r)
		}
	}
}

// A LOGOFF of a session in setup, which has nothing to sign it with, ends the sign-in,
// and gives back at once all that it held. Catches one refused, which leaves the
// sign-in to its minute, and a next leg that signs the client in after it.
func TestALogoffEndsASignIn(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
	c := on311(t, a)
	before := d.Budgets.Connection.Reserved()
	init := wrapped(bare())
	c.step(t, init)
	if r := c.sends(t, cmdLogoff, nil); r.Status != 0 || r.Flags&flagSigned != 0 || r.Session != c.ID {
		t.Errorf("the LOGOFF was answered %+v, want an unsigned success on session %d", r, c.ID)
	}
	if held := d.Budgets.Connection.Reserved(); held != before {
		t.Errorf("%d bytes are charged after it, want the connection's %d", held, before)
	}
	if r := c.step(t, init)[0]; r.Status != statusSessionDeleted {
		t.Errorf("the next leg was answered %+v, want STATUS_USER_SESSION_DELETED", r)
	}
	if ops := svc.Ops(); len(ops) != 0 {
		t.Errorf("the service was called %v, want nothing", ops)
	}
}

// sendsLeg sends the leg of init that follows the server's last, and waits for no
// reply.
func (c *client) sendsLeg(t *testing.T, init gsstest.Initiator) {
	t.Helper()
	tok, _, err := init.Step(t.Context(), c.Token)
	if err != nil {
		t.Fatal(err)
	}
	send(t, c.Client, c.Encode(c.Setup(tok)))
}

// A LOGOFF beside the leg that signs its session in, while the service lists the
// client, ends both: the leg is answered STATUS_USER_SESSION_DELETED, and the client is
// recorded no more. Catches a session that ends before it is set up and stays in its
// client's record, with nothing left to take it out.
func TestALogoffBesideTheLastLeg(t *testing.T) {
	d, svc := withPassword(t)
	faults := vfstest.Faults(svc)
	d.VFS = faults
	_, a := serve(t, d)
	c, init := on311(t, a), bare()
	c.step(t, init)
	held := faults.Hold(vfs.OpConnect)
	c.sendsLeg(t, init)
	<-held.Reached()
	if r := c.sends(t, cmdLogoff, nil); r.Status != 0 {
		t.Errorf("the LOGOFF was answered %+v, want a success", r)
	}
	held.Release()
	if rs := recv(t, c.Client); len(rs) != 1 || rs[0].Status != statusSessionDeleted {
		t.Errorf("the last leg was answered %+v, want STATUS_USER_SESSION_DELETED", rs)
	}
	if got := ends(svc); len(got) != 1 || !got[0].End.Last {
		t.Errorf("the service was told of the ends %+v, want the session's alone, the last of its client", got)
	}
	if rec, ok := recordOf(t, svc, machineOf(t)); ok {
		t.Errorf("the machine's record is there with no session: %+v", rec)
	}
}

// What a client chains to its LOGOFF runs on no session: the LOGOFF is answered in
// full, and the member after it STATUS_USER_SESSION_DELETED. Catches one served on
// the session that has just ended, a guest's too, whose requests carry no signature
// for the server to miss the key of.
func TestNothingRunsBehindALogoff(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	for _, tc := range []struct {
		cmd  uint16
		init gsstest.Initiator
	}{
		{cmdEcho, wrapped(bare())},
		{cmdLogoff, wrapped(bare())},
		{cmdIoctl, asGuest()},
	} {
		c := on311(t, a)
		if r := c.signsIn(t, tc.init); r.Status != 0 {
			t.Fatalf("the sign-in was answered %+v, want a success", r)
		}
		rs := c.chain(t, c.Request(cmdLogoff, empty...), c.related(tc.cmd))
		if rs[0].Status != 0 || rs[1].Status != statusSessionDeleted {
			t.Errorf("command %#x behind a LOGOFF: answered %+v, want a success and STATUS_USER_SESSION_DELETED", tc.cmd, rs)
		}
	}
}

// A machine's sign-in after the node's epoch moved on lists the node in its record
// again. Catches a server that keeps the epoch it started at, whose entry counts as
// absent from then on, and the machine's opens with it.
func TestTheServerFollowsTheNodesEpoch(t *testing.T) {
	d, svc := withPassword(t)
	var epoch atomic.Uint64
	d.NodeEpoch = epoch.Load
	_, a := serve(t, d)
	for now := range uint64(2) {
		svc.Reset()
		epoch.Store(nodeEpoch + now)
		adminOn(t, a)
		adminOn(t, a)
		connects := slices.DeleteFunc(svc.Ops(), func(op vfs.Op) bool { return op != vfs.OpConnect })
		if len(connects) != 1 {
			t.Errorf("two sign-ins at epoch %d listed the node %d times, want once", nodeEpoch+now, len(connects))
		}
	}
}

// A guest's session has a record of its own, named by the node, its epoch and the
// session, whichever machine it is on, and that record goes with it, whether it logs
// off or its connection closes. Catches the server's own node or epoch left out of
// the name, under which two nodes' guests share a client, and a record left behind.
func TestAGuestsRecordGoesWithItsSession(t *testing.T) {
	for _, how := range []string{"LOGOFF", "a closed connection"} {
		t.Run(how, func(t *testing.T) {
			d, svc := withPassword(t)
			d.Server.Node = [16]byte{0xaa, 15: 0xbb}
			d.NodeEpoch = func() uint64 { return nodeEpoch }
			srv, a := serve(t, d)
			c := on311(t, a)
			if r := c.signsIn(t, asGuest()); r.Status != 0 {
				t.Fatalf("the sign-in was answered %+v, want a success", r)
			}
			name := binary.BigEndian.AppendUint64(append(bytes.Clone(d.Server.Node[:]), 0, 0, 0, 0, 0, 0, 0, nodeEpoch), c.ID)
			if rec, ok := recordOf(t, svc, name); !ok || rec.Recovery != vfs.RecoverNever {
				t.Errorf("the record named % x is %+v, there: %v; want the guest's, which nothing recovers", name, rec, ok)
			}
			if _, ok := recordOf(t, svc, machineOf(t)); ok {
				t.Error("a guest is in its machine's record")
			}
			if how == "LOGOFF" {
				if r := c.sends(t, cmdLogoff, nil); r.Status != 0 {
					t.Errorf("the LOGOFF was answered %+v, want a success", r)
				}
			} else {
				_ = c.Close()
				if err := srv.Stop(t.Context()); err != nil { // which returns once the connection's sessions have ended
					t.Fatal(err)
				}
			}
			if got := ends(svc); len(got) != 1 || got[0].End.Logoff != (how == "LOGOFF") || !got[0].End.Last {
				t.Errorf("the service was told of the ends %+v, want the guest's alone, the last of its client", got)
			}
			if _, ok := recordOf(t, svc, name); ok {
				t.Error("the guest's record is there once its session has ended")
			}
		})
	}
}

// Two sessions that a ClientGuid does not tell apart, two guests of one machine or
// the users of machines that name themselves nothing, each close their own opens and
// no other's, by a LOGOFF and by a connection that is gone. Catches an end that takes
// the other's files with it, and an open left behind, which keeps its file from
// everyone.
func TestASessionsEndClosesItsOpensAlone(t *testing.T) {
	for _, c := range []struct {
		name    string
		init    func() gsstest.Initiator
		unnamed bool // the ClientGuid is all zero
		share   vfs.SMBFlags
	}{
		{"guests of one machine", asGuest, false, vfs.SMBGuest},
		{"users of machines with no name", func() gsstest.Initiator { return wrapped(bare()) }, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, svc := withPassword(t)
			svc.OpenToEveryone(t)
			svc.SMBFlags(t, svc.Store.Share.ID, c.share)
			for _, name := range []string{"a", "b"} {
				file := vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o777)}
				if _, err := svc.Create(t.Context(), svc.Admin(), svc.Store.Root, []byte(name), file); err != nil {
					t.Fatal(err)
				}
			}
			_, a := serve(t, d)
			joins := func() (*client, uint32) {
				neg := captured(t, "samba-session-negotiate311-request")
				if c.unnamed {
					clear(guidOf(neg))
				}
				s := negotiates(t, a, neg)
				if r := s.signsIn(t, c.init()); r.Status != 0 {
					t.Fatalf("the sign-in was answered %+v, want a success", r)
				}
				return s, s.connects(t, svc.Store.Share.Name)
			}
			first, firstTree := joins()
			second, secondTree := joins()
			other, tree := joins()
			for _, r := range []reply{first.asks(t, cmdCreate, firstTree, opensAlone("a")), second.asks(t, cmdCreate, secondTree, opensAlone("b"))} {
				if r.Status != 0 {
					t.Fatalf("a CREATE was answered %+v, want a success", r)
				}
			}
			held := func(name string) bool {
				t.Helper()
				r := other.asks(t, cmdCreate, tree, opensAlone(name))
				if r.Status != 0 && r.Status != statusSharingViolation {
					t.Fatalf("a CREATE of %q was answered %+v, want a success or STATUS_SHARING_VIOLATION", name, r)
				}
				return r.Status != 0
			}
			if !held("a") || !held("b") {
				t.Fatal("a file one session has to itself opened for another")
			}
			if r := first.sends(t, cmdLogoff, first.Signer); r.Status != 0 {
				t.Fatalf("the LOGOFF was answered %+v, want a success", r)
			}
			if held("a") {
				t.Error("the open of a session that logged off is still there")
			}
			if !held("b") {
				t.Error("a LOGOFF closed the open of another session")
			}
			_ = second.Close()
			for end := time.Now().Add(patience); held("b"); { // nothing tells a client that another's connection has ended
				if time.Now().After(end) {
					t.Fatal("the open of a session whose connection closed is still there")
				}
			}
		})
	}
}

// adminRefused is the record of admin refused a session after signing in by password
// from this machine.
func adminRefused(svc *memory.Service) vfs.KeylessSetup {
	return vfs.KeylessSetup{
		Outcome: vfs.KeylessRefused, Name: "admin", Client: netip.MustParseAddr("127.0.0.1"),
		Principal: svc.Store.Admin.Principal, Proof: vfs.ProofSecret,
	}
}

// A sign-in whose client the service does not record leaves no session and is
// STATUS_INSUFFICIENT_RESOURCES, also where the service asks for time, which would
// have the leg run again. A user SignIn accepted is recorded as refused, and a guest
// as nothing. The next one succeeds. Catches a session served with the node unlisted,
// whose opens no other node could recall, one that is counted or charged after it
// failed, and one the logon record shows as a sign-in alone.
func TestASignInWithNoRecordFails(t *testing.T) {
	d, svc := withPassword(t)
	d.Metrics = metrics.New("v", "c")
	faults := vfstest.Faults(svc)
	d.VFS = faults
	_, a := serve(t, d)
	c := on311(t, a)
	before := d.Budgets.Connection.Reserved()
	for i, who := range []func() gsstest.Initiator{bare, asGuest} {
		for _, fault := range []error{vfs.ErrUnavailable, &vfs.Delay{Cause: vfs.DelayResources}} {
			c.again()
			svc.Reset()
			faults.Fail(vfs.OpConnect, fault)
			r := c.signsIn(t, who())
			if r.Status != statusInsufficientResources || r.Flags&flagSigned != 0 || !bytes.Equal(r.Body, errorBody) {
				t.Errorf("with Connect answering %v: the sign-in was answered %+v, want STATUS_INSUFFICIENT_RESOURCES with an ERROR's body", fault, r)
			}
			if left := faults.Disarm(); len(left) != 0 {
				t.Errorf("with Connect answering %v: no Connect was sent", fault)
			}
			if calls := svc.Calls(); i == 1 {
				if len(calls) != 0 {
					t.Errorf("with Connect answering %v: the service was called %v for a guest, want nothing", fault, svc.Ops())
				}
			} else if !slices.Equal(svc.Ops(), []vfs.Op{vfs.OpSignIn, vfs.OpKeyless}) || *calls[1].Keyless != adminRefused(svc) {
				t.Errorf("with Connect answering %v: the service was called %v, want SignIn, then admin recorded as refused", fault, svc.Ops())
			}
			if r := c.echoes(t, nil); r.Status != statusSessionDeleted {
				t.Errorf("with Connect answering %v: a request on its session was answered %+v, want STATUS_USER_SESSION_DELETED", fault, r)
			}
			if held := d.Budgets.Connection.Reserved(); held != before {
				t.Errorf("with Connect answering %v: %d bytes are charged after it, want the connection's %d", fault, held, before)
			}
		}
	}
	if n := gauge(t, d.Metrics, "established"); n != 0 {
		t.Errorf("%v connections are established by sign-ins that failed, want 0", n)
	}
	c.again()
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Errorf("a sign-in after them was answered %+v, want a success", r)
	}
}

// A connection that closes while its sign-in's Connect is in flight leaves nothing:
// no session, no charge and no record. Catches a session set up on a connection that
// is gone, whose client stays listed for good.
func TestAConnectionThatClosesInASignInLeavesNothing(t *testing.T) {
	d, svc := withPassword(t)
	faults := vfstest.Faults(svc)
	d.VFS = faults
	srv, a := serve(t, d)
	c := on311(t, a)
	held := faults.Hold(vfs.OpConnect)
	init := bare()
	c.step(t, init)
	c.sendsLeg(t, init)
	<-held.Reached()
	_ = c.Close()
	if err := srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec, ok := recordOf(t, svc, machineOf(t)); ok {
		t.Errorf("the machine's record is there with its one session cut: %+v", rec)
	}
	if n := d.Budgets.Connection.Reserved(); n != 0 {
		t.Errorf("%d bytes are charged after the last connection, want none", n)
	}
}

// An end the service refuses goes to the node's retrier once its connection closes,
// and is sent after the adapter has stopped. It then leaves alone a listing made
// since, which may be the next adapter's. Catches an end lost with its adapter,
// whose client's files stay open, and one that unlists the next adapter's client.
func TestAnEndOutlivesItsAdapter(t *testing.T) {
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("listed since: %v", listed), func(t *testing.T) {
			d, svc := withPassword(t)
			faults := vfstest.Faults(svc)
			d.VFS = faults
			handed := make(chan func(context.Context) error, 4)
			d.Retry = func(call func(context.Context) error) { handed <- call }
			srv, a := serve(t, d)
			c := adminOn(t, a)
			held := faults.Hold(vfs.OpDisconnect)
			held.Fail(vfs.ErrUnavailable)
			send(t, c.Client, c.Encode(c.Request(cmdLogoff, empty...)))
			<-held.Reached()
			_ = c.Close()
			if err := srv.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(handed) != 1 {
				t.Fatalf("%d calls were handed to the node's retrier, want 1", len(handed))
			}
			if listed {
				info := vfs.ClientInfo{Protocol: vfs.ProtocolSMB, Name: machineOf(t), Recovery: vfs.RecoverReconnect}
				by := svc.Admin()
				by.Caps = vfs.SMBCaps
				if _, _, err := svc.Connect(t.Context(), by, info, &vfstest.Callbacks{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := (<-handed)(t.Context()); err != nil {
				t.Error(err)
			}
			if got := ends(svc); len(got) != 1 || !got[0].End.Logoff {
				t.Errorf("the service was told of the ends %+v, want the LOGOFF's once", got)
			}
			if _, ok := recordOf(t, svc, machineOf(t)); ok != listed {
				t.Errorf("the machine's record is there after the end: %v, want %v", ok, listed)
			}
		})
	}
}

// A sign-in that names the client's previous session ends it before it is answered,
// as a lost connection does, where the same user signed both in: a client that comes
// back finds its own opens closed. Any other sign-in leaves that session alone, and
// is answered as it is without the field. Catches a session anyone can end by naming
// it, one ended before the password is checked, and one left to hold its files
// against the user it belongs to.
func TestAPreviousSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		init   func() gsstest.Initiator
		status uint32
		ends   bool
	}{
		{"the same user", bare, 0, true},
		{"a wrong password", func() gsstest.Initiator { return gsstest.NTLM("admin", "wrong", "") }, statusLogonFailure, false},
		{"an anonymous sign-in", asNobody, 0, false},
		{"a guest", asGuest, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, svc := withPassword(t)
			_, a := serve(t, d)
			old, plain, c := adminOn(t, a), on311(t, a), on311(t, a)
			without := plain.signsIn(t, tc.init())
			svc.Reset()
			c.Previous = old.ID
			r := c.signsIn(t, tc.init())
			if r.Status != tc.status || without.Status != tc.status || sessionFlags(r) != sessionFlags(without) {
				t.Errorf("the sign-in was answered %+v, and with no previous session %+v; want %#x for both", r, without, tc.status)
			}
			got := ends(svc)
			if tc.ends != (len(got) == 1) || tc.ends && (got[0].Session.ID != old.ID || got[0].End.Logoff || got[0].End.Last) {
				t.Errorf("by its answer the service was told of the ends %+v, want session %d's, as a lost connection's: %v", got, old.ID, tc.ends)
			}
			want := uint32(0)
			if tc.ends {
				want = statusSessionDeleted
			}
			if r := old.echoes(t, old.Signer); r.Status != want {
				t.Errorf("a request on the previous session was answered %+v, want %#x", r, want)
			}
			if tc.ends {
				if r := c.echoes(t, c.Signer); r.Status != 0 {
					t.Errorf("a request on the new session was answered %+v, want a success", r)
				}
			}
		})
	}
}

// A previous session that is none is ignored: one this server never started, the one
// being set up, and one that has ended. Catches a client that comes back after the
// server restarted refused for the session it remembers, and a sign-in that waits
// for its own end.
func TestAPreviousSessionThatIsNone(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	gone := adminOn(t, a)
	if r := gone.sends(t, cmdLogoff, gone.Signer); r.Status != 0 {
		t.Fatalf("the LOGOFF was answered %+v, want a success", r)
	}
	for name, previous := range map[string]uint64{"never started": 1 << 62, "ended": gone.ID, "of every bit": ^uint64(0)} {
		c := on311(t, a)
		c.Previous = previous
		if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
			t.Errorf("one %s: the sign-in was answered %+v, want a success", name, r)
		}
	}
	c, init := on311(t, a), bare()
	c.step(t, init)
	c.Previous = c.ID
	if r := c.step(t, init)[0]; r.Status != 0 {
		t.Fatalf("itself: the sign-in was answered %+v, want a success", r)
	}
	if r := c.echoes(t, c.Signer); r.Status != 0 {
		t.Errorf("itself: a request on it was answered %+v, want a success", r)
	}
}
