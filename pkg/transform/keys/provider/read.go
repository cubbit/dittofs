package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// keyLen is the length of every key a key record holds, of every kind (RFC 5
// Appendix B.2).
const keyLen = 32

// The key record states RFC 5 Appendix B.2 names. Retired records, and
// retiring export keys, are served by Get like current ones.
const (
	stateCurrent = "current"
	// stateRetiring is an export key a rotation has replaced while a location
	// still holds objects under it (RFC 5 Appendix B.3); no other kind holds it.
	stateRetiring  = "retiring"
	stateRetired   = "retired" // replaced by a rotation, still served to decode what it sealed
	stateDestroyed = "destroyed"
)

var _ keys.Provider = (*Provider)(nil)

// slot names one key record within its namespace.
type slot struct{ kind, id string }

// entry is one key record as the provider caches it. row never changes once
// the entry is in a set; key, fp and failing are written under cache.mu.
type entry struct {
	row     Row
	key     []byte   // the unwrapped key, checked against fp; nil until first served
	fp      [32]byte // its recorded fingerprint, set with key
	failing bool     // a serve of its record failed, with no key cached; logged once
}

// cache holds each namespace's key records and the keys unwrapped from them.
// A set, once installed, is never changed: a reload or an update installs a
// new one, and clears every key it does not carry over.
//
// decision: the cache learns of a change to ns's records only from this
// provider's own update and from the reload a miss or a failing record
// causes, so a record another writer marks destroyed keeps being served from
// a key already cached here until a reload or a restart. That holds while one
// node serves a store's key records, since any second node serving them,
// writer or not, keeps a key the other destroyed. Invalidate across nodes, by
// a watch on the records or a check of their version on each read, before a
// second node serves one store's key records (RFC 5 §8.2 T13).
//
// ponytail: never evicts, so every namespace's rows and every unwrapped key
// stay until stop, about 250 bytes per key: its row, record and key. Replace
// it with a bounded cache that re-reads on a miss when one node serves about
// 10⁶ namespaces.
type cache struct {
	mu     sync.RWMutex
	epochs map[entity.NamespaceID]uint64 // raised by each update of a namespace, so a load that began before it reads again
	sets   map[entity.NamespaceID]map[slot]*entry

	// updateMu orders the provider's own updates, so each one's refresh of
	// the cache lands in the order its commit did.
	//
	// ponytail: one lock for every namespace, so updates of different
	// namespaces wait on each other's transactions. Take one per namespace
	// when concurrent key creations or rotations contend on it.
	updateMu sync.Mutex

	closed bool // set by Close: nothing is installed or cached after it
}

// ErrClosed is the refusal of a call on a provider after its Close. It is
// keys.ErrMaterialUnavailable, as the keys.Provider contract requires of
// every refusal of Current and Get.
var ErrClosed = fmt.Errorf("provider: closed: %w", keys.ErrMaterialUnavailable)

// Close clears every key the cache holds and drops every namespace's cached
// records, and every later call that serves, wraps, writes or checks a key,
// or reconfigures, refuses with ErrClosed. A call under way when Close runs
// may finish, returning its own copy of a key, which its caller clears, but
// caches nothing. A write starts no claim after Close; one whose claim
// committed before Close still puts and commits, so the bucket never holds
// rows the records lack, and so does a destroy's marking under way, which
// puts nothing. RotateMasterKey stops before its next namespace or retry,
// and Run returns ErrClosed at its next period. Status, Calls and
// DestroyedSince still answer, from records that hold no key. Close is
// idempotent.
//
// ponytail: the held master keys' ciphers and the configured passphrase stay
// in memory until the provider is collected, since crypto/cipher's AEAD has
// no way to wipe its key schedule and a Go string cannot be wiped. Hold
// master keys in a cipher this package can clear, and the passphrase in a
// byte slice, if a closed provider must hold neither.
func (p *Provider) Close() {
	p.cache.mu.Lock()
	defer p.cache.mu.Unlock()
	for _, set := range p.cache.sets {
		clearKeys(set)
	}
	clear(p.cache.sets)
	p.cache.closed = true
}

