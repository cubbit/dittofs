//go:build journal_conformance && journal_bench

package conformance

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// Bench-only probe of a COMMIT storm: many writers syncing different files
// at once, the load NFS COMMITs, SMB flushes and database fsyncs send. One
// iteration is one storm; its journal syncs and, on Linux over named
// devices, the device's own flush and write counters are reported per storm,
// so group commit answers in counts, never only in latency.
//
// With the join trace on (traceEnv names it) the row also reports the
// storm's shape: how spread each storm's sync arrivals are, and what
// fraction of them reach the journal while a sync is already in flight —
// the observable that answers whether one epoch's members arrive together
// or only as earlier flushes let them go. The tracer the row installs for
// it threads one function through every span the journal opens, so the
// traced run's timings are a floor beside the untraced ones, and its counts
// stand.

const (
	stormFiles = 64   // the writers one storm releases together
	stormSeed  = 1201 // the PCG seed the storm's file IDs come from
	stormProbe = 4 << 10
	// flushDevsEnv lists the block devices (names in /proc/diskstats) whose
	// flush and write counters CommitStorm reports per storm, on Linux.
	flushDevsEnv = "DITTOFS_BENCH_FLUSHDEVS"

	// warmEnv switches the probe phase's shape, which places the storm's
	// files: the default warms each file alone, one after another, so the
	// files spread as each file's record takes its room from the stream
	// before it — the shape an inventory of existing files makes — while
	// "burst" releases every probe writer together, so the files' first
	// interest arrives before any of their records moves the room and the
	// cohort meets on the stream the placement gathers it on — the shape a
	// create-and-commit burst makes.
	warmEnv  = "DITTOFS_BENCH_STORMWARM"
	burstVal = "burst"
	// traceEnv, when set to any non-empty value, turns the storm's join
	// observable on: the journal is opened with a tracer, and the row
	// reports the arrivals' spread and in-flight fraction beside the counts.
	traceEnv = "DITTOFS_BENCH_STORMTRACE"
)

var stormSizes = []struct {
	name string
	n    int
}{{"4k", 4 << 10}, {"64k", 64 << 10}}

// randFileIDs returns n file IDs of 16 random bytes each from a PCG seeded
// (seed, 0), so every run of a row places its files the same way.
func randFileIDs(seed uint64, n int) []journal.FileID {
	r := rand.New(rand.NewPCG(seed, 0))
	out := make([]journal.FileID, n)
	for i := range out {
		var id [16]byte
		binary.LittleEndian.PutUint64(id[:8], r.Uint64())
		binary.LittleEndian.PutUint64(id[8:], r.Uint64())
		out[i] = journal.NewFileID(id)
	}
	return out
}

// BenchmarkCommitStorm: one iteration is one storm. stormFiles goroutines
// released together each write one record at its file's next offset and then
// Sync that file; the storm ends when every Sync has returned. ns/op is per
// storm, and SetBytes names the payload the storm's writes carry.
func BenchmarkCommitStorm(b *testing.B) {
	files := randFileIDs(stormSeed, stormFiles)
	for _, blk := range stormSizes {
		for _, streams := range []int{1, 4, 16} {
			b.Run(fmt.Sprintf("%s/s%d", blk.name, streams), func(b *testing.B) {
				stormRow(b, blk.n, streams, files)
			})
		}
	}
}

// syncSpan is one journal sync the tracer saw: the stream it ran on, and its
// start and end. An arrival inside [start, end) of any span is one that
// reached the journal while that sync was in flight.
type syncSpan struct {
	stream uint64
	start  time.Time
	end    time.Time
}

type syncArrival struct {
	storm int
	at    time.Time
}

// stormTrace collects the join observable's inputs: every sync span the
// journal opens, with its stream, and every call's arrival at Sync, with the
// storm it belongs to. The tracer may not block and runs with no journal
// lock held, so each append takes the trace's own mutex and does nothing
// else.
type stormTrace struct {
	mu       sync.Mutex
	spans    []syncSpan
	arrivals []syncArrival
}

// tracer installs as the journal's tracer (journal.SpanSync the one span
// it keeps): every sync the journal's workers issue opens one span whose
// attributes name the stream.
func (t *stormTrace) tracer(ctx context.Context, op journal.SpanOp, attrs ...slog.Attr) (context.Context, func(error)) {
	if op != journal.SpanSync {
		return ctx, nil
	}
	var stream uint64
	for _, a := range attrs {
		if a.Key == "stream" {
			stream = a.Value.Uint64()
		}
	}
	sp := syncSpan{stream: stream, start: time.Now()}
	t.mu.Lock()
	t.spans = append(t.spans, sp)
	i := len(t.spans) - 1
	t.mu.Unlock()
	return ctx, func(error) {
		t.mu.Lock()
		t.spans[i].end = time.Now()
		t.mu.Unlock()
	}
}

