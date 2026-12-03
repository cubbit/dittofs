package v4

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// ioHeld is what the file of the tests below holds before each request.
var ioHeld = []byte("data")

// stateOp is READ, WRITE or SETATTR as the tests under state send it: the
// member's code, its arguments under a stateid quoted, what the one-call rule
// makes it due, and what the file holds once it is served.
type stateOp struct {
	name   string
	code   uint32
	args   func(quoted []byte) []byte
	due    adaptertest.Expect
	served []byte
}

// stateIO are a READ of the file, a WRITE of "x" at 0 and a SETATTR of size 1:
// a principal who may write the file may make each on his own.
var stateIO = []stateOp{
	{"READ", codeRead, func(q []byte) []byte { return readArgsOf(q, 0, 16) }, adaptertest.Expect{}, ioHeld},
	{"WRITE", codeWrite, func(q []byte) []byte { return writeArgsOf(q, 0, unstable, []byte("x")) }, writeDue, []byte("xata")},
	{"SETATTR", codeSetAttr, func(q []byte) []byte { return append(q, fattrVals(u64(1), bitSize)...) }, setattrDue, []byte("d")},
}

// refused is op's result refused with status: the head alone, and for
// SETATTR an empty attrsset.
func (op stateOp) refused(status uint32) []byte {
	if op.code == codeSetAttr {
		return append(opHead(op.code, status), words(0)...)
	}
	return opHead(op.code, status)
}

// checkServed checks got is op served: NFS4_OK, a READ answering the file's bytes
// at its end, and the file holding what op leaves in it.
func (op stateOp) checkServed(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, name string, got []byte) {
	t.Helper()
	if statusOf(got) != statusOK || op.code == codeRead && !bytes.Equal(got, readOK(ioHeld, true)) {
		t.Errorf("%s answered %x, want it served", name, got)
	}
	if back := get(t, rn, h, 0, 16); !bytes.Equal(back, op.served) {
		t.Errorf("after %s the file holds %q, want %q", name, back, op.served)
	}
}

// reads fails t unless got is a READ served whole, answering want at the
// file's end. A READ under a delegation reads the file where the
// administrator's own read would recall the delegation.
func reads(t *testing.T, name string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, readOK(want, true)) {
		t.Errorf("%s answered %x, want %x", name, got, readOK(want, true))
	}
}

