// Package monitor is the health contract's implementation: the evaluator
// that reads the conditions each component's Source raises, and the watchdog
// that answers liveness from the loops it watches. Only the node's production
// code imports it (RFC 0 §1.2), which pkg/health's import test holds.
package monitor

import (
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/health"
)

// Evaluator holds the node's sources and reads each one when asked, so a
// component publishes its conditions without a goroutine pushing them.
//
// ponytail: the evaluator holds only the sources the node adds, and the
// watchdog covers only the loops the node starts; the engine's work scheduler
// and an evaluator loop of its own are not watched, conditions carry no
// severity, and the evaluator does not export a condition's Since yet.
// Ceiling: RFC 25's full registry. Upgrade path: RFC 25's own plan, which
// adds severity to the contract's Condition, exports Since, and extends this
// package without changing what is built here.
type Evaluator struct {
	mu      sync.Mutex
	sources []health.Source
}

// Add adds s, whose conditions every later Conditions reads.
func (e *Evaluator) Add(s health.Source) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sources = append(e.sources, s)
}

// Remove removes s, whose conditions are then cleared. Removing a source not
// added does nothing.
func (e *Evaluator) Remove(s health.Source) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sources = slices.DeleteFunc(e.sources, func(x health.Source) bool { return x == s })
}

// Conditions appends every source's conditions to dst, in the order the
// sources were added.
func (e *Evaluator) Conditions(dst []health.Condition) []health.Condition {
	e.mu.Lock()
	sources := slices.Clone(e.sources)
	e.mu.Unlock()
	for _, s := range sources {
		dst = s.Conditions(dst)
	}
	return dst
}