// isClosed reports whether Close has run.
func (p *Provider) isClosed() bool {
	p.cache.mu.RLock()
	defer p.cache.mu.RUnlock()
	return p.cache.closed
}

// refuseClosed is ErrClosed once Close has run, and nil before.
func (p *Provider) refuseClosed() error {
	if p.isClosed() {
		return ErrClosed
	}
	return nil
}

// Open loads ns's key records, lists every destroyed one in the notice, and
// unwraps and checks every current one, returning the first that cannot be
// served as Get would return it, or a kind with two current records, which
// Current refuses, so a namespace whose keys cannot be reached does not open.
// The content wiring calls it as it opens each namespace.
func (p *Provider) Open(ctx context.Context, ns entity.NamespaceID) error {
	if err := p.refuseClosed(); err != nil {
		return err
	}
	set, err := p.load(ctx, ns)
	if err != nil {
		p.missUnlessCancelled(ctx, keys.MaterialID{Namespace: ns})
		return err
	}
	p.listDestroyed(ns, set)
	kinds := make(map[string]bool)
	for _, e := range set {
		if e.row.State != stateCurrent {
			continue
		}
		if kinds[e.row.Kind] {
			return twoCurrent(ns, e.row.Kind)
		}
		kinds[e.row.Kind] = true
		key, _, err := p.serve(ctx, ns, set, e)
		if err != nil {
			return err
		}
		clear(key)
	}
	return nil
}

// Current is the current material of kind in ns, served only as Get would
// serve it. A kind ns holds no current record of is ErrMaterialDestroyed when
// it holds a destroyed one, since a current record is replaced only by a
// destroyed one or by a newer current one; otherwise it is ErrUnknownMaterial.
// Both are answered from the cache: a kind is given only through the
// provider's own update, which refreshes it. A current record whose last serve
// failed reloads the namespace once first, so a right record written back over
// it is found.
func (p *Provider) Current(ctx context.Context, ns entity.NamespaceID, kind string) (keys.MaterialID, error) {
	p.calls.Add(1)
	if err := p.refuseClosed(); err != nil {
		return keys.MaterialID{}, err
	}

	set, err := p.set(ctx, ns)
	if err != nil {
		p.missUnlessCancelled(ctx, keys.MaterialID{Namespace: ns})
		return keys.MaterialID{}, err
	}
	cur, err := p.servedCurrent(ns, set, kind)
	if err != nil {
		return keys.MaterialID{}, err
	}
	if p.failing(cur) {
		if set, err = p.load(ctx, ns); err != nil {
			return keys.MaterialID{}, err
		}
		if cur, err = p.servedCurrent(ns, set, kind); err != nil {
			return keys.MaterialID{}, err
		}
	}
	// A data key is pinned only while the master key wrapping it was last
	// read active (RFC 5 §3.1, Appendix B.1); a decode, through Get, is not
	// refused for it.
	if kind == keys.KindDataKey {
		if err := p.stateRefusal(ns, cur.row); err != nil {
			return keys.MaterialID{}, err
		}
	}

	key, fp, err := p.serve(ctx, ns, set, cur)
	if err != nil {
		return keys.MaterialID{}, err
	}
	clear(key)
	return keys.MaterialID{Namespace: ns, Kind: kind, ID: cur.row.ID, Fingerprint: fp}, nil
}

// servedCurrent is currentOf's answer, with a kind whose current record is
// destroyed under a master key whose marking is under way answered
// unavailable, so no destroyed answer outruns the marking.
func (p *Provider) servedCurrent(ns entity.NamespaceID, set map[slot]*entry, kind string) (*entry, error) {
	cur, err := currentOf(ns, set, kind)
	if errors.Is(err, keys.ErrMaterialDestroyed) {
		for s, e := range set {
			if s.kind == kind && p.markedUnderway(e.row) {
				return nil, fmt.Errorf("provider: the current %s of namespace %s is being marked destroyed: %w", kind, ns, keys.ErrMaterialUnavailable)
			}
		}
	}
	return cur, err
}

