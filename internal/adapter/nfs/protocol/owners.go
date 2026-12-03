package protocol

import (
	"container/list"
	"context"
	"net/netip"
	"sync"
	"unsafe"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The charge of an entry of the owners' table beside its reply and its key's
// owner bytes: its own fields and its list element, sized from their types,
// and an allowance for its map entry, the key, the pointer and the bucket's
// share of overhead, so the ceiling holds the memory an entry really takes.
const (
	ownerMapEntryCost = 64
	ownerEntryCost    = int64(unsafe.Sizeof(ownerEntry{})+unsafe.Sizeof(list.Element{})) + ownerMapEntryCost
)

// OwnerKey is an open owner (Client, Owner) or a stateid's Other.
type OwnerKey struct {
	Client vfs.ClientID
	Owner  string
	Other  [12]byte
}

// Sender is who sent a sequenced request as the call's identity names them,
// with no call to the service: the proof and the protection the share's
// minimums compare, the address its client rules match, and the principal a
// secret or a ticket proved or the uid a claim asserted. A reply is answered
// from the table only to a retransmission of the same Sender.
//
// decision: the sender is the identity as sent, not the caller the service
// resolves it to, since resolving a claimed uid is a call and a
// retransmission answered from the table calls nothing. So it holds every
// part of the identity admission judges a call by, and a retransmission that
// differs in one is judged by the service, as the duplicate-request cache
// keys a retry on the address too. It leaves out a claim's groups, which any
// caller claiming the uid from that address may claim alike, and a ticket's
// evidence beyond its principal, which the principal's renewed ticket
// changes. A reply answers the sender it was judged for, so a policy or
// grant changed since the first send does not reach a retransmission, as it
// does not reach one the duplicate-request cache answers. Overturned if a
// client is seen retransmitting from another address or under another
// protection and looping on NFS4ERR_BAD_SEQID, or once admission reads
// another part of the identity, which then joins it.
type Sender struct {
	Proof      vfs.ProofKind
	Protection vfs.Protection
	Principal  vfs.Principal // a secret's or a ticket's
	UID        uint32        // a claim's
	Addr       netip.Addr    // the client's, unmapped as client rules read it
}

// eviction is why the table dropped an entry to make room: a named value, so
// a recorder can count each kind once the adapter's metrics have one.
type eviction uint8

const (
	evictedSpent eviction = iota + 1 // the least recently used entry whose reply ended its state
	evictedLive                      // the least recently used other entry, once no spent one is left
)

// ownerEntry is one kept reply: the request it answered, recognized by its
// seqid, its arguments' hash and its sender, and what it is charged.
type ownerEntry struct {
	key    OwnerKey
	seqid  uint32
	sum    uint64
	sender Sender
	reply  any
	spent  bool // the reply ended the state key names
	cost   int64
	charge resources.Reservation
	at     *list.Element // in the spent or the live list
}

// Owners is this node's NFSv4.0 owners' last replies (RFC 21 section 4.2), keyed
// by the state a sequenced request names, charged to the
// connection-state budget under its own ceiling and evicted least recently
// used when either is full.
//
// A key holds one entry, replaced by the next sequenced request kept under
// it, and a request under a key waits while another under the same key runs,
// from its Last to its Keep or Pass, so a retransmission that arrives while
// the first is in the service is answered the reply the first keeps. An
// entry whose reply ended its state is spent: full, the table evicts the
// least recently used spent entry first, and a live one only once none is
// left, so leftovers never push out a live open's reply.
//
// decision: an OPEN is kept under its open owner and every other sequenced
// request under the other field of the stateid it presents, since a request
// naming only a stateid names no owner the adapter could read. So an owner's
// last reply is not one entry but one per key the owner used: a request at
// an earlier seqid of the owner whose reply another key still keeps, as an
// OPEN's under its open owner after the owner's CLOSE under the stateid, with
// the same arguments and sender, is answered that reply, where RFC 7530
// section 9.1.7 asks NFS4ERR_BAD_SEQID of any seqid but the owner's last and
// its next. Such a request is a late duplicate, which the duplicate-request
// cache answers the same way, or a client's error. An entry under a stateid
// outlives its client's DropClient, which cannot find it, and ages out.
// Overturned if a client is seen answered a reply for a request it sent
// anew, or a conformance suite's stale seqid test fails on it, then by a key
// naming the owner behind a stateid.
//
// decision: a retransmission whose reply the table no longer holds, evicted
// or kept by another node or before a restart, is judged by the service,
// NFS4ERR_BAD_SEQID, and the client recovers that owner's state: replay past
// the duplicate-request cache's retry window is best-effort, as RFC 21 section 4.2
// decides, the per-owner last reply living in one node's memory. Withdraw
// this when RFC 21 section 2.1 withdraws NFSv4.0.
//
// ponytail: one node-wide mutex over the map, the lists and the turns, held
// for a lookup and a list move, never across the service call; and
// DropClient scans the whole table for the client's open owners. Shard by key
// when the mutex profile shows contention on it, and keep an index by client
// when a lease expiry's scan shows in a profile.
type Owners struct {
	budget  *resources.Budget
	ceiling int64

	mu      sync.Mutex
	m       map[OwnerKey]*ownerEntry
	turns   map[OwnerKey]chan struct{} // a key whose turn a request holds, closed as it ends
	spent   list.List                  // spent entries, most recently used first
	live    list.List                  // every other entry, most recently used first
	charged int64                      // reserved for every entry, at most ceiling
	closed  bool                       // Close ran: Keep keeps nothing

	// evicted, when set, runs under mu at each eviction with the key
	// dropped and why; waiting, when set, runs with mu released as a Last
	// starts waiting for its key's turn. A test sets them per instance.
	evicted func(OwnerKey, eviction)
	waiting func(OwnerKey)
}

// NewOwners builds an empty table charging its entries to b, at most ceiling
// bytes of it.
func NewOwners(b *resources.Budget, ceiling int64) *Owners {
	return &Owners{budget: b, ceiling: ceiling, m: make(map[OwnerKey]*ownerEntry), turns: make(map[OwnerKey]chan struct{})}
}

// Last is the reply kept for k at seqid with the arguments' hash sum, sent
// by s. It first waits for k's turn while another request under k holds it,
// and answers ctx's error if ctx ends first. On a hit it gives the turn back;
// on a miss the caller holds it, and ends it with Keep or Pass.
func (o *Owners) Last(ctx context.Context, k OwnerKey, seqid uint32, sum uint64, s Sender) (reply any, ok bool, err error) {
	o.mu.Lock()
	for {
		turn, held := o.turns[k]
		if !held {
			break
		}
		o.mu.Unlock()
		if o.waiting != nil {
			o.waiting(k)
		}
		select {
		case <-turn:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		o.mu.Lock()
	}
	defer o.mu.Unlock()
	if e := o.m[k]; e != nil && e.seqid == seqid && e.sum == sum && e.sender == s {
		o.list(e.spent).MoveToFront(e.at)
		return e.reply, true, nil
	}
	o.turns[k] = make(chan struct{})
	return nil, false, nil
}

// Keep replaces k's entry with reply, kept at seqid with the arguments' hash
// sum, sent by s, and ends the turn the caller's Last took; size is the
// reply's encoded size, charged with k's owner bytes, and spent marks a reply
// that ended the state k names. It evicts what it must to fit under the
// ceiling and the budget, and keeps nothing where even an empty table could
// not hold it, or once Close has run.
func (o *Owners) Keep(k OwnerKey, seqid uint32, sum uint64, s Sender, reply any, size int, spent bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.end(k)
	if o.closed {
		return
	}
	if e := o.m[k]; e != nil {
		o.drop(e)
	}
	cost := int64(size) + int64(len(k.Owner)) + ownerEntryCost
	if cost > o.ceiling {
		return
	}
	for o.charged+cost > o.ceiling {
		if !o.evict() {
			return
		}
	}
	charge, err := o.budget.Reserve(cost)
	for err != nil {
		if !o.evict() {
			return
		}
		charge, err = o.budget.Reserve(cost)
	}
	e := &ownerEntry{key: k, seqid: seqid, sum: sum, sender: s, reply: reply, spent: spent, cost: cost, charge: charge}
	e.at = o.list(spent).PushFront(e)
	o.m[k] = e
	o.charged += cost
}

// Pass ends the turn the caller's Last took under k, keeping nothing: the
// request's answer is one a retransmission must have judged again.
func (o *Owners) Pass(k OwnerKey) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.end(k)
}

// DropClient drops every entry kept under an open owner of c.
func (o *Owners) DropClient(c vfs.ClientID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, e := range o.m {
		if k.Client == c && k.Other == ([12]byte{}) {
			o.drop(e)
		}
	}
}

// Close drops every entry, returning its charge, and has every later Keep
// keep nothing, so the table holds none of the budget once its adapter has
// stopped, a request still running then included (RFC 24 section 2.7).
func (o *Owners) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	for _, e := range o.m {
		o.drop(e)
	}
}

// end wakes every request waiting for k's turn and frees it.
func (o *Owners) end(k OwnerKey) {
	if turn, held := o.turns[k]; held {
		close(turn)
		delete(o.turns, k)
	}
}

// list is the spent list or the live one.
func (o *Owners) list(spent bool) *list.List {
	if spent {
		return &o.spent
	}
	return &o.live
}

// evict drops the least recently used spent entry, or with none the least
// recently used live one, and reports whether there was one.
func (o *Owners) evict() bool {
	why, l := evictedSpent, &o.spent
	if l.Len() == 0 {
		why, l = evictedLive, &o.live
	}
	back := l.Back()
	if back == nil {
		return false
	}
	e := back.Value.(*ownerEntry)
	o.drop(e)
	if o.evicted != nil {
		o.evicted(e.key, why)
	}
	return true
}

// drop forgets e and returns its charge.
func (o *Owners) drop(e *ownerEntry) {
	o.list(e.spent).Remove(e.at)
	delete(o.m, e.key)
	o.charged -= e.cost
	e.charge.Release()
}