// arrive records one sync call's arrival at the journal.
func (t *stormTrace) arrive(a syncArrival) {
	t.mu.Lock()
	t.arrivals = append(t.arrivals, a)
	t.mu.Unlock()
}

// report names the storm's shape from what the tracer and the arrivals kept:
// the fraction of arrivals that landed while a sync was in flight, each
// storm's arrival spread (newest minus oldest, so a spread the writes make
// reads apart from one the flushes make), and one sync span's own duration
// beside them.
func (t *stormTrace) report(b *testing.B) {
	b.Helper()
	if len(t.arrivals) == 0 {
		b.Fatalf("bench: the join trace kept no arrival")
	}
	t.mu.Lock()
	spans := slices.Clone(t.spans)
	arrivals := slices.Clone(t.arrivals)
	t.mu.Unlock()
	first := slices.MinFunc(arrivals, func(a, c syncArrival) int { return a.at.Compare(c.at) }).at
	spans = slices.DeleteFunc(spans, func(s syncSpan) bool {
		// A probe record's sync — one warmed before the timer — never
		// overlaps a storm's arrivals once its own wait completed, and a
		// span the reporter cannot place is none to count.
		return s.start.Before(first) || s.end.IsZero()
	})
	slices.SortFunc(spans, func(a, c syncSpan) int { return a.start.Compare(c.start) })
	// The prefix maxima of the spans' ends answer "is any earlier-started
	// sync still running at at" in one binary search per arrival: an
	// arrival is in flight when the greatest end among the spans that
	// started at or before it is still after it.
	maxEnd := make([]time.Time, len(spans))
	for i := range spans {
		if i > 0 && maxEnd[i-1].After(spans[i].end) {
			maxEnd[i] = maxEnd[i-1]
		} else {
			maxEnd[i] = spans[i].end
		}
	}
	inflight := 0
	for _, a := range arrivals {
		k, _ := slices.BinarySearchFunc(spans, a.at, func(s syncSpan, at time.Time) int { return s.start.Compare(at) })
		if k := k - 1; k >= 0 && maxEnd[k].After(a.at) {
			inflight++
		}
	}
	// One spread per storm, whose arrivals the storms' own wg.Wait keeps
	// contiguous in the trace: each storm ends before the next one releases,
	// so an arrival of another storm only ever follows a completed one.
	spreads := make([]time.Duration, 0, arrivals[len(arrivals)-1].storm+1)
	cur, lo, hi := -1, time.Time{}, time.Time{}
	for _, a := range arrivals {
		if a.storm != cur {
			if cur >= 0 {
				spreads = append(spreads, hi.Sub(lo))
			}
			cur, lo, hi = a.storm, a.at, a.at
			continue
		}
		if a.at.Before(lo) {
			lo = a.at
		}
		if a.at.After(hi) {
			hi = a.at
		}
	}
	spreads = append(spreads, hi.Sub(lo))
	spanDur := make([]time.Duration, len(spans))
	for i := range spans {
		spanDur[i] = spans[i].end.Sub(spans[i].start)
	}
	slices.Sort(spanDur)
	// The rank rule jbReportP99 takes, at any percentile, over one slice.
	q := func(t []time.Duration, p int) float64 {
		rank := (p*len(t) + 99) / 100
		return float64(t[max(rank, 1)-1]) / float64(time.Microsecond)
	}
	b.ReportMetric(100*float64(inflight)/float64(len(arrivals)), "joins-inflight-%")
	b.ReportMetric(q(spreads, 50), "arrival-spread-p50-µs")
	b.ReportMetric(q(spanDur, 50), "sync-span-p50-µs")
}

