package protocol

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// What the security stage relies on in the sessions a connection holds. Catches a
// session found where it is not held, or lost where it is, and one whose keys,
// opens or trees are not the same on each of its connections.
func TestAConnectionHoldsItsSessions(t *testing.T) {
	newRegistry := func() serving { return serving{noSessions()} }
	signer := func() *Signer { return newSigner(SigningAESGMAC, make([]byte, aes128)) }
	want := func(t *testing.T, what string, on *ConnSessions, session uint64, by *Signer) {
		t.Helper()
		if h := on.Held(session); h == nil || h.Signer != by {
			t.Errorf("%s: held as %+v, want by signer %p", what, h, by)
		}
	}
	none := func(t *testing.T, what string, on *ConnSessions, session uint64) {
		t.Helper()
		if h := on.Held(session); h != nil {
			t.Errorf("%s: held as %+v, want not held", what, h)
		}
	}
	t.Run("a session is held where it was set up or bound", func(t *testing.T) {
		r := newRegistry()
		a, b, c := r.connect(), r.connect(), r.connect()
		onA, onB := signer(), signer()
		id := r.setUp(a, Held{Signer: onA})
		want(t, "where it was set up", a, id, onA)
		none(t, "on another connection", b, id)
		r.bind(b, id, onB)
		want(t, "where it was set up, once bound elsewhere", a, id, onA)
		want(t, "where it is bound", b, id, onB)
		none(t, "on a third connection", c, id)
	})
	t.Run("a session with no key is held where it was set up, until it ends", func(t *testing.T) {
		r := newRegistry()
		a, b := r.connect(), r.connect()
		id := r.setUp(a, Held{})
		want(t, "where it was set up", a, id, nil)
		none(t, "on another connection", b, id)
		r.end(id)
		none(t, "once it ended", a, id)
	})
	t.Run("an ID of no session is not held", func(t *testing.T) {
		r := newRegistry()
		a := r.connect()
		id := r.setUp(a, Held{Signer: signer()})
		for _, other := range []uint64{0, id + 1, ^uint64(0)} {
			none(t, "an ID of no session", a, other)
		}
	})
	t.Run("an ended session is held nowhere, and its signer signs on", func(t *testing.T) {
		r := newRegistry()
		a, b := r.connect(), r.connect()
		id, other := r.setUp(a, Held{Signer: signer()}), r.setUp(a, Held{})
		r.bind(b, id, signer())
		h := a.Held(id)
		r.end(id)
		none(t, "where it was set up", a, id)
		none(t, "where it was bound", b, id)
		want(t, "another session", a, other, nil)
		msg := request(cmdRead, 0, 0, 1, 8, 0)
		h.Signer.Sign(msg)
		if *(*wire.Header)(msg).Signature() == ([wire.SignatureLen]byte{}) {
			t.Error("the signer of an ended session signs nothing")
		}
	})
	t.Run("a bound connection holds the session's own sealer, opens and trees", func(t *testing.T) {
		r := newRegistry()
		a, b, c := r.connect(), r.connect(), r.connect()
		sealer := newSealer(CipherAES128GCM, make([]byte, aes128), make([]byte, aes128))
		id := r.setUp(a, Held{Signer: signer(), Sealer: sealer})
		r.bind(b, id, signer())
		tree := mustAdd(t, a.Held(id).Session.Trees)
		onA, onB := a.Held(id), b.Held(id)
		if onA.Sealer != sealer || onB.Sealer != sealer {
			t.Errorf("the session is encrypted by %p where it was set up and by %p where it is bound, want %p", onA.Sealer, onB.Sealer, sealer)
		}
		if onA.Session == nil || onA.Session.ID != id || onA.Files == nil || onB.Session != onA.Session || onB.Files != onA.Files {
			t.Errorf("held as %+v and, bound, as %+v; want one session %d and one table of opens", onA, onB, id)
		}
		if onA.tree(tree.ID) != tree || onB.tree(tree.ID) != tree {
			t.Errorf("its tree is %p and, bound, %p; want %p", onA.tree(tree.ID), onB.tree(tree.ID), tree)
		}
		if other := c.Held(r.setUp(c, Held{})); other.tree(tree.ID) != nil || onA.tree(tree.ID+1) != nil {
			t.Error("a tree is found on another session, or under another ID")
		}
		onA.Session.Trees.Remove(tree.ID)
		if onA.tree(tree.ID) != nil || onB.tree(tree.ID) != nil {
			t.Error("a disconnected tree is still found")
		}
	})
	t.Run("a sign-in anew keeps all but the session's kind", func(t *testing.T) {
		r := newRegistry()
		a, b := r.connect(), r.connect()
		id := r.setUp(a, Held{Signer: signer(), Sealer: newSealer(CipherAES128GCM, make([]byte, aes128), make([]byte, aes128))})
		r.bind(b, id, signer())
		tree := mustAdd(t, a.Held(id).Session.Trees).ID
		for name, on := range map[string]*ConnSessions{"where it was set up": a, "where it is bound": b} {
			was, before := on.Held(id), *on.Held(id)
			r.signInAgain(id, SessionGuest)
			now := on.Held(id)
			if now.Signer != was.Signer || now.Sealer != was.Sealer || now.Files != was.Files || now.tree(tree) != was.tree(tree) || now.tree(tree) == nil {
				t.Errorf("%s: held as %+v, then as %+v; want one signer, sealer, table and tree", name, was, now)
			}
			if now.Session.ID != id || now.Session.Kind != SessionGuest {
				t.Errorf("%s: the session is %+v, want %d as a guest", name, now.Session, id)
			}
			if *was != before || was.Session == now.Session {
				t.Errorf("%s: what a request holds of the session changed under it", name)
			}
			r.signInAgain(id, SessionAuthenticated)
		}
	})
	t.Run("sessions come and go while requests are checked", func(t *testing.T) {
		r := newRegistry()
		a := r.connect()
		s := signer()
		id := r.setUp(a, Held{Signer: s})
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 200 {
					r.end(r.setUp(a, Held{Signer: signer()}))
				}
			})
			wg.Go(func() {
				for range 200 {
					if h := a.Held(id); h == nil || h.Signer != s {
						t.Errorf("a session among others that come and go: held as %+v, want by signer %p", h, s)
						return
					}
				}
			})
		}
		wg.Wait()
	})
}

