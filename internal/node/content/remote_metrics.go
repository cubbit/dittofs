package content

import (
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/s3"
)

// The remote store's series (RFC 4 §4.12), labelled by the store
// configuration a recorder records for.
var (
	remoteRequestsSpec = metrics.Spec{
		Name:   "remote_requests_total",
		Help:   "Calls a remote store made, by op and result; cause is a denial's cause, empty when it names none.",
		Labels: []string{"store", "op", "result", "cause"},
	}
	remoteSecondsSpec = metrics.Spec{
		Name:    "remote_request_seconds",
		Help:    "Time per remote store call, by op folded to put, get, delete, list, health and other.",
		Labels:  []string{"store", "op"},
		Buckets: metrics.Request,
	}
	remoteBytesSpec = metrics.Spec{
		Name:   "remote_bytes_total",
		Help:   "Body bytes a remote store's calls moved, by op.",
		Labels: []string{"store", "op"},
	}
	remoteConnsSpec = metrics.Spec{
		Name:   "remote_connections_opened_total",
		Help:   "Connections a remote store's client opened.",
		Labels: []string{"store"},
	}
	remoteForeignSpec = metrics.Spec{
		Name:   "remote_list_foreign_total",
		Help:   "Keys under the block namespace a listing skipped because they are not block names.",
		Labels: []string{"store"},
	}
	remoteCapabilitySpec = metrics.Spec{
		Name:   "remote_capability",
		Help:   "The last capability check's verdict per feature of a namespace's store: 1 if present.",
		Labels: []string{"store", "namespace", "feature"},
	}
)

// decision: the closed sets below are RFC 4's, restated because the S3
// store's constants are unexported: the ops a store records (§4.12), the
// results of §4.8's errors with a denial's causes, and C.1's features. A
// value outside them records nothing, and so does a Capability for a prefix
// no bind named: a series under an op, a result or a namespace nothing
// declared would be worse than none. A new value (recheck, with RFC 9's
// calls) needs an RFC 4 amendment, whose review must reach these lists, since
// no test here can see the store's constants drift. A denial naming no cause
// in the set, which RFC 4 §4.8 rules out but a bare ErrDenied or a zero Cause
// would be, counts under an empty cause, so no denied call goes uncounted.
var (
	remoteOps     = [...]string{"put", "put_control", "get", "get_control", "delete", "list", "health"}
	remoteResults = [...]struct{ result, cause string }{
		{"ok", ""}, {"not_found", ""}, {"invalid", ""}, {"throttled", ""}, {"transient", ""},
		{"corrupt", ""}, {"local", ""}, {"denied", ""}, {"denied", "access"}, {"denied", "quota"}, {"denied", "size"},
	}
	remoteFeatures = [...]string{
		"put_integrity", "read_after_write", "storage_class", "range_get", "list_bucket", "batch_delete",
		"list", "conditional_put", "versioning", "lifecycle", "tiering", "encryption",
	}
)

var _ s3.Recorder = (*remoteRecorder)(nil)

// remoteRecorder implements s3.Recorder for one store configuration (RFC 4
// §4.12). Every series but remote_capability's is resolved at construction,
// so a call indexes and adds (RFC 25 §2.9).
type remoteRecorder struct {
	key  recorderKey
	refs int // under remoteRecorders' lock

	requests [len(remoteOps)][len(remoteResults)]prometheus.Counter
	seconds  [len(remoteOps)]prometheus.Observer // each op's child of its histogram fold
	bytes    [len(remoteOps)]prometheus.Counter
	conns    prometheus.Counter
	foreign  prometheus.Counter

	capability *prometheus.GaugeVec
	vecs       [6]*prometheus.MetricVec

	// bindings maps a prefix to its namespace's binding, copied on write
	// under bindMu so Capability loads it with no lock.
	bindings atomic.Pointer[map[string]*remoteBinding]
	bindMu   sync.Mutex
	closed   bool // under bindMu: the last release ran, so bind makes nothing
}

// remoteBinding is one prefix's namespace and its remote_capability
// children, each resolved on its feature's first Capability.
type remoteBinding struct {
	namespace string
	refs      int // under bindMu
	features  [len(remoteFeatures)]atomic.Pointer[prometheus.Gauge]
}

type recorderKey struct {
	m     *metrics.Metrics
	store string
}

// decision: the live recorders are counted here, process-wide, one per
// registry and store label, rather than by whoever holds them: the vectors'
// children are shared per registry and label value, so any two recorders for
// one value, built by any two holders, would delete each other's series. A
// holder that keeps its own count would need every other holder to share it.
var remoteRecorders = struct {
	sync.Mutex
	live map[recorderKey]*remoteRecorder
}{live: map[recorderKey]*remoteRecorder{}}