// ioFile is a file of mode 0666 holding ioHeld, which any principal the share
// grants may read and write on his own.
func ioFile(t *testing.T, rn *adaptertest.Runner) vfs.Handle {
	t.Helper()
	h := newFile(t, rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	put(t, rn, h, 0, ioHeld)
	return h
}

// refill sets h back to ioHeld, as the administrator.
func refill(t *testing.T, rn *adaptertest.Runner, h vfs.Handle) {
	t.Helper()
	setFile(t, rn, h, vfs.Attrs{}.WithSize(int64(len(ioHeld))))
	put(t, rn, h, 0, ioHeld)
}

// unchanged fails t unless h holds ioHeld, after the refusal name.
func unchanged(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, name string) {
	t.Helper()
	if back := get(t, rn, h, 0, 16); !bytes.Equal(back, ioHeld) {
		t.Errorf("after %s the file holds %q, want %q", name, back, ioHeld)
	}
}

// held40 opens h for read and write through the service as owner "oo" of
// NFSv4.0 client cl at seqid 1, confirms it at seqid 2, and answers its
// stateid and the lock stateid of the LOCK that introduces lock owner "lo"
// with a write lock of [0, 10) under it, at the open owner's seqid 3.
func held40(t *testing.T, rn *adaptertest.Runner, cl vfs.ClientID, h vfs.Handle) (open, lock []byte) {
	t.Helper()
	c := rn.Mem.Admin()
	c.Client = cl
	one, two := uint32(1), uint32(2)
	r, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{
		H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData,
		Owner: vfs.LockOwner{Client: cl, Name: []byte("oo")}, Seqs: vfs.Seqs{Owner: &one},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if r.Ref.State.Seq, err = rn.Mem.ConfirmOpen(t.Context(), c, r.Ref, vfs.Seqs{Owner: &two}); err != nil {
		t.Fatalf("ConfirmOpen: %v", err)
	}
	open = quote(r.Ref.State)
	lock = stateidAs(t, "LOCK introducing lo", codeLock, member(t, rn, rn.Mem.Admin(), 0, h, codeLock, newOwnerArgsOf(typeWrite, 0, 10, 3, open, 0, cl, "lo"), lockDue))
	return open, lock
}

// delegated opens h for read and write through the service as c's owner
// "oo", asking a write delegation, and answers the open's reference and the
// delegation's.
func delegated(t *testing.T, rn *adaptertest.Runner, c vfs.Call, h vfs.Handle) (open, deleg vfs.OpenRef) {
	t.Helper()
	r, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{
		H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData, Want: vfs.GrantRead | vfs.GrantWrite,
		Owner: vfs.LockOwner{Client: c.Client, Name: []byte("oo")},
	})
	if err != nil || r.Grant == nil {
		t.Fatalf("an open asking a write delegation answered %+v, %v", r.Grant, err)
	}
	deleg = vfs.Delegated(r.Grant.ID, h)
	deleg.State.Seq = 1
	return r.Ref, deleg
}

// Under an open or a lock stateid, READ, WRITE and SETATTR are served for
// the opener, while another principal, whom the share grants and the file's
// mode lets read and write, is refused, NFS4ERR_ACCESS over NFSv4.0, where
// the call is judged as the holder of the state, and NFS4ERR_BAD_STATEID over
// NFSv4.1 on the opener's own session, the file left as it was: the stateid
// grants him nothing (RFC 21 section 5.2 rule 5, RFC 14 section 2.2).
func TestIOUnderAnOpenOrLockStateidIsItsOpeners(t *testing.T) {
	for _, minor := range []core.Version{0, 1} {
		t.Run(fmt.Sprintf("minor %d", minor), func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			f := ioFile(t, rn)
			alice := grantedUser(t, rn)
			opener, refusal := rn.Mem.Admin(), uint32(statusAccess)
			var open, lock []byte
			if minor == 0 {
				open, lock = held40(t, rn, nfs40(t, rn, "c40"), f)
			} else {
				opener, refusal = onSession(t, rn, "c", 1), statusBadStateid
				ref := opened(t, rn, opener, f)
				open, lock = quote(ref.State), quote(lockedAs(t, rn, opener, ref, "lo", vfs.ByteRange{Length: 10}))
				alice.Client, alice.Session = opener.Client, opener.Session
			}
			for _, s := range []struct {
				name   string
				quoted []byte
			}{{"open", open}, {"lock state", lock}} {
				for _, op := range stateIO {
					name := op.name + " under the " + s.name
					if got := member(t, rn, alice, minor, f, op.code, op.args(s.quoted), op.due); !bytes.Equal(got, op.refused(refusal)) {
						t.Errorf("%s by another principal answered %x, want %x", name, got, op.refused(refusal))
					}
					unchanged(t, rn, f, name+" by another principal")
					op.checkServed(t, rn, f, name+" by the opener", member(t, rn, opener, minor, f, op.code, op.args(s.quoted), op.due))
					refill(t, rn, f)
				}
			}
		})
	}
}

