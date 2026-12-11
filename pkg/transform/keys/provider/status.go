package provider

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// Status is what the provider cannot serve now and how old each loaded
// namespace's current data key is, as plain values the content wiring turns
// into RFC 5 Appendix B.4's conditions and Appendix B.6's gauges. Each
// MaterialID names its material by namespace, kind and ID, with no
// fingerprint: a refused record's fingerprint is the thing in doubt. A
// namespace whose records Open or Current could not load is in Unavailable
// by its namespace alone, with no kind or ID.
type Status struct {
	Unavailable  []keys.MaterialID                // material_unavailable; encryption_keys_unavailable counts its keys
	Unknown      []keys.MaterialID                // material_unknown
	CurrentSince map[entity.NamespaceID]time.Time // encryption_current_key_age_seconds
	// MasterKeysUnavailable are the master keys, by their IDs as the
	// custody reports them, that the provider cannot use now: last read in a
	// state but active or destroyed while a live record names them or they
	// are the primary, named by a live record with no state read yet, read
	// destroyed with their records' marking under way, or, after a failed
	// primary-version read, the primary last read. material_unavailable, and
	// counted in encryption_keys_unavailable.
	MasterKeysUnavailable [][]byte
	// MasterKeyNamespaces maps each of MasterKeysUnavailable, by its ID as a
	// string, to the namespaces a live record of which it wraps, in order,
	// among those whose records the provider has read: every namespace of
	// the configuration at open, and each one loaded since. A key no such
	// record names maps to none.
	MasterKeyNamespaces map[string][]entity.NamespaceID
	// MasterKeysDestroyed are the master keys read destroyed whose records
	// are all marked destroyed. material_destroyed.
	MasterKeysDestroyed [][]byte
}

// misses holds what the provider was asked for and refused: IDs its
// namespace's records lacked (unknown), and IDs whose records could not be
// loaded or, once reached, could not be served (unavailable), with a
// namespace whose records Open or Current could not load named by its
// namespace alone. An ID leaves once its record is served or found destroyed,
// and a namespace once its records load.
//
// ponytail: an ID asked for and never given or never loadable stays until it
// is, so a caller asking for made-up IDs, or for a namespace whose records
// never load again, grows it without bound. Cap it when Get can be reached by
// IDs no census listed.
//
// mu is taken after cache.mu, never before: serve records a miss under the
// cache's write lock.
type misses struct {
	mu          sync.Mutex
	n           atomic.Int64 // len(unknown) + len(unavailable), so a serve finding none takes no lock
	unknown     map[keys.MaterialID]struct{}
	unavailable map[keys.MaterialID]struct{}
}

// miss records id as unknown, or as unavailable, whichever the latest refusal
// found.
func (m *misses) miss(id keys.MaterialID, unknown bool) {
	id.Fingerprint = [32]byte{}

	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.unknown, id)
	delete(m.unavailable, id)
	if unknown {
		m.unknown[id] = struct{}{}
	} else {
		m.unavailable[id] = struct{}{}
	}
	m.n.Store(int64(len(m.unknown) + len(m.unavailable)))
}

// settle drops id, whose record was served or found destroyed, or whose
// namespace's records loaded.
func (m *misses) settle(id keys.MaterialID) {
	if m.n.Load() == 0 {
		return
	}
	id.Fingerprint = [32]byte{}

	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.unknown, id)
	delete(m.unavailable, id)
	m.n.Store(int64(len(m.unknown) + len(m.unavailable)))
}

// Calls is how many times Current and Get have been called, failing calls
// included, so a test can assert the provider was asked nothing.
func (p *Provider) Calls() uint64 { return p.calls.Load() }

// Status reads what the provider holds refused, and, from the cache, the
// time each loaded namespace's current data key became current. A namespace
// holding two current data keys has no such time.
//
// ponytail: walks every cached record of every namespace under the cache's
// read lock, decoding each current data key's record, so a load or a first
// serve waits for the walk, and a health source reading Status for its
// conditions pays it at every evaluation, once a second. Keep each
// namespace's current data-key time beside its set when one node serves
// about 10⁶ namespaces.
func (p *Provider) Status() Status {
	st := Status{CurrentSince: make(map[entity.NamespaceID]time.Time)}
	st.MasterKeysUnavailable, st.MasterKeyNamespaces, st.MasterKeysDestroyed = p.masterKeysStatus()

	p.misses.mu.Lock()
	st.Unavailable = slices.SortedFunc(maps.Keys(p.misses.unavailable), compareMaterial)
	st.Unknown = slices.SortedFunc(maps.Keys(p.misses.unknown), compareMaterial)
	p.misses.mu.Unlock()

	p.cache.mu.RLock()
	defer p.cache.mu.RUnlock()

	for ns, set := range p.cache.sets {
		var since int64
		current := 0
		for s, e := range set {
			if s.kind != keys.KindDataKey || e.row.State != stateCurrent {
				continue
			}
			current++
			// A record that does not decode has no start time to give.
			if rec, err := decodeKeyRecord(e.row.Record); err == nil && rec.since > since {
				since = rec.since
			}
		}
		if current == 1 && since != 0 {
			st.CurrentSince[ns] = time.Unix(0, since)
		}
	}
	return st
}

// compareMaterial orders material by namespace, kind and ID, so Status lists
// it the same way each time.
func compareMaterial(a, b keys.MaterialID) int {
	return cmp.Or(slices.Compare(a.Namespace[:], b.Namespace[:]), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
}
