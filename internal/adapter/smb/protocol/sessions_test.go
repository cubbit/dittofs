package protocol

import (
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// registry is what sessionsConformance asks of an implementation of Sessions:
// one server's sessions.
type registry interface {
	connect() Sessions                            // the Sessions of a new connection
	setUp(on Sessions, h Held) uint64             // a session signed in on a connection, with h's keys
	bind(on Sessions, session uint64, by *Signer) // session bound to a connection, where by signs it
	signInAgain(session uint64, kind SessionKind)
	connectTree(session uint64, t *Tree)
	disconnectTree(session uint64, tree uint32)
	end(session uint64)
}

// sessionsConformance checks what the security stage relies on in an
// implementation of Sessions.
func sessionsConformance(t *testing.T, newRegistry func() registry) {
	signer := func() *Signer { return newSigner(SigningAESGMAC, make([]byte, aes128)) }
	want := func(t *testing.T, what string, on Sessions, session uint64, by *Signer) {
		t.Helper()
		if h := on.Held(session); h == nil || h.Signer != by {
			t.Errorf("%s: held as %+v, want by signer %p", what, h, by)
		}
	}
	none := func(t *testing.T, what string, on Sessions, session uint64) {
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
	t.Run("a session with no key is held", func(t *testing.T) {
		r := newRegistry()
		a := r.connect()
		want(t, "a session with no key", a, r.setUp(a, Held{}), nil)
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
		tree := &Tree{ID: 3}
		r.connectTree(id, tree)
		onA, onB := a.Held(id), b.Held(id)
		if onA.Sealer != sealer || onB.Sealer != sealer {
			t.Errorf("the session is encrypted by %p where it was set up and by %p where it is bound, want %p", onA.Sealer, onB.Sealer, sealer)
		}
		if onA.Session == nil || onA.Session.ID != id || onA.Files == nil || onB.Session != onA.Session || onB.Files != onA.Files {
			t.Errorf("held as %+v and, bound, as %+v; want one session %d and one table of opens", onA, onB, id)
		}
		if onA.tree(3) != tree || onB.tree(3) != tree {
			t.Errorf("its tree is %p and, bound, %p; want %p", onA.tree(3), onB.tree(3), tree)
		}
		if other := c.Held(r.setUp(c, Held{})); other.tree(3) != nil || onA.tree(4) != nil {
			t.Error("a tree is found on another session, or under another ID")
		}
		r.disconnectTree(id, 3)
		if onA.tree(3) != nil || onB.tree(3) != nil {
			t.Error("a disconnected tree is still found")
		}
	})
	t.Run("a sign-in anew keeps all but the session's kind", func(t *testing.T) {
		r := newRegistry()
		a, b := r.connect(), r.connect()
		id := r.setUp(a, Held{Signer: signer(), Sealer: newSealer(CipherAES128GCM, make([]byte, aes128), make([]byte, aes128))})
		r.bind(b, id, signer())
		r.connectTree(id, &Tree{ID: 3})
		for name, on := range map[string]Sessions{"where it was set up": a, "where it is bound": b} {
			was, before := on.Held(id), *on.Held(id)
			r.signInAgain(id, SessionGuest)
			now := on.Held(id)
			if now.Signer != was.Signer || now.Sealer != was.Sealer || now.Files != was.Files || now.tree(3) != was.tree(3) || now.tree(3) == nil {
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

// memRegistry is a registry in memory: how each connection that holds a session
// holds it.
type memRegistry struct {
	mu   sync.RWMutex
	last uint64
	on   map[uint64]map[Sessions]*Held
}

func newMemRegistry() *memRegistry { return &memRegistry{on: map[uint64]map[Sessions]*Held{}} }

// memSessions is the Sessions of one of r's connections.
type memSessions struct{ r *memRegistry }

func (s *memSessions) Held(session uint64) *Held {
	s.r.mu.RLock()
	defer s.r.mu.RUnlock()
	return s.r.on[session][s]
}

// memTrees is one session's trees in memory.
type memTrees struct {
	mu   sync.RWMutex
	byID map[uint32]*Tree
}

func (ts *memTrees) Get(id uint32) *Tree {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.byID[id]
}

func (r *memRegistry) connect() Sessions { return &memSessions{r} }

func (r *memRegistry) setUp(on Sessions, h Held) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last++
	h.Session = &Session{ID: r.last, Kind: SessionAuthenticated, Trees: &memTrees{byID: map[uint32]*Tree{}}}
	h.Files = &FileIDs{}
	r.on[r.last] = map[Sessions]*Held{on: &h}
	return r.last
}

func (r *memRegistry) bind(on Sessions, session uint64, by *Signer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range r.on[session] {
		bound := *h
		bound.Signer = by
		r.on[session][on] = &bound
		return
	}
}

func (r *memRegistry) signInAgain(session uint64, kind SessionKind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for on, h := range r.on[session] {
		now, s := *h, *h.Session
		s.Kind = kind
		now.Session = &s
		r.on[session][on] = &now
	}
}

// trees is the session's trees, which end with it.
func (r *memRegistry) trees(session uint64) *memTrees {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, h := range r.on[session] {
		return h.Session.Trees.(*memTrees)
	}
	return &memTrees{byID: map[uint32]*Tree{}}
}

func (r *memRegistry) connectTree(session uint64, t *Tree) {
	ts := r.trees(session)
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.byID[t.ID] = t
}

func (r *memRegistry) disconnectTree(session uint64, tree uint32) {
	ts := r.trees(session)
	ts.mu.Lock()
	defer ts.mu.Unlock()
	delete(ts.byID, tree)
}

func (r *memRegistry) end(session uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.on, session)
}

func TestMemRegistryConforms(t *testing.T) {
	sessionsConformance(t, func() registry { return newMemRegistry() })
}