// serving is a Registry whose sessions a test sets up and changes with no client.
type serving struct{ *Registry }

func (r serving) connect() *ConnSessions { return r.Connect(netip.Addr{}) }

func (r serving) setUp(on *ConnSessions, h Held) uint64 {
	s, err := on.Start()
	if err != nil {
		panic(err) // a test's own mistake: its registry has no room, or the connection closed
	}
	h.Session, s.Kind = s, SessionAuthenticated
	h.Session.Proof = &gss.Context{Proof: vfs.ProofSecret}
	on.SetUp(h)
	return h.Session.ID
}

// started is a session begun on c, to be set up.
func started(t *testing.T, c *ConnSessions) *Session {
	t.Helper()
	s, err := c.Start()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (r serving) bind(on *ConnSessions, session uint64, by *Signer) { on.Bind(session, by) }

func (r serving) signInAgain(session uint64, kind SessionKind) {
	was, _ := r.Find(session)
	now := *was
	now.Kind = kind
	_ = r.Renew(&now)
}

func (r serving) end(session uint64) { _ = r.End(context.Background(), session, true) }

// noSessions is a registry whose sessions have nothing to end at the service.
func noSessions() *Registry { return endingWith(func(context.Context, *Session, bool) {}) }

// endingWith is a registry of epoch 7 with room for 256 sessions, whose end is end.
func endingWith(end func(ctx context.Context, s *Session, logoff bool)) *Registry {
	return NewRegistry(new(atomic.Uint64), func() uint64 { return 7 }, resources.NewBudget("connection", 1<<20), end)
}

// endings is what a registry's end was called with, in order.
type endings struct {
	mu  sync.Mutex
	all []ending
}

type ending struct {
	session uint64
	logoff  bool
}

func (e *endings) end(_ context.Context, s *Session, logoff bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.all = append(e.all, ending{s.ID, logoff})
}

func (e *endings) are(t *testing.T, when string, want ...ending) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.Equal(e.all, want) {
		t.Errorf("%s, ended at the service: %v, want %v", when, e.all, want)
	}
}

