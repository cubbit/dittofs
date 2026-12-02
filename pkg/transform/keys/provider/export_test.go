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
