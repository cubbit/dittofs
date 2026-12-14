package content_test

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// syncerRow is one series of RFC 3 §2.12, restated: its name without the
// dittofs_ prefix, its type, its label names, and the values its closed
// label takes, if it has one.
type syncerRow struct {
	name   string
	typ    dto.MetricType
	labels []string
	closed []string
}

var (
	gauge     = dto.MetricType_GAUGE
	counter   = dto.MetricType_COUNTER
	histogram = dto.MetricType_HISTOGRAM
	hs        = []string{"half", "store"}
	classes   = []string{"demand", "background", "speculation"}
)

// syncerRows is RFC 3 §2.12's tables. The four _limit series are not here:
// syncer.Half carries no field for them yet.
var syncerRows = []syncerRow{
	{"syncer_workers", gauge, []string{"half"}, nil},
	{"syncer_workers_busy", gauge, hs, nil},
	{"syncer_inflight_bytes", gauge, hs, nil},
	{"syncer_queue_depth", gauge, []string{"half", "store", "class"}, classes},
	{"syncer_queue_wait_seconds", histogram, []string{"half", "store", "class"}, classes},
	{"syncer_refused_total", counter, []string{"half", "store", "reason"}, []string{"unhealthy", "queue_full", "waiters_full", "displaced", "evicted", "closed"}},
	{"syncer_detached_buffers", gauge, []string{"half"}, nil},
	{"syncer_waiters", gauge, []string{"half", "store", "class"}, classes},
	{"syncer_transfers_total", counter, []string{"half", "store", "outcome"}, []string{"ok", "failed", "unknown"}},
	{"syncer_bytes_total", counter, hs, nil},
	{"syncer_transfer_duration_seconds", histogram, hs, nil},
	{"syncer_first_byte_seconds", histogram, hs, nil},
	{"syncer_retries_total", counter, []string{"half", "store", "reason"}, []string{"transient", "throttled", "slow_tail", "verify", "floor", "stalled", "trickle"}},
	{"syncer_retry_budget_exhausted_total", counter, hs, nil},
	{"syncer_throttle_window", gauge, hs, nil},
	{"syncer_throttled_seconds_total", counter, hs, nil},
	{"syncer_store_throughput_bytes_per_second", gauge, hs, nil},
	{"syncer_fetch_joined_total", counter, hs, nil},
	{"syncer_fetch_detached_total", counter, []string{"half", "store", "reason"}, []string{"behind", "flow_closed"}},
	{"syncer_fetch_rehomed_total", counter, hs, nil},
	{"syncer_speculation_preempted_total", counter, hs, nil},
	{"syncer_store_healthy", gauge, hs, nil},
	{"syncer_store_unhealthy_seconds_total", counter, hs, nil},
	{"syncer_store_transitions_total", counter, hs, nil},
	{"syncer_probe_duration_seconds", histogram, hs, nil},
}

// gatherSyncer registers SyncerSeries over read on a fresh registry and
// gathers it, as a scrape reads it.
func gatherSyncer(t *testing.T, read func() (syncer.Stats, bool)) []*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(content.SyncerSeries(read))
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	return fams
}

func statsOf(s syncer.Stats) func() (syncer.Stats, bool) {
	return func() (syncer.Stats, bool) { return s, true }
}

// withStores is a Stats with n stores per half, named up-i and fetch-i.
func withStores(n int) syncer.Stats {
	var s syncer.Stats
	for i := range n {
		s.Upload.Stores = append(s.Upload.Stores, syncer.StoreStats{Store: syncer.StoreID(i + 1), Name: fmt.Sprintf("up-%d", i)})
		s.Fetch.Stores = append(s.Fetch.Stores, syncer.StoreStats{Store: syncer.StoreID(i + 1), Name: fmt.Sprintf("fetch-%d", i)})
	}
	return s
}

func labelsOf(m *dto.Metric) map[string]string {
	out := map[string]string{}
	for _, l := range m.GetLabel() {
		out[l.GetName()] = l.GetValue()
	}
	return out
}

// value is a sample's value: a histogram's count, else its gauge or counter.
func value(m *dto.Metric) float64 {
	switch {
	case m.Histogram != nil:
		return float64(m.Histogram.GetSampleCount())
	case m.Counter != nil:
		return m.Counter.GetValue()
	default:
		return m.Gauge.GetValue()
	}
}

