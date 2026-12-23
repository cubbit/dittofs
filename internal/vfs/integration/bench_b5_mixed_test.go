//go:build engine_bench

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The mixed case's load: each appender writes benchMixedWrites blocks of
// benchMixedWrite bytes, one per benchMixedPeriod, never fsyncing; each
// fsyncing file overwrites a block of its first benchMixedPrefill bytes,
// committed before the window, then fsyncs, once per benchMixedPeriod.
const (
	benchMixedPeriod  = 5 * time.Millisecond
	benchMixedWrite   = 4 * 1024
	benchMixedPrefill = 64 * 1024
	// benchMixedWrites is ten existence ages of writes at one per period, so
	// the window holds about ten group commits of the appenders by age alone.
	benchMixedWrites = int(10 * benchExistenceAge / benchMixedPeriod)
)

// benchMixedFsyncers is how many files fsync in each sub-benchmark.
var benchMixedFsyncers = []int{1, 4}

// benchB5Mixed is B5 under a mixed load: benchWriters appending files that
// never fsync, beside one or four files that overwrite committed content and
// fsync every benchMixedPeriod. Each such fsync asks for its file's existence
// at once, so each starts a group commit, and a group commit takes with it
// every other file staged by its cut-off (RFC 8 §5.2): the appenders are
// committed at the fsyncs' pace, not their own age. The case reports what that
// costs the store and the writers. It fails only a count RFC 8 §5.2 fixes, a
// window with no fsync round (mixedError) and a size left uncommitted.
//
// decision: no B5 row of RFC 8 §15.4 bounds this mix, so the rates are
// reported, not checked: an existence commit rate per journal, the rate of
// those that wrote an appender's file record (counted as the append-interval
// case counts), the appenders' file records per file per second, the files
// per commit, the commits per fsync round, the keys written per second, the
// fsync p99 and the appenders' write latency. With 64 appenders and one or
// four fsyncing files above the batch bound of 64, a round is two batches;
// engine_group_commit_splits_total counts only the halving of a conflicting
// batch, never that cut. txn/fsync-round is txns over the commits that wrote an
// overwrite record, not over group commits: with four fsyncing files one may be
// swept into the second batch, so both count and the metric is a lower bound.
// Production's batch bound is 256, so the commits per round here are an upper
// bound of production's.
//
// It also reports the steps stepRecorder lists, over the same windows;
// vfs-before-engine is the fsyncs' alone.
func benchB5Mixed(b *testing.B) {
	for _, k := range benchMixedFsyncers {
		b.Run(fmt.Sprintf("fsyncers=%d", k), func(b *testing.B) {
			benchB5MixedWith(b, k)
		})
	}
}

