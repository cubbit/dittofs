package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// checkPeriod is how often Run reads the master keys' primary version and
// states, RFC 9 §7.5's recheck period.
const checkPeriod = 5 * time.Minute

// masterState is the last state read of one master key.
type masterState uint8

const (
	masterUnread      masterState = iota // no state read yet
	masterActive                         // read active: it wraps and pins
	masterUnavailable                    // read in any state but active or destroyed
	masterDestroyed                      // read destroyed
)

// masterRef is one key record's master key: the record's kind and state, and
// the master key ID its record names, the one its wrap names or, for a
// destroyed record, the one its mark kept.
type masterRef struct{ kind, state, id string }

// check is what the provider knows of its master keys: the state each was
// last read in, the primary version last read, every master key a key record
// names, by namespace, and the destroyed master keys whose marking is under
// way or done.
//
// mu is taken after cache.mu, never before: load and commit index a
// namespace's records under the cache's lock.
type check struct {
	mu            sync.Mutex
	states        map[string]masterState
	primary       []byte // nil before the first read that answered
	primaryFailed bool   // the last primary-version read failed
	refs          map[entity.NamespaceID][]masterRef
	marking       map[string]struct{} // read destroyed, every mark not yet committed
	destroyed     map[string]struct{} // read destroyed, every mark committed and reported
	// repairs are the namespaces whose bucket lags a destroy's mark, true
	// while Run's pass putting it runs.
	repairs map[entity.NamespaceID]bool
}

// refsOf is the master key each record of rows names; a record held in the
// clear, one that does not decode and a destroyed one that kept no ID name
// none.
func refsOf(rows []Row) []masterRef {
	var refs []masterRef
	for _, row := range rows {
		rec, err := decodeKeyRecord(row.Record)
		if err != nil || len(rec.masterKeyID) == 0 {
			continue
		}
		refs = append(refs, masterRef{row.Kind, row.State, string(rec.masterKeyID)})
	}
	return refs
}

// index records the master keys rows, ns's records, name.
func (c *check) index(ns entity.NamespaceID, rows []Row) {
	refs := refsOf(rows)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(refs) == 0 {
		delete(c.refs, ns)
		return
	}
	c.refs[ns] = refs
}

// toRead is the master keys a check reads the state of: the primary, and at
// open every master key a record names, a destroyed record's kept ID
// included, so a marking cut short under a key that is not the primary
// resumes; on each period, every master key a live record names, so a key
// read unavailable is read again for as long as a record still names it, and
// every one whose marking has not completed. c.mu must be held.
func (c *check) toRead(atOpen bool) []string {
	ids := make(map[string]struct{})
	if c.primary != nil {
		ids[string(c.primary)] = struct{}{}
	}
	for _, refs := range c.refs {
		for _, r := range refs {
			if atOpen || r.state != stateDestroyed {
				ids[r.id] = struct{}{}
			}
		}
	}
	for id := range c.marking {
		ids[id] = struct{}{}
	}
	return slices.Sorted(maps.Keys(ids))
}

// stale reports whether a live record names a master key other than
// primary that owned says is the custody's. c.mu must be held.
func (c *check) stale(primary []byte, owned func([]byte) bool) bool {
	for _, refs := range c.refs {
		for _, r := range refs {
			if r.state != stateDestroyed && r.id != string(primary) && owned([]byte(r.id)) {
				return true
			}
		}
	}
	return false
}

// set records st as id's last state read. Destroyed is final in this
// process: once id has read destroyed, a later answer leaves it so, and a
// marking under way goes on, since a server that purges a destroyed key then
// answers it not found, which reads unavailable. A first destroyed answer
// starts id's marking.
func (c *check) set(id string, st masterState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.states[id] == masterDestroyed {
		return
	}
	c.states[id] = st
	if st == masterDestroyed {
		c.marking[id] = struct{}{}
	}
}

// isMarking reports whether id is a master key whose marking is under way.
func (c *check) isMarking(id []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.marking[string(id)]
	return ok
}

// markedUnderway reports whether row is a destroyed record whose kept master
// key's marking is under way: until it completes, such a record is
// unavailable and no notice names it, so no report outruns a mark.
func (p *Provider) markedUnderway(row Row) bool {
	if row.State != stateDestroyed {
		return false
	}
	rec, err := decodeKeyRecord(row.Record)
	return err == nil && len(rec.masterKeyID) > 0 && p.check.isMarking(rec.masterKeyID)
}