// Over a zero Stats with two stores per half, the export is exactly RFC 3
// §2.12's names, each of its type and labels, every closed-label value of
// every series present at 0 in both halves and for each store under its
// Name, retries_total{reason="verify"} included, and nothing else.
func TestSyncerSeriesMatchRFC(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fams := gatherSyncer(t, statsOf(withStores(2)))
	got := map[string]*dto.MetricFamily{}
	for _, f := range fams {
		got[f.GetName()] = f
	}
	for _, row := range syncerRows {
		name := "dittofs_" + row.name
		f, ok := got[name]
		if !ok {
			t.Errorf("series %s: missing from the export", name)
			continue
		}
		delete(got, name)
		if f.GetType() != row.typ {
			t.Errorf("series %s: type %v, want %v", name, f.GetType(), row.typ)
		}
		switch {
		case row.typ == counter && !strings.HasSuffix(name, "_total"):
			t.Errorf("series %s: a counter not ending _total", name)
		case row.typ == histogram && !strings.HasSuffix(name, "_seconds"):
			t.Errorf("series %s: a histogram not in seconds", name)
		}
		want := max(1, len(row.closed)) * 2
		if slices.Contains(row.labels, "store") {
			want *= 2
		}
		if len(f.GetMetric()) != want {
			t.Errorf("series %s: %d label sets, want %d", name, len(f.GetMetric()), want)
		}
		seen := map[string]bool{}
		for _, m := range f.GetMetric() {
			l := labelsOf(m)
			if names := slices.Sorted(maps.Keys(l)); !slices.Equal(names, slices.Sorted(slices.Values(row.labels))) {
				t.Errorf("series %s: labels %v, want %v", name, names, row.labels)
			}
			if v := value(m); v != 0 {
				t.Errorf("series %s%v: %v, want 0 over a zero Stats", name, l, v)
			}
			if row.closed != nil {
				seen[l["half"]+"/"+l["store"]+"/"+l[row.labels[len(row.labels)-1]]] = true
			}
		}
		for _, c := range []struct{ half, store string }{
			{"upload", "up-0"}, {"upload", "up-1"}, {"fetch", "fetch-0"}, {"fetch", "fetch-1"},
		} {
			half, store := c.half, c.store
			for _, v := range row.closed {
				if !seen[half+"/"+store+"/"+v] {
					t.Errorf("series %s: no %s=%q for store %s in half %s", name, row.labels[len(row.labels)-1], v, store, half)
				}
			}
		}
	}
	for name := range got {
		t.Errorf("series %s: exported, but RFC 3 §2.12 lists no such series", name)
	}
}