// newRemoteRecorder returns the recorder for store on m, building and
// resolving it when none is live, and counts the caller among its holders;
// release releases the caller's hold; calls after the first do nothing, so a
// holder's second release takes nothing from another.
func newRemoteRecorder(m *metrics.Metrics, store string) (r *remoteRecorder, release func()) {
	remoteRecorders.Lock()
	defer remoteRecorders.Unlock()

	var once sync.Once
	release = func() { once.Do(r.close) }
	key := recorderKey{m, store}
	if r = remoteRecorders.live[key]; r != nil {
		r.refs++
		return r, release
	}

	requests := m.Counter(remoteRequestsSpec)
	seconds := m.Histogram(remoteSecondsSpec)
	bytes := m.Counter(remoteBytesSpec)
	conns := m.Counter(remoteConnsSpec)
	foreign := m.Counter(remoteForeignSpec)
	r = &remoteRecorder{
		key:        key,
		refs:       1,
		conns:      conns.WithLabelValues(store),
		foreign:    foreign.WithLabelValues(store),
		capability: m.Gauge(remoteCapabilitySpec),
	}
	r.vecs = [...]*prometheus.MetricVec{requests.MetricVec, seconds.MetricVec, bytes.MetricVec, conns.MetricVec, foreign.MetricVec, r.capability.MetricVec}
	for i, op := range remoteOps {
		for j, res := range remoteResults {
			r.requests[i][j] = requests.WithLabelValues(store, op, res.result, res.cause)
		}
		r.bytes[i] = bytes.WithLabelValues(store, op)
		fold := op // the histogram keeps the five data calls and folds the rest to other
		if op == "put_control" || op == "get_control" {
			fold = "other"
		}
		r.seconds[i] = seconds.WithLabelValues(store, fold)
	}
	r.bindings.Store(&map[string]*remoteBinding{})
	remoteRecorders.live[key] = r

	return r, release
}

// Call records one call on its op's and result's series.
func (r *remoteRecorder) Call(op, result, cause string, took time.Duration, bytes int64) {
	i := slices.Index(remoteOps[:], op)
	j := remoteResult(result, cause)
	if j < 0 && result == "denied" {
		j = remoteResult(result, "")
	}
	if i < 0 || j < 0 {
		return
	}
	r.requests[i][j].Inc()
	r.seconds[i].Observe(took.Seconds())
	if bytes > 0 {
		r.bytes[i].Add(float64(bytes))
	}
}

// remoteResult is result's and cause's index in remoteResults, -1 for none.
func remoteResult(result, cause string) int {
	for j, v := range remoteResults {
		if v.result == result && v.cause == cause {
			return j
		}
	}
	return -1
}

// ConnOpened records one connection the client opened.
func (r *remoteRecorder) ConnOpened() { r.conns.Inc() }

// ForeignKey records one key a listing skipped.
func (r *remoteRecorder) ForeignKey() { r.foreign.Inc() }

// Capability sets feature's gauge for the namespace bound to prefix: 1 if
// present, 0 otherwise.
func (r *remoteRecorder) Capability(prefix, feature string, present bool) {
	b := (*r.bindings.Load())[prefix]
	f := slices.Index(remoteFeatures[:], feature)
	if b == nil || f < 0 {
		return
	}
	g := b.features[f].Load()
	if g == nil {
		if g = r.resolve(prefix, b, f); g == nil {
			return
		}
	}
	v := 0.0
	if present {
		v = 1
	}
	(*g).Set(v)
}

// resolve resolves b's child for feature f, unless b was unbound since
// Capability loaded it: a child made then would outlive the delete.
func (r *remoteRecorder) resolve(prefix string, b *remoteBinding, f int) *prometheus.Gauge {
	r.bindMu.Lock()
	defer r.bindMu.Unlock()

	if (*r.bindings.Load())[prefix] != b {
		return nil
	}
	if g := b.features[f].Load(); g != nil {
		return g
	}
	g := r.capability.WithLabelValues(r.key.store, b.namespace, remoteFeatures[f])
	b.features[f].Store(&g)

	return &g
}