// currentOf is the one current record of kind in set, the records of ns.
func currentOf(ns entity.NamespaceID, set map[slot]*entry, kind string) (*entry, error) {
	var cur *entry
	destroyed := false
	for s, e := range set {
		if s.kind != kind {
			continue
		}
		if !servable(kind, e.row.State) {
			// Corrupt or written by a later version: unavailable, as Get
			// answers it, never taken for a namespace with no such key.
			//
			// decision: one such record refuses the whole kind, even beside
			// a valid current record. An unnamed state never gets here from
			// metadata, which refuses it on write and fails the namespace's
			// whole Load on read, so a later version that adds a state stops
			// older nodes' reads and key writes of that namespace, and
			// RotateMasterKey's walk of every namespace, during a rolling
			// upgrade. A retiring record of a kind other than an export key
			// does get here: metadata stores it, and no writer makes one. Revisit
			// when a state is added: serve the current record beside it instead.
			return nil, fmt.Errorf("provider: namespace %s holds a %s in state %q: %w", ns, kind, e.row.State, keys.ErrMaterialUnavailable)
		}
		if e.row.State == stateDestroyed {
			destroyed = true
		}
		if e.row.State != stateCurrent {
			continue
		}
		if cur != nil {
			return nil, twoCurrent(ns, kind)
		}
		cur = e
	}
	if cur == nil && destroyed {
		return nil, fmt.Errorf("provider: the current %s of namespace %s is destroyed: %w", kind, ns, keys.ErrMaterialDestroyed)
	}
	if cur == nil {
		return nil, fmt.Errorf("provider: namespace %s holds no current %s: %w", ns, kind, keys.ErrUnknownMaterial)
	}
	return cur, nil
}

// servable reports whether a record of kind in state is one RFC 5 Appendix
// B.2 names: retiring is named only for an export key.
func servable(kind, state string) bool {
	switch state {
	case stateCurrent, stateRetired, stateDestroyed:
		return true
	case stateRetiring:
		return kind == kindExportKey
	}
	return false
}

// twoCurrent is the refusal of ns holding two current records of kind.
func twoCurrent(ns entity.NamespaceID, kind string) error {
	return fmt.Errorf("provider: namespace %s holds two current %s records: %w", ns, kind, keys.ErrMaterialUnavailable)
}

// failing reports whether e's last serve failed.
func (p *Provider) failing(e *entry) bool {
	p.cache.mu.RLock()
	defer p.cache.mu.RUnlock()
	return e.failing
}

// Get returns a copy of the content of id, looked up by its namespace, kind
// and ID; id.Fingerprint is not consulted, since the record's own is checked.
// An ID the cached records lack reloads the namespace once before it is
// ErrUnknownMaterial, so a record another writer added is found, and so does
// a cached record whose last serve failed, so a right record written back over
// it is found.
func (p *Provider) Get(ctx context.Context, id keys.MaterialID) ([]byte, error) {
	p.calls.Add(1)
	if err := p.refuseClosed(); err != nil {
		return nil, err
	}
	s := slot{id.Kind, id.ID}

	p.cache.mu.RLock()
	set := p.cache.sets[id.Namespace]
	p.cache.mu.RUnlock()

	e := set[s]
	if e == nil || p.failing(e) {
		// One load in each case: the first of a namespace never read, or the
		// reload of one whose cached rows lack the ID or hold it failing.
		var err error
		if set, err = p.load(ctx, id.Namespace); err != nil {
			p.missUnlessCancelled(ctx, id)
			return nil, err
		}
		if e = set[s]; e == nil {
			p.misses.miss(id, true)
			return nil, fmt.Errorf("provider: %s %x of namespace %s: %w", id.Kind, id.ID, id.Namespace, keys.ErrUnknownMaterial)
		}
	}

	key, _, err := p.serve(ctx, id.Namespace, set, e)
	if err != nil {
		return nil, err
	}
	return key, nil
}