// syncerLeaf names, for a leaf of syncer.Half by its field path, the series
// it carries and its closed label's value. A path under Stores is the store's.
var syncerLeaf = map[string]struct{ name, label, value string }{
	"Workers":                       {"syncer_workers", "", ""},
	"DetachedBuffers":               {"syncer_detached_buffers", "", ""},
	"Stores.WorkersBusy":            {"syncer_workers_busy", "", ""},
	"Stores.InflightBytes":          {"syncer_inflight_bytes", "", ""},
	"Stores.QueueDepth.Demand":      {"syncer_queue_depth", "class", "demand"},
	"Stores.QueueDepth.Background":  {"syncer_queue_depth", "class", "background"},
	"Stores.QueueDepth.Speculation": {"syncer_queue_depth", "class", "speculation"},
	"Stores.Waiters.Demand":         {"syncer_waiters", "class", "demand"},
	"Stores.Waiters.Background":     {"syncer_waiters", "class", "background"},
	"Stores.Waiters.Speculation":    {"syncer_waiters", "class", "speculation"},
	"Stores.QueueWait.Demand":       {"syncer_queue_wait_seconds", "class", "demand"},
	"Stores.QueueWait.Background":   {"syncer_queue_wait_seconds", "class", "background"},
	"Stores.QueueWait.Speculation":  {"syncer_queue_wait_seconds", "class", "speculation"},
	"Stores.Refused.Unhealthy":      {"syncer_refused_total", "reason", "unhealthy"},
	"Stores.Refused.QueueFull":      {"syncer_refused_total", "reason", "queue_full"},
	"Stores.Refused.WaitersFull":    {"syncer_refused_total", "reason", "waiters_full"},
	"Stores.Refused.Displaced":      {"syncer_refused_total", "reason", "displaced"},
	"Stores.Refused.Evicted":        {"syncer_refused_total", "reason", "evicted"},
	"Stores.Refused.Closed":         {"syncer_refused_total", "reason", "closed"},
	"Stores.Transfers.OK":           {"syncer_transfers_total", "outcome", "ok"},
	"Stores.Transfers.Failed":       {"syncer_transfers_total", "outcome", "failed"},
	"Stores.Transfers.Unknown":      {"syncer_transfers_total", "outcome", "unknown"},
	"Stores.Bytes":                  {"syncer_bytes_total", "", ""},
	"Stores.TransferDuration":       {"syncer_transfer_duration_seconds", "", ""},
	"Stores.FirstByte":              {"syncer_first_byte_seconds", "", ""},
	"Stores.Retries.Transient":      {"syncer_retries_total", "reason", "transient"},
	"Stores.Retries.Throttled":      {"syncer_retries_total", "reason", "throttled"},
	"Stores.Retries.SlowTail":       {"syncer_retries_total", "reason", "slow_tail"},
	"Stores.Retries.Verify":         {"syncer_retries_total", "reason", "verify"},
	"Stores.Retries.Floor":          {"syncer_retries_total", "reason", "floor"},
	"Stores.Retries.Stalled":        {"syncer_retries_total", "reason", "stalled"},
	"Stores.Retries.Trickle":        {"syncer_retries_total", "reason", "trickle"},
	"Stores.RetryBudgetExhausted":   {"syncer_retry_budget_exhausted_total", "", ""},
	"Stores.ThrottleLimit":          {"syncer_throttle_window", "", ""},
	"Stores.Throttled":              {"syncer_throttled_seconds_total", "", ""},
	"Stores.Throughput":             {"syncer_store_throughput_bytes_per_second", "", ""},
	"Stores.Joined":                 {"syncer_fetch_joined_total", "", ""},
	"Stores.Rehomed":                {"syncer_fetch_rehomed_total", "", ""},
	"Stores.SpeculationPreempted":   {"syncer_speculation_preempted_total", "", ""},
	"Stores.Detached.Behind":        {"syncer_fetch_detached_total", "reason", "behind"},
	"Stores.Detached.FlowClosed":    {"syncer_fetch_detached_total", "reason", "flow_closed"},
	"Stores.Healthy":                {"syncer_store_healthy", "", ""},
	"Stores.Unhealthy":              {"syncer_store_unhealthy_seconds_total", "", ""},
	"Stores.Transitions":            {"syncer_store_transitions_total", "", ""},
	"Stores.ProbeDuration":          {"syncer_probe_duration_seconds", "", ""},
}

// syncerSkipped is the leaves no series carries: the store's id, since the
// store label is its Name, and the per-flow gauges, which the node exports
// by share and the store's totals already sum.
var syncerSkipped = []string{"Stores.Store", "Stores.Name", "Flows"}

var histogramType = reflect.TypeFor[syncer.Histogram]()

// syncerLeaves walks v's fields, a Histogram whole, the first entry of a
// slice, and calls f with each leaf's path and value.
func syncerLeaves(prefix string, v reflect.Value, f func(path string, leaf reflect.Value)) {
	for i := range v.NumField() {
		path := prefix + v.Type().Field(i).Name
		fv := v.Field(i)
		switch {
		case slices.Contains(syncerSkipped, path):
		case fv.Type() == histogramType:
			f(path, fv)
		case fv.Kind() == reflect.Struct:
			syncerLeaves(path+".", fv, f)
		case fv.Kind() == reflect.Slice:
			syncerLeaves(path+".", fv.Index(0), f)
		default:
			f(path, fv)
		}
	}
}