// bind names the namespace a prefix's capability series carry, and counts
// the caller among the binding's holders; unbind releases it, deleting the
// namespace's series on the last release. A prefix holds one namespace on a
// store and a namespace one prefix, since remote.prefix is bound (RFC 13
// §5.1): a second bind of a bound prefix naming the same namespace shares the
// first's binding, and unbind deletes every series of its namespace. A bind
// naming another namespace, a prefix reused before the old holder released
// it, replaces the binding and deletes the old namespace's series, so its
// verdicts never carry the old label; the old holder's unbind then deletes
// nothing. A bind after the last release binds nothing.
func (r *remoteRecorder) bind(prefix, namespace string) (unbind func()) {
	r.bindMu.Lock()
	defer r.bindMu.Unlock()

	if r.closed {
		return func() {}
	}

	cur := *r.bindings.Load()
	b := cur[prefix]
	if b == nil || b.namespace != namespace {
		if b != nil {
			r.capability.DeletePartialMatch(prometheus.Labels{"store": r.key.store, "namespace": b.namespace})
		}
		b = &remoteBinding{namespace: namespace}
		next := maps.Clone(cur)
		next[prefix] = b
		r.bindings.Store(&next)
	}
	b.refs++

	var once sync.Once
	return func() { once.Do(func() { r.unbind(prefix, b) }) }
}

func (r *remoteRecorder) unbind(prefix string, b *remoteBinding) {
	r.bindMu.Lock()
	defer r.bindMu.Unlock()

	cur := *r.bindings.Load()
	if b.refs--; b.refs > 0 || cur[prefix] != b {
		return
	}
	next := maps.Clone(cur)
	delete(next, prefix)
	r.bindings.Store(&next)
	r.capability.DeletePartialMatch(prometheus.Labels{"store": r.key.store, "namespace": b.namespace})
}

// close releases one hold, called only through a holder's release; the last
// release deletes every series carrying this store and every binding, so a
// later newRemoteRecorder for the same store builds afresh.
func (r *remoteRecorder) close() {
	remoteRecorders.Lock()
	defer remoteRecorders.Unlock()

	if r.refs--; r.refs > 0 {
		return
	}
	delete(remoteRecorders.live, r.key)

	r.bindMu.Lock()
	r.closed = true
	r.bindings.Store(&map[string]*remoteBinding{})
	r.bindMu.Unlock()
	for _, v := range r.vecs {
		v.DeletePartialMatch(prometheus.Labels{"store": r.key.store})
	}
}

// The codec's series (RFC 4 §4.12), labelled by the name the syncer
// registers the codec.Store under, so verifyAlert joins them to the syncer's.
var (
	codecVerifiedSpec = metrics.Spec{
		Name:   "codec_chunks_verified_total",
		Help:   "Chunks the codec returned verified.",
		Labels: []string{"store"},
	}
	codecMeasuringSpec = metrics.Spec{
		Name:   "codec_measuring_passes_total",
		Help:   "Blocks encoded with a measuring pass.",
		Labels: []string{"store"},
	}
	codecFailuresSpec = metrics.Spec{
		Name:   "codec_verify_failures_total",
		Help:   "Chunks that failed verification, by kind: hash, name, version or malformed.",
		Labels: []string{"store", "kind"},
	}
	codecSecondsSpec = metrics.Spec{
		Name:    "codec_seconds",
		Help:    "Time to encode or decode one block, by direction.",
		Labels:  []string{"store", "direction"},
		Buckets: metrics.Request,
	}
)

// decision: the codec's failure kinds and directions are RFC 4 §4.12's,
// restated because the codec passes them as plain values; a new kind needs an
// RFC 4 amendment, whose review must reach this list. A kind outside it counts
// under malformed, as a denial naming no known cause counts under an empty
// cause: the alert cannot see a kind until the list has it, and a dropped
// failure would let a recovered re-get cancel a real one, so the only alert
// would fail open.
// A direction outside the list records nothing, since no alert reads
// codec_seconds. The directions are indexed by remote.Direction less one:
// DirPut encodes, DirGet decodes.
var (
	codecKinds      = [...]string{"hash", "name", "version", "malformed"}
	codecDirections = [...]string{"encode", "decode"}
)

// verifyAlert is RFC 25 §7's ticket on chunks that failed verification and
// that the syncer's single re-get did not recover (RFC 4 §4.12).
//
// decision: the two sides are raw deltas over the hour, whole counts, rather
// than increase(), whose extrapolation clips each side apart so their
// difference drifts with the recovered failures; the `or … * 0` keeps a row
// for a store the syncer never retried; half="fetch" keeps a put's corrupt
// retry out, since the codec counts read failures only. Its ceilings: a
// failure and its re-get split across the window's edge raise a spurious
// ticket; the subtraction assumes one re-get per failed chunk, so a
// whole-block get failing several chunks and recovered by one re-get leaves a
// remainder; a reset of the codec's counter in the hour, or a series younger
// than it, silences the ticket for an hour after a restart, while a reset of
// the syncer's counter alone makes its delta negative, so recovered failures
// raise a ticket; and a scrape that misses the syncer's snapshot drops its
// side, so the `or … * 0` branch raises a false ticket on every failure. So
// whoever registers the rule gives it a `for:` longer than one scrape, or
// takes the `or` branch only when the syncer's series never existed, and both
// counters must survive a store's re-register. Replace it with a counter of
// unrecovered failures kept by whoever sees both, if any of these shows.
// No test evaluates the expression: its selectors are checked against a
// scrape, its arithmetic is reasoned.
const verifyAlert = `sum by (store) (dittofs_codec_verify_failures_total - dittofs_codec_verify_failures_total offset 1h)` +
	` - (sum by (store) (dittofs_syncer_retries_total{reason="verify", half="fetch"} - dittofs_syncer_retries_total{reason="verify", half="fetch"} offset 1h)` +
	` or sum by (store) (dittofs_codec_verify_failures_total - dittofs_codec_verify_failures_total offset 1h) * 0) >= 1`