// readState reads the state of the master key id names: an error only when
// the read got no answer, which leaves the last state in force.
func (p *Provider) readState(ctx context.Context, id []byte) (masterState, error) {
	err := p.custody.state(ctx, id)
	switch {
	case err == nil:
		return masterActive, nil
	case errors.Is(err, keys.ErrMaterialDestroyed):
		return masterDestroyed, nil
	case errors.Is(err, keys.ErrMaterialUnavailable):
		return masterUnavailable, nil
	}
	return masterUnread, err
}

// readUnread reads, once, the state of each master key a wrap of wraps names
// that has no state read yet, so a key first used after the last check, an
// empty install's first or a new key file's after a swap, pins as soon as
// its records commit. A read that gets no answer leaves the key unread, its
// Pins refused until the next check.
func (p *Provider) readUnread(ctx context.Context, wraps [][]byte) {
	for _, w := range wraps {
		s, err := parseStoredWrap(w)
		if err != nil {
			continue
		}
		p.check.mu.Lock()
		st := p.check.states[string(s.masterKeyID)]
		p.check.mu.Unlock()
		if st != masterUnread {
			continue
		}
		st, err = p.readState(ctx, s.masterKeyID)
		if err != nil {
			p.log.WarnContext(ctx, "master key state read got no answer; Pins under it are refused until the next check", "master_key", fmt.Sprintf("%x", s.masterKeyID), "err", err)
			continue
		}
		p.check.set(string(s.masterKeyID), st)
	}
}

// stateRefusal is Current's refusal of row, ns's current data key, while the
// master key wrapping it was last read in a state but active: unavailable
// while it has no state read, was read in any other state, or was read
// destroyed with its marking under way; destroyed once the marking has
// committed and been reported. A record held in the clear, or that does not
// decode, is left to serve.
func (p *Provider) stateRefusal(ns entity.NamespaceID, row Row) error {
	rec, err := decodeKeyRecord(row.Record)
	if err != nil || len(rec.masterKeyID) == 0 {
		return nil
	}
	p.check.mu.Lock()
	st := p.check.states[string(rec.masterKeyID)]
	_, marking := p.check.marking[string(rec.masterKeyID)]
	p.check.mu.Unlock()
	switch {
	case st == masterActive:
		return nil
	case st == masterUnread:
		return fmt.Errorf("provider: data key %x of namespace %s: master key %x has no state read yet: %w", row.ID, ns, rec.masterKeyID, keys.ErrMaterialUnavailable)
	case st == masterDestroyed && !marking:
		return fmt.Errorf("provider: data key %x of namespace %s: master key %x is destroyed: %w", row.ID, ns, rec.masterKeyID, keys.ErrMaterialDestroyed)
	}
	return fmt.Errorf("provider: data key %x of namespace %s: master key %x is not active: %w", row.ID, ns, rec.masterKeyID, keys.ErrMaterialUnavailable)
}