// Each leaf of a half, set alone on the second of two stores to a value no
// other leaf holds, moves exactly the one series its row names, in that half
// and under that store's name, to that value: seconds for a duration, 1 for
// true, a histogram's count. The first store's series stay as they were. A
// leaf with no row, such as a field added to Stats and not exported, fails.
func TestSyncerSeriesFieldWalk(t *testing.T) {
	prof.Watch(t, prof.Options{})
	base := sampleMap(gatherSyncer(t, statsOf(withStores(2))))
	shape := reflect.ValueOf(withStores(1).Upload)
	n := 0
	for _, half := range []string{"upload", "fetch"} {
		syncerLeaves("", shape, func(path string, _ reflect.Value) {
			n++
			want := float64(n + 1)
			s := withStores(2)
			h := map[string]*syncer.Half{"upload": &s.Upload, "fetch": &s.Fetch}[half]
			leaf := reflect.ValueOf(h).Elem()
			for _, p := range strings.Split(path, ".") {
				if leaf.Kind() == reflect.Slice {
					leaf = leaf.Index(1)
				}
				leaf = leaf.FieldByName(p)
			}
			switch {
			case leaf.Type() == histogramType:
				leaf.Addr().Interface().(*syncer.Histogram).Counts[0] = uint64(want)
			case leaf.Type() == reflect.TypeFor[time.Duration]():
				leaf.SetInt(int64(time.Duration(want) * time.Second))
			case leaf.Kind() == reflect.Bool:
				leaf.SetBool(true)
				want = 1
			case leaf.CanUint():
				leaf.SetUint(uint64(want))
			default:
				leaf.SetInt(int64(want))
			}
			row, ok := syncerLeaf[path]
			if !ok {
				t.Errorf("leaf %s.%s: no series carries it", half, path)
				return
			}
			key := "dittofs_" + row.name + "|half=" + half
			if strings.HasPrefix(path, "Stores.") {
				key += "|store=" + h.Stores[1].Name
			}
			if row.label != "" {
				key += "|" + row.label + "=" + row.value
			}
			got := sampleMap(gatherSyncer(t, statsOf(s)))
			if len(got) != len(base) {
				t.Errorf("leaf %s.%s: %d samples, want %d", half, path, len(got), len(base))
			}
			var moved []string
			for k, v := range got {
				if v != base[k] {
					moved = append(moved, k)
				}
			}
			if len(moved) != 1 || moved[0] != key {
				t.Errorf("leaf %s.%s: moved %v, want only %s", half, path, moved, key)
				return
			}
			if got[key] != want {
				t.Errorf("leaf %s.%s: %s = %v, want %v", half, path, key, got[key], want)
			}
		})
	}
	if n != 2*len(syncerLeaf) {
		t.Errorf("walk: %d leaves over both halves, want %d, one per row in each", n, 2*len(syncerLeaf))
	}
}

// sampleMap keys each sample as name|label=value|... in the labels' order,
// which the client sorts by name, with half and store first.
func sampleMap(fams []*dto.MetricFamily) map[string]float64 {
	out := map[string]float64{}
	for _, f := range fams {
		for _, m := range f.GetMetric() {
			l := labelsOf(m)
			key := f.GetName() + "|half=" + l["half"]
			if s, ok := l["store"]; ok {
				key += "|store=" + s
			}
			for _, k := range []string{"class", "reason", "outcome"} {
				if v, ok := l[k]; ok {
					key += "|" + k + "=" + v
				}
			}
			out[key] = value(m)
		}
	}
	return out
}

// A histogram with counts in its first, a middle and its overflow bucket
// exports each le bucket as the running total, the overflow only in the
// count and the +Inf bucket, and its sum in seconds.
func TestSyncerSeriesHistogram(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := withStores(1)
	h := &s.Upload.Stores[0].TransferDuration
	h.Counts[0], h.Counts[9], h.Counts[18] = 2, 3, 5
	h.Sum = 1500 * time.Millisecond
	var got *dto.Histogram
	for _, f := range gatherSyncer(t, statsOf(s)) {
		if f.GetName() != "dittofs_syncer_transfer_duration_seconds" {
			continue
		}
		for _, m := range f.GetMetric() {
			if labelsOf(m)["half"] == "upload" {
				got = m.Histogram
			}
		}
	}
	if got == nil {
		t.Fatal("transfer_duration_seconds{half=upload}: not exported")
	}
	if got.GetSampleCount() != 10 {
		t.Errorf("count: %d, want 10, the overflow included", got.GetSampleCount())
	}
	if got.GetSampleSum() != 1.5 {
		t.Errorf("sum: %v, want 1.5 seconds", got.GetSampleSum())
	}
	bounds := syncer.Histogram{}.Bounds()
	if len(bounds) != len(metrics.Request.Bounds()) || len(got.GetBucket()) != len(bounds) {
		t.Fatalf("buckets: %d exported over %d bounds, want RFC 25's %d request buckets", len(got.GetBucket()), len(bounds), len(metrics.Request.Bounds()))
	}
	for i, b := range got.GetBucket() {
		want := uint64(2)
		if i >= 9 {
			want = 5
		}
		if bounds[i].Seconds() != metrics.Request.Bounds()[i] {
			t.Errorf("bound %d: %v, want RFC 25's request bucket %v", i, bounds[i].Seconds(), metrics.Request.Bounds()[i])
		}
		if b.GetUpperBound() != bounds[i].Seconds() || b.GetCumulativeCount() != want {
			t.Errorf("bucket %d: le=%v count %d, want le=%v count %d", i, b.GetUpperBound(), b.GetCumulativeCount(), bounds[i].Seconds(), want)
		}
	}
}