// A session is named by the node epoch it was started under and by an ID that
// counts from 1 over every connection, and over every server the process builds, and
// is never given out again. Catches an ID counted for each connection or server, or
// one that comes back once its session is gone, and an epoch read once.
func TestASessionsNameIsGivenOnce(t *testing.T) {
	epoch := uint64(7)
	var ids atomic.Uint64
	server := func() *Registry {
		return NewRegistry(&ids, func() uint64 { return epoch }, resources.NewBudget("connection", 1<<20), func(context.Context, *Session, bool) {})
	}
	r := server()
	a, b := r.Connect(netip.Addr{}), r.Connect(netip.Addr{})
	first := started(t, a)
	if err := r.End(t.Context(), first.ID, true); err != nil {
		t.Fatal(err)
	}
	epoch = 8
	second, third := started(t, a), started(t, b)
	fourth := started(t, server().Connect(netip.Addr{}))
	got := []vfs.SessionRef{first.Ref(), second.Ref(), third.Ref(), fourth.Ref()}
	want := []vfs.SessionRef{{NodeEpoch: 7, ID: 1}, {NodeEpoch: 8, ID: 2}, {NodeEpoch: 8, ID: 3}, {NodeEpoch: 8, ID: 4}}
	if !slices.Equal(got, want) {
		t.Errorf("four sessions are named %v, want %v", got, want)
	}
}

// A session two connections hold ends once, when the last of them closes, and a
// LOGOFF beside the closes ends it once too. Catches a first channel lost that ends
// the session under the other, and two that go at once each taking the other for
// the last, or neither.
func TestASessionEndsOnceWithItsLastConnection(t *testing.T) {
	for _, order := range []string{"first set up, then bound", "first bound, then set up", "at once", "at once, beside a LOGOFF"} {
		t.Run(order, func(t *testing.T) {
			for range 200 {
				var ended endings
				r := serving{endingWith(ended.end)}
				a, b := r.Connect(netip.Addr{}), r.Connect(netip.Addr{})
				id := r.setUp(a, Held{})
				r.bind(b, id, nil)
				var wg sync.WaitGroup
				switch order {
				case "at once, beside a LOGOFF":
					wg.Go(func() { r.end(id) })
					fallthrough
				case "at once":
					wg.Go(func() { a.Close(t.Context()) })
					wg.Go(func() { b.Close(t.Context()) })
					wg.Wait()
				default:
					if order == "first bound, then set up" {
						a, b = b, a
					}
					a.Close(t.Context())
					ended.are(t, "with one of its two connections closed")
					if b.Held(id) == nil {
						t.Fatal("the connection left holds the session no more")
					}
					b.Close(t.Context())
				}
				if n := len(ended.all); n != 1 {
					t.Fatalf("the session was ended %d times, want once", n)
				}
				if order != "at once, beside a LOGOFF" {
					ended.are(t, "with both its connections closed", ending{id, false})
				}
				if _, ok := r.Find(id); ok || a.Held(id) != nil || b.Held(id) != nil {
					t.Fatal("the session is still found once it has ended")
				}
			}
		})
	}
}