func stormRow(b *testing.B, n, streams int, files []journal.FileID) {
	joint := os.Getenv(traceEnv) != ""
	var tr stormTrace
	j, s := stormOpen(b, streams, &tr, joint)
	s.files = files
	// Warm every stream the files land on, as jbJournalJ1 does: one probe
	// record per file far past the storms' span, synced alone, then the
	// pool's refill waited out, so no first take lands in the timed region.
	probe := make([]byte, stormProbe)
	// Each probe sync's marks name the stream the file landed on, so the
	// row reports how many streams the cohort met on: one says the placement
	// gathered the storm, and the stream count says it spread.
	onStreams := make(map[uint32]struct{})
	note := func(marks []journal.SyncMark) {
		for _, m := range marks {
			onStreams[m.Stream] = struct{}{}
		}
	}
	if os.Getenv(warmEnv) == burstVal {
		var marks sync.Map
		var wg sync.WaitGroup
		start := make(chan struct{})
		for w := range files {
			wg.Go(func() {
				<-start
				if _, err := s.write(w, jbProbeOff, probe); err != nil {
					b.Errorf("bench: probe file %d: %v", w, err)
					return
				}
				ms, err := s.h.Sync(b.Context(), files[w])
				if err != nil {
					b.Errorf("bench: sync file %d's probe: %v", w, err)
					return
				}
				marks.Store(w, ms)
			})
		}
		close(start)
		wg.Wait()
		for w := range files {
			if ms, ok := marks.Load(w); ok {
				note(ms.([]journal.SyncMark))
			}
		}
	} else {
		for w := range files {
			if _, err := s.write(w, jbProbeOff, probe); err != nil {
				b.Fatalf("bench: probe file %d: %v", w, err)
			}
			ms, err := s.h.Sync(b.Context(), files[w])
			if err != nil {
				b.Fatalf("bench: sync file %d's probe: %v", w, err)
			}
			note(ms)
		}
	}
	if err := s.pool.WaitSpares(b.Context()); err != nil {
		b.Fatalf("bench: the pool's refill behind the probes: %v", err)
	}
	// The probes' first writes, released together on a stream with no
	// segment yet, each hold a spare, and the refused ones ask the pool for
	// more: it makes and conditions a spare WaitSpares does not wait for,
	// whose writes would land in the first timed storm. The wait is bounded
	// because a conditioning that fails never lets the pool idle.
	idle, cancel := context.WithTimeout(b.Context(), 30*time.Minute)
	defer cancel()
	if err := s.pool.WaitIdle(idle); err != nil {
		b.Fatalf("bench: the pool's background writes behind the probes: %v", err)
	}
	nf := len(files)
	bufs := make([][]byte, nf)
	writeT := make([][]time.Duration, nf)
	syncT := make([][]time.Duration, nf)
	for w := range nf {
		bufs[w] = make([]byte, n)
		writeT[w] = make([]time.Duration, 0, b.N)
		syncT[w] = make([]time.Duration, 0, b.N)
	}
	errs := make([]error, nf)
	devs := flushDevs()
	before := j.Stats().Counters.Syncs
	disk0 := readDiskstats(b, devs)
	refused0 := s.spareRefusals()
	b.SetBytes(int64(n * nf))
	b.ResetTimer()
	for i := range b.N {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range nf {
			wg.Go(func() {
				<-start
				if errs[w] != nil {
					return
				}
				_, waited, _, _, err := s.writeAll(w, int64(i*n), bufs[w])
				writeT[w] = append(writeT[w], waited)
				if err != nil {
					errs[w] = err
					return
				}
				if joint {
					tr.arrive(syncArrival{storm: i, at: time.Now()})
				}
				t0 := time.Now()
				err = s.sync(w)
				syncT[w] = append(syncT[w], time.Since(t0))
				if err != nil {
					errs[w] = err
				}
			})
		}
		close(start)
		wg.Wait()
	}
	b.StopTimer()
	// cohort-streams, reported with the row: the count of streams the storm's
	// files met on at their placement (reported once after the reset clears
	// the warm-up's line).
	b.ReportMetric(float64(len(onStreams)), "cohort-streams")
	disk1 := readDiskstats(b, devs)
	for w, err := range errs {
		if err != nil {
			b.Fatalf("file %d: %v", w, err)
		}
	}
	// The same rank rule jbReportP99 takes, at any percentile: the p-th
	// percentile's rank rounded up, so a percentile of few samples never
	// underflows below the first.
	q := func(t [][]time.Duration, p int) float64 {
		flat := slices.Concat(t...)
		slices.Sort(flat)
		rank := (p*len(flat) + 99) / 100
		return float64(flat[max(rank, 1)-1]) / float64(time.Microsecond)
	}
	b.ReportMetric(q(syncT, 50), "sync-p50-µs")
	b.ReportMetric(q(syncT, 99), "sync-p99-µs")
	b.ReportMetric(q(writeT, 99), "write-p99-µs")
	b.ReportMetric(float64(j.Stats().Counters.Syncs-before)/float64(b.N), "journal-syncs/storm")
	b.ReportMetric(float64(s.spareRefusals()-refused0)/float64(b.N), "spare-refusals/storm")
	if devs != nil {
		b.ReportMetric(float64(disk1.flushes-disk0.flushes)/float64(b.N), "dev-flushes/storm")
		b.ReportMetric(float64(disk1.writes-disk0.writes)/float64(b.N), "dev-writes/storm")
	}
	if joint {
		tr.report(b)
	}
}

