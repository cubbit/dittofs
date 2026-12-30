package nfs

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// account is a node whose share holds a file f its one user may open, that
// user's NFSv4.1 clients, and the end of the user's account.
type account struct {
	n    *stateNode
	file []byte                        // a PUTFH of f
	h    vfs.Handle                    // f's handle
	id   vfs.Identity                  // the identity the adapter forwards for the user
	new  func(complete bool) *v4client // a client of the user; with complete, past its RECLAIM_COMPLETE
	end  func()                        // the account deleted or disabled
	due  func()                        // the sessions' clock moved past a renewal, so the next SEQUENCE renews
}

// pastRenewal is how far a session's clock moves for its next SEQUENCE to
// renew the lease rather than read the renewal kept: past the adapter's
// renewal interval, one sweep long.
const pastRenewal = memory.SweepEvery + time.Second

// accounts are the ways a client's account goes after the client acquired
// state (RFC 18 section 3.7): a Kerberos user's record deleted or disabled,
// and an AUTH_SYS user's disabled. An AUTH_SYS user's deletion is no row: its
// uid then names no one, and its calls act as the share's anonymous.
var accounts = []struct {
	name string
	make func(t *testing.T) *account
}{
	{"a deleted Kerberos user", func(t *testing.T) *account {
		a := krbAccount(t)
		a.end = func() { a.n.mem.RemoveUser(t, a.id.Evidence.Principal) }
		return a
	}},
	{"a disabled Kerberos user", func(t *testing.T) *account {
		a := krbAccount(t)
		a.end = func() { a.n.mem.DisableUser(t, a.id.Evidence.Principal) }
		return a
	}},
	{"a disabled AUTH_SYS user", sysAccount},
}

// session makes cl's client with EXCHANGE_ID and CREATE_SESSION, and with
// complete its RECLAIM_COMPLETE.
func (cl *v4client) session(name string, complete bool) *v4client {
	t := cl.n.t
	t.Helper()

	id, seq := cl.exchangeID(name, 1)
	cl.id = id
	if complete {
		cl.createSession(seq, fewOps)
		return cl
	}

	r := cl.lone(createSession4(id, seq, fewOps, backOps, 0))
	r.want(t, "CREATE_SESSION", nfs4OK)
	cl.sess, cl.seq, cl.next = protocol.SessionID(r.body(0)[:sessionIDLen]), 1, seq+1

	return cl
}

// krbAccount is an account of carol, a Kerberos user with no uid, whose calls
// act as the share's anonymous, which the share grants writes: its clients
// sign in over Kerberos.
func krbAccount(t *testing.T) *account {
	t.Helper()

	f := newGSSFixture(t, 1<<20)
	d := adapter.Deps{VFS: f.faults, Budgets: f.b, Metrics: metrics.New("test", "test")}
	h := handlers(d)
	// The sessions read the fixture's clock, as the contexts do, so the test
	// moves a lease's renewal with no sleep.
	h.Sessions = protocol.NewSessions(d.Budgets, f.clock, rand.Reader)
	h.Callbacks = newCallbacks(h.Sessions, h.Owners)
	t.Cleanup(h.Owners.Close)
	srv, err := core.NewServer(d, nfsSettings(allVersions), core.Listener{
		Services: []string{"nfs"}, Network: "tcp",
		Protocol: protocol.New(tables(d, h), f.b, h.Sessions, f.clock, protocol.SignIn(f.faults)),
	})
	if err != nil {
		t.Fatal(err)
	}
	start(t, srv)
	addr := serving(t, srv)
	t.Cleanup(func() { f.sweep(t, &gssServer{b: f.b, addr: addr}) })

	n := &stateNode{t: t, mem: f.svc, reg: h.Sessions, addr: addr}
	t.Cleanup(func() {
		for _, cl := range n.held {
			dropHeld(n.reg, cl)
			n.reg.EndClient(cl)
		}
	})

	f.svc.OpenToEveryone(t)
	krb := "carol@" + gssRealm
	carol := f.svc.AddKerberosUser(t, "carol", krb)
	file := n.file("f", []byte("held"))

	return &account{
		n: n, file: putFH(file), h: file,
		id:  vfs.Identity{Proof: vfs.ProofTicket, Evidence: vfs.Evidence{Principal: carol, Name: krb}},
		due: func() { f.clock.advance(pastRenewal) },
		new: func(complete bool) *v4client {
			cl := n.conn(0, 1)
			cl.gss = f.setUp(t, cl.c, "carol")
			return cl.session("carol", complete)
		},
	}
}

