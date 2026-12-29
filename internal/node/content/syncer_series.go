package content

import (
	"iter"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// SyncerSeries exports the syncer's Stats as RFC 3 §2.12's series. read answers false when
// the snapshot could not be read in time, and the collector then exports nothing.
func SyncerSeries(read func() (syncer.Stats, bool)) prometheus.Collector {
	return syncerSeries{read}
}

// syncerSeries keeps no state and takes no lock: each Collect reads one
// snapshot and emits constant metrics from it.
type syncerSeries struct{ read func() (syncer.Stats, bool) }

func syncerDesc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("dittofs_syncer_"+name, help, labels, nil)
}

// decision: syncer_workers and syncer_detached_buffers are labelled half
// alone: no store owns a pool or the detached-buffer cap, and an empty or
// invented store value would read as a store a query by store could match.
// Withdraw if the pool ever becomes per store.
var (
	syncerWorkers         = syncerDesc("workers", "The pool size.", "half")
	syncerDetachedBuffers = syncerDesc("detached_buffers", "Chunk buffers held by detached callers, against the detached-buffer cap.", "half")
)

var (
	syncerWorkersBusy   = syncerDesc("workers_busy", "Workers transferring.", "half", "store")
	syncerInflightBytes = syncerDesc("inflight_bytes", "Bytes held by transfers in flight.", "half", "store")
	syncerQueueDepth    = syncerDesc("queue_depth", "Transfers waiting, summed over the store's flows.", "half", "store", "class")
	syncerWaiters       = syncerDesc("waiters", "Queued transfers no join converted, joined callers, and each converted transfer's starter, summed over the store's flows.", "half", "store", "class")
	syncerQueueWait     = syncerDesc("queue_wait_seconds", "Time from call to dispatch.", "half", "store", "class")
	// decision: refused_total carries no class: it is not a queue metric,
	// and the syncer counts refusals by reason alone. Withdraw if the
	// syncer starts counting them by class.
	syncerRefused          = syncerDesc("refused_total", "Calls refused, by reason.", "half", "store", "reason")
	syncerTransfers        = syncerDesc("transfers_total", "Transfers ended, by outcome; unknown is a result the store never reported.", "half", "store", "outcome")
	syncerBytes            = syncerDesc("bytes_total", "Encoded bytes transferred.", "half", "store")
	syncerTransferDuration = syncerDesc("transfer_duration_seconds", "Time from dispatch to the transfer's end.", "half", "store")
	syncerFirstByte        = syncerDesc("first_byte_seconds", "Time to the first byte.", "half", "store")
	syncerRetries          = syncerDesc("retries_total", "Attempts beyond the first, by reason.", "half", "store", "reason")
	syncerBudgetExhausted  = syncerDesc("retry_budget_exhausted_total", "Failed attempts reported rather than retried because the retry budget was empty.", "half", "store")
	syncerThrottleWindow   = syncerDesc("throttle_window", "The store's throttle limit per direction, against its cap.", "half", "store")
	syncerThrottled        = syncerDesc("throttled_seconds_total", "Time flows spent held after a throttling response.", "half", "store")
	syncerThroughput       = syncerDesc("store_throughput_bytes_per_second", "The store's aggregate throughput in this direction.", "half", "store")
	syncerJoined           = syncerDesc("fetch_joined_total", "Callers that joined a fetch already in flight.", "half", "store")
	syncerDetached         = syncerDesc("fetch_detached_total", "Joined callers detached, by reason.", "half", "store", "reason")
	syncerRehomed          = syncerDesc("fetch_rehomed_total", "Undispatched fetches moved to a demanding flow.", "half", "store")
	syncerPreempted        = syncerDesc("speculation_preempted_total", "Speculative fetches that yielded to demand.", "half", "store")
	syncerHealthy          = syncerDesc("store_healthy", "The direction's health: 1 healthy, 0 unhealthy.", "half", "store")
	syncerUnhealthy        = syncerDesc("store_unhealthy_seconds_total", "Time spent unhealthy.", "half", "store")
	syncerTransitions      = syncerDesc("store_transitions_total", "Changes of health state.", "half", "store")
	syncerProbeDuration    = syncerDesc("probe_duration_seconds", "Time per probe.", "half", "store")
)