// While one session's cleanup waits on the service, every other's is done, and
// sessions are set up and served, whether they were on the connection that closed
// or on another. Whoever names the one that is ending waits for that cleanup, or
// until its own context ends, and never runs a second. Catches a cleanup under
// the registry's lock, or one session's after another's, and a reconnect served
// before the cleanup of the session it names.
func TestASlowCleanupHoldsNoOtherSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ended endings
		const sessions = 50 // many, as a close picks their order at random
		slow, answered := uint64(1), make(chan struct{})
		r := serving{endingWith(func(ctx context.Context, s *Session, logoff bool) {
			if s.ID == slow {
				<-answered
			}
			ended.end(ctx, s, logoff)
		})}
		a, b := r.Connect(netip.Addr{}), r.Connect(netip.Addr{})
		for range sessions {
			r.setUp(a, Held{})
		}
		closed := make(chan struct{})
		go func() { a.Close(t.Context()); close(closed) }()
		synctest.Wait()

		if len(ended.all) != sessions-1 {
			t.Errorf("ended at the service while session %d waits on it: %v, want the %d others", slow, ended.all, sessions-1)
		}
		if _, ok := r.Find(2); ok {
			t.Error("a session is still found with its cleanup done")
		}
		if id := r.setUp(b, Held{}); b.Held(id) == nil {
			t.Error("a session set up meanwhile is not held")
		}
		if s, ok := r.Find(slow); !ok || s == nil {
			t.Error("the session is not found before its cleanup is done")
		}
		if b.Bind(slow, nil) || r.Renew(&Session{ID: slow}) == nil {
			t.Error("a session that is ending is bound or signed in anew")
		}
		gone, cancel := context.WithCancel(t.Context())
		cancel()
		if err := r.End(gone, slow, false); !errors.Is(err, context.Canceled) {
			t.Errorf("End, waiting on a cleanup with its context ended, answers %v", err)
		}
		waited := make(chan error, 1)
		go func() { waited <- r.End(t.Context(), slow, true) }()
		synctest.Wait()
		select {
		case err := <-waited:
			t.Errorf("End answers %v before the session's cleanup is done", err)
		case <-closed:
			t.Error("the connection's close returns before the session's cleanup is done")
		default:
		}
		close(answered)
		if err := <-waited; err != nil {
			t.Errorf("End, once the cleanup is done, answers %v", err)
		}
		<-closed
		if len(ended.all) != sessions || ended.all[sessions-1] != (ending{slow, false}) {
			t.Errorf("ended at the service: %v, want session %d last, once and not as a LOGOFF", ended.all, slow)
		}
	})
}

// A session still being set up is held by its own connection alone, with nothing in
// it, is neither bound nor signed in anew, and ends with nothing to end at the
// service; one that ended meanwhile is not set up. Catches a setup that completes
// on a connection that is gone, whose session nothing then ends.
func TestASessionInSetupEndsWithItsConnection(t *testing.T) {
	for name, end := range map[string]func(r *Registry, on *ConnSessions, session uint64){
		"the connection closes": func(_ *Registry, on *ConnSessions, _ uint64) { on.Close(t.Context()) },
		"it is ended":           func(r *Registry, _ *ConnSessions, session uint64) { _ = r.End(t.Context(), session, true) },
	} {
		t.Run(name, func(t *testing.T) {
			var ended endings
			r := endingWith(ended.end)
			a, b := r.Connect(netip.Addr{}), r.Connect(netip.Addr{})
			s := started(t, a)
			if h := a.Held(s.ID); h == nil || h.Session != nil || h.Files != nil || h.Signer != nil || h.Sealer != nil {
				t.Errorf("a session in setup is held as %+v, want with no session, opens or key", h)
			}
			if got, ok := r.Find(s.ID); !ok || got != nil {
				t.Errorf("a session in setup is found as %v, %t; want nil, true", got, ok)
			}
			if b.Bind(s.ID, nil) || r.Renew(s) == nil {
				t.Error("a session in setup is bound or signed in anew")
			}
			end(r, a, s.ID)
			if a.SetUp(Held{Session: s}) || a.Held(s.ID) != nil {
				t.Error("a session that ended is set up")
			}
			if _, ok := r.Find(s.ID); ok {
				t.Error("a session that ended in setup is still found")
			}
			ended.are(t, "a session that was never set up")
		})
	}
}

// A setup that completes while its session is ending is refused. Catches one that is
// told it succeeded and is then ended at the service, by the end of a session in setup.
func TestASessionThatIsEndingIsNotSetUp(t *testing.T) {
	r := noSessions()
	a := r.Connect(netip.Addr{})
	s := started(t, a)
	r.byID[s.ID].on = nil // as End leaves it until its cleanup is done
	if a.SetUp(Held{Session: s}) {
		t.Error("a session that is ending is set up")
	}
}