// checkMasterKeys reads the custody's primary version and the state of the
// master keys toRead names, reports a rotation needed to Deps.RotationNeeded
// while a live record names an owned master key other than the primary, and
// marks the records of every master key found destroyed. At open it first
// walks every namespace of the configuration to learn the master keys their
// records name, and a state read that gets no answer fails it, as a provider
// unreachable at start fails; a failed primary-version read never does, since
// every record still unwraps, and Status reports it. On a period a read that
// gets no answer changes nothing and is tried again at the next.
func (p *Provider) checkMasterKeys(ctx context.Context, atOpen bool) error {
	if atOpen {
		if err := p.learnMasterKeys(ctx); err != nil {
			return err
		}
	}
	primary, perr := p.custody.primary(ctx)
	c := &p.check
	c.mu.Lock()
	c.primaryFailed = perr != nil
	if perr == nil {
		c.primary = primary
	}
	ids := c.toRead(atOpen)
	c.mu.Unlock()
	if perr != nil {
		p.log.WarnContext(ctx, "primary master key version read failed; nothing is re-wrapped, and it is read again at the next check", "err", perr)
	}

	for _, id := range ids {
		// A master key the custody does not own is never read, so its answer
		// never refuses a Pin or marks a record; Status names it unavailable.
		if !p.custody.owns([]byte(id)) {
			continue
		}
		st, err := p.readState(ctx, []byte(id))
		if err != nil {
			if atOpen {
				return fmt.Errorf("provider: read the state of master key %x: %w", id, err)
			}
			p.log.WarnContext(ctx, "master key state read got no answer; its last state stays in force", "master_key", fmt.Sprintf("%x", id), "err", err)
			continue
		}
		c.set(id, st)
	}

	if perr == nil && p.rotationNeeded != nil {
		c.mu.Lock()
		stale := c.stale(primary, p.custody.owns)
		c.mu.Unlock()
		if stale {
			p.rotationNeeded(bytes.Clone(primary))
		}
	}
	// Every marking under way is resumed, a cut one included, whatever this
	// read answered.
	//
	// decision: across a restart, a marking cut short is resumed only while
	// the server still answers its key destroyed. The process forgets which
	// keys it read destroyed, and a key the server has since purged reads not
	// found, unavailable; the only trace left is the master key ID the
	// committed marks keep, and a data key destroyed on its own keeps the same
	// ID, so a kept ID cannot tell a cut master-key marking from a single
	// destroy. Until then, the namespaces the cut marking reached answer
	// destroyed while the rest serve. Persist the keys read destroyed, a row
	// per key, if a purge can come between a cut marking and the next start.
	c.mu.Lock()
	marking := slices.Sorted(maps.Keys(c.marking))
	c.mu.Unlock()
	for _, id := range marking {
		if err := p.mark(ctx, id); err != nil {
			p.log.ErrorContext(ctx, "destroyed master key's marking was cut short; Pins under it stay refused as unavailable and the next check resumes it", "master_key", fmt.Sprintf("%x", id), "err", err)
		}
	}
	return nil
}

// learnMasterKeys loads every namespace of the configuration once and
// indexes the master keys their records name, and learns from them whether
// the configuration encrypts, for the escrow gate, by the rule every load
// applies.
//
// ponytail: one Load per namespace of the configuration at every open. Index
// the records by master key ID when an open over the namespaces shows the
// walk in a profile.
func (p *Provider) learnMasterKeys(ctx context.Context) error {
	nss, err := p.records.Namespaces(ctx, p.store)
	if err != nil {
		return fmt.Errorf("provider: list the namespaces of the configuration: %w", err)
	}
	for _, ns := range nss {
		rows, err := p.loadRecords(ctx, ns)
		if err != nil {
			return err
		}
		p.check.index(ns, rows)
		p.noteEncrypting(rows)
	}
	return nil
}

