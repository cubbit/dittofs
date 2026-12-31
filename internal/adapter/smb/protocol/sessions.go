package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// ErrTooManySessions is a session there is no room to hold: the connection-state
// budget refused its cost.
var ErrTooManySessions = errors.New("smb: no room for another session")

var errConnClosed = fmt.Errorf("smb: a session started on a connection that closed: %w", core.ErrNoSession)

// errNoKey is a sign-in that proved a user and agreed no key with the client: the
// session's keys would be anyone's to derive.
var errNoKey = errors.New("smb: a sign-in that agreed no session key")

// sessionCost is what a session is charged from its start until its cleanup is
// done, set up or not, beside what its sign-in says of the user: the fixed cost of
// RFC 24 section 4.5, an NFSv4.1 session's too, which its measurement M2 settles.
const sessionCost = 4 << 10

// A connection holds at most maxSetups sessions in setup, each for at most
// setupWait between two legs of its sign-in (RFC 22 §4.1).
//
// decision: each holds what a client can start and never finish. 64, since one
// connection signs in every user of a multi-user host; 60 s, since a leg waits on
// one round trip to the directory at most. Raise the count for a host shown to
// sign in more users at once.
const (
	maxSetups = 64
	setupWait = time.Minute
)

// Registry is one server's sessions, by ID, and the connections that hold each.
// It is safe for concurrent use.
//
// decision: one table a server, and a view of it a connection. A binding and a
// setup that names a previous session look a session up whatever connection
// holds it, and every other request only among its own connection's (RFC 22
// §4.1, §4.2). Overturned if one session comes to be held by two nodes.
type Registry struct {
	ids   *atomic.Uint64
	epoch func() uint64
	room  *resources.Budget
	end   func(ctx context.Context, s *Session, logoff bool)

	mu   sync.Mutex // taken before a ConnSessions' mu
	byID map[uint64]*registered
}

// registered is a session in the registry, from its start until its cleanup is
// done.
type registered struct {
	session *Session // nil while it is being set up
	charge  resources.Reservation
	user    int64           // of charge, what is for who its user is
	on      []*ConnSessions // the connections that hold it, none once it is ending
	ended   chan struct{}   // closed once its cleanup is done
}

// NewRegistry returns a registry of no session. ids counts the sessions the
// process has started, whatever registry started them, since a node names a
// session by its ID and keeps its epoch when it builds the adapter again. epoch
// is the node's current epoch, and room is what each session's cost and
// unfinished sign-in are charged to. end is called once for each session that was
// set up, with no lock held, when the last connection to hold it closes or once
// End takes it off them all: it ends the session at the service, as a LOGOFF does
// if logoff, and returns when that is done or handed to the node's retrier,
// whether or not ctx ends.
func NewRegistry(ids *atomic.Uint64, epoch func() uint64, room *resources.Budget, end func(ctx context.Context, s *Session, logoff bool)) *Registry {
	return &Registry{ids: ids, epoch: epoch, room: room, end: end, byID: map[uint64]*registered{}}
}

// Connect is the sessions of a new connection from client: none.
func (r *Registry) Connect(client netip.Addr) *ConnSessions {
	c := &ConnSessions{r: r, client: client, held: map[uint64]*Held{}}
	c.signIns = gss.NewHeldExchanges(maxSetups, setupWait, r.room, client, func(k gss.Key) {
		id := binary.BigEndian.Uint64([]byte(k))
		if h := c.Held(id); h != nil && h.setup != nil { // and not one that is signed in anew, which stays as it is
			// The client went away: nothing is left at the service, so this waits for nothing.
			_ = r.End(context.Background(), id, false)
		}
	})
	return c
}

// Find finds a session by its ID, whatever connections hold it: false for none,
// and a nil Session for one still being set up. A session that is ending is found
// until its cleanup is done, so whoever may end it waits for that in End.
func (r *Registry) Find(session uint64) (*Session, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.byID[session]
	if e == nil {
		return nil, false
	}
	return e.session, true
}

