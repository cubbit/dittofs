package protocol

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// leasePeriod is one client lease, open state's own: a pending proposal is
// held for one, and dropped by the sweep past it.
const leasePeriod = 90 * time.Second

// pendingCost is the fixed charge of one pending entry to the
// connection-state budget: the client owner's name at its wire cap, 1 KiB,
// with the entry's own bytes inside it.
const pendingCost int64 = 1 << 10

// Pending is one proposal waiting for its confirm: the client ID and confirm
// the service's Propose answered, the minor version that proposed, and the
// ClientInfo the confirm's Connect registers, which carries the adapter's
// own bytes. Confirm is fresh for every proposal, so the client ID and Confirm
// together name one proposal: the NFSv4.0 confirm compares its verifier with
// it, and a confirm's Drop of its proposal checks it, so a later proposal under
// the same client ID is kept. An NFSv4.1 confirm is checked through the
// record's stored sequence ID, which Confirm's low 32 bits made.
type Pending struct {
	Proposal vfs.Proposal // handed to Connect only
	Minor    uint32
	Confirm  [8]byte // the adapter's own
	Info     vfs.ClientInfo
}

// pendingEntry is one held proposal with its lease and pool charge.
type pendingEntry struct {
	p       Pending
	name    string
	created time.Time
	charge  resources.Reservation
}

// Sessions is the node's table of clients pending confirmation, keyed by the
// client ID the proposal answered, with one entry per owner name, reading
// Clock for each entry's lease and drawing confirms from its random source,
// and the node's sessions, by ID and by client.
//
// decision: the table is volatile memory of the node that answered, and the
// confirm names only the client ID, so the entry is held here with the
// service's proposal handed whole to Connect, which drops the service's own
// (RFC 14 section 2.9): a proposal no confirm reaches dies with its lease
// here, and the client proposes again. Overturned by RFC 14 section 2.9's
// own trigger, a proposal that outlives the node that answered it.
type Sessions struct {
	mu     sync.Mutex
	table  map[vfs.ClientID]*pendingEntry
	byName map[string]vfs.ClientID
	budget *resources.Budget
	clk    Clock
	rnd    io.Reader

	sessions map[SessionID]*Session
	byClient map[vfs.ClientID][]*Session
	limits   map[vfs.ClientID]*limiter
	refs     atomic.Uint64
	closed   bool // Close ran: Propose and Create hold and charge nothing
}

// NewSessions builds an empty pending table, charging every entry to b's
// connection-state budget and drawing its confirms from rnd.
func NewSessions(b *resources.Budgets, clk Clock, rnd io.Reader) *Sessions {
	return &Sessions{
		table:    make(map[vfs.ClientID]*pendingEntry),
		byName:   make(map[string]vfs.ClientID),
		budget:   b.Connection,
		clk:      clk,
		rnd:      rnd,
		sessions: make(map[SessionID]*Session),
		byClient: make(map[vfs.ClientID][]*Session),
		limits:   make(map[vfs.ClientID]*limiter),
	}
}

// NewConfirm draws the adapter's own confirm: eight bytes. For NFSv4.1 only
// their low 32 bits matter, the sequence ID the confirming CREATE_SESSION must
// carry; the NFSv4.0 confirm, once it is served, compares all eight.
//
// decision: the confirm is drawn here and not taken from the service's
// proposal, because open state stores the adapter bytes Propose is handed and
// draws its own Confirm only after it has them, so nothing derived from that
// Confirm can reach the record the confirm writes. Overturned if RFC 14's
// Connect comes to write the adapter bytes it is handed.
func (s *Sessions) NewConfirm() (c [8]byte, err error) {
	s.mu.Lock()

	defer s.mu.Unlock()

	_, err = io.ReadFull(s.rnd, c[:])

	return c, err
}

// Propose holds p under its owner name, replacing the name's earlier proposal.
// A full connection-state budget is ErrDelay of DelayResources, the refusal
// the request resends against.
func (s *Sessions) Propose(name []byte, p Pending) error {
	s.mu.Lock()

	defer s.mu.Unlock()

	s.sweep()

	if s.closed {
		return &vfs.Delay{Cause: vfs.DelayResources}
	}

	cl := p.Proposal.Client

	old := s.entry(string(name), cl)
	if old == nil {
		res, err := s.budget.Reserve(pendingCost)
		if err != nil {
			return &vfs.Delay{Cause: vfs.DelayResources}
		}

		s.hold(cl, string(name), p, res)

		return nil
	}

	// Every entry costs the same, so the replaced one keeps its charge.
	delete(s.table, old.p.Proposal.Client)
	delete(s.byName, old.name)
	s.hold(cl, string(name), p, old.charge)

	return nil
}

