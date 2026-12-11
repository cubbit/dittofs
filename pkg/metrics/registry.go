package metrics

import (
	"errors"
	"fmt"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
)

// Spec is one vector: its name without the dittofs_ prefix, its help, its
// label names and, for a histogram, its bucket set (RFC 25 §8.2).
//
// ponytail: unchecked. A name or label that breaks RFC 25 §2.1-§2.4 registers
// as given; check it here, panicking, when RFC 25's registry lands.
type Spec struct {
	Name    string
	Help    string
	Labels  []string
	Buckets Buckets // histograms only
}

// Buckets is a histogram's bucket set (RFC 25 §2.6).
type Buckets uint8

const (
	None       Buckets = iota // not a histogram
	Request                   // anything a client request waits on
	Background                // passes, handovers, takeovers, freezes
	Size                      // payload, block and transaction sizes in bytes
	Count                     // keys per transaction, files per commit, refs per batch
)

// buckets is each set's upper bounds: in seconds, in bytes for Size, and a
// plain count for Count. Count doubles up to 1<<17, past Badger's batch entry
// limit (about 105k at the default memtable), so a transaction near the
// backend's limit still lands in a bucket of its own.
var buckets = [...][]float64{
	Request:    {100e-6, 250e-6, 500e-6, 1e-3, 2.5e-3, 5e-3, 10e-3, 25e-3, 50e-3, 100e-3, 250e-3, 500e-3, 1, 2.5, 5, 10, 30, 60},
	Background: {10e-3, 100e-3, 1, 5, 10, 30, 60, 5 * 60, 15 * 60, 60 * 60, 6 * 60 * 60},
	Size:       {512, 2 << 10, 8 << 10, 32 << 10, 128 << 10, 512 << 10, 2 << 20, 8 << 20, 32 << 20, 128 << 20},
	Count:      {1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1 << 10, 2 << 10, 4 << 10, 8 << 10, 16 << 10, 32 << 10, 64 << 10, 128 << 10},
}

// Bounds is b's upper bounds in seconds, for a component that registers its
// histogram on a prometheus.Registerer rather than on Metrics.
func (b Buckets) Bounds() []float64 { return slices.Clone(buckets[b]) }

// Counter registers s as a counter vector, or returns the one registered
// under it already.
func (m *Metrics) Counter(s Spec) *prometheus.CounterVec {
	return register(m, s, prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: Namespace, Name: s.Name, Help: s.Help}, s.Labels))
}

// Gauge registers s as a gauge vector, or returns the one registered under
// it already.
func (m *Metrics) Gauge(s Spec) *prometheus.GaugeVec {
	return register(m, s, prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: Namespace, Name: s.Name, Help: s.Help}, s.Labels))
}

// Histogram registers s as a histogram vector over its bucket set, or
// returns the one registered under it already; a Spec with none panics,
// since the client library would fill in its default set.
func (m *Metrics) Histogram(s Spec) *prometheus.HistogramVec {
	if s.Buckets == None || int(s.Buckets) >= len(buckets) {
		panic(fmt.Sprintf("metrics: histogram %s: no bucket set", s.Name))
	}
	return register(m, s, prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: Namespace, Name: s.Name, Help: s.Help, Buckets: buckets[s.Buckets]}, s.Labels))
}

// register registers v, or returns the vector of v's kind registered under
// its spec already: a node's components share its registry, and each
// registers what it records, as each adapter does. A vector registered
// under the same name with another spec or kind panics, naming it. The
// bucket set is compared here, since the client library's descriptor holds
// none, and would hand a second set the first one's vector.
//
// The label names are compared in order before the library sees them: it
// sorts them before it hashes the descriptor, so the same names in another
// order would share one vector, and every value the second caller records
// would land under the first order's labels without an error.
func register[V prometheus.Collector](m *Metrics, s Spec, v V) V {
	m.specsMu.Lock()
	prev, seen := m.specs[s.Name]
	if !seen {
		m.specs[s.Name] = s
	}
	m.specsMu.Unlock()
	if seen && !slices.Equal(prev.Labels, s.Labels) {
		panic(fmt.Sprintf("metrics: %s: labels %v, registered as %v", s.Name, s.Labels, prev.Labels))
	}
	if seen && prev.Buckets != s.Buckets {
		panic(fmt.Sprintf("metrics: %s: bucket set %d, registered as %d", s.Name, s.Buckets, prev.Buckets))
	}
	err := m.registry.Register(v)
	if err == nil {
		return v
	}
	var dup prometheus.AlreadyRegisteredError
	if errors.As(err, &dup) {
		if existing, ok := dup.ExistingCollector.(V); ok {
			return existing
		}
	}
	panic(fmt.Sprintf("metrics: %s: %v", s.Name, err))
}
