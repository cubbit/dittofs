package content

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// spec is chain's series named name, as the registry takes it. A name chain
// does not list panics: it is this file's bug.
func spec(name string) metrics.Spec {
	i := slices.IndexFunc(chain.Series(), func(s chain.Spec) bool { return s.Name == name })
	if i < 0 {
		panic("content: chain lists no series " + name)
	}
	s := chain.Series()[i]
	out := metrics.Spec{Name: s.Name, Help: s.Help, Labels: s.Labels}
	if s.Type == "histogram" {
		out.Buckets = metrics.Request
	}
	return out
}

// The directions and sides of a transform's bytes and time.
const (
	dirEncode, dirDecode = 0, 1
	sideIn, sideOut      = 0, 1
)

var (
	directions = [...]string{dirEncode: "encode", dirDecode: "decode"}
	sides      = [...]string{sideIn: "in", sideOut: "out"}
	applied    = [...]string{"false", "true"}
)

// numReasons is how many decode failure labels chain names.
const numReasons = int(chain.ReasonTooLarge) + 1

// Recorder is the chain.Recorder a store's chain records RFC 5 §6's series
// through, over the root's registry (RFC 25 §8).
type Recorder struct {
	chunks    *prometheus.CounterVec
	bytes     *prometheus.CounterVec
	seconds   *prometheus.HistogramVec
	failures  *prometheus.CounterVec
	encrypted *prometheus.CounterVec
}

var _ chain.Recorder = (*Recorder)(nil)

// NewRecorder registers RFC 5 §6's transform series and
// encryption_chunks_total on m, or takes those registered already, so every
// chain of the node records into one set.
func NewRecorder(m *metrics.Registry) *Recorder {
	return &Recorder{
		chunks:    m.Counter(spec("transform_chunks_total")),
		bytes:     m.Counter(spec("transform_bytes_total")),
		seconds:   m.Histogram(spec("transform_seconds")),
		failures:  m.Counter(spec("transform_decode_failures_total")),
		encrypted: m.Counter(spec("encryption_chunks_total")),
	}
}

// For resolves name's series. Its decode failures are made at zero for every
// error, so an alert on one reads a counter that exists from the store's open
// (RFC 25 §2.3); the rest appear on first use, each resolved once. A
// transform of the encrypt stage also counts its applied encodes in
// encryption_chunks_total.
func (r *Recorder) For(name string) chain.TransformRecorder {
	t := &transformRecorder{}
	for i := range numReasons {
		t.failures[i] = r.failures.WithLabelValues(name, chain.FailureReason(i).String())
	}
	for a := range applied {
		t.chunks[a] = lazyCounter(r.chunks, name, applied[a])
	}
	for d := range directions {
		t.seconds[d] = lazy(func() prometheus.Observer { return r.seconds.WithLabelValues(name, directions[d]) })
		for s := range sides {
			t.bytes[d][s] = lazyCounter(r.bytes, name, directions[d], sides[s])
		}
	}
	if stage, ok := chain.StageOf(name); ok && stage == transform.StageEncrypt {
		t.encrypted = lazyCounter(r.encrypted)
	}
	return t
}

// transformRecorder is one transform's series.
type transformRecorder struct {
	chunks    [len(applied)]*resolved[prometheus.Counter]
	bytes     [len(directions)][len(sides)]*resolved[prometheus.Counter]
	seconds   [len(directions)]*resolved[prometheus.Observer]
	failures  [numReasons]prometheus.Counter
	encrypted *resolved[prometheus.Counter] // nil unless the transform encrypts
}

func (t *transformRecorder) Encoded(ok bool, n, m int, took time.Duration) {
	a := 0
	if ok {
		a = 1
	}
	t.chunks[a].get().Inc()
	t.record(dirEncode, n, m, took)
	if ok && t.encrypted != nil {
		t.encrypted.get().Inc()
	}
}

func (t *transformRecorder) Decoded(n, m int, took time.Duration) { t.record(dirDecode, n, m, took) }

func (t *transformRecorder) DecodeFailed(reason chain.FailureReason) {
	if int(reason) < numReasons {
		t.failures[reason].Inc()
	}
}

func (t *transformRecorder) record(d, n, m int, took time.Duration) {
	t.bytes[d][sideIn].get().Add(float64(n))
	t.bytes[d][sideOut].get().Add(float64(m))
	t.seconds[d].get().Observe(took.Seconds())
}

// resolved is a series resolved on its first use and loaded with no lock
// after. Two first uses racing resolve the same child, so either may win.
type resolved[T any] struct {
	p       atomic.Pointer[T]
	resolve func() T
}

func lazy[T any](resolve func() T) *resolved[T] { return &resolved[T]{resolve: resolve} }

func lazyCounter(v *prometheus.CounterVec, labels ...string) *resolved[prometheus.Counter] {
	return lazy(func() prometheus.Counter { return v.WithLabelValues(labels...) })
}

