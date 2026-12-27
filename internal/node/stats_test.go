package node

import (
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/health/monitor"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/workqueue"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// The engine's series, each of its kind and with its labels, are read from
// its Stats at each scrape, not copied once: a figure that moved between two
// scrapes shows at the second.
func TestEngineSeriesReadAtScrape(t *testing.T) {
	t.Parallel()
	share := entity.ShareID{1}
	s := engine.Stats{
		Reads: map[string]int64{}, RemovalRuns: map[string]int64{},
		Shares: map[entity.ShareID]engine.ShareStats{share: {}},
	}
	c := engineSeries{snap: testSnapshot(func() engine.Stats { return s })}
	scrape := func(n int) string {
		text := strings.ReplaceAll(`# HELP dittofs_engine_group_commit_splits_total Group commit batches split.
# TYPE dittofs_engine_group_commit_splits_total counter
dittofs_engine_group_commit_splits_total N
# HELP dittofs_engine_lock_wait_seconds Contended takes of a lock.
# TYPE dittofs_engine_lock_wait_seconds histogram
dittofs_engine_lock_wait_seconds_bucket{area="file_state",le="+Inf"} N
dittofs_engine_lock_wait_seconds_sum{area="file_state"} N
dittofs_engine_lock_wait_seconds_count{area="file_state"} N
# HELP dittofs_engine_pending_existence_ops Operations the existence commits committed.
# TYPE dittofs_engine_pending_existence_ops counter
dittofs_engine_pending_existence_ops N
# HELP dittofs_engine_read_seconds Time reads took.
# TYPE dittofs_engine_read_seconds histogram
dittofs_engine_read_seconds_bucket{le="+Inf"} N
dittofs_engine_read_seconds_sum N
dittofs_engine_read_seconds_count N
# HELP dittofs_engine_reads_total Reads, by their outcome.
# TYPE dittofs_engine_reads_total counter
dittofs_engine_reads_total{class="hole"} N
# HELP dittofs_engine_removal_runs_total Removal runs, by their result.
# TYPE dittofs_engine_removal_runs_total counter
dittofs_engine_removal_runs_total{result="done"} N
# HELP dittofs_engine_removals_oldest_seconds Age of the oldest removal not done, per share under the worst-n rule; share="" is the largest.
# TYPE dittofs_engine_removals_oldest_seconds gauge
dittofs_engine_removals_oldest_seconds{share=""} N
dittofs_engine_removals_oldest_seconds{share="SHARE"} M
# HELP dittofs_engine_removals_pending Removals not done, per share under the worst-n rule; share="" is the total.
# TYPE dittofs_engine_removals_pending gauge
dittofs_engine_removals_pending{share=""} N
dittofs_engine_removals_pending{share="SHARE"} M
# HELP dittofs_engine_self_fences_total Times the node fenced for a store that committed no write transaction.
# TYPE dittofs_engine_self_fences_total counter
dittofs_engine_self_fences_total{reason="store"} N
# HELP dittofs_engine_stability_points_total Stability points the engine reached.
# TYPE dittofs_engine_stability_points_total counter
dittofs_engine_stability_points_total N
# HELP dittofs_engine_write_refusals_total Writes the engine refused.
# TYPE dittofs_engine_write_refusals_total counter
dittofs_engine_write_refusals_total N
`, "N", strconv.Itoa(n))
		// the share's own row differs from the total, so a row read from the
		// wrong figure shows
		return strings.NewReplacer("M", strconv.Itoa(10*n), "SHARE", share.String()).Replace(text)
	}
	set := func(n int64) {
		s.SelfFences, s.StabilityPoints, s.WriteRefusals, s.PendingExistenceOps, s.GroupCommitSplits = n, n, n, n, n
		s.Reads["hole"], s.RemovalRuns["done"] = n, n
		s.ReadSeconds = engine.Series{Count: n, Total: time.Duration(n) * time.Second}
		s.FileStateLockWaits = s.ReadSeconds
		s.RemovalsPending, s.OldestRemoval = n, time.Duration(n)*time.Second
		s.Shares[share] = engine.ShareStats{RemovalsPending: 10 * n, OldestRemoval: 10 * time.Duration(n) * time.Second}
	}
	for _, n := range []int64{1, 2} {
		set(n)
		if err := testutil.CollectAndCompare(c, strings.NewReader(scrape(int(n)))); err != nil {
			t.Errorf("scrape with every figure at %d: %v", n, err)
		}
	}
}

// The engine's conditions reach the evaluator with their subject's scope,
// identity and name, their cause and their detail: the node's, each journal's
// and each share's.
func TestEngineConditions(t *testing.T) {
	t.Parallel()
	cause := errors.New("store committed nothing for 30 s")
	s := engine.Stats{
		Node: engine.NodeStats{Conditions: []engine.Condition{{Name: "node_fenced", Subject: engine.Subject{Scope: engine.ScopeNode, ID: "n1"}, Cause: cause, Detail: "fenced"}}},
		Journals: map[string]engine.JournalStats{"/dev/a": {Conditions: []engine.Condition{
			{Name: "journal_read_only", Subject: engine.Subject{Scope: engine.ScopeJournal, ID: "j1", Name: "/dev/a"}},
		}}},
		Shares: map[entity.ShareID]engine.ShareStats{{1}: {Conditions: []engine.Condition{
			{Name: "journal_unreconciled", Subject: engine.Subject{Scope: engine.ScopeShare, ID: "s1"}},
		}}},
	}
	var e monitor.Evaluator
	src := &engineConditions{snap: testSnapshot(func() engine.Stats { return s })}
	e.Add(src)
	want := []health.Condition{
		{Name: "node_fenced", Subject: health.Subject{Scope: health.ScopeNode, ID: "n1"}, Cause: cause, Detail: "fenced"},
		{Name: "journal_read_only", Subject: health.Subject{Scope: health.ScopeJournal, ID: "j1", Name: "/dev/a"}},
		{Name: "journal_unreconciled", Subject: health.Subject{Scope: health.ScopeShare, ID: "s1"}},
	}
	if got := e.Conditions(nil); !reflect.DeepEqual(got, want) {
		t.Errorf("conditions: got %+v, want %+v", got, want)
	}
	e.Remove(src)
	if got := e.Conditions(nil); len(got) != 0 {
		t.Errorf("conditions after removing the engine's source: got %+v, want none", got)
	}
}

// Only a pointer to the engine's adapter is a health.Source: Remove finds a
// source by identity, and a value holding a func can't be compared.
func TestEngineConditionsIsAPointerSource(t *testing.T) {
	t.Parallel()
	src := reflect.TypeFor[health.Source]()
	if reflect.TypeFor[engineConditions]().Implements(src) {
		t.Error("engineConditions as a value implements health.Source, want only *engineConditions")
	}
	if !reflect.TypeFor[*engineConditions]().Implements(src) {
		t.Error("*engineConditions does not implement health.Source")
	}
}

// testSnapshot builds a snapshot answering stats on a clock that never
// advances: no fetch of these collectors can run past its deadline.
func testSnapshot(stats func() engine.Stats) *snapshot {
	return newSnapshot(stats, sim.NewTestClock(startish), newPartialCounter())
}

// A fetch past its deadline raises one node-scope condition naming the
// unavailability, so a health pass cannot read as clean over a wedge: the
// status writer's next consumption of the evaluator names the omission,
// while the export omits the series and counts the scrape.
func TestEngineConditionsDeadlinedRaisesUnavailability(t *testing.T) {
	t.Parallel()
	block := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	clock := sim.NewTestClock(startish)
	t.Cleanup(func() { close(block) }) // the wedged fetch answers whenever the test ends, success or not
	snap := newSnapshot(func() engine.Stats {
		once.Do(func() { close(entered) })
		<-block
		return engine.Stats{}
	}, clock, newPartialCounter())
	const node = "6e6f6465000000000000000000000000"
	e := &engineConditions{snap: snap, subject: health.Subject{Scope: health.ScopeNode, ID: node}}

	got := make(chan []health.Condition, 1)
	go func() { got <- e.Conditions(nil) }()
	select {
	case <-entered: // the flight is led, its watcher armed
	case <-time.After(10 * time.Second):
		t.Fatal("the conditions fetch never reached the snapshot")
	}
	// The deadline waits on the injected clock alone: no advance, no omit.
	clock.Advance(6 * time.Second)
	var conds []health.Condition
	select {
	case conds = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the conditions fetch never returned past its deadline")
	}
	if len(conds) != 1 {
		t.Fatalf("a deadlined fetch yielded %d conditions (%+v), want the one naming the unavailability", len(conds), conds)
	}
	want := health.Condition{
		Name:    "engine_stats_unavailable",
		Subject: health.Subject{Scope: health.ScopeNode, ID: node},
		Cause:   errStatsUnavailable,
		Detail:  "the engine's statistics did not answer within their deadline; the export omits its series and this condition names the omission",
	}
	if conds[0] != want {
		t.Errorf("a deadlined fetch raised %+v, want %+v", conds[0], want)
	}
}

// A wedged fetch is one flight: however many callers call get() while it
// runs, each joins the same in-flight fetch, and one advance of the
// injected clock past the deadline answers them all, every one with false.
// The entered count of the wedged seam is asserted once before the advance
// and once after the answers — the after is the deterministic half, since
// every caller has then answered through the one flight.
func TestSnapshotOneWedgedFlightAnswersAllCallers(t *testing.T) {
	t.Parallel()
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	var entered atomic.Int32
	enteredOnce := make(chan struct{})
	var once sync.Once
	fetches := func() engine.Stats {
		if entered.Add(1) == 1 {
			once.Do(func() { close(enteredOnce) })
		}
		<-block
		return engine.Stats{}
	}
	clock := sim.NewTestClock(startish)
	snap := newSnapshot(fetches, clock, newPartialCounter())

	// The started gate releases once every caller has entered get(), so
	// the answers below are the concurrent joining the single flight
	// describes, not eight spreads of a sequential launch — and what the
	// gate waits on is the entering of get(), never its answer.
	var started sync.WaitGroup
	const callers = 8
	started.Add(callers)
	answers := make(chan bool, callers)
	for range callers {
		go func() {
			started.Done()
			_, ok := snap.get()
			answers <- ok
		}()
	}
	started.Wait()
	select {
	case <-enteredOnce: // the one flight is led, its watcher armed
	case <-time.After(10 * time.Second):
		t.Fatal("no caller ever reached the snapshot")
	}
	clock.Advance(statsDeadline + time.Second)
	for range callers {
		select {
		case ok := <-answers:
			if ok {
				t.Error("a caller of a flight past its deadline answered served, want every one omitted")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a caller of a wedged flight never answered past the deadline")
		}
	}
	// Only after every caller answered is the seam's entry count
	// deterministic: none can have led a second fetch, for every one already
	// joined the wedged flight's expiry.
	if n := entered.Load(); n != 1 {
		t.Fatalf("the wedged fetch was entered %d times over %d callers, want 1: the single flight served them all", n, callers)
	}
}

// The work queue's entries are exported by journal, source and state, summed
// over the source's shards, with the source's reservation as their limit, and
// both are read from the engine's Stats at each scrape.
func TestEngineQueueSeries(t *testing.T) {
	t.Parallel()

	id := journal.JournalID{7}
	label := hex.EncodeToString(id[:])
	other := journal.JournalID{8}
	otherLabel := hex.EncodeToString(other[:])
	figure := 1
	c := engineSeries{snap: testSnapshot(func() engine.Stats {
		k := figure

		return engine.Stats{Journals: map[string]engine.JournalStats{"/dev/a": {
			ID:    id,
			Stats: &journal.Stats{},
			Work: map[string]map[entity.ShardID]workqueue.Stats{
				"offload": {
					1: {Pending: 3 * k, Backoff: 2 * k, Running: 1 * k},
					2: {Pending: 4 * k, Running: 5 * k},
				},
				"removal": {},
			},
			WorkLimits: map[string]workqueue.Limits{
				"offload": {Total: 100 * k, Concurrency: 8},
				"removal": {Total: 50 * k, Concurrency: 2},
			},
		}, "/dev/b": {
			ID:    other,
			Stats: &journal.Stats{},
			Work: map[string]map[entity.ShardID]workqueue.Stats{
				"offload": {1: {Pending: 1 * k, Running: 2 * k}},
			},
			WorkLimits: map[string]workqueue.Limits{"offload": {Total: 20 * k, Concurrency: 4}},
		}}}
	})}

	scrape := func(k int) string {
		return fmt.Sprintf(`# HELP dittofs_engine_queue_entries Entries in the work queue, by state.
# TYPE dittofs_engine_queue_entries gauge
dittofs_engine_queue_entries{journal="%[1]s",source="offload",state="backoff"} %[2]d
dittofs_engine_queue_entries{journal="%[1]s",source="offload",state="pending"} %[3]d
dittofs_engine_queue_entries{journal="%[1]s",source="offload",state="running"} %[4]d
dittofs_engine_queue_entries{journal="%[1]s",source="removal",state="backoff"} 0
dittofs_engine_queue_entries{journal="%[1]s",source="removal",state="pending"} 0
dittofs_engine_queue_entries{journal="%[1]s",source="removal",state="running"} 0
dittofs_engine_queue_entries{journal="%[7]s",source="offload",state="backoff"} 0
dittofs_engine_queue_entries{journal="%[7]s",source="offload",state="pending"} %[8]d
dittofs_engine_queue_entries{journal="%[7]s",source="offload",state="running"} %[9]d
# HELP dittofs_engine_queue_entries_limit The source's reservation of the work queue's entries.
# TYPE dittofs_engine_queue_entries_limit gauge
dittofs_engine_queue_entries_limit{journal="%[1]s",source="offload"} %[5]d
dittofs_engine_queue_entries_limit{journal="%[1]s",source="removal"} %[6]d
dittofs_engine_queue_entries_limit{journal="%[7]s",source="offload"} %[10]d
`, label, 2*k, 7*k, 6*k, 100*k, 50*k, otherLabel, k, 2*k, 20*k)
	}
	for _, k := range []int{1, 2} {
		figure = k

		err := testutil.CollectAndCompare(c, strings.NewReader(scrape(k)),
			"dittofs_engine_queue_entries", "dittofs_engine_queue_entries_limit")
		if err != nil {
			t.Errorf("scrape with every figure times %d: %v", k, err)
		}
	}
}

// A journal that serves no series of its own serves none of the queue's: one
// with no identity, and one no open is behind.
func TestEngineQueueSeriesSkipsUnidentifiedJournals(t *testing.T) {
	t.Parallel()

	id := journal.JournalID{7}
	label := hex.EncodeToString(id[:])
	work := map[string]map[entity.ShardID]workqueue.Stats{"offload": {1: {Pending: 3}}}
	limits := map[string]workqueue.Limits{"offload": {Total: 100}}
	c := engineSeries{snap: testSnapshot(func() engine.Stats {
		return engine.Stats{Journals: map[string]engine.JournalStats{
			"/dev/a": {ID: id, Stats: &journal.Stats{}, Work: work, WorkLimits: limits},
			"/dev/b": {Stats: &journal.Stats{}, Work: work, WorkLimits: limits},
			"/dev/c": {ID: journal.JournalID{8}, Work: work, WorkLimits: limits},
		}}
	})}
	want := fmt.Sprintf(`# HELP dittofs_engine_queue_entries Entries in the work queue, by state.
# TYPE dittofs_engine_queue_entries gauge
dittofs_engine_queue_entries{journal="%[1]s",source="offload",state="backoff"} 0
dittofs_engine_queue_entries{journal="%[1]s",source="offload",state="pending"} 3
dittofs_engine_queue_entries{journal="%[1]s",source="offload",state="running"} 0
# HELP dittofs_engine_queue_entries_limit The source's reservation of the work queue's entries.
# TYPE dittofs_engine_queue_entries_limit gauge
dittofs_engine_queue_entries_limit{journal="%[1]s",source="offload"} 100
`, label)

	err := testutil.CollectAndCompare(c, strings.NewReader(want),
		"dittofs_engine_queue_entries", "dittofs_engine_queue_entries_limit")
	if err != nil {
		t.Errorf("scrape with three journals, two unidentified: %v", err)
	}
}

// Each removal gauge names the worst topShares shares, largest first, ties
// by share ID, and its share="" row is the total Stats carries, not the sum
// of the rows shown.
func TestEngineSeriesRemovalsWorstN(t *testing.T) {
	t.Parallel()
	// Shares 1 to 22 hold their own number; two more tie with the 3 of share
	// 3, so the cut at topShares falls through the tie: the ones of figure 3
	// shown are the first by ID.
	s := engine.Stats{Shares: map[entity.ShareID]engine.ShareStats{}}
	for i := 1; i <= topShares+2; i++ {
		s.Shares[entity.ShareID{byte(i)}] = engine.ShareStats{
			RemovalsPending: int64(i), OldestRemoval: time.Duration(i) * time.Second,
		}
	}
	for _, b := range []byte{100, 200} {
		s.Shares[entity.ShareID{b}] = engine.ShareStats{RemovalsPending: 3, OldestRemoval: 3 * time.Second}
	}
	s.RemovalsPending, s.OldestRemoval = 1000, 77*time.Second // no sum, no row
	c := engineSeries{snap: testSnapshot(func() engine.Stats { return s })}

	ch := make(chan prometheus.Metric, 1000)
	c.Collect(ch)
	close(ch)
	got := map[string][]string{} // name to its rows in emission order
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		name := strings.Split(m.Desc().String(), `"`)[1]
		if !strings.Contains(name, "removals_") {
			continue
		}
		got[name] = append(got[name], fmt.Sprintf("%s=%v", d.GetLabel()[0].GetValue(), d.GetGauge().GetValue()))
	}

	var want []string
	for i := topShares + 2; i >= 4; i-- { // 22 down to 4: 19 rows
		want = append(want, fmt.Sprintf("%s=%d", entity.ShareID{byte(i)}, i))
	}
	// the 20th row: of the three shares at 3, the first by ID
	want = append(want, fmt.Sprintf("%s=3", entity.ShareID{3}))
	pending := append(slices.Clone(want), "=1000")
	oldest := append(want, "=77") // the same shares, the same figures in seconds
	if !reflect.DeepEqual(got["dittofs_engine_removals_pending"], pending) {
		t.Errorf("removals_pending rows %v, want %v", got["dittofs_engine_removals_pending"], pending)
	}
	if !reflect.DeepEqual(got["dittofs_engine_removals_oldest_seconds"], oldest) {
		t.Errorf("removals_oldest_seconds rows %v, want %v", got["dittofs_engine_removals_oldest_seconds"], oldest)
	}
}

// remoteCounters is every counter of the remote's series.
var remoteCounters = []string{
	"dittofs_engine_fetch_bytes_total", "dittofs_engine_fetches_total", "dittofs_engine_fills_total",
	"dittofs_engine_reresolves_total", "dittofs_engine_speculation_bytes_total", "dittofs_engine_speculation_used_bytes_total",
}

// specGauges collects c's speculation gauges, by name, as share=bytes rows
// in emission order.
func specGauges(t *testing.T, c engineSeries) map[string][]string {
	t.Helper()
	ch := make(chan prometheus.Metric, 1000)
	c.Collect(ch)
	close(ch)
	got := map[string][]string{}
	for m := range ch {
		name := strings.Split(m.Desc().String(), `"`)[1]
		if !strings.Contains(name, "speculation_inflight") {
			continue
		}
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		got[name] = append(got[name], fmt.Sprintf("%s=%d", d.GetLabel()[0].GetValue(), int64(d.GetGauge().GetValue())))
	}
	return got
}

// The remote's series read Stats' fetch, fill, speculation and
// re-resolution figures, a declined fill by its reason, and the speculation
// gauges name the worst topShares shares with a flow open, largest in flight
// first, each with its own budget, and their share="" rows sum every share
// with a flow open: a share with no flow has no row.
func TestEngineRemoteSeries(t *testing.T) {
	t.Parallel()
	const kib = 1 << 10
	s := engine.Stats{
		Fetches:              map[string]int64{"chunks": 3, "block": 4},
		FetchBytes:           5 * kib,
		Fills:                map[string]int64{"done": 6, "refused": 7, "declined": 24},
		FillDeclines:         map[string]int64{"low_water": 8, "scan": 9, "bound": 7},
		SpeculationBytes:     10 * kib,
		SpeculationUsedBytes: 11 * kib,
		Reresolves:           12,
		Shares:               map[entity.ShareID]engine.ShareStats{},
	}
	// Shares 1 to topShares+2 hold their number of KiB in flight under a
	// budget of a hundred times it; a share with no flow open, and a removal
	// pending, holds none and has no budget.
	var total int
	for i := 1; i <= topShares+2; i++ {
		s.Shares[entity.ShareID{byte(i)}] = engine.ShareStats{
			SpeculationInflightBytes: int64(i) * kib, SpeculationInflightLimit: int64(100*i) * kib,
		}
		total += i * kib
	}
	s.Shares[entity.ShareID{200}] = engine.ShareStats{RemovalsPending: 1}
	c := engineSeries{snap: testSnapshot(func() engine.Stats { return s })}

	want := `# HELP dittofs_engine_fetch_bytes_total Bytes demand fetches brought from the remote.
# TYPE dittofs_engine_fetch_bytes_total counter
dittofs_engine_fetch_bytes_total 5120
# HELP dittofs_engine_fetches_total Demand fetches from the remote, by their shape.
# TYPE dittofs_engine_fetches_total counter
dittofs_engine_fetches_total{shape="block"} 4
dittofs_engine_fetches_total{shape="chunks"} 3
# HELP dittofs_engine_fills_total Fills of remote bytes into the journal, by their result; a declined fill also by its reason.
# TYPE dittofs_engine_fills_total counter
dittofs_engine_fills_total{reason="",result="done"} 6
dittofs_engine_fills_total{reason="",result="refused"} 7
dittofs_engine_fills_total{reason="bound",result="declined"} 7
dittofs_engine_fills_total{reason="low_water",result="declined"} 8
dittofs_engine_fills_total{reason="scan",result="declined"} 9
# HELP dittofs_engine_reresolves_total Re-resolutions after an absent object.
# TYPE dittofs_engine_reresolves_total counter
dittofs_engine_reresolves_total 12
# HELP dittofs_engine_speculation_bytes_total Speculative bytes fetched.
# TYPE dittofs_engine_speculation_bytes_total counter
dittofs_engine_speculation_bytes_total 10240
# HELP dittofs_engine_speculation_used_bytes_total Speculative bytes a read used before eviction.
# TYPE dittofs_engine_speculation_used_bytes_total counter
dittofs_engine_speculation_used_bytes_total 11264
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), remoteCounters...); err != nil {
		t.Errorf("the remote's counters: %v", err)
	}

	got := specGauges(t, c)
	var inflight, limit []string
	for i := topShares + 2; i > 2; i-- { // the worst topShares, largest first
		inflight = append(inflight, fmt.Sprintf("%s=%d", entity.ShareID{byte(i)}, i*kib))
		limit = append(limit, fmt.Sprintf("%s=%d", entity.ShareID{byte(i)}, 100*i*kib))
	}
	inflight = append(inflight, fmt.Sprintf("=%d", total)) // the cut shares counted too
	limit = append(limit, fmt.Sprintf("=%d", 100*total))
	if !reflect.DeepEqual(got["dittofs_engine_speculation_inflight_bytes"], inflight) {
		t.Errorf("speculation_inflight_bytes rows %v, want %v", got["dittofs_engine_speculation_inflight_bytes"], inflight)
	}
	if !reflect.DeepEqual(got["dittofs_engine_speculation_inflight_bytes_limit"], limit) {
		t.Errorf("speculation_inflight_bytes_limit rows %v, want %v", got["dittofs_engine_speculation_inflight_bytes_limit"], limit)
	}
}

// A node whose engine never fetched nor speculated, and whose shares have no
// flow open, as every node offload's flag leaves off, exports none of the
// remote's series, not their zeros. A share with a flow open, or bytes
// speculated with no demand fetch, brings the counters, at 0 where nothing
// was counted.
func TestEngineRemoteSeriesAbsentWithoutAFlow(t *testing.T) {
	t.Parallel()
	s := engine.Stats{Shares: map[entity.ShareID]engine.ShareStats{{1}: {RemovalsPending: 1}}}
	c := engineSeries{snap: testSnapshot(func() engine.Stats { return s })}
	for _, name := range append(slices.Clone(remoteCounters), "dittofs_engine_speculation_inflight_bytes", "dittofs_engine_speculation_inflight_bytes_limit") {
		if n := testutil.CollectAndCount(c, name); n != 0 {
			t.Errorf("a node with no flow that never fetched exports %d rows of %s, want 0", n, name)
		}
	}

	const reresolves = `# HELP dittofs_engine_reresolves_total Re-resolutions after an absent object.
# TYPE dittofs_engine_reresolves_total counter
dittofs_engine_reresolves_total 0
`
	s.SpeculationBytes = 1
	if err := testutil.CollectAndCompare(c, strings.NewReader(reresolves), "dittofs_engine_reresolves_total"); err != nil {
		t.Errorf("with bytes speculated and no demand fetch: %v", err)
	}
	s.SpeculationBytes = 0
	s.Fetches = map[string]int64{"chunks": 1}
	if err := testutil.CollectAndCompare(c, strings.NewReader(reresolves), "dittofs_engine_reresolves_total"); err != nil {
		t.Errorf("with a demand fetch and no flow open: %v", err)
	}
	s.Fetches = nil
	s.Shares[entity.ShareID{2}] = engine.ShareStats{SpeculationInflightLimit: 1}
	if err := testutil.CollectAndCompare(c, strings.NewReader(reresolves), "dittofs_engine_reresolves_total"); err != nil {
		t.Errorf("with a flow open and nothing counted: %v", err)
	}
}