// benchB5MixedWith runs the mixed case with k fsyncing files: the first
// benchWriters files append, the k after them fsync.
//
// decision: each writer paces itself by a ticker of benchMixedPeriod, which
// drops a tick while a call runs late; the period is the load's input, nothing
// waits on it for an event. The fsync rate the writers reached is reported.
func benchB5MixedWith(b *testing.B, k int) {
	n := benchWriters + k
	settings := benchSettledSettings
	settings.SpareTarget += k
	c := composeBenchOn(b, n, benchExistenceAge, 0, settings, nil)
	ctx := b.Context()

	// Only the appenders' file records are counted as their commits: the
	// fsyncing files' records read as other, their overwrite records as the
	// rounds (commits with an overwrite record).
	c.txns.watch(c.ids[:benchWriters])

	prefill := make([]byte, benchMixedPrefill)

	if err := together(ctx, k, func(ctx context.Context, w int) error {
		f := benchWriters + w

		ref := vfs.Anonymous(c.files[f])
		if _, err := c.fs.Write(ctx, c.admin, ref, 0, prefill, vfs.Unstable); err != nil {
			return err
		}

		return c.e.CommitExistence(ctx, c.share.ID, c.ids[f])
	}); err != nil {
		b.Fatalf("bench: the content to overwrite: %v", err)
	}

	// Best effort: a timed append that takes a spare, at a stream's first write
	// or at a roll, can set the pool to work again, and that work is part of
	// what the run measures.
	c.settlePool(b)

	var (
		writes, fsyncs []time.Duration
		window         time.Duration
		counts         mixedCounts
		keys, splits   int
	)

	steps := stepTotals{}

	b.ResetTimer()

	for i := range b.N {
		w := benchMixedWindow(b, c, k, int64(i*benchMixedWrites))

		writes = append(writes, w.writes...)
		fsyncs = append(fsyncs, w.fsyncs...)
		window += w.took
		keys += w.keys
		splits += w.splits

		steps.add(w.steps)

		counts.txns += w.counts.txns
		counts.records += w.counts.records
		counts.rounds += w.counts.rounds
		counts.swept += w.counts.swept
		counts.appenderTxns += w.counts.appenderTxns
		counts.perCommit = append(counts.perCommit, w.counts.perCommit...)

		c.awaitSizes(b, int64((i+1)*benchMixedWrites)*benchMixedWrite, benchMixedDeadline)
	}

	b.StopTimer()

	secs := window.Seconds()
	median, most := counts.filesPerCommit()

	b.Logf(
		"%d fsyncing files: window %v, %d existence commits (%d splits, "+
			"%d writing an appender), "+
			"%d appender records, %d fsync rounds (%d sweeping appenders), "+
			"%d keys written, %d fsyncs, %d appender writes, "+
			"appender records per commit median %d most %d",
		k,
		window,
		counts.txns,
		splits,
		counts.appenderTxns,
		counts.records,
		counts.rounds,
		counts.swept,
		keys,
		len(fsyncs),
		len(writes),
		median,
		most,
	)

	b.ReportMetric(0, "ns/op") // waits and polling are in the wall time: keep benchstat off it
	b.ReportMetric(float64(counts.txns)/secs, "existence-txn/s")
	b.ReportMetric(float64(counts.appenderTxns)/secs, "appender-txn/s")
	b.ReportMetric(float64(counts.records)/float64(benchWriters)/secs, "appender-records/file/s")
	b.ReportMetric(float64(median), "appender-files/commit")
	b.ReportMetric(float64(most), "appender-files/commit-max")
	b.ReportMetric(ratio(counts.swept, counts.rounds), "sweep-share")
	b.ReportMetric(ratio(counts.txns, counts.rounds), "txn/fsync-round")
	b.ReportMetric(float64(keys)/secs, "keys-written/s")
	b.ReportMetric(float64(len(fsyncs))/secs, "fsyncs/s")
	b.ReportMetric(microseconds(percentile(fsyncs, 99)), "fsync-p99-µs")
	b.ReportMetric(microseconds(percentile(writes, 99)), "write-p99-µs")
	b.ReportMetric(microseconds(mean(writes)), "write-mean-µs")

	if err := mixedError(counts, splits); err != nil {
		b.Fatalf("%d fsyncing files: %v", k, err)
	}

	if err := steps.composed(); err != nil {
		b.Fatalf("%d fsyncing files: %v", k, err)
	}

	steps.report(b)
}

// mixedWindow is one window of the mixed case: the latency of each appender
// write and of each fsync begun in it, how long it lasted, what the store
// committed in it, the keys the store wrote, the group commit's splits and the
// steps that ended in it.
type mixedWindow struct {
	writes, fsyncs []time.Duration
	took           time.Duration
	counts         mixedCounts
	keys, splits   int
	steps          stepSamples
}

// benchMixedDeadline bounds one window: benchMixedWrites periods, plus room
// for a slow device, before a stuck call fails the benchmark.
const benchMixedDeadline = benchBurstDeadline + 10*benchExistenceAge

