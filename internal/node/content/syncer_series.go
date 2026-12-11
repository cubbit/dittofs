package content

import (
	"github.com/prometheus/client_golang/prometheus"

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
// alone, though RFC 3 §2.12 says every metric carries store: no store owns
// a pool or the detached-buffer cap, and an empty or invented store value
// would read as a store a query by store could match. Withdraw if the pool
// ever becomes per store.
var (
	syncerWorkers         = syncerDesc("workers", "The pool size.", "half")
	syncerDetachedBuffers = syncerDesc("detached_buffers", "Chunk buffers held by detached callers, against the detached-buffer cap.", "half")
)

var (
	syncerWorkersBusy   = syncerDesc("workers_busy", "Workers transferring.", "half", "store")
	syncerInflightBytes = syncerDesc("inflight_bytes", "Bytes held by transfers in flight.", "half", "store")
	syncerQueueDepth    = syncerDesc("queue_depth", "Transfers waiting, summed over the store's flows.", "half", "store", "class")
	syncerWaiters       = syncerDesc("waiters", "Queued transfers plus joined callers, summed over the store's flows.", "half", "store", "class")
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
	syncerThrottleWindow   = syncerDesc("throttle_window", "The store's throttle limit in this direction.", "half", "store")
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
	// merge: two stores registered under one name emit the same series twice,
	// which Gather reports as an error, and RFC 25 §2.4's 64-value cap on
	// store, with its _other series, is not applied. Merge, and cap, once a
	// composer can register one name twice or a node exceeds 64 stores.
	// Flows are not read: the per-flow gauges are exported by share by the
	// node, and the store's totals already sum them.
	for i := range h.Stores {
		collectSyncerStore(ch, half, &h.Stores[i])
	}
}

func collectSyncerStore(ch chan<- prometheus.Metric, half string, st *syncer.StoreStats) {
	gauge := func(d *prometheus.Desc, v float64, extra ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, append([]string{half, st.Name}, extra...)...)
	}
	counter := func(d *prometheus.Desc, v float64, extra ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v, append([]string{half, st.Name}, extra...)...)
	}
	histogram := func(d *prometheus.Desc, h *syncer.Histogram, extra ...string) {
		ch <- syncerHistogram(d, h, append([]string{half, st.Name}, extra...))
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
	r := st.Refused
	for reason, v := range map[string]uint64{
		"unhealthy": r.Unhealthy, "queue_full": r.QueueFull, "waiters_full": r.WaitersFull,
		"displaced": r.Displaced, "evicted": r.Evicted, "closed": r.Closed,
	} {
		counter(syncerRefused, float64(v), reason)
	}
	o := st.Transfers
	for outcome, v := range map[string]uint64{"ok": o.OK, "failed": o.Failed, "unknown": o.Unknown} {
		counter(syncerTransfers, float64(v), outcome)
	}
	counter(syncerBytes, float64(st.Bytes))
	histogram(syncerTransferDuration, &st.TransferDuration)
	histogram(syncerFirstByte, &st.FirstByte)
	rt := st.Retries
	for reason, v := range map[string]uint64{
		"transient": rt.Transient, "throttled": rt.Throttled, "slow_tail": rt.SlowTail, "verify": rt.Verify,
		"floor": rt.Floor, "stalled": rt.Stalled, "trickle": rt.Trickle,
	} {
		counter(syncerRetries, float64(v), reason)
	}
	counter(syncerBudgetExhausted, float64(st.RetryBudgetExhausted))
	gauge(syncerThrottleWindow, float64(st.ThrottleLimit))
	counter(syncerThrottled, st.Throttled.Seconds())
	gauge(syncerThroughput, float64(st.Throughput))
	counter(syncerJoined, float64(st.Joined))
	counter(syncerDetached, float64(st.Detached.Behind), "behind")
	counter(syncerDetached, float64(st.Detached.FlowClosed), "flow_closed")
	counter(syncerRehomed, float64(st.Rehomed))
	counter(syncerPreempted, float64(st.SpeculationPreempted))
	healthy := 0.0
	if st.Healthy {
		healthy = 1
	}
	gauge(syncerHealthy, healthy)
	counter(syncerUnhealthy, st.Unhealthy.Seconds())
	counter(syncerTransitions, float64(st.Transitions))
	histogram(syncerProbeDuration, &st.ProbeDuration)
}

// syncerHistogram turns h's per-bucket counts into the exposition's
// cumulative buckets over h's own bounds, the last count, above every bound,
// left to the +Inf bucket the count stands for.
func syncerHistogram(d *prometheus.Desc, h *syncer.Histogram, labels []string) prometheus.Metric {
	bounds := h.Bounds()
	buckets := make(map[float64]uint64, len(bounds))
	var count uint64
	for i, n := range h.Counts {
		count += n
		if i < len(bounds) {
			buckets[bounds[i].Seconds()] = count
		}
	}
	return prometheus.MustNewConstHistogram(d, count, h.Sum.Seconds(), buckets, labels...)
}