// set returns ns's cached records, loading them on first use.
func (p *Provider) set(ctx context.Context, ns entity.NamespaceID) (map[slot]*entry, error) {
	p.cache.mu.RLock()
	set, ok := p.cache.sets[ns]
	p.cache.mu.RUnlock()
	if ok {
		return set, nil
	}
	return p.load(ctx, ns)
}

// load reads ns's records and installs them, keeping the key of every record
// whose state and bytes are unchanged. A failed read is
// ErrMaterialUnavailable and installs nothing. A read overtaken by an update
// of ns reads again: the update's set may be newer than the rows read, or
// older, since its commit reached the store before its set reached the cache
// and another provider's commit can land after it, and a mix of the two can
// hold a retired record as current beside its successor.
func (p *Provider) load(ctx context.Context, ns entity.NamespaceID) (map[slot]*entry, error) {
	// ponytail: rereads with no cap, so a load keeps reading while commits of
	// ns keep landing during each read: any commit raises the epoch whatever
	// its outcome, one an overtaking writer refuses included, though a write
	// refused before its commit raises nothing. Each reread waits on a Load
	// and follows a commit, and key writes are rare enough that it settles in
	// a pass or two. Cap the rereads and return an error, or hold
	// cache.updateMu across the read, which closes the window without waiting
	// on a bucket, once a profile shows loads spinning under a stream of
	// commits.
	for {
		// Load returns an ended ctx's error, so a reread stops on it.
		p.cache.mu.RLock()
		epoch := p.cache.epochs[ns]
		p.cache.mu.RUnlock()

		rows, err := p.records.Load(ctx, ns)
		if err != nil {
			return nil, fmt.Errorf("provider: load the key records of namespace %s: %w: %w", ns, keys.ErrMaterialUnavailable, err)
		}
		p.misses.settle(keys.MaterialID{Namespace: ns})

		p.cache.mu.Lock()
		if p.cache.closed {
			p.cache.mu.Unlock()
			return nil, ErrClosed
		}
		if p.cache.epochs[ns] == epoch {
			set := newSet(rows, p.cache.sets[ns])
			p.cache.sets[ns] = set
			p.noteEncrypting(rows)
			p.check.index(ns, rows)
			p.cache.mu.Unlock()
			return set, nil
		}
		p.cache.mu.Unlock()
	}
}

// loadRecords is ns's key records. A failed read is ErrMaterialUnavailable,
// unless ctx has ended: a caller's cancel says nothing of the material, so its
// error is returned unclassed.
//
// decision: load keeps classing a cancelled read ErrMaterialUnavailable beside
// the ctx error, as Get and Current have always answered, and does not use
// this; missUnlessCancelled keeps that cancel out of Status. Move load onto
// it if a read's caller must ever tell a cancel from missing material by the
// class alone.
func (p *Provider) loadRecords(ctx context.Context, ns entity.NamespaceID) ([]Row, error) {
	rows, err := p.records.Load(ctx, ns)
	switch {
	case err == nil:
		return rows, nil
	case ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		// Either sentinel: a store may answer a child ctx's, of the other kind.
		return nil, fmt.Errorf("provider: load the key records of namespace %s: %w", ns, err)
	default:
		return nil, fmt.Errorf("provider: load the key records of namespace %s: %w: %w", ns, keys.ErrMaterialUnavailable, err)
	}
}

// missUnlessCancelled records id unavailable after a failed load, unless the
// load stopped because ctx ended: a caller's cancel says nothing of the
// material, and must not reach the health condition.
func (p *Provider) missUnlessCancelled(ctx context.Context, id keys.MaterialID) {
	if ctx.Err() == nil && !p.isClosed() {
		p.misses.miss(id, false)
	}
}