// mark marks destroyed every key record of the configuration whose wrap
// names the master key id, one Update per namespace whose records name it,
// keeping id in the mark (RFC 16 §4.2), then reports it: Pin and
// a marked record's Get turn from unavailable to destroyed, the notice names
// every data key and chunking key marked under id, and Status names id. A
// namespace holding a mark under id whose current export key still serves is
// queued for Run's repair pass, which puts its keys object. A record already
// destroyed is left as it is, so marking again writes nothing; an error leaves
// id's marking under way, for the next check to resume.
//
// The namespaces are those the check's index says name id: the walk at New
// indexed every namespace of the configuration, and every load and commit
// since keeps it current.
//
// ponytail: each open marks again every master key a destroyed record's
// kept ID still reads destroyed, so with k such keys an open makes one
// Update, writing nothing, in each namespace naming one of them, and Run then
// one write with no change each, about k × those namespaces calls. Persist
// the keys whose marking completed, and skip them at open, when an open over
// many destroyed master keys shows the cost.
func (p *Provider) mark(ctx context.Context, id string) error {
	var nss []entity.NamespaceID
	p.check.mu.Lock()
	for ns, refs := range p.check.refs {
		if slices.ContainsFunc(refs, func(r masterRef) bool { return r.id == id }) {
			nss = append(nss, ns)
		}
	}
	p.check.mu.Unlock()
	slices.SortFunc(nss, func(a, b entity.NamespaceID) int { return bytes.Compare(a[:], b[:]) })
	var found []keys.MaterialID
	var lagging []entity.NamespaceID
	for _, ns := range nss {
		var ids []keys.MaterialID
		var holds, sealed bool
		// decision: a mark is committed with no put first, claiming the
		// next sequence so the bucket lags the key lock: a bucket that lags
		// by a destroyed mark loses nothing, since the master key it names
		// unwraps nothing any more, and a put held up by its bucket would hold
		// the check, and the destroyed answer, behind it. The repair pass
		// puts the marks after. Put first if a lagging bucket can ever be
		// read as the namespace's last word on its keys.
		err := p.commit(ctx, ns, func(seq uint64, rows []Row) (uint64, []Row, error) {
			ids, holds, sealed = nil, false, false
			var out []Row
			now := p.now().UnixNano()
			for _, row := range rows {
				rec, err := decodeKeyRecord(row.Record)
				if err != nil || string(rec.masterKeyID) != id {
					continue
				}
				holds = true
				if encryptingKind(row.Kind) {
					ids = append(ids, keys.MaterialID{Namespace: ns, Kind: row.Kind, ID: row.ID, Fingerprint: rec.fingerprint})
				}
				if row.State == stateDestroyed {
					continue
				}
				out = append(out, Row{Kind: row.Kind, ID: row.ID, State: stateDestroyed, Record: keyRecord{fingerprint: rec.fingerprint, since: now, masterKeyID: rec.masterKeyID}.encode()})
			}
			merged, err := apply(ns, rows, out)
			if err != nil {
				return 0, nil, err
			}
			_, err = currentExport(ns, merged)
			sealed = err == nil
			if len(out) == 0 {
				return seq, nil, nil
			}
			if seq == math.MaxUint64 {
				return 0, nil, fmt.Errorf("provider: the keys object of namespace %s is at the last sequence, %d", ns, seq)
			}
			return seq + 1, out, nil
		})
		if err != nil {
			return fmt.Errorf("provider: mark the records of namespace %s under master key %x destroyed: %w", ns, id, err)
		}
		found = append(found, ids...)
		// decision: a namespace whose current export key the marking
		// destroyed gets no repair pass: its bucket's last version is sealed
		// under that export key, which only the destroyed master key
		// unwrapped, so no reader could authenticate a version holding the
		// marks, and the writer refuses it. Its bucket keeps the version
		// before the marks for good.
		if holds && sealed {
			lagging = append(lagging, ns)
		}
	}

	// decision: the switch to destroyed comes only once every namespace's
	// marks have committed, so a decode, the notice and Status report the
	// master key, or a key it wraps, as destroyed only after the store holds
	// every mark, and a block pinned under such a key then fails its commit.
	// Until then Pin and a marked record's Get answer unavailable.
	c := &p.check
	c.mu.Lock()
	delete(c.marking, id)
	c.destroyed[id] = struct{}{}
	for _, ns := range lagging {
		if _, ok := c.repairs[ns]; !ok {
			c.repairs[ns] = false
		}
	}
	c.mu.Unlock()
	p.notice.add(found)
	p.log.WarnContext(ctx, "master key is destroyed; every key record it wraps is marked destroyed", "master_key", fmt.Sprintf("%x", id), "keys", len(found), "namespaces_to_put", len(lagging))
	return nil
}

// Run reads the master keys' primary version and states every check period,
// 5 minutes, on Deps.After, until ctx ends, and runs the repair pass that
// puts each namespace's keys object a destroy's marks left behind, tried
// again each period until it succeeds. It returns nil once ctx ends and
// every repair pass it started has stopped; after Close it returns ErrClosed
// at its next period, having waited for its repair passes. The content wiring runs one per
// provider, started before the provider serves: a destroy New finds only
// queues its repair passes, and nothing puts those keys objects until Run
// starts.
func (p *Provider) Run(ctx context.Context) error {
	if err := p.refuseClosed(); err != nil {
		return err
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		p.startRepairs(ctx, &wg)
		next := p.after(checkPeriod)
		if p.waiting != nil {
			p.waiting()
		}
		select {
		case <-next:
		case <-ctx.Done():
			return nil
		}
		if err := p.refuseClosed(); err != nil {
			return err
		}
		// A period's check never fails: each failed read is logged and kept.
		_ = p.checkMasterKeys(ctx, false)
	}
}

// startRepairs starts a repair pass for every queued namespace with none
// running.
func (p *Provider) startRepairs(ctx context.Context, wg *sync.WaitGroup) {
	c := &p.check
	c.mu.Lock()
	defer c.mu.Unlock()
	for ns, running := range c.repairs {
		if running {
			continue
		}
		c.repairs[ns] = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.repair(ctx, ns)
		}()
	}
}