var _ codec.Recorder = (*codecRecorder)(nil)

// codecRecorder implements codec.Recorder for one codec.Store, under the name
// the syncer registers it by (RFC 4 §4.12).
//
// ponytail: its holder counting repeats remoteRecorder's shell, the map, the
// count and the delete on the last release. Share it when a third recorder
// needs the same.
//
// Every series is resolved at construction, so a call indexes and adds (RFC
// 25 §2.9), and every failure kind is exported at 0 from then, since an alert
// reads them (RFC 25 §2.3).
type codecRecorder struct {
	key  recorderKey
	refs int // under codecRecorders' lock

	verified  prometheus.Counter
	measuring prometheus.Counter
	failures  [len(codecKinds)]prometheus.Counter
	seconds   [len(codecDirections)]prometheus.Observer
	vecs      [4]*prometheus.MetricVec
}

// codecRecorders counts the live codec recorders per registry and store
// label, for the reason remoteRecorders does.
var codecRecorders = struct {
	sync.Mutex
	live map[recorderKey]*codecRecorder
}{live: map[recorderKey]*codecRecorder{}}

// newCodecRecorder returns the recorder for store on m, building and
// resolving it when none is live, and counts the caller among its holders;
// release releases the caller's hold, once however often it is called; the
// last release deletes every codec series carrying store. A holder releases
// only after its store's last read, or later failures land in series no
// longer exported.
func newCodecRecorder(m *metrics.Metrics, store string) (r *codecRecorder, release func()) {
	codecRecorders.Lock()
	defer codecRecorders.Unlock()

	var once sync.Once
	release = func() { once.Do(r.close) }
	key := recorderKey{m, store}
	if r = codecRecorders.live[key]; r != nil {
		r.refs++
		return r, release
	}

	verified := m.Counter(codecVerifiedSpec)
	measuring := m.Counter(codecMeasuringSpec)
	failures := m.Counter(codecFailuresSpec)
	seconds := m.Histogram(codecSecondsSpec)
	r = &codecRecorder{
		key:       key,
		refs:      1,
		verified:  verified.WithLabelValues(store),
		measuring: measuring.WithLabelValues(store),
		vecs:      [...]*prometheus.MetricVec{verified.MetricVec, measuring.MetricVec, failures.MetricVec, seconds.MetricVec},
	}
	for i, kind := range codecKinds {
		r.failures[i] = failures.WithLabelValues(store, kind)
	}
	for i, dir := range codecDirections {
		r.seconds[i] = seconds.WithLabelValues(store, dir)
	}
	codecRecorders.live[key] = r

	return r, release
}

// Verified counts n chunks verified.
func (r *codecRecorder) Verified(n int) {
	if n > 0 {
		r.verified.Add(float64(n))
	}
}

// MeasuringPass counts one measuring pass.
func (r *codecRecorder) MeasuringPass() { r.measuring.Inc() }

// VerifyFailed counts one chunk that failed verification under kind.
func (r *codecRecorder) VerifyFailed(kind string) {
	i := slices.Index(codecKinds[:], kind)
	if i < 0 {
		i = slices.Index(codecKinds[:], "malformed")
	}
	r.failures[i].Inc()
}

// Took records one block's encode (remote.DirPut) or decode (remote.DirGet).
func (r *codecRecorder) Took(d remote.Direction, took time.Duration) {
	if i := int(d) - int(remote.DirPut); i >= 0 && i < len(r.seconds) {
		r.seconds[i].Observe(took.Seconds())
	}
}

// close releases one hold, called only through a holder's release; the last
// deletes every series carrying this store, so a later newCodecRecorder for
// it builds afresh.
func (r *codecRecorder) close() {
	codecRecorders.Lock()
	defer codecRecorders.Unlock()

	if r.refs--; r.refs > 0 {
		return
	}
	delete(codecRecorders.live, r.key)
	for _, v := range r.vecs {
		v.DeletePartialMatch(prometheus.Labels{"store": r.key.store})
	}
}