// newSet builds a set of rows, a later row replacing an earlier one of its
// kind and ID, carries over from old the key of every row whose state and
// bytes are unchanged, and clears every key of old it does not carry over.
// cache.mu must be held.
func newSet(rows []Row, old map[slot]*entry) map[slot]*entry {
	set := make(map[slot]*entry, len(rows))
	for _, row := range rows {
		s := slot{row.Kind, row.ID}
		e := &entry{row: row}
		if o := old[s]; o != nil && o.row.State == row.State && bytes.Equal(o.row.Record, row.Record) {
			e.key, e.fp, e.failing = o.key, o.fp, o.failing
		}
		set[s] = e
	}
	// A new entry holds a key only by carrying it over, taking old's slice, so
	// every old entry gives up its key: a reader still holding one opens it
	// again rather than serving bytes cleared here or by a later drop.
	for s, o := range old {
		if e := set[s]; e == nil || e.key == nil {
			clear(o.key)
		}
		o.key = nil
	}
	return set
}

// clearKeys clears every key set holds. cache.mu must be held.
func clearKeys(set map[slot]*entry) {
	for _, e := range set {
		clear(e.key)
		e.key = nil
	}
}

// commit runs fn on ns's key records and key lock through the view's Update
// and then makes the cached rows those fn last saw with the rows it returned
// written over them, as Update wrote them. After an error of the view's ns's
// rows are dropped, since the commit may have happened; fn's own error
// committed nothing, so the rows stay. Every commit of a key record by the
// provider goes through commit, from its writer.
func (p *Provider) commit(ctx context.Context, ns entity.NamespaceID, fn func(seq uint64, rows []Row) (uint64, []Row, error)) error {
	p.cache.updateMu.Lock()
	defer p.cache.updateMu.Unlock()

	var seen, out []Row
	var fnErr error
	err := p.records.Update(ctx, ns, func(seq uint64, rows []Row) (uint64, []Row, error) {
		next, o, err := fn(seq, rows)
		if err == nil {
			err = p.newWrapsHeld(ns, rows, o)
		}
		seen, out, fnErr = rows, o, err
		return next, o, err
	})

	p.cache.mu.Lock()
	defer p.cache.mu.Unlock()

	if p.cache.closed {
		// The commit landed or failed as Update says, but a closed provider
		// caches nothing.
		return err
	}
	p.cache.epochs[ns]++
	if err != nil {
		if fnErr == nil {
			clearKeys(p.cache.sets[ns])
			delete(p.cache.sets, ns)
		}
		return err
	}
	set := newSet(append(seen[:len(seen):len(seen)], out...), p.cache.sets[ns])
	p.cache.sets[ns] = set
	rows := make([]Row, 0, len(set))
	for _, e := range set {
		rows = append(rows, e.row)
	}
	p.noteEncrypting(rows)
	p.check.index(ns, rows)
	return nil
}

// newWrapsHeld refuses out, the rows a commit writes over rows, ns's
// committed records, when one holds a wrap rows lacks under a master key no
// held key file holds, as a wrap made before a Reconfigure dropped its key
// does: committed, it would strand its key. A record keeping its committed
// wrap, as a retired data key does, is not judged.
func (p *Provider) newWrapsHeld(ns entity.NamespaceID, rows, out []Row) error {
	if p.kf == nil {
		return nil
	}
	for _, row := range out {
		rec, live, err := liveWrap(ns, row)
		// decision: a row that does not decode passes, since no writer mints
		// a record except through keyRecord.encode, so such a row is
		// committed bytes passed through, and stillWrapping fails closed on
		// it, so no drop completes while one exists. Refuse here too if a
		// writer can ever hand in bytes of its own.
		if err != nil || !live || p.kf.holds(rec.masterKeyID) {
			continue
		}
		kept := slices.ContainsFunc(rows, func(r Row) bool {
			old, oldLive, err := liveWrap(ns, r)
			return err == nil && oldLive && r.Kind == row.Kind && r.ID == row.ID && bytes.Equal(old.key, rec.key)
		})
		if !kept {
			return fmt.Errorf("provider: %s %x of namespace %s is wrapped under master key %x, which no held key file holds: %w", row.Kind, row.ID, ns, rec.masterKeyID, keys.ErrMaterialUnavailable)
		}
	}
	return nil
}

