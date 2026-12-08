package provider

import (
	"context"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// reload drops every cached record and key, then opens again each namespace
// the cache held, so the provider reads what another writer wrote. Calls and
// Get's misses are kept, unlike across a restart. An Open refused for its
// material is left for the caller's next read to see.
func (p *Provider) reload(ctx context.Context) {
	p.cache.mu.Lock()
	held := make([]entity.NamespaceID, 0, len(p.cache.sets))
	for ns := range p.cache.sets {
		held = append(held, ns)
		p.cache.epochs[ns]++
	}
	clear(p.cache.sets)
	p.cache.mu.Unlock()

	for _, ns := range held {
		_ = p.Open(ctx, ns)
	}
}

// pauseBeforeCreate makes p's CreateKeys call fn after its wraps and before
// its update.
func (p *Provider) pauseBeforeCreate(fn func()) { p.beforeCreate = fn }

// cachedEntry returns ns's installed set and its entry of kind and id, as a
// reader takes them before serving.
func (p *Provider) cachedEntry(ns entity.NamespaceID, kind, id string) (map[slot]*entry, *entry) {
	p.cache.mu.RLock()
	defer p.cache.mu.RUnlock()
	set := p.cache.sets[ns]
	return set, set[slot{kind, id}]
}

// cachedKey is the key p's cache holds for kind and id of ns, the cached
// slice itself, or nil.
func (p *Provider) cachedKey(ns entity.NamespaceID, kind, id string) []byte {
	p.cache.mu.RLock()
	defer p.cache.mu.RUnlock()
	if e := p.cache.sets[ns][slot{kind, id}]; e != nil {
		return e.key
	}
	return nil
}

// update commits fn's rows over ns's records as the writer's commit does,
// leaving the key lock as it is and putting no keys object.
func (p *Provider) update(ctx context.Context, ns entity.NamespaceID, fn func(rows []Row) ([]Row, error)) error {
	return p.commit(ctx, ns, func(seq uint64, rows []Row) (uint64, []Row, error) {
		out, err := fn(rows)
		return seq, out, err
	})
}

// pauseAfterPut makes p's writer call fn after each keys object's put and
// before its read-back. fn runs under the namespace's writer lock, so a write
// of the same namespace from it deadlocks.
func (p *Provider) pauseAfterPut(fn func()) { p.afterPut = fn }

// pauseBeforeCommit makes fn run in each of p's writes after the read-back
// matched and before the change's commit.
func (p *Provider) pauseBeforeCommit(fn func()) { p.beforeCommit = fn }

// setCustody replaces p's custody, so a test can wrap the real one in a fault.
func (p *Provider) setCustody(c custody) { p.custody = c }

// build is the provider of the master key `key`, named masterKeyID, over deps,
// under an empty Config, checked at open as New checks it.
func build(masterKeyID [16]byte, key []byte, deps Deps) (*Provider, error) {
	fk, err := newFileKey(masterKeyID, key, "")
	if err != nil {
		return nil, err
	}
	p := overKeys(&keySet{cur: fk, held: map[[16]byte]*fileKey{masterKeyID: fk}}, deps)
	p.setConfig(Config{}, key)
	// A provider over no records, as a codec test builds, has no namespace
	// to walk.
	if deps.Records != nil {
		if err := p.checkMasterKeys(context.Background(), true); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// checkEscrow is escrowed's verdict alone.
func (p *Provider) checkEscrow() error {
	_, err := p.escrowed()
	return err
}

// newWrapped is New with its custody wrapped by wrap before the check at
// open, so a test reaches a master key's state or primary through a fault.
func newWrapped(ctx context.Context, cfg Config, deps Deps, wrap func(custody) custody) (*Provider, error) {
	return openProvider(ctx, cfg, deps, wrap)
}

// onWaiting makes fn run in p's Run each time its wait for the next check
// period is set.
func (p *Provider) onWaiting(fn func()) { p.waiting = fn }
