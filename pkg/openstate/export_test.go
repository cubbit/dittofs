package openstate

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// seeded is a Deps.Rand drawn from a fixed seed, so a case mints the same
// tokens on every run; the table reads it from many steps at once.
type seeded struct {
	mu sync.Mutex
	r  *rand.ChaCha8
}

func newSeeded(name string) *seeded {
	var seed [32]byte
	copy(seed[:], name)
	return &seeded{r: rand.NewChaCha8(seed)}
}

func (s *seeded) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Read(p)
}

// indexes is what the table keeps beside its files' entries, each of it
// derived from them.
type indexes struct {
	refs    map[refKey]holder
	byID    map[entity.OpenID]refKey
	creates map[createKey]refKey
	via     map[entity.FileID]int
	granted map[entity.ClientID]int
	keys    map[clientKey]keyUse
	states  map[entity.FileID]int
	held    map[heldKey]int
	owners  map[ownerKey]int
}

func newIndexes() indexes {
	return indexes{refs: map[refKey]holder{}, byID: map[entity.OpenID]refKey{}, creates: map[createKey]refKey{}, via: map[entity.FileID]int{},
		granted: map[entity.ClientID]int{}, keys: map[clientKey]keyUse{}, states: map[entity.FileID]int{},
		held: map[heldKey]int{}, owners: map[ownerKey]int{}}
}

// kept is the indexes as the table holds them, and each entry's count of its
// state.
func (t *Table) kept() indexes {
	x := newIndexes()
	t.idx.Lock()
	for k, v := range t.refs.all() {
		x.refs[k] = v
	}
	for k, v := range t.byID.all() {
		x.byID[k] = v
	}
	for k, v := range t.creates {
		x.creates[k] = v
	}
	for k, v := range t.via {
		x.via[k] = v
	}
	for k, v := range t.granted {
		x.granted[k] = v
	}
	for k, v := range t.keys {
		v.by = maps.Clone(v.by)
		x.keys[k] = v
	}
	for k, v := range t.held {
		x.held[k] = v
	}
	for k, v := range t.owners {
		x.owners[k] = v
	}
	t.idx.Unlock()
	t.entries(func(e *entry) { x.states[e.file] = e.states })
	return x
}

// rebuild derives the indexes from the files' entries alone.
func (t *Table) rebuild() indexes {
	x := newIndexes()
	t.entries(func(e *entry) {
		for tok, o := range e.opens {
			k := refKey{o.Ref.Shard, tok}
			x.refs[k] = holder{StateOpen, e.file, o.Client, o.Principal, o.Ref.Seq, o.sessioned()}
			if o.ID != 0 {
				x.byID[o.ID] = k
			}
			if o.Durable.Create != ([16]byte{}) {
				x.creates[createKey{o.Client, o.Durable.Create}] = k
			}
			if !o.Via.IsZero() {
				x.via[o.Via]++
			}
			x.count(o.Client, cappedOpens, 1)
			if o.lease != (LeaseKey{}) {
				u := x.keys[clientKey{o.Client, o.lease}]
				if u.by == nil {
					u.by = map[entity.Principal]int{}
				}
				u.file, u.opens = e.file, u.opens+1
				u.by[o.Principal]++
				x.keys[clientKey{o.Client, o.lease}] = u
			}
		}
		for tok, ls := range e.lstates {
			var p entity.Principal
			if ls.open != nil {
				p = ls.open.Principal
			}
			x.refs[refKey{ls.ref.Shard, tok}] = holder{StateLock, e.file, ls.owner.Client, p, ls.ref.Seq, ls.sessioned()}
			x.count(ls.owner.Client, cappedRanges, len(ls.locks))
			k := ownerKey{ls.owner.Client, string(ls.owner.Name)}
			if x.owners[k]++; x.owners[k] == 1 {
				x.count(ls.owner.Client, cappedOwners, 1)
			}
		}
		for tok, g := range e.grants {
			x.refs[refKey{g.id.Shard, tok}] = holder{StateGrant, e.file, g.client, entity.Principal{}, 1, g.sessioned}
			if g.counted {
				x.granted[g.client]++
			}
		}
		for tok, w := range e.watches {
			x.refs[refKey{w.id.Shard, tok}] = holder{StateWatch, e.file, w.client, entity.Principal{}, 1, false}
			x.count(w.client, cappedWatches, 1)
		}
		for _, w := range e.waiters {
			x.count(w.Owner.Client, cappedWaiters, 1)
		}
		n := len(e.opens) + len(e.lstates) + len(e.grants) + len(e.watches)
		if e.releasing {
			n++ // the mark keeps the entry
		}
		if e.renaming != nil {
			n++ // so does a rename whose outcome is unknown
		}
		if n > 0 {
			x.states[e.file] = n
		}
	})
	return x
}