// entry is the proposal the name or the client ID already holds, releasing
// any second entry the other key held, since one proposal answers both.
func (s *Sessions) entry(name string, cl vfs.ClientID) *pendingEntry {
	id, hasName := s.byName[name]
	byID, hasID := s.table[cl]

	switch {
	case hasName && hasID && s.table[id] != byID:
		// Two entries for one proposal: the id's is the stale one.
		delete(s.byName, byID.name)
		delete(s.table, cl)
		byID.charge.Release()

		return s.table[id]
	case hasName:
		return s.table[id]
	case hasID:
		return byID
	}

	return nil
}

// hold stores p under cl and name with the given charge.
func (s *Sessions) hold(cl vfs.ClientID, name string, p Pending, res resources.Reservation) {
	s.table[cl] = &pendingEntry{p: p, name: name, created: s.clk.Now(), charge: res}
	s.byName[name] = cl
}

// Confirm answers the proposal the confirm's client ID names, false when none
// is held or its lease has passed. It releases no charge itself: a confirm
// answered NFS4ERR_DELAY finds the proposal again on its resend, and the
// sweep alone drops what its lease has passed.
func (s *Sessions) Confirm(cl vfs.ClientID) (Pending, bool) {
	s.mu.Lock()

	defer s.mu.Unlock()

	e, ok := s.table[cl]
	if !ok || !s.clk.Now().Before(e.created.Add(leasePeriod)) {
		return Pending{}, false
	}

	return e.p, true
}

// Drop forgets the proposal the confirm's client ID names and releases its
// charge: only the confirm's writer calls it, once its write has succeeded.
// confirm is the one of the proposal the writer read: a proposal that replaced
// it since, under the same client ID, is a later SETCLIENTID's and stays.
func (s *Sessions) Drop(cl vfs.ClientID, confirm [8]byte) {
	s.mu.Lock()

	defer s.mu.Unlock()

	s.sweep()

	e, ok := s.table[cl]
	if !ok || e.p.Confirm != confirm {
		return
	}

	delete(s.byName, e.name)
	delete(s.table, cl)
	e.charge.Release()
}

// Sweep drops every proposal past its lease and releases its charges.
// Propose, Drop and Create sweep first, so an idle node holds its expired
// entries until its next call of any of them.
func (s *Sessions) Sweep() {
	s.mu.Lock()

	defer s.mu.Unlock()

	s.sweep()
}

// sweep drops every entry past its lease, releasing its charge. Propose and
// Drop run it before they change the table, and Create before it charges the
// pool; Confirm never does, since the sweep alone may drop an entry a delayed
// confirm comes back for.
func (s *Sessions) sweep() {
	now := s.clk.Now()
	for cl, e := range s.table {
		if now.Before(e.created.Add(leasePeriod)) {
			continue
		}

		delete(s.byName, e.name)
		delete(s.table, cl)
		e.charge.Release()
	}
}

// The caps a session is granted (RFC 21 section 3.1 and section 11.5), and
// what the connection-state pool charges for it.
//
// ponytail: 8 KiB per cached reply covers every non-idempotent operation's
// reply with its attributes, and bounds a session at 512 KiB however many
// clients ask for more. A client that wants a cached READ reply is told it is
// too big and asks again uncached. Raise the cap when a supported client is
// shown asking to cache replies larger than 8 KiB for operations that are not
// idempotent.
//
// ponytail: 64 slots caps one client at 64 requests in flight per session. A
// client that needs more opens a second session or uses several nodes at once
// (RFC 21 section 3.3). Raise the cap, or size it from a memory budget, when
// a single-client benchmark is limited by slots.
const (
	maxForeSlots = 64
	maxBackSlots = 16
	maxCached    = 8 << 10
	maxOps       = 128 // the compound cap of RFC 21 section 11.5
)

