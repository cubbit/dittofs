package content

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// spec is chain's series named name, as the registry takes it. A name chain
// does not list panics: it is this file's bug.
func spec(name string) metrics.Spec {
	all := chain.Series()
	i := slices.IndexFunc(all, func(s chain.Spec) bool { return s.Name == name })
	if i < 0 {
		panic("content: chain lists no series " + name)
	}
	s := all[i]
	out := metrics.Spec{Name: s.Name, Help: s.Help, Labels: s.Labels}
	// ponytail: every histogram takes the request buckets, right for
	// transform_seconds, the only one; give chain.Spec a bucket set when a
	// second histogram wants another (RFC 25 §2.6).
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
//
// decision: a custom transform whose default build fails reports no stage
// (chain.StageOf), so its encodes are not counted in encryption_chunks_total
// even if it encrypts: the stage is known only from a build. Count it once
// chain records a transform's stage at registration.
func (r *Recorder) For(name string) chain.TransformRecorder {
	t := &transformRecorder{}
	for i := range chain.NumReasons {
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
	failures  [chain.NumReasons]prometheus.Counter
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

func (t *transformRecorder) DecodeFailed(reason chain.FailureReason) { t.failures[reason].Inc() }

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

// Materials publishes the material providers' Status at each scrape as RFC 5
// Appendix B.6's gauges, and at each evaluation as the conditions
// material_unavailable and material_unknown (RFC 25 §3.9). It holds no copy:
// every read asks each provider again, so a key read good clears both.
type Materials struct {
	now         func() time.Time
	unavailable *prometheus.Desc
	age         *prometheus.Desc

	mu        sync.Mutex
	providers []published
}

// published is one provider and the store it serves.
type published struct {
	store string
	p     *provider.Provider
}

var (
	_ prometheus.Collector = (*Materials)(nil)
	_ health.Source        = (*Materials)(nil)
)

// NewMaterials registers the collector on m, its key ages measured on now,
// time.Now when now is nil. One registry takes one: a second call on it
// fails as already registered.
//
// decision: registered on the underlying registry, past metrics.Spec's
// checks, so the registry's specs never list its two names, because a
// collector reading Status at scrape is no vector those checks take; its
// names and labels come from chain.Series all the same. Route it through the
// registry once RFC 25's registry takes collectors.
func NewMaterials(m *metrics.Registry, now func() time.Time) (*Materials, error) {
	if now == nil {
		now = time.Now
	}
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

// Add publishes p's Status, store being the ID of the remote store p serves,
// until remove is called; adding a provider already published under store
// does nothing, and its remove removes nothing. A provider serves one store,
// so adding one published under another store is refused with an error. A namespace belongs to
// one store, so to one published provider: a second one reporting it, a
// provider replaced with the new one added before the old one is removed,
// has its key age and keys counted once in a scrape.
func (s *Materials) Add(store string, p *provider.Provider) (remove func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.IndexFunc(s.providers, func(x published) bool { return x.p == p }); i >= 0 {
		if s.providers[i].store != store {
			return nil, fmt.Errorf("content: a provider published under store %q added under %q", s.providers[i].store, store)
		}
		return func() {}, nil
	}
	s.providers = append(s.providers, published{store, p})
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.providers = slices.DeleteFunc(s.providers, func(x published) bool { return x.p == p })
		})
	}, nil
}

// storeStatus is one provider's Status and its store.
type storeStatus struct {
	store string
	st    provider.Status
}

// statuses reads every provider's Status now.
func (s *Materials) statuses() []storeStatus {
	s.mu.Lock()
	ps := slices.Clone(s.providers)
	s.mu.Unlock()
	out := make([]storeStatus, len(ps))
	for i, x := range ps {
		out[i] = storeStatus{x.store, x.p.Status()}
	}
	return out
}

func (s *Materials) Describe(ch chan<- *prometheus.Desc) { ch <- s.unavailable; ch <- s.age }

// Collect exports encryption_keys_unavailable and
// encryption_current_key_age_seconds per namespace holding one current data
// key, a namespace once however many providers report it, since the registry
// fails a whole scrape on a repeated series. The namespace label is the
// namespace's ID (RFC 25 §2.4). An age is never below 0, as it would be
// for a record another node wrote with its clock ahead.
//
// decision: encryption_keys_unavailable counts the namespace keys and the
// master keys the providers cannot serve, each once however many providers
// report it. A master key is counted because it is a key the provider cannot
// use, and a key-service outage shows in no namespace key until a load needs
// one. A namespace whose key records could not be loaded is not counted: its
// keys are not known, and its condition says so.
func (s *Materials) Collect(ch chan<- prometheus.Metric) {
	now, sts := s.now(), s.statuses()
	// ponytail: one series per namespace, uncapped, where RFC 25 §2.4 caps an
	// entity label at 64 values per metric. Export the worst 64 ages and the
	// rest as _other once the registry applies the cap.
	for ns, since := range currentSince(sts) {
		ch <- prometheus.MustNewConstMetric(s.age, prometheus.GaugeValue, max(now.Sub(since), 0).Seconds(), ns.String())
	}
	ch <- prometheus.MustNewConstMetric(s.unavailable, prometheus.GaugeValue, float64(keysUnavailable(sts)))
}

// currentSince is the time each namespace's current data key became current,
// over sts, each namespace once: the time the newest provider reporting one
// for it gives, the last added first, so during a replacement the new
// provider's is exported once it has one, and the old provider's until then,
// as while the new one has not loaded the namespace, holds two current data
// keys, or holds a current data-key record that does not decode or carries
// no start time.
func currentSince(sts []storeStatus) map[entity.NamespaceID]time.Time {
	out := make(map[entity.NamespaceID]time.Time)
	for _, x := range slices.Backward(sts) {
		for ns, since := range x.st.CurrentSince {
			if _, ok := out[ns]; !ok {
				out[ns] = since
			}
		}
	}
	return out
}

// keysUnavailable is encryption_keys_unavailable over sts: each namespace key
// and master key reported unavailable, once however many report it, and no
// entry for a namespace whose records could not be loaded.
func keysUnavailable(sts []storeStatus) int {
	missing := make(map[keys.MaterialID]bool)
	masters := make(map[string]bool)
	for _, x := range sts {
		for _, id := range x.st.Unavailable {
			if id.Kind != "" {
				// Belt and braces: Status already reports no fingerprint, so
				// this only keeps one key counted once if a provider ever does.
				id.Fingerprint = [32]byte{}
				missing[id] = true
			}
		}
		for _, mk := range x.st.MasterKeysUnavailable {
			masters[string(mk)] = true
		}
	}
	return len(missing) + len(masters)
}

// Conditions appends every provider's material conditions.
func (s *Materials) Conditions(dst []health.Condition) []health.Condition {
	for _, x := range s.statuses() {
		dst = materialConditions(dst, x.store, x.st)
	}
	return dst
}

// materialConditions appends st's conditions: material_unavailable and
// material_unknown on each material's namespace, naming its kind and ID; and
// for each master key the provider cannot use, material_unavailable on store,
// raised whether or not any namespace is loaded yet, and on each namespace
// whose records it wraps (Status.MasterKeyNamespaces), naming the master
// key's ID. Only IDs reach a detail, never material.
//
// decision: the store's material_unavailable applies to the store alone, not
// to the shares on it (RFC 25 §3.3): a share reads a master key's outage from
// its namespace's condition, so the shares of a namespace under a healthy key
// stay healthy while another key is out. Withdraw the exception if a master
// key can ever fail a namespace whose records it does not wrap.
//
// decision: one namespace can carry two material_unavailable with one
// subject, one for a data key a master key's outage refuses and one for the
// master key, and each comes twice while a replaced provider is still
// published. Both are kept: the worst severity is the same, and nothing keys
// a condition by its subject alone until conditions carry a start time.
//
// decision: a master key read destroyed raises nothing here once its records
// are marked: they are marked destroyed before the provider lists it as
// destroyed, and the engine raises material_destroyed for them, so the
// condition keeps one owner (RFC 25 §2.7). One whose marking is under way is
// still unavailable, and raises.
func materialConditions(dst []health.Condition, store string, st provider.Status) []health.Condition {
	material := func(name string, cause error, id keys.MaterialID) health.Condition {
		detail := fmt.Sprintf("%s %x", id.Kind, id.ID)
		if id.Kind == "" {
			detail = "the namespace's key records could not be loaded"
		}
		return health.Condition{Name: name, Subject: namespace(id.Namespace), Cause: cause, Detail: detail}
	}
	for _, id := range st.Unavailable {
		dst = append(dst, material(chain.CondMaterialUnavailable, keys.ErrMaterialUnavailable, id))
	}
	for _, id := range st.Unknown {
		dst = append(dst, material(chain.CondMaterialUnknown, keys.ErrUnknownMaterial, id))
	}
	for _, mk := range st.MasterKeysUnavailable {
		c := health.Condition{
			Name:    chain.CondMaterialUnavailable,
			Subject: health.Subject{Scope: health.ScopeStore, ID: store},
			Cause:   keys.ErrMaterialUnavailable,
			Detail:  fmt.Sprintf("master key %x", mk),
		}
		dst = append(dst, c)
		// ponytail: one condition per namespace a master key wraps, so a key
		// service outage over 10^4 namespaces raises 10^4 each evaluation.
		// Cap the namespaces raised, keeping the store's condition, once RFC
		// 25 sets a cap on a node's conditions.
		for _, ns := range st.MasterKeyNamespaces[string(mk)] {
			c.Subject = namespace(ns)
			dst = append(dst, c)
		}
	}
	return dst
}

func namespace(ns entity.NamespaceID) health.Subject {
	return health.Subject{Scope: health.ScopeNamespace, ID: ns.String()}
}
