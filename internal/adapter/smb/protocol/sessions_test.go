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
	setUp(on Sessions, h Held) uint64             // a session set up on a connection, which holds it as h
	bind(on Sessions, session uint64, by *Signer) // session bound to a connection, where by signs it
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

func (r *memRegistry) connect() Sessions { return &memSessions{r} }

func (r *memRegistry) setUp(on Sessions, h Held) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last++
	r.on[r.last] = map[Sessions]*Held{on: &h}
	return r.last
}

func (r *memRegistry) bind(on Sessions, session uint64, by *Signer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on[session][on] = &Held{Signer: by}
}

func (r *memRegistry) end(session uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.on, session)
}

func TestMemRegistryConforms(t *testing.T) {
	sessionsConformance(t, func() registry { return newMemRegistry() })
}