// A snapshot not read in time exports no series at all, never zeros.
func TestSyncerSeriesUnreadOmits(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fams := gatherSyncer(t, func() (syncer.Stats, bool) { return withStores(1), false })
	if len(fams) != 0 {
		t.Errorf("an unread snapshot: %d families exported, want none", len(fams))
	}
}

// At 64 stores per half, no series has more than 10,000 samples, buckets,
// _sum and _count included; the largest, queue_wait_seconds, has 8,064.
func TestSyncerSeriesBudget(t *testing.T) {
	prof.Watch(t, prof.Options{})
	sawQueueWait := false
	for _, f := range gatherSyncer(t, statsOf(withStores(64))) {
		n := 0
		for _, m := range f.GetMetric() {
			n++
			if m.Histogram != nil {
				n += len(m.Histogram.GetBucket()) + 2 // the +Inf bucket and _sum; this sample is _count
			}
		}
		if n > 10000 {
			t.Errorf("series %s: %d samples at 64 stores, want at most 10000", f.GetName(), n)
		}
		if f.GetName() == "dittofs_syncer_queue_wait_seconds" {
			sawQueueWait = true
			if n != 8064 {
				t.Errorf("series %s: %d samples at 64 stores, want 8064", f.GetName(), n)
			}
		}
	}
	if !sawQueueWait {
		t.Error("series dittofs_syncer_queue_wait_seconds: missing at 64 stores")
	}
}

// A half with no stores still exports its pool-wide gauges, and nothing else.
func TestSyncerSeriesNoStores(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := syncer.Stats{Upload: syncer.Half{Workers: 3, DetachedBuffers: 2}}
	got := sampleMap(gatherSyncer(t, statsOf(s)))
	want := map[string]float64{
		"dittofs_syncer_workers|half=upload": 3, "dittofs_syncer_detached_buffers|half=upload": 2,
		"dittofs_syncer_workers|half=fetch": 0, "dittofs_syncer_detached_buffers|half=fetch": 0,
	}
	if !maps.Equal(got, want) {
		t.Errorf("no stores: exported %v, want %v", got, want)
	}
}

// A store whose name is empty or not valid UTF-8 exports none of its series,
// without panicking the scrape; the other store in its half is unaffected.
func TestSyncerSeriesBadNameOmitsStore(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, bad := range []string{"", "bad\xff"} {
		s := withStores(2)
		s.Upload.Stores[0].Name = bad
		got := sampleMap(gatherSyncer(t, statsOf(s)))
		for k := range got {
			if strings.Contains(k, "|half=upload|store=") && !strings.Contains(k, "|store=up-1") {
				t.Errorf("name %q: exported %s, want none of its series", bad, k)
			}
		}
		if _, ok := got["dittofs_syncer_bytes_total|half=upload|store=up-1"]; !ok {
			t.Errorf("name %q: the other store's bytes_total is missing", bad)
		}
	}
}

// Two stores under one name make Gather fail with the registry's duplicate
// error: the series "was collected before with the same name and label
// values".
func TestSyncerSeriesDuplicateNameFailsGather(t *testing.T) {
	prof.Watch(t, prof.Options{})
	s := withStores(2)
	s.Upload.Stores[1].Name = s.Upload.Stores[0].Name
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(content.SyncerSeries(statsOf(s)))
	const want = "was collected before with the same name and label values"
	if _, err := reg.Gather(); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Gather over two stores named alike: error %v, want one containing %q", err, want)
	}
}