// Renew puts s, a session signed in anew, in the place of the one of its ID on
// every connection that holds it, which keeps its keys and its opens. s takes its
// epoch, its address, its trees and its lookups from that one. It is
// core.ErrNoSession for a session that is not set up, or is ending. With no room
// for who s is, it is ErrTooManySessions, and the one before s stays.
//
// decision: a session signed in anew is a new Session, put in place whole, so a
// request runs under one identity from its start to its end (RFC 20 §4.4).
// Overturned if a sign-in must reach the requests that already run.
func (r *Registry) Renew(s *Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.byID[s.ID]
	if e == nil || e.session == nil || len(e.on) == 0 {
		return core.ErrNoSession
	}
	if err := r.identified(e, e.session.Addr, s.Proof.IdentitySize()); err != nil {
		return err
	}
	s.Epoch, s.Addr, s.Trees, s.Lookups = e.session.Epoch, e.session.Addr, e.session.Trees, e.session.Lookups
	e.session = s
	for _, c := range e.on {
		h := *c.Held(s.ID)
		h.Session = s
		c.put(s.ID, &h)
	}
	return nil
}

// identified charges e for the n bytes it takes to say who its user is, for addr,
// until its cleanup is done. A session signed in anew is charged what that takes more
// than it did before, and given nothing back. The caller holds r.mu.
func (r *Registry) identified(e *registered, addr netip.Addr, n int64) error {
	if n <= e.user {
		return nil
	}
	more, err := r.room.ReserveFor(addr, n-e.user)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTooManySessions, err)
	}
	e.charge.Merge(&more)
	e.user = n
	return nil
}

// End ends a session: no connection holds it from then on, and End returns once
// its cleanup is done. Where another call or a close ended it first, End waits
// for that one's, until ctx ends. It returns nil for an ID of no session.
func (r *Registry) End(ctx context.Context, session uint64, logoff bool) error {
	r.mu.Lock()
	e := r.byID[session]
	if e == nil {
		r.mu.Unlock()
		return nil
	}
	on := e.on
	e.on = nil
	for _, c := range on {
		c.drop(session)
	}
	r.mu.Unlock()
	if len(on) == 0 {
		select {
		case <-e.ended:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.cleanUp(ctx, session, e, logoff)
	return nil
}

// cleanUp ends session, which no connection holds any more, at the service, and
// then forgets it.
func (r *Registry) cleanUp(ctx context.Context, session uint64, e *registered, logoff bool) {
	defer func() {
		r.mu.Lock()
		delete(r.byID, session)
		r.mu.Unlock()
		e.charge.Release()
		close(e.ended)
	}()
	if e.session != nil {
		e.session.Trees.RemoveAll()
		r.end(ctx, e.session, logoff)
	}
}

// ConnSessions is the sessions one connection holds: those started on it and
// those bound to it.
type ConnSessions struct {
	r       *Registry
	client  netip.Addr     // what its sessions and sign-ins are charged for
	signIns *gss.Exchanges // of the sessions in setup, each under its session's key
	closed  bool           // guarded by r.mu

	mu      sync.RWMutex // held alone to read, and inside r.mu to write
	held    map[uint64]*Held
	carried []uint64 // those of held that are set up, in the order they joined
}

// Held is what the connection holds of session, with no Session in it while that
// is being set up.
func (c *ConnSessions) Held(session uint64) *Held {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.held[session]
}

// Start starts a session on the connection, to be set up. It returns its ID and
// the node epoch it is named under, the rest for its sign-in to fill. It is
// ErrTooManySessions where there is no room for one, or none left for its
// address, and fails once the connection is closed.
func (c *ConnSessions) Start() (*Session, error) {
	s := &Session{Epoch: c.r.epoch(), Addr: c.client}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.closed {
		return nil, errConnClosed
	}
	charge, err := c.r.room.ReserveFor(c.client, sessionCost)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTooManySessions, err)
	}
	s.ID = c.r.ids.Add(1)
	c.r.byID[s.ID] = &registered{charge: charge, on: []*ConnSessions{c}, ended: make(chan struct{})}
	c.put(s.ID, &Held{setup: &setup{session: s}})
	return s, nil
}

