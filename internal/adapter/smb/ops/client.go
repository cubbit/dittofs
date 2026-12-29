package ops

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errNoRecord is a session with no client record: the service listed the node in
// none. It says why as text alone, since an error that is a delay would have the
// request run again, on a sign-in that is over.
var errNoRecord = errors.New("smb: the node is not listed in the client's record")

// A session's end that fails is sent again after endRetry, doubling, and handed to
// the node's retrier once it has failed for endWait (RFC 20 §3.2).
const (
	endRetry = time.Second
	endWait  = 30 * time.Second
)

// recordCost is what a session is charged, beside its own cost, for its client here
// and for its end at the service, from its setup until the service has taken that
// end (RFC 24 §4.5): it bounds the ends that wait for a service that takes none.
const recordCost = 512

// Clients is the client records that this node's sessions are of: a machine's,
// which its sessions share, or a session's own. It counts the sessions of each, so
// that the node is listed in a record while it holds one and not after (RFC 14
// §2.1, RFC 22 §4.4). The zero value of the unexported fields holds none. It is
// safe for concurrent use.
//
// decision: a session counts from Join on, before the call that lists the node, and
// mu is never held across a call: the Gen of the record's entry orders the calls
// instead, so no sign-in waits for another session's end. Overturned if the service
// comes to order them itself.
type Clients struct {
	VFS   vfs.Service
	Node  [16]byte
	Epoch func() uint64 // the node's current epoch
	// Callbacks makes the value the service calls a client back through, and what
	// tells it the client's ID once it is known.
	Callbacks func() (cb vfs.Callbacks, connected func(vfs.ClientID))
	// Retry is the node's retrier, which outlives the adapter; nil drops the call.
	Retry func(call func(ctx context.Context) error)
	// Stopped reports whether the adapter has stopped.
	Stopped func() bool
	Room    *resources.Budget // what each session's recordCost is charged to, for its address
	Log     *slog.Logger

	mu     sync.Mutex
	byName map[string]*client
	of     map[uint64]counted // by the session's ID
	owed   map[vfs.ClientID][]sessionEnd
}

// counted is a session that is counted among its client's.
type counted struct {
	client *client
	charge resources.Reservation
}

// client is a record this node holds a session of.
type client struct {
	name     string
	sessions int           // counted from the step that sends its Connect or skips it
	id       vfs.ClientID  // zero until a call names it
	gen      uint64        // the latest a call answered for the node's entry
	listed   bool          // a Connect listed the node, at epoch
	epoch    uint64        // that the node was listed at
	listing  chan struct{} // closed once the Connect in flight has returned; nil with none
}

// sessionEnd is the end of one session at the service.
type sessionEnd struct {
	name    string // its client's
	client  vfs.ClientID
	session vfs.SessionRef
	how     vfs.SessionEnd
	charge  resources.Reservation // the session's, released once the service has taken this
}

// Join counts s, a user's or a guest's, among the sessions of its client, and
// returns the client's record once the node is listed in it. guid is what the
// client called its machine, and call is the request that sets s up. End ends s
// from then on; a Join that fails has ended it, or found no room for it.
func (c *Clients) Join(ctx context.Context, call vfs.Call, s *protocol.Session, guid [16]byte) (vfs.ClientID, error) {
	info := vfs.ClientInfo{Protocol: vfs.ProtocolSMB, Name: guid[:], Recovery: vfs.RecoverReconnect}
	if s.Kind == protocol.SessionGuest {
		info.Recovery = vfs.RecoverNever
	}
	if s.Kind == protocol.SessionGuest || guid == ([16]byte{}) {
		info.Name = s.Name(c.Node)
	}
	charge, err := c.Room.ReserveFor(s.Addr, recordCost)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	cl := c.byName[string(info.Name)]
	if cl == nil {
		cl = &client{name: string(info.Name)}
		put(&c.byName, cl.name, cl)
	}
	cl.sessions++
	put(&c.of, s.ID, counted{cl, charge})
	id, err := c.list(ctx, call, cl, info)
	c.mu.Unlock()
	if err != nil {
		c.End(context.WithoutCancel(ctx), s, false)
		return 0, err
	}
	return id, nil
}

// put sets m[k] to v, in a map made at its first entry.
func put[K comparable, V any](m *map[K]V, k K, v V) {
	if *m == nil {
		*m = map[K]V{}
	}
	(*m)[k] = v
}