// ponytail: 25 of RFC 3 §2.12's 29 series. syncer_waiters_limit,
// syncer_detached_buffers_limit, syncer_throttle_window_limit and
// syncer_inflight_bytes_limit have no field in syncer.Half until the
// syncer's limit work adds them; add their descriptors then, which the
// field walk demands.
func (syncerSeries) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		syncerWorkers, syncerDetachedBuffers, syncerWorkersBusy, syncerInflightBytes, syncerQueueDepth,
		syncerWaiters, syncerQueueWait, syncerRefused, syncerTransfers, syncerBytes, syncerTransferDuration,
		syncerFirstByte, syncerRetries, syncerBudgetExhausted, syncerThrottleWindow, syncerThrottled,
		syncerThroughput, syncerJoined, syncerDetached, syncerRehomed, syncerPreempted, syncerHealthy,
		syncerUnhealthy, syncerTransitions, syncerProbeDuration,
	} {
		ch <- d
	}
}

func (c syncerSeries) Collect(ch chan<- prometheus.Metric) {
	s, ok := c.read()
	if !ok {
		return // a snapshot not read in time is omitted, never exported as zeros
	}
	// decision: both halves export every series, a fetch-only one at zero
	// under half="upload" as Stats holds it, so one path serves both halves
	// at 321 extra series for 64 stores.
	collectSyncerHalf(ch, "upload", &s.Upload)
	collectSyncerHalf(ch, "fetch", &s.Fetch)
}

func collectSyncerHalf(ch chan<- prometheus.Metric, half string, h *syncer.Half) {
	ch <- prometheus.MustNewConstMetric(syncerWorkers, prometheus.GaugeValue, float64(h.Workers), half)
	ch <- prometheus.MustNewConstMetric(syncerDetachedBuffers, prometheus.GaugeValue, float64(h.DetachedBuffers), half)
	// decision: one series set per entry of Stores, under its Name, with no
	// merge, so the composer must register unique, non-empty, valid UTF-8
	// names. A store whose name is empty or not valid UTF-8 exports nothing
	// rather than panic the scrape or pass for a pool-wide series. Two stores under one name emit the same
	// series twice: Gather reports it as an error, and the node's handler,
	// with promhttp.ContinueOnError, serves the first store's series and
	// silently drops the second's. RFC 25 §2.4's 64-value cap on store, with
	// its _other series, is not applied. Merge, and cap, once a composer can
	// register one name twice or a node exceeds 64 stores.
	// Flows are not read: the per-flow gauges are exported by share by the
	// node, and the store's totals already sum them.
	for i := range h.Stores {
		collectSyncerStore(ch, half, &h.Stores[i])
	}
}

func collectSyncerStore(ch chan<- prometheus.Metric, half string, st *syncer.StoreStats) {
	if st.Name == "" || !utf8.ValidString(st.Name) {
		return
	}
	labels := func(extra ...string) []string { return append([]string{half, st.Name}, extra...) }
	gauge := func(d *prometheus.Desc, v float64, extra ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels(extra...)...)
	}
	counter := func(d *prometheus.Desc, v uint64, extra ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), labels(extra...)...)
	}
	seconds := func(d *prometheus.Desc, v time.Duration) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v.Seconds(), labels()...)
	}
	histogram := func(d *prometheus.Desc, h *syncer.Histogram, extra ...string) {
		ch <- syncerHistogram(d, h, labels(extra...))
	}

	gauge(syncerWorkersBusy, float64(st.WorkersBusy))
	gauge(syncerInflightBytes, float64(st.InflightBytes))
	for _, c := range []struct {
		class        string
		depth, waits int
		wait         *syncer.Histogram
	}{
		{"demand", st.QueueDepth.Demand, st.Waiters.Demand, &st.QueueWait.Demand},
		{"background", st.QueueDepth.Background, st.Waiters.Background, &st.QueueWait.Background},
		{"speculation", st.QueueDepth.Speculation, st.Waiters.Speculation, &st.QueueWait.Speculation},
	} {
		gauge(syncerQueueDepth, float64(c.depth), c.class)
		gauge(syncerWaiters, float64(c.waits), c.class)
		histogram(syncerQueueWait, c.wait, c.class)
	}
	counter(syncerRefused, st.Refused.Unhealthy, "unhealthy")
	counter(syncerRefused, st.Refused.QueueFull, "queue_full")
	counter(syncerRefused, st.Refused.WaitersFull, "waiters_full")
	counter(syncerRefused, st.Refused.Displaced, "displaced")
	counter(syncerRefused, st.Refused.Evicted, "evicted")
	counter(syncerRefused, st.Refused.Closed, "closed")
	counter(syncerTransfers, st.Transfers.OK, "ok")
	counter(syncerTransfers, st.Transfers.Failed, "failed")
	counter(syncerTransfers, st.Transfers.Unknown, "unknown")
	counter(syncerBytes, st.Bytes)
	histogram(syncerTransferDuration, &st.TransferDuration)
	histogram(syncerFirstByte, &st.FirstByte)
	counter(syncerRetries, st.Retries.Transient, "transient")
	counter(syncerRetries, st.Retries.Throttled, "throttled")
	counter(syncerRetries, st.Retries.SlowTail, "slow_tail")
	counter(syncerRetries, st.Retries.Verify, "verify")
	counter(syncerRetries, st.Retries.Floor, "floor")
	counter(syncerRetries, st.Retries.Stalled, "stalled")
	counter(syncerRetries, st.Retries.Trickle, "trickle")
	counter(syncerBudgetExhausted, st.RetryBudgetExhausted)
	gauge(syncerThrottleWindow, float64(st.ThrottleLimit))
	seconds(syncerThrottled, st.Throttled)
	gauge(syncerThroughput, float64(st.Throughput))
	counter(syncerJoined, st.Joined)
	counter(syncerDetached, st.Detached.Behind, "behind")
	counter(syncerDetached, st.Detached.FlowClosed, "flow_closed")
	counter(syncerRehomed, st.Rehomed)
	counter(syncerPreempted, st.SpeculationPreempted)
	healthy := 0.0
	if st.Healthy {
		healthy = 1
	}
	gauge(syncerHealthy, healthy)
	seconds(syncerUnhealthy, st.Unhealthy)
	counter(syncerTransitions, st.Transitions)
	histogram(syncerProbeDuration, &st.ProbeDuration)
}