// benchMixedWindow runs one window: every appender writes benchMixedWrites
// blocks from block from, while the k fsyncing files overwrite and fsync until
// the appenders are done. The window runs from the record's emptying to the
// last appender write; an fsync begun after it is not counted.
//
// decision: an fsync begun in the window and still running at its end counts
// with its whole latency, as dropping it would drop the slow ones first, but
// the steps are kept only when they end in the window, so the store's
// background work after it is in no step. So up to k fsyncs a window are in
// fsync-p99-µs without all their steps. Overturned if a window holds so few
// fsyncs that k of them move a step's p99: then close the steps once those
// fsyncs return.
func benchMixedWindow(b *testing.B, c *bench, k int, from int64) mixedWindow {
	b.Helper()

	ctx := b.Context()
	writes := make([][]time.Duration, benchWriters)
	fsyncs := make([][]time.Duration, k)
	begun := make([][]time.Time, k)

	c.counts.Take()
	c.txns.takeTxns()

	splits := c.e.Stats().GroupCommitSplits
	c.steps.openWindow()

	start := time.Now()

	fctx, stop := context.WithCancel(ctx)
	defer stop()

	fsynced := make(chan error, 1)

	go func() {
		fsync := func(ctx context.Context, w int) error {
			return benchMixedFsyncs(ctx, c, benchWriters+w, &fsyncs[w], &begun[w])
		}
		fsynced <- togetherWithin(fctx, k, benchMixedDeadline, fsync)
	}()

	err := togetherWithin(
		ctx,
		benchWriters,
		benchMixedDeadline,
		func(ctx context.Context, w int) error {
			return benchMixedAppends(ctx, c, w, from, &writes[w])
		},
	)

	steps := c.steps.closeWindow()
	txns := c.txns.takeTxns()
	written := c.counts.Take()
	took := time.Since(start)
	end := start.Add(took)
	splits = c.e.Stats().GroupCommitSplits - splits

	stop()

	if ferr := <-fsynced; ferr != nil {
		b.Fatalf("an fsync failed: %v", ferr)
	}

	if err != nil {
		b.Fatalf("an append refused: %v", err)
	}

	w := mixedWindow{
		took:   took,
		counts: mixedTally(txns),
		keys:   written.Sets + written.Deletes,
		splits: int(splits),
		steps:  steps,
	}
	for _, ws := range writes {
		w.writes = append(w.writes, ws...)
	}

	for f, fs := range fsyncs {
		for j, d := range fs {
			if begun[f][j].Before(end) {
				w.fsyncs = append(w.fsyncs, d)
			}
		}
	}

	return w
}

// benchMixedAppends writes benchMixedWrites blocks to appender w, from block
// from, one per period, keeping each write's latency.
func benchMixedAppends(
	ctx context.Context,
	c *bench,
	w int,
	from int64,
	took *[]time.Duration,
) error {
	data := make([]byte, benchMixedWrite)
	ref := vfs.Anonymous(c.files[w])

	tick := time.NewTicker(benchMixedPeriod)
	defer tick.Stop()

	for j := range int64(benchMixedWrites) {
		start := time.Now()

		off := (from + j) * benchMixedWrite
		if _, err := c.fs.Write(ctx, c.admin, ref, off, data, vfs.Unstable); err != nil {
			return err
		}

		*took = append(*took, time.Since(start))

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}

	return nil
}

// benchMixedFsyncs overwrites a block of file f's committed content and
// fsyncs it, once per period, until ctx ends, keeping when each fsync began
// and its latency. The end of ctx is the window's, not a failure.
func benchMixedFsyncs(
	ctx context.Context,
	c *bench,
	f int,
	took *[]time.Duration,
	begun *[]time.Time,
) error {
	data := make([]byte, benchMixedWrite)
	ref := vfs.Anonymous(c.files[f])

	tick := time.NewTicker(benchMixedPeriod)
	defer tick.Stop()

	for j := 0; ; j++ {
		off := int64(j%(benchMixedPrefill/benchMixedWrite)) * benchMixedWrite
		if _, err := c.fs.Write(ctx, c.admin, ref, off, data, vfs.Unstable); err != nil {
			return windowEnded(ctx, err)
		}

		start := time.Now()

		if _, err := c.fs.Commit(c.steps.withCallStart(ctx), c.admin, ref, 0, 0); err != nil {
			return windowEnded(ctx, err)
		}

		*took = append(*took, time.Since(start))
		*begun = append(*begun, start)

		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// windowEnded is err, or nil once ctx has ended: a call cut short by the window's
// end is no failure.
func windowEnded(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}

	return err
}

// ratio is n over d, zero for no d.
func ratio(n, d int) float64 {
	if d == 0 {
		return 0
	}

	return float64(n) / float64(d)
}

// mean is the mean of took, zero for none.
func mean(took []time.Duration) time.Duration {
	if len(took) == 0 {
		return 0
	}

	var sum time.Duration
	for _, d := range took {
		sum += d
	}

	return sum / time.Duration(len(took))
}