func (r *resolved[T]) get() T {
	if p := r.p.Load(); p != nil {
		return *p
	}
	v := r.resolve()
	r.p.Store(&v)
	return v
}

// StatusReader is what Materials reads of a store's material provider.
type StatusReader interface {
	Status() provider.Status
}

// Materials publishes the material providers' Status at each scrape as RFC 5
// Appendix B.6's gauges, and at each evaluation as the namespace conditions
// material_unavailable and material_unknown (RFC 25 §3.9). It holds no copy:
// every read asks each provider again, so a key read good clears both.
type Materials struct {
	now         func() time.Time
	unavailable *prometheus.Desc
	age         *prometheus.Desc

	mu        sync.Mutex
	providers []StatusReader
}

var (
	_ prometheus.Collector = (*Materials)(nil)
	_ health.Source        = (*Materials)(nil)
)

// NewMaterials registers the collector on m, its key ages measured on now.
func NewMaterials(m *metrics.Registry, now func() time.Time) (*Materials, error) {
	desc := func(name string) *prometheus.Desc {
		s := spec(name)
		return prometheus.NewDesc(metrics.Namespace+"_"+s.Name, s.Help, s.Labels, nil)
	}
	s := &Materials{now: now, unavailable: desc("encryption_keys_unavailable"), age: desc("encryption_current_key_age_seconds")}
	if err := m.Registry().Register(s); err != nil {
		return nil, fmt.Errorf("content: register the material series: %w", err)
	}
	return s, nil
}

// Add publishes p's Status until remove is called.
func (s *Materials) Add(p StatusReader) (remove func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.providers = append(s.providers, p)
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if i := slices.Index(s.providers, p); i >= 0 {
				s.providers = slices.Delete(s.providers, i, i+1)
			}
		})
	}
}

// statuses reads every provider's Status now.
func (s *Materials) statuses() []provider.Status {
	s.mu.Lock()
	ps := slices.Clone(s.providers)
	s.mu.Unlock()
	out := make([]provider.Status, len(ps))
	for i, p := range ps {
		out[i] = p.Status()
	}
	return out
}

func (s *Materials) Describe(ch chan<- *prometheus.Desc) { ch <- s.unavailable; ch <- s.age }

// Collect exports encryption_keys_unavailable as the count of material every
// provider holds unavailable, and encryption_current_key_age_seconds per
// namespace holding one current data key.
func (s *Materials) Collect(ch chan<- prometheus.Metric) {
	now, n := s.now(), 0
	for _, st := range s.statuses() {
		n += len(st.Unavailable)
		for ns, since := range st.CurrentSince {
			ch <- prometheus.MustNewConstMetric(s.age, prometheus.GaugeValue, now.Sub(since).Seconds(), ns.String())
		}
	}
	ch <- prometheus.MustNewConstMetric(s.unavailable, prometheus.GaugeValue, float64(n))
}

// Conditions appends every provider's material conditions.
func (s *Materials) Conditions(dst []health.Condition) []health.Condition {
	for _, st := range s.statuses() {
		dst = materialConditions(dst, st)
	}
	return dst
}

// materialConditions appends st's conditions: material_unavailable and
// material_unknown on each material's namespace, naming its kind and ID, and
// material_unavailable for each unusable master key on every namespace st
// lists opened, naming the master key's ID. Only IDs reach a detail, never
// material.
//
// decision: a master key read destroyed raises nothing here: its records are
// marked destroyed before the provider lists it, and the engine raises
// material_destroyed for them, so the condition keeps one owner (RFC 25
// §2.7).
func materialConditions(dst []health.Condition, st provider.Status) []health.Condition {
	material := func(name string, cause error, id keys.MaterialID) health.Condition {
		detail := fmt.Sprintf("%s %x", id.Kind, id.ID)
		if id.Kind == "" {
			detail = "the namespace's key records could not be loaded"
		}
		return health.Condition{Name: name, Subject: namespace(id.Namespace.String()), Cause: cause, Detail: detail}
	}
	for _, id := range st.Unavailable {
		dst = append(dst, material(chain.CondMaterialUnavailable, keys.ErrMaterialUnavailable, id))
	}
	for _, id := range st.Unknown {
		dst = append(dst, material(chain.CondMaterialUnknown, keys.ErrUnknownMaterial, id))
	}
	for _, mk := range st.MasterKeysUnavailable {
		for _, ns := range st.Opened {
			dst = append(dst, health.Condition{
				Name:    chain.CondMaterialUnavailable,
				Subject: namespace(ns.String()),
				Cause:   keys.ErrMaterialUnavailable,
				Detail:  fmt.Sprintf("master key %x", mk),
			})
		}
	}
	return dst
}

func namespace(id string) health.Subject { return health.Subject{Scope: health.ScopeNamespace, ID: id} }