// sysAccount is an account of alice, an AUTH_SYS user the share grants
// writes, whose record is disabled at its end.
func sysAccount(t *testing.T) *account {
	t.Helper()

	n := newStateNode(t, only4)
	alice := n.mem.AddUser(t, "alice", aliceUID)
	n.mem.Grant(t, n.mem.Store.Share.ID, alice)
	h := n.file("f", []byte("held"))

	return &account{
		n: n, file: putFH(h), h: h,
		id: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: aliceUID, GID: aliceUID}},
		new: func(complete bool) *v4client {
			return n.conn(aliceUID, 1).session("alice", complete)
		},
		end: func() { n.mem.DisableUser(t, alice) },
		due: func() { n.mem.Clock.Advance(pastRenewal) },
	}
}

// openRefused fails t unless c's OPEN of f, which grants state, is
// NFS4ERR_ACCESS.
func (a *account) openRefused(t *testing.T, c *v4client, owner string) {
	t.Helper()
	c.do(putFH(a.n.mem.Store.Root), open4(0, shareAccessBoth, c.id, owner, false, "f")).
		want(t, "an OPEN by the gone account", nfs4OK, nfs4ErrAccess)
}

// A client whose account is deleted or disabled after it opened a file closes
// the open: CLOSE only gives state back, so the account is release-only, and a
// new OPEN of the file, which grants state, is still NFS4ERR_ACCESS (RFC 18
// section 3.7, RFC 19 section 3.1). Catches a CLOSE refused at resolution,
// which leaves the open blocking every other client until the lease ends.
func TestAGoneAccountClosesItsOpenOverLoopback(t *testing.T) {
	for _, row := range accounts {
		t.Run(row.name, func(t *testing.T) {
			a := row.make(t)
			c := a.new(true)
			open := c.opened("f", "oa", shareAccessBoth)

			a.end()

			c.do(a.file, close4(0, open)).want(t, "the CLOSE by "+row.name, nfs4OK, nfs4OK)
			a.openRefused(t, c, "ob")
		})
	}
}

// A client whose account is deleted or disabled after it locked a range
// releases it with LOCKU, which only gives state back, while a LOCK of another
// range under the same lock state, and a READ under the open, are still
// NFS4ERR_ACCESS. Catches a LOCKU refused at resolution, which leaves the lock
// blocking every other client until the lease ends, and a LOCK let through
// with it.
func TestAGoneAccountUnlocksOverLoopback(t *testing.T) {
	for _, row := range accounts {
		t.Run(row.name, func(t *testing.T) {
			a := row.make(t)
			c := a.new(true)
			open := c.opened("f", "oa", shareAccessBoth)
			r := c.do(a.file, lockNew4(writeLock, 0, 10, 0, open, 0, c.id, "la"))
			r.want(t, "the LOCK", nfs4OK, nfs4OK)
			lock := r.stateid(t, 1)

			a.end()

			r = c.do(a.file, locku4(writeLock, 0, lock, 0, 10))
			r.want(t, "the LOCKU by "+row.name, nfs4OK, nfs4OK)
			c.do(a.file, lockExist4(writeLock, 20, 10, r.stateid(t, 1), 0)).
				want(t, "a LOCK by "+row.name, nfs4OK, nfs4ErrAccess)
			c.do(a.file, read4(open, 0, 4)).want(t, "a READ by "+row.name, nfs4OK, nfs4ErrAccess)
		})
	}
}