// The two fixed costs of RFC 24 section 4.5, proposed at 4 KiB for a session
// and 256 bytes for a slot and settled by its measurement M2. A slot's cache
// is charged beside its cost, whatever the client sends.
const (
	sessionCost int64 = 4 << 10
	slotCost    int64 = 256
)

// SessionID is a session's ID on the wire: 16 bytes drawn from the
// registry's random source.
type SessionID [16]byte

// Channel is one channel's attributes as granted.
type Channel struct {
	Slots, MaxRequest, MaxResponse, MaxCached, MaxOps uint32
}

// Callback is what a back channel is called with: the program and minor
// version the client named and the credential it asked to be called under,
// AUTH_NONE or AUTH_SYS.
type Callback struct {
	Minor, Program, Flavour uint32
	Cred                    []byte
}

// Spec is what CREATE_SESSION asks of Create: the channels as the client asked
// for them, the back channel's callback (nil: none can be called), and the
// client record's protection and bitmaps, which the session keeps.
type Spec struct {
	Fore, Back  Channel
	Callback    *Callback
	Protect     bool
	MustEnforce []uint32
	MustAllow   []uint32
}

// BackChannel is one session's back channel on this node: how the client is
// called and the connections it is bound to, in the order bound. The latest
// bound is the one called on.
type BackChannel struct {
	ID      SessionID
	Minor   uint32
	Program uint32
	Flavour uint32
	Cred    []byte
	Slots   uint32 // the callbacks in flight at once, at most maxBackSlots

	mu    sync.Mutex
	conns []*core.Conn
}

// NewBackChannel builds the back channel of session id, called as program prog
// of minor version minor under flavour and cred, with slots slots.
func NewBackChannel(
	id SessionID,
	minor, prog, flavour uint32,
	cred []byte,
	slots uint32,
) *BackChannel {
	return &BackChannel{
		ID:      id,
		Minor:   minor,
		Program: prog,
		Flavour: flavour,
		Cred:    cred,
		Slots:   slots,
	}
}

// Bind makes c the connection calls go on, moving it to the end when it was
// bound already.
func (b *BackChannel) Bind(c *core.Conn) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.conns = append(slices.DeleteFunc(b.conns, isConn(c)), c)
}

// Unbind forgets c and reports whether no connection is left.
func (b *BackChannel) Unbind(c *core.Conn) (last bool) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.conns = slices.DeleteFunc(b.conns, isConn(c))

	return len(b.conns) == 0
}

// Bound is one connection's list of the sessions it is bound to, in the order
// bound, under its own mutex: the one place a close and a bind meet (RFC 21
// section 3.4's list). The zero value is an open, empty list.
//
// decision: the back channels' Unbind is not called when a connection ends,
// which the code that serves a back channel's connection adds. Overturned by
// that code.
type Bound struct {
	mu     sync.Mutex
	closed bool
	ids    []SessionID
}

// IDs is the sessions the connection is bound to, in the order bound.
func (b *Bound) IDs() []SessionID {
	b.mu.Lock()

	defer b.mu.Unlock()

	return slices.Clone(b.ids)
}

// Has reports whether the connection is bound to the session id names.
func (b *Bound) Has(id SessionID) bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	return slices.Contains(b.ids, id)
}

// drop takes id off the list.
func (b *Bound) drop(id SessionID) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.ids = slices.DeleteFunc(b.ids, isID(id))
}

// Session is one session of a client on this node: its channels as granted,
// the client record's protection and bitmaps as they were at CREATE_SESSION,
// and the pool charge it holds until it ends.
type Session struct {
	ID        SessionID
	Ref       vfs.SessionRef
	Client    vfs.ClientID
	Fore      Channel
	BackAttrs Channel      // the back channel's attributes as answered, bound or not
	Back      *BackChannel // nil: none the client can be called on

	Protect     bool
	MustEnforce []uint32
	MustAllow   []uint32

	// lim is the client's lease limiter, whose reading and kept status the
	// session's SEQUENCEs serve.
	lim *limiter

	tab slots // the fore channel's slots, under their own mutex

	// waiting is the calls waiting behind a clone that AdmitWait let in and
	// whose release has not yet run.
	waiting atomic.Uint32

	// grace is the grace instances this session's own replies showed, which
	// its client's RECLAIM_COMPLETE names. Guarded by graceMu, taken only
	// while the kept status asks for a reclaim.
	grace   []vfs.GraceRef
	graceMu sync.Mutex

	// Guarded by Sessions.mu.
	ended  bool
	conns  []*Bound
	charge resources.Reservation
}