// serve returns a copy of e's key, e one of set, the records of ns, which the
// caller owns and clears, and its recorded fingerprint once its state, its
// unwrap and its fingerprint have been checked. The key, or the failure, is
// recorded on the installed entry holding e's record (installedFor), never
// on e once a reload replaced it; a failure beside a key that entry already
// holds serves that key. The copy is made under cache.mu, so a set replacing
// e's, which clears its key, never clears a key being read.
func (p *Provider) serve(ctx context.Context, ns entity.NamespaceID, set map[slot]*entry, e *entry) ([]byte, [32]byte, error) {
	id := keys.MaterialID{Namespace: ns, Kind: e.row.Kind, ID: e.row.ID}
	if e.row.State == stateDestroyed {
		if p.markedUnderway(e.row) {
			return nil, [32]byte{}, fmt.Errorf("provider: %s %x of namespace %s is being marked destroyed: %w", e.row.Kind, e.row.ID, ns, keys.ErrMaterialUnavailable)
		}
		p.misses.settle(id)
		return nil, [32]byte{}, fmt.Errorf("provider: %s %x of namespace %s: %w", e.row.Kind, e.row.ID, ns, keys.ErrMaterialDestroyed)
	}

	p.cache.mu.RLock()
	key, fp := bytes.Clone(e.key), e.fp
	p.cache.mu.RUnlock()
	if key != nil {
		p.misses.settle(id)
		return key, fp, nil
	}

	// decision: a reader holding an entry a new set replaced opens its record
	// again, so a serve that began before an update destroyed the record may
	// still return its key, as it would had it finished first: a destroy
	// orders against serves that start after it returns. Withdraw this if a
	// destroy must also fail serves already under way.
	// ponytail: concurrent cold reads of one key each open it, so with a key
	// service each pays its own TLS dial and Decrypt, and with the service
	// down each waits out the timeout. Put a per-entry singleflight around
	// open once a cold start shows the duplicate calls in a profile.
	key, fp, err := p.open(ctx, ns, set, e.row)
	if err != nil && ctx.Err() != nil {
		// The caller gave up, which says nothing of the key: it stays as it
		// was, and nothing is logged.
		return nil, [32]byte{}, fmt.Errorf("provider: %s %x of namespace %s: %w", e.row.Kind, e.row.ID, ns, err)
	}
	if err != nil {
		// decision: a record that fails its codec, whose two master key IDs
		// differ, whose wrap names a master key this provider does not hold,
		// whose unwrap fails or whose key no longer matches its fingerprint is
		// unavailable, never destroyed: the right record or key may come back,
		// and only a destroyed state is loss for good (RFC 5 Appendix B.4).
		// Withdraw it if a record can ever be known lost from its bytes alone.
		err = fmt.Errorf("provider: %s %x of namespace %s: %w: %w", e.row.Kind, e.row.ID, ns, keys.ErrMaterialUnavailable, err)
		p.cache.mu.Lock()
		cur := installedFor(p.cache.sets[ns], e)
		if cur != nil && cur.key != nil {
			// Another serve opened the same record meanwhile, so it is
			// served: installedFor matched its bytes, so the cached key is
			// this record's, and this caller is served it too.
			key, fp := bytes.Clone(cur.key), cur.fp
			p.cache.mu.Unlock()
			p.misses.settle(id)
			return key, fp, nil
		}
		replaced := cur == nil
		first := !replaced && !cur.failing
		if !replaced {
			cur.failing = true
			// Recorded under cache.mu, so a serve that caches the key after
			// this settles it after this too, and Status never keeps it.
			p.misses.miss(id, false)
		}
		p.cache.mu.Unlock()
		if replaced {
			// A set replaced e's record meanwhile, such as one destroying it
			// or its master key, so e's failure says nothing of the record now
			// installed: it is neither logged nor recorded as a miss, and the
			// next read of the installed entry reports its own state. A reload
			// that carried the record over unchanged replaced nothing.
			return nil, [32]byte{}, err
		}
		if first {
			p.log.Error("key record cannot be served", "namespace", ns.String(), "kind", e.row.Kind, "id", fmt.Sprintf("%x", e.row.ID), "err", err)
		}
		return nil, [32]byte{}, err
	}

	p.cache.mu.Lock()
	// A key is cached only in an installed entry, so a set that replaced e
	// meanwhile, and cleared what it dropped, leaves no key behind in e.
	if cur := installedFor(p.cache.sets[ns], e); cur != nil {
		clear(cur.key) // a concurrent serve's, which readers only copy under the lock
		cur.key, cur.fp, cur.failing = key, fp, false
		key = bytes.Clone(key)
		// Settled under cache.mu, as a miss is recorded, and only for the
		// installed record: a replaced one's success says nothing of it.
		p.misses.settle(id)
	}
	p.cache.mu.Unlock()
	return key, fp, nil
}