// A client whose account is deleted or disabled after it locked and unlocked
// a range frees the lock state, which holds no lock, with FREE_STATEID, which
// only gives state back, while a WRITE under the open is still
// NFS4ERR_ACCESS. Catches a FREE_STATEID refused at resolution.
func TestAGoneAccountFreesItsStateOverLoopback(t *testing.T) {
	for _, row := range accounts {
		t.Run(row.name, func(t *testing.T) {
			a := row.make(t)
			c := a.new(true)
			open := c.opened("f", "oa", shareAccessBoth)
			r := c.do(a.file, lockNew4(writeLock, 0, 10, 0, open, 0, c.id, "la"))
			r.want(t, "the LOCK", nfs4OK, nfs4OK)
			r = c.do(a.file, locku4(writeLock, 0, r.stateid(t, 1), 0, 10))
			r.want(t, "the LOCKU", nfs4OK, nfs4OK)
			lock := r.stateid(t, 1)

			a.end()

			c.do(freeStateid4(lock)).want(t, "the FREE_STATEID by "+row.name, nfs4OK)
			c.do(a.file, write4(open, 0, []byte("gone"))).want(t, "a WRITE by "+row.name, nfs4OK, nfs4ErrAccess)
		})
	}
}

// A client whose account is deleted or disabled after it opened a file tests
// the open's stateid with TEST_STATEID, which grants nothing and reads no
// data, and is told it is valid, while a READ under it is still
// NFS4ERR_ACCESS. Catches a TEST_STATEID refused at resolution, which tells
// the client nothing of the state it still has to give back.
func TestAGoneAccountTestsItsStateOverLoopback(t *testing.T) {
	for _, row := range accounts {
		t.Run(row.name, func(t *testing.T) {
			a := row.make(t)
			c := a.new(true)
			open := c.opened("f", "oa", shareAccessBoth)

			a.end()

			tested(t, c, "the TEST_STATEID by "+row.name, open, nfs4OK)
			c.do(a.file, read4(open, 0, 4)).want(t, "a READ by "+row.name, nfs4OK, nfs4ErrAccess)
		})
	}
}

// A client whose account is deleted or disabled before it ended its reclaim
// ends it with RECLAIM_COMPLETE, which only gives up its claim to state it
// held, while an OPEN is still NFS4ERR_ACCESS. Catches a RECLAIM_COMPLETE
// refused at resolution, which leaves the client's grace open.
func TestAGoneAccountCompletesItsReclaimOverLoopback(t *testing.T) {
	for _, row := range accounts {
		t.Run(row.name, func(t *testing.T) {
			a := row.make(t)
			c := a.new(false)

			a.end()

			c.do(reclaimComplete4).want(t, "the RECLAIM_COMPLETE by "+row.name, nfs4OK)
			a.openRefused(t, c, "oa")
		})
	}
}

// A delegation is returned over the wire after the account that holds it is
// deleted or disabled: the COMPOUND's SEQUENCE, past the renewal interval,
// renews the client's lease resolving no one, and the DELEGRETURN behind it,
// on the holder's session, is served, while a new OPEN is still
// NFS4ERR_ACCESS (RFC 18 section 3.7). Catches a renewal, or a return, that
// starts resolving the principal: the client could then never give the
// delegation back.
func TestAGoneAccountReturnsItsDelegationOverLoopback(t *testing.T) {
	for _, row := range accounts {
		t.Run(row.name, func(t *testing.T) {
			a := row.make(t)
			c := a.new(true)
			sid := a.n.delegateAs(c, a.h, a.id)

			a.end()
			a.due()

			c.do(a.file, delegReturn4(sid)).want(t, "the DELEGRETURN by "+row.name, nfs4OK, nfs4OK)
			a.openRefused(t, c, "ob")
		})
	}
}