// Over NFSv4.1 the owner of a client that protects its state, as
// SP4_MACH_CRED makes it, is served READ, WRITE and SETATTR under an open and
// a lock state another of the client's principals holds, while any other
// principal of the client is NFS4ERR_BAD_STATEID, the file left as it was
// (RFC 21 section 5.2 rule 5 and section 3.3, RFC 14 section 2.2).
func TestAProtectedClientsOwnerIsServedUnderItsState(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := ioFile(t, rn)
	owner := rn.Mem.Admin()
	info := vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: []byte("host"), Boot: [8]byte{1}, Protect: true, Recovery: vfs.RecoverStatus}
	p, err := rn.Mem.Propose(t.Context(), owner, info)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	info.Proposal = &p
	if owner.Client, _, err = rn.Mem.Connect(t.Context(), owner, info, &vfstest.Callbacks{}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	owner.Session = vfs.SessionRef{ID: 1}
	alice := grantedUser(t, rn)
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, rn.Mem.AddUser(t, "bob", 2001))
	bob := claiming(rn, 2001)
	alice.Client, alice.Session = owner.Client, owner.Session
	bob.Client, bob.Session = owner.Client, owner.Session
	ref := opened(t, rn, alice, f)
	for _, s := range []struct {
		name   string
		quoted []byte
	}{{"open", quote(ref.State)}, {"lock state", quote(lockedAs(t, rn, alice, ref, "lo", vfs.ByteRange{Length: 10}))}} {
		for _, op := range stateIO {
			name := op.name + " under alice's " + s.name
			if got := member(t, rn, bob, 1, f, op.code, op.args(s.quoted), op.due); !bytes.Equal(got, op.refused(statusBadStateid)) {
				t.Errorf("%s by bob answered %x, want %x", name, got, op.refused(statusBadStateid))
			}
			unchanged(t, rn, f, name+" by bob")
			op.checkServed(t, rn, f, name+" by the client's owner", member(t, rn, owner, 1, f, op.code, op.args(s.quoted), op.due))
			refill(t, rn, f)
		}
	}
}

// An NFSv4.1 client's open stateid and delegation stateid, quoted over
// NFSv4.0 by the very principal that opened, are NFS4ERR_BAD_STATEID to READ,
// WRITE and SETATTR, the file left as it was, and the open and the
// delegation still serve the client over NFSv4.1 after (RFC 21 section 5.2
// rules 5 and 6, RFC 17 section 3.1).
func TestAnNFSv41StateidOverNFSv40IsBad(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := ioFile(t, rn)
	c := onSession(t, rn, "c", 1)
	open, deleg := delegated(t, rn, c, f)
	states := []struct {
		name   string
		quoted []byte
	}{{"open", quote(open.State)}, {"delegation", quote(deleg.State)}}
	for _, s := range states {
		for _, op := range stateIO {
			name := op.name + " over NFSv4.0 under the NFSv4.1 " + s.name
			if got := member(t, rn, rn.Mem.Admin(), 0, f, op.code, op.args(s.quoted), op.due); !bytes.Equal(got, op.refused(statusBadStateid)) {
				t.Errorf("%s answered %x, want %x", name, got, op.refused(statusBadStateid))
			}
		}
	}
	// The client's own READ through the open, before any change, reads the
	// file whole: none of the refusals above changed it.
	read := stateIO[0]
	reads(t, "READ over NFSv4.1 under the open", member(t, rn, c, 1, f, codeRead, read.args(states[0].quoted), read.due), ioHeld)
	for i, s := range states {
		b := []byte{'1' + byte(i)}
		if got := member(t, rn, c, 1, f, codeWrite, writeArgsOf(s.quoted, 0, unstable, b), writeDue); statusOf(got) != statusOK {
			t.Errorf("WRITE over NFSv4.1 under the %s answered %x, want it served", s.name, got)
		}
		if got := member(t, rn, c, 1, f, codeSetAttr, stateIO[2].args(s.quoted), setattrDue); statusOf(got) != statusOK {
			t.Errorf("SETATTR over NFSv4.1 under the %s answered %x, want it served", s.name, got)
		}
		reads(t, "READ over NFSv4.1 under the "+s.name, member(t, rn, c, 1, f, codeRead, read.args(s.quoted), read.due), b)
	}
}