// list returns the ID of cl's record once the node is listed in it at its current
// epoch. It waits for a Connect another session has in flight, and sends its own
// where that one failed. The caller holds mu, which is let go meanwhile.
//
// ponytail: a Connect that fails once it has listed the node, as when its
// connection closes under it, leaves an entry no session is behind, whose Gen was
// never told: it goes with the next last session of the client, or with the node's
// restart. Read the record for the entry's Gen if such entries are seen to stay.
func (c *Clients) list(ctx context.Context, call vfs.Call, cl *client, info vfs.ClientInfo) (vfs.ClientID, error) {
	for !cl.listed || cl.epoch != c.Epoch() {
		if other := cl.listing; other != nil {
			c.mu.Unlock()
			select {
			case <-other:
			case <-ctx.Done():
			}
			c.mu.Lock()
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			continue
		}
		mine, epoch := make(chan struct{}), c.Epoch()
		cl.listing = mine
		c.mu.Unlock()
		cb, connected := c.Callbacks()
		id, gen, err := c.VFS.Connect(ctx, call, info, cb)
		if err == nil {
			connected(id)
		}
		c.mu.Lock()
		cl.listing = nil
		close(mine)
		if err != nil {
			return 0, err
		}
		cl.id, cl.gen, cl.listed, cl.epoch = id, gen, true, epoch
	}
	return cl.id, nil
}

// End ends s at the service, as a LOGOFF does if logoff, and counts it no more. It
// returns once that is done, or once it has failed for endWait or until ctx ended
// and is the node's retrier's to repeat. It does nothing for a session that joined
// no client or has ended.
func (c *Clients) End(ctx context.Context, s *protocol.Session, logoff bool) {
	c.mu.Lock()
	of, ok := c.of[s.ID]
	if !ok {
		c.mu.Unlock()
		return
	}
	delete(c.of, s.ID)
	cl := of.client
	cl.sessions--
	e := sessionEnd{name: cl.name, client: cl.id, session: s.Ref(), how: vfs.SessionEnd{Logoff: logoff}, charge: of.charge}
	if cl.sessions == 0 {
		delete(c.byName, cl.name)
		e.how.Last, e.how.Gen = true, cl.gen
	}
	c.mu.Unlock()
	if e.client == 0 { // the service never named its record, so it holds nothing there
		e.charge.Release()
		return
	}
	ctx, cancel := context.WithTimeout(ctx, endWait)
	defer cancel()
	for wait := endRetry; ; wait *= 2 {
		err := c.send(ctx, &e)
		if err == nil {
			e.charge.Release()
			return
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			c.owe(e, err)
			return
		}
	}
}

// send sends e, again at each later Gen it is answered while the node holds no
// session of the client. The Gen it sent names no later listing: a crashed node,
// whose store keeps no change, is answered it each time.
func (c *Clients) send(ctx context.Context, e *sessionEnd) error {
	for {
		gen, err := c.VFS.Disconnect(ctx, vfs.Call{Caps: vfs.SMBCaps, Client: e.client, Session: e.session}, e.client, e.session, e.how)
		if errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
			return nil // the record is gone, and all it held with it
		}
		if err != nil {
			return err
		}
		// A later listing is a session's this node holds, whose own end unlists the
		// node, or, once the adapter has stopped, may be one of the adapter's after it,
		// which this one can't see.
		if gen <= e.how.Gen || c.Stopped() || c.holds(e, gen) {
			return nil
		}
		e.how.Gen = gen
	}
}

// holds reports whether the node holds a session of e's client, which then keeps
// gen for its end.
func (c *Clients) holds(e *sessionEnd, gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cl := c.byName[e.name]
	if cl == nil {
		return false
	}
	cl.id, cl.gen = e.client, max(cl.gen, gen)
	return true
}

// owe hands e, which failed with err, to the node's retrier, as one call for each
// client, which sends all the ends it is owed, in order: each closes the opens of a
// session of its own, so a later one takes the place of none (RFC 20 §3.2).
func (c *Clients) owe(e sessionEnd, err error) {
	c.Log.Warn("smb: a session's end failed and is repeated until it succeeds", "client", e.client, "err", err)
	if c.Retry == nil {
		e.charge.Release()
		return
	}
	c.mu.Lock()
	_, handed := c.owed[e.client]
	put(&c.owed, e.client, append(c.owed[e.client], e))
	c.mu.Unlock()
	if !handed {
		c.Retry(func(ctx context.Context) error { return c.pay(ctx, e.client) })
	}
}

// pay sends every end client is owed, until one fails.
func (c *Clients) pay(ctx context.Context, client vfs.ClientID) error {
	for {
		c.mu.Lock()
		if len(c.owed[client]) == 0 {
			delete(c.owed, client)
			c.mu.Unlock()
			return nil
		}
		e := c.owed[client][0]
		c.mu.Unlock()
		if err := c.send(ctx, &e); err != nil {
			return err
		}
		e.charge.Release()
		c.mu.Lock()
		c.owed[client] = slices.Delete(c.owed[client], 0, 1)
		c.mu.Unlock()
	}
}