// syncerHistogram turns h's per-bucket counts into the exposition's
// cumulative buckets over h's own bounds; the last count, above every bound,
// is left to the +Inf bucket the count stands for.
func syncerHistogram(d *prometheus.Desc, h *syncer.Histogram, labels []string) prometheus.Metric {
	bounds := h.Bounds()
	buckets := make(map[float64]uint64, len(bounds))
	var count uint64
	for i, b := range bounds {
		count += h.Counts[i]
		buckets[b.Seconds()] = count
	}
	count += h.Counts[len(bounds)]
	return prometheus.MustNewConstHistogram(d, count, h.Sum.Seconds(), buckets, labels...)
}

// storeConditions is RFC 25 §3.9's condition for each direction of a store
// while it is unhealthy, with its constant detail, in the order StoreHealth
// appends them.
var storeConditions = [...]struct {
	dir          remote.Direction
	name, detail string
}{
	{remote.DirPut, "store_put_unhealthy", "the syncer refuses uploads to the store until its put probes pass"},
	{remote.DirGet, "store_get_unhealthy", "the syncer refuses fetches from the store until its get probes pass"},
}

// StoreHealth publishes RFC 25 §3.9's store_put_unhealthy and store_get_unhealthy for each
// store stores yields, from its flow's Health in each direction.
//
// Any open flow on a store reports that store's health, so the caller picks
// one per store the syncer registers and names its subject: of scope
// health.ScopeStore, so the store's shares inherit the condition (RFC 25
// §3.9), with as its ID the registered store's own value, unique among the
// stores the syncer registers. A store configuration serving two namespaces
// is two registered stores, whose health can differ, so its configuration ID
// alone would merge their conditions. The conditions carry the flow's Health
// error as their cause. stores is ranged again at every evaluation, on the
// goroutine of each caller of the evaluator's Conditions, so it must be safe
// to range from several goroutines at once and while the node changes its
// stores; the source itself keeps no state between calls. Each flow it
// yields must be open on a syncer not closed: a closed syncer's health stays
// as it was when its probes stopped, so remove the source before closing the
// syncer; an evaluation already under way at Remove may still report its
// conditions once.
func StoreHealth(stores iter.Seq2[health.Subject, syncer.Flow]) health.Source {
	return &storeHealth{stores}
}

// storeHealth is a pointer source: the evaluator removes a source by ==, and
// a struct holding a func is not comparable.
type storeHealth struct {
	stores iter.Seq2[health.Subject, syncer.Flow]
}

func (s *storeHealth) Conditions(dst []health.Condition) []health.Condition {
	for sub, f := range s.stores {
		for _, c := range storeConditions {
			if err := f.Health(c.dir); err != nil {
				dst = append(dst, health.Condition{Name: c.name, Subject: sub, Cause: err, Detail: c.detail})
			}
		}
	}
	return dst
}