// Under a delegation stateid an NFSv4.1 client holds, each principal of the
// client is authorised afresh, as anonymous I/O is: a READ by one the file's
// mode lets read is served, and a WRITE and a SETATTR of size by one it does
// not let write are NFS4ERR_ACCESS, the file left as it was; a principal of
// another client is NFS4ERR_BAD_STATEID even for the READ, the delegation
// never bypassed (RFC 21 section 5.2 rule 6, RFC 17 section 3.1).
func TestADelegationIsAuthorisedAfreshForEachPrincipal(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	put(t, rn, f, 0, ioHeld)
	c := onSession(t, rn, "c", 1)
	_, deleg := delegated(t, rn, c, f)
	quoted := quote(deleg.State)
	alice := grantedUser(t, rn)
	alice.Client, alice.Session = c.Client, c.Session
	read := stateIO[0]
	reads(t, "alice's READ under the delegation", member(t, rn, alice, 1, f, codeRead, read.args(quoted), read.due), ioHeld)
	for _, op := range stateIO[1:] {
		if got := member(t, rn, alice, 1, f, op.code, op.args(quoted), op.due); !bytes.Equal(got, op.refused(statusAccess)) {
			t.Errorf("alice's %s under the delegation answered %x, want %x", op.name, got, op.refused(statusAccess))
		}
	}
	other := alice
	other.Client = seed(t, rn, alice, "d", [8]byte{2}, nil)
	other.Session = vfs.SessionRef{ID: 2}
	if got := member(t, rn, other, 1, f, codeRead, read.args(quoted), read.due); !bytes.Equal(got, opHead(codeRead, statusBadStateid)) {
		t.Errorf("another client's READ under the delegation answered %x, want NFS4ERR_BAD_STATEID", got)
	}
	// The holder reads the file as it was: alice's refusals changed nothing.
	reads(t, "the holder's READ under the delegation", member(t, rn, c, 1, f, codeRead, read.args(quoted), read.due), ioHeld)
}

// A WRITE under an open or a lock stateid whose open was granted write
// before the read-only marker was set is served, the open's grant deciding
// it, while under the delegation stateid, as under the anonymous one, the
// WRITE is decided on its own call and is NFS4ERR_ACCESS (RFC 7 section 7.9,
// RFC 21 section 5.2 rule 6 and section 11.3).
func TestAWriteUnderTheReadOnlyMarker(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := ioFile(t, rn)
	c := onSession(t, rn, "c", 1)
	open, deleg := delegated(t, rn, c, f)
	lock := lockedAs(t, rn, c, open, "lo", vfs.ByteRange{Length: 10})
	if _, err := rn.Mem.SetAttr(t.Context(), c, vfs.Target{H: f, Open: &deleg}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithFlags(vfs.FlagReadOnly)}); err != nil {
		t.Fatalf("SetAttr of the read-only marker: %v", err)
	}
	want := bytes.Clone(ioHeld)
	for _, w := range []struct {
		name   string
		quoted []byte
		data   byte
		status uint32
	}{
		{"the open", quote(open.State), 'o', statusOK},
		{"the lock state", quote(lock), 'l', statusOK},
		{"the delegation", quote(deleg.State), 'g', statusAccess},
		{"the anonymous stateid", anonymous, 'a', statusAccess},
	} {
		got := member(t, rn, c, 1, f, codeWrite, writeArgsOf(w.quoted, 0, unstable, []byte{w.data}), writeDue)
		if w.status == statusOK {
			want[0] = w.data
			if statusOf(got) != statusOK {
				t.Errorf("WRITE under %s answered %x, want it served", w.name, got)
			}
		} else if !bytes.Equal(got, opHead(codeWrite, w.status)) {
			t.Errorf("WRITE under %s answered %x, want %x", w.name, got, opHead(codeWrite, w.status))
		}
		read := member(t, rn, c, 1, f, codeRead, readArgsOf(quote(open.State), 0, 16), adaptertest.Expect{})
		if !bytes.Equal(read, readOK(want, true)) {
			t.Errorf("after the WRITE under %s READ answered %x, want %x", w.name, read, readOK(want, true))
		}
	}
}