// installedFor is the entry of set, ns's installed records, holding e's
// record: e itself, or the entry a reload carried the same state and bytes
// into; nil once a set replaced the record. cache.mu must be held.
func installedFor(set map[slot]*entry, e *entry) *entry {
	cur := set[slot{e.row.Kind, e.row.ID}]
	if cur == e || cur != nil && cur.row.State == e.row.State && bytes.Equal(cur.row.Record, e.row.Record) {
		return cur
	}
	return nil
}

// open decodes row's record of ns, whose records are set, and returns its key,
// unwrapped when it is wrapped, and its recorded fingerprint, which the key
// must match. A state RFC 5 does not name, corrupted or written by a later
// version, opens nothing, nor does retiring on any kind but an export key.
func (p *Provider) open(ctx context.Context, ns entity.NamespaceID, set map[slot]*entry, row Row) ([]byte, [32]byte, error) {
	if !servable(row.Kind, row.State) || row.State == stateDestroyed {
		return nil, [32]byte{}, fmt.Errorf("%w: a %s in state %q", errKeyRecord, row.Kind, row.State)
	}
	rec, err := decodeKeyRecord(row.Record)
	if err != nil {
		return nil, [32]byte{}, err
	}

	var key []byte
	if len(rec.masterKeyID) == 0 {
		// Only a non-encrypting namespace's chunk-ID key is held in the clear:
		// a clear record of another kind, or in a namespace holding a data or
		// chunking key, is a forged one, since nothing binds a clear key.
		if row.Kind != keys.KindChunkIDKey || encrypts(set) {
			return nil, [32]byte{}, fmt.Errorf("%w: a %s held in the clear", errKeyRecord, row.Kind)
		}
		key = bytes.Clone(rec.key)
	} else {
		s, err := parseStoredWrap(rec.key)
		if err != nil {
			return nil, [32]byte{}, err
		}
		if !bytes.Equal(s.masterKeyID, rec.masterKeyID) {
			return nil, [32]byte{}, fmt.Errorf("%w: record names master key %x, its wrap %x", errKeyRecord, rec.masterKeyID, s.masterKeyID)
		}
		if key, err = p.unwrap(ctx, rec.key, wrapAAD(ns[:], row.Kind, row.ID)); err != nil {
			return nil, [32]byte{}, err
		}
	}

	if len(key) != keyLen {
		clear(key)
		return nil, [32]byte{}, fmt.Errorf("%w: a %d-byte %s, not %d bytes", errKeyRecord, len(key), row.Kind, keyLen)
	}
	if fp := fingerprint(key); !hmac.Equal(fp[:], rec.fingerprint[:]) {
		clear(key)
		return nil, [32]byte{}, fmt.Errorf("key no longer matches its recorded fingerprint %x", rec.fingerprint)
	}
	return key, rec.fingerprint, nil
}

// encrypts reports whether set, a namespace's records, holds a data or
// chunking key, which only an encrypting namespace has.
//
// decision: state-blind, so a namespace whose only data key is destroyed
// still encrypts here, and shuts the escrow gate. It fails closed; read the
// states if such a namespace must ever wrap ungated.
func encrypts(set map[slot]*entry) bool {
	for s := range set {
		if encryptingKind(s.kind) {
			return true
		}
	}
	return false
}