// slotsPerWait is how many fore-channel slots each wait behind a clone takes
// a place of: a quarter of the slots wait at once (RFC 21 section 9.3).
const slotsPerWait = 4

// waitPlaces is how many calls of a session of slots fore-channel slots may
// wait behind a clone at once: the larger of 1 and a quarter of the slots,
// rounded down.
func waitPlaces(slots uint32) uint32 {
	return max(1, slots/slotsPerWait)
}

// AdmitWait admits one call's wait behind a clone into the session's places:
// the larger of 1 and a quarter of its fore-channel slots. ok false past them;
// release gives the place back and is called once. It is a wait gate.
//
// decision: only a call that waits takes a place, since the service asks the
// gate as the wait begins, so a write to a file no clone holds never takes a
// place from one that waits. A wait refused here is answered at once
// (NFS4ERR_DELAY), so the session's other slots keep moving. A release of a
// running clone's destination (a REMOVE or a last CLOSE) takes no place: the
// service defers it rather than hold the call. A session ended while calls
// wait keeps their places until they return: DESTROY_SESSION ends no call in
// flight, and no new call can name the ended session. Withdraw the release
// rule if the service ever holds a release in the call.
func (s *Session) AdmitWait() (release func(), ok bool) {
	places := waitPlaces(s.Fore.Slots)
	for {
		n := s.waiting.Load()
		if n >= places {
			return nil, false
		}
		if s.waiting.CompareAndSwap(n, n+1) {
			return s.releaseWait, true
		}
	}
}

// releaseWait gives back the place AdmitWait took.
func (s *Session) releaseWait() { s.waiting.Add(^uint32(0)) }

// grant is ch as granted: the lesser of what was asked and the caps, at least
// one slot.
func grant(ch Channel, slots uint32) Channel {
	return Channel{
		Slots:       max(1, min(ch.Slots, slots)),
		MaxRequest:  min(ch.MaxRequest, wire.MaxRecord),
		MaxResponse: min(ch.MaxResponse, wire.MaxRecord),
		MaxCached:   min(ch.MaxCached, maxCached),
		MaxOps:      min(ch.MaxOps, maxOps),
	}
}

// cost is the pool charge of n slots of a channel caching cached bytes.
func cost(n, cached uint32) int64 {
	return int64(n) * (slotCost + int64(cached))
}