// count adds n of kind k to what client c holds, as the table counts it.
func (x indexes) count(c entity.ClientID, k capped, n int) {
	if c != 0 && n != 0 {
		x.held[heldKey{c, k}] += n
	}
}

// entries runs fn on every file's entry, under its step.
func (t *Table) entries(fn func(e *entry)) {
	for i := range t.files {
		fs := &t.files[i]
		fs.mu.Lock()
		for _, e := range fs.entries {
			e.mu.Lock()
			fn(e)
			e.mu.Unlock()
		}
		fs.mu.Unlock()
	}
}

// check reports the first of the table's invariants that does not hold: the
// indexes are those its entries derive; no lock is held under an open that is
// closed; every durable open matches its record; and no revoked reference
// names state still held.
func (t *Table) check() error {
	k, b := t.kept(), t.rebuild()
	for _, d := range []struct {
		name       string
		kept, want any
	}{{"refs", k.refs, b.refs}, {"byID", k.byID, b.byID}, {"creates", k.creates, b.creates}, {"via", k.via, b.via}, {"granted", k.granted, b.granted}, {"keys", k.keys, b.keys}, {"states", k.states, b.states}, {"held", k.held, b.held}, {"owners", k.owners, b.owners}} {
		if !reflect.DeepEqual(d.kept, d.want) {
			return fmt.Errorf("the index %s kept, %v, is not the one the entries derive, %v", d.name, d.kept, d.want)
		}
	}
	var err error
	t.entries(func(e *entry) {
		for _, ls := range e.lstates {
			if ls.open != nil && e.opens[ls.open.Ref.Token] != ls.open && err == nil {
				err = fmt.Errorf("a lock state of %v is held under a closed open", e.file)
			}
		}
		for _, o := range e.opens {
			if !o.durable || o.unsaved || err != nil {
				continue
			}
			rec, gerr := t.d.Opens.Get(ctx, o.share, o.opened(), o.ID)
			want := t.recordOf(e, o)
			// The reference naming it is minted afresh at each install.
			rec.Nonce, rec.StateSeq = want.Nonce, want.StateSeq
			if !o.persistent() {
				// Only a persistent open's record is written again as the open
				// changes; any other durable record names its holder.
				rec = entity.OpenRecord{ID: rec.ID, Client: rec.Client, File: rec.File, Kind: rec.Kind}
				want = entity.OpenRecord{ID: want.ID, Client: want.Client, File: want.File, Kind: want.Kind}
			}
			if gerr != nil || !reflect.DeepEqual(rec, want) {
				err = fmt.Errorf("durable open %d is stored as %+v (%v), held as %+v", o.ID, rec, gerr, want)
			}
		}
	})
	if err != nil {
		return err
	}
	t.idx.Lock()
	defer t.idx.Unlock()
	for k := range t.revoked {
		if _, held := t.refs.get(k); held {
			return fmt.Errorf("revoked reference %+v names state still held", k)
		}
	}
	return nil
}

// unchecked is the tables a case changed past their calls, minting state
// no entry holds or setting a count, whose invariants check does not judge.
var unchecked sync.Map

// checked stops tab once the case is done and fails t if its invariants do
// not hold, unless the case stopped it first, as a restart stops it.
func checked(t *testing.T, tab *Table) {
	t.Cleanup(func() {
		tab.cmu.Lock()
		stopped := tab.stopped
		tab.cmu.Unlock()
		if _, raw := unchecked.Load(tab); stopped || raw || t.Failed() {
			return
		}
		// check reads the indexes and the entries apart, so a sweep a clock
		// advance fired must finish first: Stop cancels it and waits for it,
		// and for the serving a CloneClose left to run.
		tab.Stop()
		if err := tab.check(); err != nil {
			t.Error(err)
		}
	})
}

// mint is mintUnder with nothing run under idx.
func (t *Table) mint(e *entry, c entity.ClientID, s ShardID, typ StateType) (StateRef, error) {
	return t.mintUnder(e, c, entity.Principal{}, false, s, typ, nil)
}

// onNameRead runs f after each record read by name, before its lease is read.
func (t *Table) onNameRead(f func()) { t.nameRead = f }

// onChecked has f run while each numbered request is between its owner's
// check and its answer.
func (t *Table) onChecked(f func()) { t.checked = f }

// onLeaving runs f before each release of a client record, once its
// Reach.Sessions is written.
func (t *Table) onLeaving(f func()) { t.leaving = f }

// The default lease and its renewal interval, under the names the tests
// read them by: a table the test does not set a lease on arms these.
const (
	leasePeriod     = DefaultLease
	renewalInterval = DefaultLease / renewalDivisor
)

// maxPerSource is the per-source proposal cap a table the test does not set
// one on holds.
const maxPerSource = DefaultProposalsPerSource
