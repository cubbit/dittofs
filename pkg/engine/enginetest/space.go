package enginetest

import "github.com/cubbit/dittofs/pkg/metadata/entity"

// MeasuredDrain is the drain rate r, in bytes per second, the engine's pacing
// reads for the journal of the fixture's device: the rate its dirty plus
// unreclaimed bytes fell over the last window while work was pending,
// floored at r₀ (RFC 8 §10.2.1). It refuses by name until the fixture
// composes the engine's pacing.
func (f *Fixture) MeasuredDrain() float64 {
	f.t.Helper()
	f.t.Fatal(refuse("the measured drain rate"))
	return 0
}

// SetNamespaceTarget sets the chunking Target namespace ns's record holds to
// target bytes, written underneath the engine, which reads it at the next
// Bind of each share of ns (RFC 2 §3.2). It refuses by name until the store
// holds a namespace's chunking settings.
func (f *Fixture) SetNamespaceTarget(ns entity.NamespaceID, target int64) {
	f.t.Helper()
	f.t.Fatal(refuse("the namespace's chunking setting"))
}
