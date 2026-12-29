package openstate

import (
	"iter"
	"sync"
)

// striped is a map split 256 ways by its key, so lookups through different opens
// rarely meet on a mutex. A part's mutex is held for one operation: it is taken under
// Table.idx or under nothing, and nothing is taken under it.
type striped[K comparable, V any] struct {
	part  func(K) uint8
	parts [256]struct {
		mu sync.Mutex
		m  map[K]V
	}
}

func (s *striped[K, V]) get(k K) (V, bool) {
	p := &s.parts[s.part(k)]
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.m[k]
	return v, ok
}

func (s *striped[K, V]) set(k K, v V) {
	p := &s.parts[s.part(k)]
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[K]V{}
	}
	p.m[k] = v
}

func (s *striped[K, V]) drop(k K) {
	p := &s.parts[s.part(k)]
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, k)
}

// all yields every entry, one part locked at a time: the loop's body may not use s.
// Under idx nothing is added or removed meanwhile.
func (s *striped[K, V]) all() iter.Seq2[K, V] {
	return func(yield func(K, V) bool) {
		part := func(i int) bool {
			p := &s.parts[i]
			p.mu.Lock()
			defer p.mu.Unlock()
			for k, v := range p.m {
				if !yield(k, v) {
					return false
				}
			}
			return true
		}
		for i := range s.parts {
			if !part(i) {
				return
			}
		}
	}
}