// Create registers a session of client cl asked for as sp says, granting the
// lesser of each value asked and its cap, but for the back channel's slots and
// operations, answered as offered (RFC 21 section 3.1), and charges it
// to the connection-state pool: the session's cost, and each slot's with its
// cache. Where the pool cannot charge the slots asked, the back channel gives
// way first, down to none, then the fore channel down to one slot; where it
// cannot charge that, the error is a delay of resources and nothing is kept
// (RFC 24 section 4.5).
//
// decision: a back channel given way to none still answers the call OK, with
// CONN_BACK_CHAN clear and no callbacks registered, where a client that asked
// to be called may expect an error. RFC 21 section 3.1 has a session granted
// fewer slots where the node cannot charge them, and the client sees the flag.
// Overturned if a client is seen to rely on the callback it asked for.
//
// Create takes the whole spec, and draws the session's ID itself, since the
// back channel is named by the ID it is built under.
//
// ponytail: a client may hold any number of sessions: the pool is the only
// bound. Add a cap of 16 sessions per source address, with its error row,
// when a client is seen to exhaust the pool on its own (RFC 21 section 3.3).
//
// ponytail: one mutex guards every decision of every client, where the
// service's own step is per client. Split it per client ID when a profile of
// 64 sessions shows its contention.
func (s *Sessions) Create(cl vfs.ClientID, sp Spec) (*Session, error) {
	s.mu.Lock()

	defer s.mu.Unlock()

	if s.closed {
		return nil, &vfs.Delay{Cause: vfs.DelayResources}
	}

	s.sweep() // an expired proposal's charge is not a reason to delay

	fore, back := grant(sp.Fore, maxForeSlots), grant(sp.Back, maxBackSlots)

	backSlots := uint32(0)
	if sp.Callback != nil {
		backSlots = min(sp.Back.Slots, maxBackSlots)
	}

	foreSlots := fore.Slots

	res, err := s.charge(&foreSlots, &backSlots, fore.MaxCached, back.MaxCached)
	if err != nil {
		return nil, err
	}

	fore.Slots = foreSlots

	// The back channel's slots and operations are answered as offered, since
	// the server MUST NOT change them (RFC 8881 section 18.36.3). They bound
	// nothing the node keeps: its callbacks in flight are Back.Slots, the
	// lesser of the offer and maxBackSlots and fewer where the pool cannot
	// charge them, none where the client offered none or the pool charges
	// none, which the unset CONN_BACK_CHAN flag and a nil Back say.
	back.Slots, back.MaxOps = sp.Back.Slots, sp.Back.MaxOps

	sess := &Session{
		tab:         slots{s: make([]slot, fore.Slots)},
		Client:      cl,
		Fore:        fore,
		BackAttrs:   back,
		Protect:     sp.Protect,
		MustEnforce: slices.Clone(sp.MustEnforce),
		MustAllow:   slices.Clone(sp.MustAllow),
		charge:      res,
	}

	if _, err := io.ReadFull(s.rnd, sess.ID[:]); err != nil {
		res.Release()

		return nil, fmt.Errorf("draw a session id: %w", err)
	}

	if _, dup := s.sessions[sess.ID]; dup {
		res.Release()

		return nil, fmt.Errorf("session id %x drawn twice", sess.ID)
	}

	sess.Ref = vfs.SessionRef{ID: s.refs.Add(1)}

	if sp.Callback != nil && backSlots > 0 {
		c := sp.Callback
		sess.Back = NewBackChannel(sess.ID, c.Minor, c.Program, c.Flavour, c.Cred, backSlots)
	}

	s.sessions[sess.ID] = sess
	s.byClient[cl] = append(s.byClient[cl], sess)

	lim := s.limits[cl]
	if lim == nil {
		lim = &limiter{}
		lim.last.Store(-1)
		s.limits[cl] = lim
	}

	sess.lim = lim

	return sess, nil
}

// charge reserves the session's cost and its slots, lowering back then fore
// until the pool takes them: the one reservation of the session.
func (s *Sessions) charge(fore, back *uint32, foreCached, backCached uint32) (
	resources.Reservation,
	error,
) {
	for {
		n := sessionCost + cost(*fore, foreCached) + cost(*back, backCached)

		res, err := s.budget.Reserve(n)
		if err == nil {
			return res, nil
		}

		switch {
		case *back > 0:
			*back--
		case *fore > 1:
			*fore--
		default:
			return resources.Reservation{}, &vfs.Delay{Cause: vfs.DelayResources}
		}
	}
}

// Bind binds the connection b to sess's fore channel, listing sess on it,
// and reports whether it did: not on a closed list, nor on an ended session. A
// connection already listed on it stays listed once.
// The connection's mutex is taken before the registry's, the order End keeps.
func (s *Sessions) Bind(sess *Session, b *Bound) bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	if b.closed {
		return false
	}

	s.mu.Lock()

	defer s.mu.Unlock()

	if sess.ended {
		return false
	}

	if slices.Contains(b.ids, sess.ID) {
		return true
	}

	b.ids = append(b.ids, sess.ID)
	sess.conns = append(sess.conns, b)

	return true
}

// Unbound is the connection b's close, the one place a list is closed: it
// closes b's list, so a bind after it binds nothing, and takes b off the fore
// channel of each session it listed. The connection's mutex is taken before the
// registry's, as Bind does.
func (s *Sessions) Unbound(b *Bound) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.closed = true

	s.mu.Lock()

	defer s.mu.Unlock()

	for _, id := range b.ids {
		if sess, ok := s.sessions[id]; ok {
			sess.conns = slices.DeleteFunc(sess.conns, func(o *Bound) bool {
				return o == b
			})
		}
	}

	b.ids = nil
}

// End ends the session id names, returns its charge and takes its ID off the
// list of each connection bound, and reports whether it was the client's last
// on this node. A session already ended is not last.
func (s *Sessions) End(id SessionID) (last bool) {
	return s.end(id, false)
}