// repair runs one write with no change on ns, which puts its committed
// records over a bucket behind the key lock. A failure leaves ns queued, for
// Run to start again at the next period. A namespace whose current export
// key is destroyed is dropped: the writer refuses it for good; so is one whose
// keys object has no place, ErrNoKeysObject.
func (p *Provider) repair(ctx context.Context, ns entity.NamespaceID) {
	err := p.write(ctx, ns, func([]Row) ([]Row, error) { return nil, nil })
	c := &p.check
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err == nil, errors.Is(err, ErrClosed):
		// A closed provider writes nothing more, so the repair stops quietly.
		delete(c.repairs, ns)
	case errors.Is(err, keys.ErrMaterialDestroyed):
		p.log.WarnContext(ctx, "keys object repair stopped: the namespace's current export key is destroyed", "namespace", ns.String(), "err", err)
		delete(c.repairs, ns)
	case errors.Is(err, ErrNoKeysObject):
		// A namespace whose keys object has no place has no bucket copy to
		// bring forward: its records hold the marks, and that is all.
		delete(c.repairs, ns)
	default:
		if ctx.Err() == nil {
			p.log.WarnContext(ctx, "keys object repair failed; it is tried again at the next check", "namespace", ns.String(), "err", err)
		}
		c.repairs[ns] = false
	}
}

// masterKeysStatus is Status's master keys: those it cannot use, and those
// found destroyed, each sorted, a key in one list never in the other. A key
// it cannot use is one read unavailable, one whose marking is under way, one
// a live record names that the custody does not own, which is never read,
// an owned one a live record names whose state read got no answer yet, which
// Pin refuses, and, after a failed primary-version read, the last primary read or, before
// any answered, every owned master key a live record names. A key read
// unavailable is listed only while a live record names it or it is the
// primary. named maps each key it cannot use to the namespaces whose live
// records name it, and is nil when there is none.
func (p *Provider) masterKeysStatus() (unavailable [][]byte, named map[string][]entity.NamespaceID, destroyed [][]byte) {
	c := &p.check
	c.mu.Lock()
	defer c.mu.Unlock()
	// One walk of the records: the namespaces each master key a live record
	// names wraps, once each.
	live := make(map[string][]entity.NamespaceID)
	for ns, refs := range c.refs {
		for _, r := range refs {
			// A namespace's records all come in one pass, so it is listed
			// already only if it is the last one listed.
			if l := live[r.id]; r.state != stateDestroyed && (len(l) == 0 || l[len(l)-1] != ns) {
				live[r.id] = append(l, ns)
			}
		}
	}
	un := make(map[string]struct{})
	// decision: a failed primary-version read lists the primary, so each
	// namespace its records name carries material_unavailable, though every
	// record still unwraps. Unanswered state reads keep the last state, so
	// this read is the main sign that the key service is down, and the
	// namespaces it would stop serving are the ones to raise. Keep the key on
	// the store alone if a separate signal of the key service's reach is built.
	if c.primaryFailed && c.primary != nil {
		un[string(c.primary)] = struct{}{}
	}
	for id := range live {
		owned := p.custody.owns([]byte(id))
		if !owned || c.states[id] == masterUnread || c.primaryFailed && c.primary == nil {
			un[id] = struct{}{}
		}
	}
	// A key read unavailable counts only while a live record names it or it
	// is the primary: a period reads no other, so its last state would
	// otherwise stay listed after a rotation away from it.
	for id, st := range c.states {
		if _, named := live[id]; st == masterUnavailable && (named || id == string(c.primary)) {
			un[id] = struct{}{}
		}
	}
	for id := range c.marking {
		un[id] = struct{}{}
	}
	for id := range c.destroyed {
		delete(un, id)
	}
	for _, id := range slices.Sorted(maps.Keys(un)) {
		unavailable = append(unavailable, []byte(id))
		if nss := live[id]; len(nss) > 0 {
			if named == nil {
				named = make(map[string][]entity.NamespaceID)
			}
			named[id] = slices.SortedFunc(slices.Values(nss), func(a, b entity.NamespaceID) int { return slices.Compare(a[:], b[:]) })
		}
	}
	for _, id := range slices.Sorted(maps.Keys(c.destroyed)) {
		destroyed = append(destroyed, []byte(id))
	}
	return unavailable, named, destroyed
}