// stormOpen is jbJournalJ1's open, also returning the journal, whose Stats
// the row reads, and installing the join trace's tracer behind traceEnv's
// word.
func stormOpen(b *testing.B, streams int, tr *stormTrace, joint bool) (*journal.Journal, jbJournal) {
	b.Helper()
	dir := filepath.Join(jbBase(b), "journal")
	if err := os.Mkdir(dir, 0o700); err != nil {
		b.Fatalf("bench: journal directory: %v", err)
	}
	var pool journaltest.SparesWait
	opts := []journal.Option{
		journal.WithClock(jbClock{origin: time.Now()}),
		journal.WithSettings(journal.Settings{Streams: streams}),
		journaltest.WithSparesReady(&pool),
	}
	if joint {
		opts = append(opts, journal.WithTracer(tr.tracer))
	}
	ctx := b.Context()
	id, err := journal.Init(ctx, dir, jbInstall, opts...)
	if err != nil {
		b.Fatalf("bench: journal init: %v", err)
	}
	j, err := journal.Open(ctx, dir, journal.Version{}, id, nil, opts...)
	if err != nil {
		b.Fatalf("bench: journal open: %v", err)
	}
	b.Cleanup(func() { _ = j.Close() })
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		b.Fatalf("bench: version limit: %v", err)
	}
	deadline := time.Now().Add(30 * time.Minute)
	want := int64(2*streams+2) * journaltest.SegmentCap
	for {
		st := j.Stats()
		if st.Spares >= streams+1 && st.RepackReserveBytes >= journaltest.SegmentCap && st.UsedBytes >= want {
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("bench: the pool made %d of %d spares and reserve %d of %d bytes, footprint %d of %d",
				st.Spares, streams+1, st.RepackReserveBytes, int64(journaltest.SegmentCap), st.UsedBytes, want)
		}
		<-time.After(time.Millisecond)
	}
	h, err := j.Share(journaltest.Tag(0), 0, journal.Version{})
	if err != nil {
		b.Fatalf("bench: share: %v", err)
	}
	b.Cleanup(func() { _ = h.Close() })
	return j, jbJournal{b: b, h: h, pool: pool, refused: new(atomic.Int64)}
}

func flushDevs() []string {
	v := os.Getenv(flushDevsEnv)
	if v == "" || runtime.GOOS != "linux" {
		return nil
	}
	return strings.Split(v, ",")
}

type diskCounts struct{ writes, flushes uint64 }

const (
	diskstatsHead    = 3      // major, minor, name: the fields before the stats
	diskstatsWrites  = 5 - 1  // iostats.rst field 5, writes completed
	diskstatsFlushes = 16 - 1 // iostats.rst field 16, flush requests completed (kernel 5.5 on)
	diskstatsFields  = diskstatsHead + 17
)

// readDiskstats sums, over devs, /proc/diskstats' writes completed and flush
// requests completed. A line is major, minor, name, then the stats the
// kernel's Documentation/admin-guide/iostats.rst numbers from 1: field 5 is
// writes completed and field 16 flush requests completed (kernel 5.5 on), so
// they sit at indexes 3+4 and 3+15 of the split line.
func readDiskstats(b *testing.B, devs []string) diskCounts {
	var c diskCounts
	if devs == nil {
		return c
	}
	f, err := os.Open("/proc/diskstats")
	if err != nil {
		b.Fatalf("bench: %v", err)
	}
	defer f.Close()
	seen := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < diskstatsFields || !slices.Contains(devs, fs[diskstatsHead-1]) {
			continue
		}
		w, err1 := strconv.ParseUint(fs[diskstatsHead+diskstatsWrites], 10, 64)
		fl, err2 := strconv.ParseUint(fs[diskstatsHead+diskstatsFlushes], 10, 64)
		if err1 != nil || err2 != nil {
			b.Fatalf("bench: diskstats line %q: %v %v", sc.Text(), err1, err2)
		}
		c.writes += w
		c.flushes += fl
		seen++
	}
	if err := sc.Err(); err != nil {
		b.Fatalf("bench: %v", err)
	}
	if seen != len(devs) {
		b.Fatalf("bench: diskstats named %d of %d devices %q", seen, len(devs), devs)
	}
	return c
}