// A session signed in anew is the one found, and the one ended at the service, from
// then on, with the epoch, the address and the trees it had. Catches a renewal the
// registry keeps on the connections alone, so the end is of the identity before it,
// one that loses the session's trees or starts its lookups' bound anew, one whose end names another session to the
// service, and a LOGOFF told to the service as a lost connection.
func TestARenewedSessionIsTheOneEnded(t *testing.T) {
	var ended *Session
	var asLogoff bool
	r := serving{endingWith(func(_ context.Context, s *Session, logoff bool) { ended, asLogoff = s, logoff })}
	id := r.setUp(r.Connect(netip.MustParseAddr("192.0.2.1")), Held{})
	before, _ := r.Find(id)
	ref, client, trees, lookups := before.Ref(), before.Addr, before.Trees, before.Lookups
	if lookups == nil {
		t.Fatal("a session is set up with no bound on its lookups")
	}
	now := &Session{ID: id, Kind: SessionGuest}
	if r.Renew(now) != nil {
		t.Fatal("a session that is set up is not renewed")
	}
	if found, _ := r.Find(id); found != now || found.Ref() != ref || found.Addr != client || found.Trees != trees || found.Lookups != lookups {
		t.Errorf("found as %+v, want as renewed, %+v, named %+v, of %v, with trees %p and lookups %p", found, now, ref, client, trees, lookups)
	}
	r.end(id)
	if ended != now || !asLogoff {
		t.Errorf("ended at the service: %+v, as a LOGOFF %t; want %+v, true", ended, asLogoff, now)
	}
}

// A session holds 4 KiB of the connection-state pool from its start until its
// cleanup is done, set up or not, and one the pool has no room for is refused.
// Catches a session charged only once it is set up, one whose charge outlives it,
// and one that makes room while the service still ends it.
func TestASessionIsChargedUntilItsCleanupIsDone(t *testing.T) {
	const cost = 4096
	room := resources.NewBudget("connection", 2*cost)
	ending := int64(-1)
	r := serving{NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, func(context.Context, *Session, bool) { ending = room.Reserved() })}
	a := r.Connect(netip.Addr{})
	charged := func(when string, sessions int64) {
		t.Helper()
		if got := room.Reserved(); got != sessions*cost {
			t.Errorf("%s: %d bytes charged, want %d", when, got, sessions*cost)
		}
	}
	id := r.setUp(a, Held{})
	charged("one set up", 1)
	started(t, a)
	charged("another in setup", 2)
	if s, err := a.Start(); !errors.Is(err, ErrTooManySessions) {
		t.Errorf("a third session with room for two: %+v, %v; want ErrTooManySessions", s, err)
	}
	r.end(id)
	if ending != 2*cost {
		t.Errorf("%d bytes charged while the service ends the first, want %d", ending, 2*cost)
	}
	charged("the first ended", 1)
	started(t, a)
	charged("a third in its room", 2)
	a.Close(t.Context())
	charged("the connection closed", 0)
}

// A session's trees end with it, before the service is told: each gives back what
// it was charged, and a TREE_CONNECT still running connects none. Catches trees
// that outlive their session, and trees charged to a pool of their own, or for
// another address than the session.
func TestASessionsTreesEndWithIt(t *testing.T) {
	room := resources.NewBudget("connection", 1<<20)
	var left bool
	r := serving{NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, func(_ context.Context, s *Session, _ bool) { _, left = s.Trees.Get(1) })}
	client := netip.MustParseAddr("192.0.2.1")
	a := r.Connect(client)
	id := r.setUp(a, Held{})
	trees, before := a.Held(id).Session.Trees, room.Left(client)
	mustAdd(t, trees)
	if got := before - room.Left(client); got != costOfATree {
		t.Errorf("a tree takes %d bytes of what its session's address has left, want %d", got, costOfATree)
	}
	r.end(id)
	if left {
		t.Error("the session's tree is connected while the service ends the session")
	}
	if tree, err := trees.Add(Tree{}); !errors.Is(err, core.ErrNoSession) {
		t.Errorf("an ended session connects %+v, %v; want ErrNoSession", tree, err)
	}
	if got := room.Reserved(); got != 0 {
		t.Errorf("%d bytes are charged once the session ended, want none", got)
	}
}