// encryptingKind reports whether kind is one only an encrypting namespace
// holds: a data or a chunking key.
func encryptingKind(kind string) bool {
	return kind == keys.KindDataKey || kind == keys.KindChunkingKey
}

// noteEncrypting records that a namespace of the configuration encrypts once
// rows, one namespace's records, show it does, by encryptsRows. Every load
// and commit applies it, and so does the check at New to every namespace of
// the configuration, so a fresh provider gates its first wrap as one that has
// opened every namespace.
//
// decision: the latch, Provider.encrypting, is per process, sticky and never
// persisted: a namespace's first data key committed by another provider after
// this one's walk is learned here only once its records are loaded. It holds
// while one provider serves one configuration. The node's namespace creates
// each build a provider of their own and release their slot before the keys
// object's put, so the gap opens within one node too: a create opened while
// another's first data key is still in its put does not see it. It matters
// only if remote.materials moves to an unescrowed key meanwhile.
func (p *Provider) noteEncrypting(rows []Row) {
	if p.encryptsRows(rows) {
		p.encrypting.Store(true)
	}
}

// encryptsRows reports whether rows, one namespace's records, are an
// encrypting namespace of this configuration: they hold a data or chunking
// key, in any state, and are not wholly another custody's, every record that
// holds a wrap naming a master key the custody does not own. A record that
// does not decode, or a namespace whose every wrap is destroyed, counts as
// this configuration's, so the escrow gate fails closed.
//
// decision: another configuration's deleted namespace, which the listing
// reaches until its drain, shuts no gate here, so its data keys do not hold a
// non-encrypting configuration's key file to an escrow pass. Count it too if
// a namespace's records can name only another custody's keys while being
// this configuration's.
func (p *Provider) encryptsRows(rows []Row) bool {
	if !slices.ContainsFunc(rows, func(r Row) bool { return encryptingKind(r.Kind) }) {
		return false
	}
	wrapped := false
	for _, row := range rows {
		rec, err := decodeKeyRecord(row.Record)
		if err != nil {
			return true
		}
		if row.State == stateDestroyed || len(rec.masterKeyID) == 0 {
			continue
		}
		if p.custody.owns(rec.masterKeyID) {
			return true
		}
		wrapped = true
	}
	return !wrapped
}

// RecordedCurrent is the ID and fingerprint of ns's current key of kind, read
// from records alone, so it answers on a node whose provider for the store is
// not running and unwraps nothing: what the management API shows of a
// namespace's current data key. False when ns holds no record of kind, as a
// namespace that does not encrypt holds no data key. A kind with no current
// record, two, or one in a state no version names is the error Current
// answers it with, and a record that does not decode is
// keys.ErrMaterialUnavailable.
func RecordedCurrent(ctx context.Context, records KeyRecords, ns entity.NamespaceID, kind string) (keys.MaterialID, bool, error) {
	rows, err := records.Load(ctx, ns)
	if err != nil {
		return keys.MaterialID{}, false, fmt.Errorf("provider: load the key records of namespace %s: %w: %w", ns, keys.ErrMaterialUnavailable, err)
	}
	set := make(map[slot]*entry, len(rows))
	for _, row := range rows {
		if row.Kind == kind {
			set[slot{row.Kind, row.ID}] = &entry{row: row}
		}
	}
	if len(set) == 0 {
		return keys.MaterialID{}, false, nil
	}
	cur, err := currentOf(ns, set, kind)
	if err != nil {
		return keys.MaterialID{}, false, err
	}
	rec, err := decodeKeyRecord(cur.row.Record)
	if err != nil {
		return keys.MaterialID{}, false, fmt.Errorf("provider: the current %s of namespace %s: %w: %w", kind, ns, keys.ErrMaterialUnavailable, err)
	}
	return keys.MaterialID{Namespace: ns, Kind: kind, ID: cur.row.ID, Fingerprint: rec.fingerprint}, true, nil
}