// signInKey is the key of session's sign-in among the connection's.
func signInKey(session uint64) gss.Key {
	return gss.Key(binary.BigEndian.AppendUint64(nil, session))
}

// SignIn runs one leg of a sign-in, on the client's token in. For session 0 it
// starts a session, whose mechanism newMech makes, and otherwise goes on with one
// this connection is setting up. It returns the session, the server's token, and,
// from the last leg, what the sign-in established, for SetUp to complete it.
//
// An error ends the session: ErrTooManySessions and gss.ErrTooManyExchanges are
// no room for one, or for who the last leg says the user is, and any other is a
// sign-in that failed. core.ErrNoSession alone ends none: no sign-in of that session
// waits here for a leg. One whose mechanism panics is ended too, and one whose next
// leg does not come in time.
func (c *ConnSessions) SignIn(ctx context.Context, session uint64, newMech func() gss.Mechanism, in []byte) (s *Session, out []byte, done *gss.Context, err error) {
	first := session == 0
	if first {
		if s, err = c.Start(); err != nil {
			return nil, nil, nil, err
		}
	} else {
		h := c.Held(session)
		if h == nil || h.setup == nil {
			return nil, nil, nil, core.ErrNoSession
		}
		s, newMech = h.setup.session, nil
	}
	id, ends := s.ID, true
	// Deferred, so that a mechanism that panics leaves no session.
	defer func() {
		if ends {
			_ = c.r.End(ctx, id, false) // one in setup has nothing at the service, so this waits for nothing
		}
	}()
	out, done, err = c.signIns.Step(ctx, signInKey(id), newMech, in)
	switch {
	case !first && errors.Is(err, gss.ErrNoExchange):
		ends = false
		return nil, nil, nil, core.ErrNoSession
	case err == nil && done != nil && done.Proof != vfs.ProofNone && len(done.Keys.Session) == 0:
		err = errNoKey
	case err == nil && done != nil:
		err = c.charge(id, done.IdentitySize())
	}
	if err != nil {
		return nil, nil, nil, err
	}
	ends = false
	return s, out, done, nil
}

// charge charges session, in setup, for the n bytes its sign-in takes to say who the
// user is.
func (c *ConnSessions) charge(session uint64, n int64) error {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	e := c.r.byID[session]
	if e == nil {
		return core.ErrNoSession // it ended while the leg ran
	}
	return c.r.identified(e, c.client, n)
}

// SignInAnew runs one leg of a sign-in of session, which is set up, on the client's
// token in. It returns the server's token and, from the last leg, what the sign-in
// established, for Renew. newMech makes the mechanism of the first leg. A session
// has one such sign-in at a time on each connection, which waits for its next leg as
// long as one of a session in setup does, outside their count, and leaves the
// session as it is when none comes. gss.ErrTooManyExchanges is no room for it to
// wait in, and any other error a sign-in that failed: neither ends the session.
func (c *ConnSessions) SignInAnew(ctx context.Context, session uint64, newMech func() gss.Mechanism, in []byte) (out []byte, done *gss.Context, err error) {
	return c.signIns.StepEstablished(ctx, signInKey(session), newMech, in)
}

// Renew is Registry.Renew.
func (c *ConnSessions) Renew(s *Session) error { return c.r.Renew(s) }

// End ends a session the connection holds, in setup or set up, as Registry.End
// does. It is core.ErrNoSession for one the connection does not hold.
func (c *ConnSessions) End(ctx context.Context, session uint64, logoff bool) error {
	if c.Held(session) == nil {
		return core.ErrNoSession
	}
	return c.r.End(ctx, session, logoff)
}