// The sessions of one address hold at most a quarter of the connection-state pool,
// whatever connections they are on, and the next is refused as where the pool is
// full. Another address still starts one, and one that ends makes room. Catches a
// limit for each connection, which a client gets round by opening another, and one
// client that keeps every other from signing in.
func TestTheSessionsOfAnAddressStopAtAQuarterOfThePool(t *testing.T) {
	const cost = 4096
	room := resources.NewBudget("connection", 8*cost) // two for each address
	r := NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, func(context.Context, *Session, bool) {})
	greedy, other := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	a, b, c := r.Connect(greedy), r.Connect(greedy), r.Connect(other)
	first := started(t, a)
	if second := started(t, b); first.Addr != greedy || second.Addr != greedy {
		t.Errorf("the sessions are charged for %v and %v, want %v", first.Addr, second.Addr, greedy)
	}
	if s, err := a.Start(); !errors.Is(err, ErrTooManySessions) || !errors.Is(err, resources.ErrAddrQuarter) {
		t.Errorf("a third session of the address: %+v, %v; want ErrTooManySessions for ErrAddrQuarter", s, err)
	}
	if s := started(t, c); s.Addr != other {
		t.Errorf("the other address's session is charged for %v, want %v", s.Addr, other)
	}
	if err := r.End(t.Context(), first.ID, true); err != nil {
		t.Fatal(err)
	}
	started(t, b)
}

// A session signed in anew is charged for who its user is from then on, where that
// takes more than before, and with no room for it stays the one it was. Catches a
// charge that each sign-in adds to, one made for the address of nobody, and a session
// renewed, or ended, where its new groups found no room.
func TestASessionSignedInAnewIsChargedForWhoItIs(t *testing.T) {
	room := resources.NewBudget("connection", 1<<16)
	r := NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, func(context.Context, *Session, bool) {})
	client := netip.MustParseAddr("192.0.2.1")
	c := r.Connect(client)
	first := started(t, c)
	if !c.SetUp(Held{Session: first}) {
		t.Fatal("the session is not set up")
	}
	alone, last := room.Reserved(), first
	for _, tc := range []struct {
		groups, charged int
		err             error
	}{{10, 10, nil}, {20, 20, nil}, {20, 20, nil}, {5, 20, nil}, {20, 20, nil}, {1000, 20, ErrTooManySessions}} {
		s := &Session{ID: first.ID, Proof: groups(tc.groups)}
		if err := r.Renew(s); !errors.Is(err, tc.err) {
			t.Fatalf("signed in anew in %d groups: %v, want %v", tc.groups, err, tc.err)
		} else if err == nil {
			last = s
		}
		if got, want := room.Reserved()-alone, groups(tc.charged).IdentitySize(); got != want || room.Left(client) != 1<<14-alone-want {
			t.Errorf("signed in anew in %d groups, it is charged %d bytes, with %d left to its address; want those of %d groups, %d", tc.groups, got, room.Left(client), tc.charged, want)
		}
		if got, _ := r.Find(first.ID); got != last {
			t.Errorf("signed in anew in %d groups, the session is %+v, want %+v", tc.groups, got, last)
		}
	}
	if err := r.End(t.Context(), first.ID, true); err != nil || room.Reserved() != 0 {
		t.Errorf("once it ended, %v, %d bytes are charged; want none", err, room.Reserved())
	}
}

// groups is what a sign-in established for a user in n groups.
func groups(n int) *gss.Context {
	return &gss.Context{Evidence: vfs.Evidence{SIDs: make([]vfs.SID, n)}}
}

// A connection that closed starts and binds nothing. Catches a request that
// outlives its connection's close and leaves a session no close will end.
func TestAClosedConnectionTakesNoSession(t *testing.T) {
	r := serving{noSessions()}
	a, b := r.Connect(netip.Addr{}), r.Connect(netip.Addr{})
	id := r.setUp(b, Held{})
	a.Close(t.Context())
	if s, err := a.Start(); err == nil {
		t.Errorf("a closed connection starts session %d", s.ID)
	}
	if a.Bind(id, nil) {
		t.Error("a closed connection is bound to a session")
	}
}