// Abort takes back a session whose CREATE_SESSION failed, as End does, and
// drops the client's limiter where the session was its last and no session has
// used the limiter: no renewal reading and no accepted RECLAIM_COMPLETE mark.
// Whichever session made it, a client left with no session and a limiter
// nothing used has nothing to keep, and its ID is never made again to find it.
// A limiter a session used stays, as End leaves it, its accepted mark with it.
func (s *Sessions) Abort(id SessionID) {
	s.end(id, true)
}

func (s *Sessions) end(id SessionID, abort bool) (last bool) {
	s.mu.Lock()

	sess, ok := s.sessions[id]
	if !ok {
		s.mu.Unlock()

		return false
	}

	s.endLocked(sess)

	last = len(s.byClient[sess.Client]) == 0
	if abort && last {
		// The atomics are enough while the session being aborted is one no
		// request ever ran on, as CREATE_SESSION's rollback is: End has no
		// caller yet, and one that ends a session with a SEQUENCE still in
		// flight must read the limiter under its own lock first.
		if lim := sess.lim; lim.last.Load() < 0 && !lim.accepted.Load() {
			delete(s.limits, sess.Client)
		}
	}

	conns := sess.conns
	s.mu.Unlock()

	// The registry's lock is released first: a connection's lock is always
	// taken before it, as Bind does.
	for _, b := range conns {
		b.drop(id)
	}

	return last
}

// EndClient ends every session of cl and drops its limiter: the end of its
// lease.
func (s *Sessions) EndClient(cl vfs.ClientID) {
	s.mu.Lock()

	var ended []*Session

	for _, sess := range slices.Clone(s.byClient[cl]) {
		s.endLocked(sess)

		ended = append(ended, sess)
	}

	delete(s.limits, cl)

	s.mu.Unlock()

	for _, sess := range ended {
		for _, b := range sess.conns {
			b.drop(sess.ID)
		}
	}
}

// Close drops every proposal and ends every session, returning their charges
// to the connection-state pool, and has every later Propose and Create refused
// with a delay of resources, charging nothing, so the registry holds none of
// the pool once its adapter has stopped, a request still running then
// included (RFC 24 section 2.7).
func (s *Sessions) Close() {
	s.mu.Lock()

	s.closed = true

	for cl, e := range s.table {
		delete(s.byName, e.name)
		delete(s.table, cl)
		e.charge.Release()
	}

	var ended []*Session

	for _, sess := range s.sessions {
		s.endLocked(sess)

		ended = append(ended, sess)
	}

	clear(s.limits)

	s.mu.Unlock()

	// The registry's lock is released first: a connection's lock is always
	// taken before it, as Bind does.
	for _, sess := range ended {
		for _, b := range sess.conns {
			b.drop(sess.ID)
		}
	}
}

// endLocked takes sess out of the registry and releases its charge.
func (s *Sessions) endLocked(sess *Session) {
	sess.ended = true
	sess.charge.Release()

	delete(s.sessions, sess.ID)

	left := slices.DeleteFunc(s.byClient[sess.Client], isSession(sess))
	if len(left) == 0 {
		delete(s.byClient, sess.Client)

		// The client's limiter outlives its last session, its accepted mark
		// with it: RECLAIM_COMPLETE is the client's, not the session's (RFC 8881
		// section 18.51.3), so a session made anew is answered a second
		// completion NFS4ERR_COMPLETE_ALREADY. EndClient, the end of the lease,
		// drops it, and so does Abort for a limiter no session used.
		//
		// ponytail: a client whose last session ends and that no EndClient
		// follows keeps its limiter, a few words of memory, for the life of the
		// node: DESTROY_SESSION then DESTROY_CLIENTID, a DESTROY_CLIENTID
		// another node served, or a client gone with no callbacks to report
		// its lease's end. DESTROY_CLIENTID must call EndClient; add a sweep
		// of limiters of clients with no session and an expired lease when a
		// node is seen holding thousands of them.
		return
	}

	s.byClient[sess.Client] = left
}

// isConn matches the connection c, for slices.DeleteFunc.
func isConn(c *core.Conn) func(*core.Conn) bool {
	return func(x *core.Conn) bool {
		return x == c
	}
}

// isID matches the session ID id, for slices.DeleteFunc.
func isID(id SessionID) func(SessionID) bool {
	return func(x SessionID) bool {
		return x == id
	}
}

// isSession matches the session sess, for slices.DeleteFunc.
func isSession(sess *Session) func(*Session) bool {
	return func(x *Session) bool {
		return x == sess
	}
}