// EndPrevious ends session previous, whatever connections hold it, as the loss of
// them all does, if the user s signed in signed that one in too (MS-SMB2
// 3.3.5.5.3), and returns once its cleanup is done. It leaves any other as it is, s
// too, and says nothing of it, since a client may name a session it only guessed.
func (c *ConnSessions) EndPrevious(ctx context.Context, previous uint64, s *Session) {
	p, _ := c.r.Find(previous)
	if p == nil || previous == s.ID || p.Kind != SessionAuthenticated || s.Kind != SessionAuthenticated {
		return
	}
	if by := s.Proof.Evidence.Principal; by == (vfs.Principal{}) || by != p.Proof.Evidence.Principal {
		return
	}
	_ = c.r.End(ctx, previous, false) // fails only as ctx ends, and the setup with it
}

// SetUp completes the setup of a session Start returned on this connection, held
// as h from then on, with no tree and no open yet. It is false for a session of
// another connection, and where the session ended meanwhile: end is not called for
// that one, so whoever began it at the service ends it there.
func (c *ConnSessions) SetUp(h Held) bool {
	return c.join(h.Session.ID, func(e *registered) *Held {
		if e.session != nil || !slices.Contains(e.on, c) {
			return nil
		}
		h.Files = &FileIDs{}
		h.Session.Trees = NewTrees(c.r.room, h.Session.Addr, h.Files)
		h.Session.Lookups = &Lookups{}
		e.session = h.Session
		return &h
	})
}

// Bind binds a session to the connection, where by signs it. It is false for a
// session that is not set up or is ending, for one the connection holds already,
// and once the connection is closed.
func (c *ConnSessions) Bind(session uint64, by *Signer) bool {
	return c.join(session, func(e *registered) *Held {
		if c.closed || e.session == nil || len(e.on) == 0 || slices.Contains(e.on, c) {
			return nil
		}
		h := *e.on[0].Held(session)
		h.Signer = by
		e.on = append(e.on, c)
		return &h
	})
}

// join has the connection carry session as what as returns, under the registry's
// lock, for the session in it; and is false where there is none or as returns nil.
func (c *ConnSessions) join(session uint64, as func(*registered) *Held) bool {
	c.r.mu.Lock()
	var h *Held
	if e := c.r.byID[session]; e != nil {
		h = as(e)
	}
	if h != nil {
		c.put(session, h)
		c.mu.Lock()
		c.carried = append(c.carried, session)
		c.mu.Unlock()
	}
	c.r.mu.Unlock()
	return h != nil
}

// Close takes the connection, which is closing, off every session it holds, and
// ends those no other connection holds. It returns once their cleanup is done,
// each run on its own, so a slow one delays no other. The connection holds no
// session from then on, and no sign-in goes on.
func (c *ConnSessions) Close(ctx context.Context) {
	c.signIns.Close()
	last := map[uint64]*registered{}
	c.r.mu.Lock()
	c.closed = true
	c.mu.Lock()
	for id := range c.held {
		e := c.r.byID[id]
		e.on = slices.DeleteFunc(e.on, func(on *ConnSessions) bool { return on == c })
		if len(e.on) == 0 {
			last[id] = e
		}
	}
	c.held, c.carried = nil, nil
	c.mu.Unlock()
	c.r.mu.Unlock()
	var wg sync.WaitGroup
	for id, e := range last {
		wg.Go(func() { c.r.cleanUp(ctx, id, e, false) })
	}
	wg.Wait()
}

// put holds session as h. The caller holds r.mu, as drop's does.
func (c *ConnSessions) put(session uint64, h *Held) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held[session] = h
}

// drop has the connection hold session no more, nor a sign-in of it.
func (c *ConnSessions) drop(session uint64) {
	c.mu.Lock()
	delete(c.held, session)
	c.carried = slices.DeleteFunc(c.carried, func(id uint64) bool { return id == session })
	c.mu.Unlock()
	c.signIns.Drop(signInKey(session))
}

// Carried is the sessions the connection carries now, as core.Conn's SetSession has
// them.
func (c *ConnSessions) Carried() string {
	c.mu.RLock()
	carried := slices.Clone(c.carried)
	c.mu.RUnlock()
	ids := make([]string, len(carried))
	for i, id := range carried {
		ids[i] = fmt.Sprintf("%016x", id)
	}
	return strings.Join(ids, ",")
}