// A connection shows the sessions that are set up on it or bound to it, in the
// order they joined, and one no more once it ends. Catches a session shown before
// its sign-in, one left once it is gone, one shown on another's connection, and one
// set up or bound a second time, shown twice or with its trees gone.
func TestAConnectionShowsItsSessions(t *testing.T) {
	r := serving{noSessions()}
	a, b := r.connect(), r.connect()
	shows := func(when, wantA, wantB string) {
		t.Helper()
		if onA, onB := a.Carried(), b.Carried(); onA != wantA || onB != wantB {
			t.Errorf("%s, the connections show %q and %q; want %q and %q", when, onA, onB, wantA, wantB)
		}
	}
	late := started(t, a)
	shows("with a session in setup", "", "")
	r.setUp(a, Held{})
	if b.SetUp(Held{Session: late}) {
		t.Error("a session begun on one connection is set up on another")
	}
	a.SetUp(Held{Session: late})
	shows("with two set up, the later one first", "0000000000000002,0000000000000001", "")
	b.Bind(2, nil)
	trees := late.Trees
	if a.SetUp(Held{Session: late}) || b.Bind(2, nil) || late.Trees != trees {
		t.Error("a session is set up again, or bound again to one connection, or loses its trees to a second setup")
	}
	r.setUp(b, Held{})
	shows("with one bound", "0000000000000002,0000000000000001", "0000000000000002,0000000000000003")
	r.end(2)
	shows("with the bound one ended", "0000000000000001", "0000000000000003")
	b.Close(t.Context())
	shows("with the second closed", "0000000000000001", "")
}

// A sign-in and a logoff take what they take, however many sessions their connection
// carries. Catches a list of them all that each writes anew.
func TestASignInTakesTheSameBesideManySessions(t *testing.T) {
	room := resources.NewBudget("connection", 1<<26)
	r := serving{NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, func(context.Context, *Session, bool) {})}
	c := r.connect()
	one := func() float64 { return testing.AllocsPerRun(20, func() { r.end(r.setUp(c, Held{})) }) }
	alone := one()
	for range 500 {
		r.setUp(c, Held{})
	}
	if many := one(); many > alone+20 {
		t.Errorf("a session set up and ended beside 500 makes %v allocations, against %v with none", many, alone)
	}
}

// welcoming is Protocol that sets a session up on each connection as it opens, as
// though a client had signed in on it: an input, until SESSION_SETUP signs one in.
type welcoming struct{ *Protocol }

func (p welcoming) NewConn(c *core.Conn) core.Stages {
	st := p.Protocol.NewConn(c)
	if conn := st.Security.(security).conn; c != nil {
		conn.Negotiated.Store(newEnds().Negotiated.Load())
		conn.credits.grant(1)
		serving{p.sessions}.setUp(conn.Sessions, Held{})
	}
	return st
}