// An NFSv4.0 open or lock stateid an administrator revoked is
// NFS4ERR_ADMIN_REVOKED to READ, WRITE and SETATTR once, the adapter freeing
// it on the client's behalf, NFSv4.0 having no FREE_STATEID, by a FreeState
// outside the one-call rule and nothing else, and NFS4ERR_BAD_STATEID after;
// over NFSv4.1, whose client frees it by FREE_STATEID, it is
// NFS4ERR_ADMIN_REVOKED each time and nothing is freed (RFC 21 sections 5.1
// and 11.5, RFC 20 section 4.3).
func TestARevokedStateidIsAdminRevokedOnceOverNFSv40(t *testing.T) {
	for _, op := range stateIO {
		for _, kind := range []string{"open", "lock state"} {
			t.Run(op.name+" under the "+kind, func(t *testing.T) {
				rn := adaptertest.NewRunner(t)
				f := ioFile(t, rn)
				cl := nfs40(t, rn, "c40")
				quoted, lock := held40(t, rn, cl, f)
				if kind == "lock state" {
					quoted = lock
				}
				rn.Mem.Revoke(t, cl)
				// READ makes no call the record counts, so its FreeState
				// is its one call; WRITE's and SETATTR's are outside it.
				first := op.due
				if first.Call == 0 {
					first.Call = vfs.OpFreeState
				} else {
					first.FreesRevoked = true
				}
				got := member(t, rn, rn.Mem.Admin(), 0, f, op.code, op.args(quoted), first)
				if !bytes.Equal(got, op.refused(statusAdminRevoked)) {
					t.Errorf("the revoked %s answered %x, want %x", kind, got, op.refused(statusAdminRevoked))
				}
				calls := rn.Rec.Calls()
				if n := len(calls); n == 0 || calls[n-1].Op != vfs.OpFreeState || !bytes.Equal(quote(calls[n-1].State), quoted) {
					t.Errorf("the revoked %s's request made %+v, want a FreeState of it last", kind, calls)
				}
				if got := member(t, rn, rn.Mem.Admin(), 0, f, op.code, op.args(quoted), op.due); !bytes.Equal(got, op.refused(statusBadStateid)) {
					t.Errorf("the freed %s answered %x, want %x", kind, got, op.refused(statusBadStateid))
				}
				unchanged(t, rn, f, "the refusals")
			})
		}
		t.Run(op.name+" over NFSv4.1", func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			f := ioFile(t, rn)
			c := onSession(t, rn, "c", 1)
			quoted := quote(opened(t, rn, c, f).State)
			rn.Mem.Revoke(t, c.Client)
			for range 2 {
				if got := member(t, rn, c, 1, f, op.code, op.args(quoted), op.due); !bytes.Equal(got, op.refused(statusAdminRevoked)) {
					t.Errorf("the revoked open answered %x, want %x", got, op.refused(statusAdminRevoked))
				}
			}
		})
	}
}

// WRITE's role while draining reads its explicit stateid alone: a
// delegation stateid's flushes, and an open's, a lock state's, the special
// stateids and the current stateid are none, so refused, even where the
// current stateid is the delegation's (RFC 21 section 11.5, RFC 20 section
// 4.7).
func TestWritesRoleReadsItsStateid(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := ioFile(t, rn)
	c := onSession(t, rn, "c", 1)
	open, deleg := delegated(t, rn, c, f)
	lock := lockedAs(t, rn, c, open, "lo", vfs.ByteRange{Length: 10})
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, w := range []struct {
		name   string
		quoted []byte
		want   core.Role
	}{
		{"a delegation stateid", quote(deleg.State), core.RoleFlush},
		{"an open stateid", quote(open.State), core.RoleNone},
		{"a lock stateid", quote(lock), core.RoleNone},
		{"the anonymous stateid", anonymous, core.RoleNone},
		{"the bypass stateid", bypass, core.RoleNone},
		{"the current stateid", append(words(1), make([]byte, 12)...), core.RoleNone},
	} {
		inv, _, err := members.Ops[codeWrite].Decode(writeArgsOf(w.quoted, 0, unstable, []byte("x")), 1)
		if err != nil {
			t.Fatalf("%s: %v", w.name, err)
		}
		r := &core.Request{Version: 1, State: &protocol.State{Cur: protocol.Current{FH: f}}}
		setCurrent(t, r, deleg.State)
		if inv.Role == nil {
			t.Fatalf("%s: WRITE's role is its row's alone", w.name)
		}
		if got := inv.Role(r); got != w.want {
			t.Errorf("WRITE under %s: role %d while draining, want %d", w.name, got, w.want)
		}
	}
}