// A server lists a connection's sessions with it, and ends them as it closes.
// Catches a connection's sessions wired to neither.
func TestAServersConnectionCarriesItsSessions(t *testing.T) {
	d := adapter.Deps{VFS: memory.New(t), Budgets: budgets()}
	adaptertest.CheckLeaks(t, d.Budgets)
	s := settings.DefaultSMB()
	s.Addrs, s.Port = []netip.Addr{netip.MustParseAddr("127.0.0.1")}, 0
	ended := make(chan uint64, 1)
	sessions := NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, d.Budgets.Connection, func(_ context.Context, s *Session, _ bool) { ended <- s.ID })
	tb := newRouter().table
	tb.Protocol = "smb"
	srv, err := core.NewServer(d, s, core.Listener{Services: []string{"smb"}, Network: "tcp", Protocol: welcoming{New(tb, sessions)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	c, err := net.Dial("tcp", srv.Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}][0].String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// A reply says the server has the connection.
	msg := asks(cmdRead, 0, 0, 0, 0)
	rec, err := wire.AppendFrame(nil, len(msg))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(append(rec, msg...)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, make([]byte, wire.FrameHeaderLen)); err != nil {
		t.Fatal(err)
	}
	var listed []string
	for info := range srv.Connections() {
		listed = append(listed, info.Session)
	}
	if !slices.Equal(listed, []string{"0000000000000001"}) {
		t.Errorf("the connections list sessions %q, want one, session 1's", listed)
	}
	_ = c.Close()
	select {
	case id := <-ended:
		if id != 1 {
			t.Errorf("the close ended session %d, want 1", id)
		}
	case <-time.After(10 * time.Second):
		t.Error("the connection closed and its session was not ended")
	}
}

// Only a session the same user signed in is a sign-in's previous one, and it has
// ended once EndPrevious returns, also where a LOGOFF is ending it already. Catches
// a user's session ended by another's, or by one the service named nobody for, two
// ends of one session, and a reconnect served before the cleanup of what it replaces.
func TestThePreviousSessionIsTheSameUsers(t *testing.T) {
	user := func(id byte) vfs.Principal {
		var p vfs.Principal
		p.Kind, p.ID[0] = 1, id
		return p
	}
	signed := func(kind SessionKind, by vfs.Principal) *Session {
		return &Session{Kind: kind, Proof: &gss.Context{Proof: vfs.ProofSecret, Evidence: vfs.Evidence{Principal: by}}}
	}
	for _, tc := range []struct {
		name          string
		previous, now *Session
		ends          bool
	}{
		{"the same user", signed(SessionAuthenticated, user(1)), signed(SessionAuthenticated, user(1)), true},
		{"another user", signed(SessionAuthenticated, user(1)), signed(SessionAuthenticated, user(2)), false},
		{"two users with no name", signed(SessionAuthenticated, vfs.Principal{}), signed(SessionAuthenticated, vfs.Principal{}), false},
		{"a guest under the user's name", signed(SessionAuthenticated, user(1)), signed(SessionGuest, user(1)), false},
		{"a user after a guest", signed(SessionGuest, user(1)), signed(SessionAuthenticated, user(1)), false},
	} {
		var ended endings
		r := serving{endingWith(ended.end)}
		a, b := r.connect(), r.connect()
		s := started(t, a)
		s.Kind, s.Proof = tc.previous.Kind, tc.previous.Proof
		a.SetUp(Held{Session: s})
		b.EndPrevious(t.Context(), s.ID, tc.now)
		if held := a.Held(s.ID) != nil; held == tc.ends {
			t.Errorf("%s: the previous session is held: %v, want %v", tc.name, held, !tc.ends)
		}
		if tc.ends {
			ended.are(t, tc.name, ending{s.ID, false})
		} else {
			ended.are(t, tc.name)
		}
	}
	var none endings
	r := serving{endingWith(none.end)}
	a := r.connect()
	id := r.setUp(a, Held{})
	s, _ := r.Find(id)
	s.Proof.Evidence.Principal = user(1)
	a.EndPrevious(t.Context(), id, s)
	none.are(t, "a session that names itself")
	synctest.Test(t, func(t *testing.T) {
		var ended endings
		answered := make(chan struct{})
		r := serving{endingWith(func(ctx context.Context, s *Session, logoff bool) {
			<-answered
			ended.end(ctx, s, logoff)
		})}
		a, b := r.connect(), r.connect()
		id := r.setUp(a, Held{})
		s, _ := r.Find(id)
		s.Proof.Evidence.Principal = user(1)
		go r.end(id)
		synctest.Wait()
		over := make(chan struct{})
		go func() { b.EndPrevious(t.Context(), id, signed(SessionAuthenticated, user(1))); close(over) }()
		synctest.Wait()
		select {
		case <-over:
			t.Error("EndPrevious returns before the session's cleanup is done")
		default:
		}
		close(answered)
		<-over
		ended.are(t, "a previous session that is logging off", ending{id, true})
	})
}

// A connection ends the sessions it holds, and no other's. Catches a LOGOFF that
// ends a session its client only guessed.
func TestAConnectionEndsItsOwnSessions(t *testing.T) {
	var ended endings
	r := serving{endingWith(ended.end)}
	a, b := r.connect(), r.connect()
	id := r.setUp(a, Held{})
	for _, other := range []uint64{0, id, id + 1} {
		if err := b.End(t.Context(), other, true); !errors.Is(err, core.ErrNoSession) {
			t.Errorf("ending session %d where it is not held answers %v, want core.ErrNoSession", other, err)
		}
	}
	if err := a.End(t.Context(), id, true); err != nil {
		t.Error(err)
	}
	ended.are(t, "where it is held", ending{id, true})
}
