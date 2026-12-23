//go:build engine_bench

package integration

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// b5Bursts is how many bursts one run makes: each writer writes 1 MiB and
// then fsyncs, b5Bursts times.
const b5Bursts = 8

// BenchmarkB5 is RFC 8 §15.4's B5, the group commit: 64 writers each with
// an fsync every 1 MiB, appending, then overwriting committed content. The
// counts follow from RFC 8 §5.1 and §5.2, so a run that breaks one fails; the
// latency is reported.
//
// The fsync p99 is the nearest rank over the 8 × 64 = 512 fsyncs of a run,
// the 6th slowest, and the 64 fsyncs of a burst wait on one commit, so it is
// about the slowest burst's commit, not the latency of one fsync among many.
// Its name, fsync-p99-µs, is the v1 baseline's, so benchstat pairs the two.
// The append and overwrite runs also report the steps of their fsync bursts,
// as stepRecorder lists them.
//
// The mixed case, appenders beside files that fsync every few milliseconds,
// is outside the B5 row of RFC 8 §15.4: its fsync p99 is over the fsyncs of
// its window, and its rates are reported, not checked.
func BenchmarkB5(b *testing.B) {
	b.Run("append/writers=64", benchB5Append)
	b.Run("append-interval/writers=64", benchB5AppendInterval)
	b.Run("overwrite/writers=64", benchB5Overwrite)
	b.Run("mixed/writers=64", benchB5Mixed)
}

// benchB5AppendAge is the existence age of the append bursts: far longer than
// every burst of a run, so the existence timer cannot come due in a burst's
// window and no transaction that writes a file record there is the timer's.
const benchB5AppendAge = time.Hour

// benchB5Append appends past committed content: an fsync's path holds no
// existence commit, only the group commit's marks transactions, counted and
// reported but not bounded. The transactions that wrote neither a file record
// nor a sync mark, the composition's usage fold, are counted apart, on no
// fsync's path. The first MiB of each file is committed before the bursts,
// since an fsync waits for marks only where its extent covers committed
// content.
//
// decision: the transactions of a burst are classified by the keys they wrote,
// and the keys cannot tell an existence commit of the timer from one on an
// fsync's path. So the timer is kept out of the window, by an existence age
// longer than the whole run, and any transaction that wrote a record of one
// of the bench's files in it is the fsync path's and fails. The existence
// commits that follow are checked in benchB5AppendInterval, at the
// benchmark's own age. Revisit if the engine reports why it committed a file.
func benchB5Append(b *testing.B) {
	c := composeBenchOn(b, benchWriters, benchB5AppendAge, 0, benchBurstSettings(b, b5Bursts), nil)
	ctx := b.Context()
	data := make([]byte, mib)

	c.fill(b, mib)
	// Best effort: a timed append that takes a spare, at a stream's first write
	// or at a roll, can set the pool to work again, and that work is part of
	// what the run measures.
	c.settlePool(b)

	var fsyncs []time.Duration

	steps := stepTotals{}

	most, mostMarks, mostOthers, mostBoth := 0, 0, 0, 0

	b.ResetTimer()

	for i := range b.N {
		for k := range b5Bursts {
			off := int64(1+i*b5Bursts+k) * mib
			if err := together(ctx, benchWriters, func(ctx context.Context, w int) error {
				ref := vfs.Anonymous(c.files[w])
				_, err := c.fs.Write(ctx, c.admin, ref, off, data, vfs.Unstable)

				return err
			}); err != nil {
				b.Fatalf("burst %d of run %d: a write refused: %v", k+1, i+1, err)
			}

			c.counts.TakeUpdates()
			c.txns.takeTxns()

			took := make([]time.Duration, benchWriters)

			c.steps.openWindow()

			if err := together(ctx, benchWriters, func(ctx context.Context, w int) error {
				start := time.Now()
				ctx = c.steps.withCallStart(ctx)
				_, err := c.fs.Commit(ctx, c.admin, vfs.Anonymous(c.files[w]), 0, 0)
				took[w] = time.Since(start)

				return err
			}); err != nil {
				b.Fatalf("burst %d of run %d: an fsync failed: %v", k+1, i+1, err)
			}

			steps.add(c.steps.closeWindow())

			updates := c.counts.TakeUpdates().Updates
			txns := c.txns.takeTxns()

			b.Logf(
				"burst %d of run %d: %d store transactions, %d committed",
				k+1,
				i+1,
				updates,
				len(txns),
			)

			fsyncs = append(fsyncs, took...)

			marks, others, err := appendBurstError(txns, benchWriters)
			if err != nil {
				b.Fatalf("burst %d of run %d: %d fsyncs: %v", k+1, i+1, benchWriters, err)
			}

			b.Logf(
				"burst %d of run %d: %d marks transactions, %d other transactions",
				k+1,
				i+1,
				marks,
				others,
			)
			mostMarks = max(mostMarks, marks)
			mostOthers = max(mostOthers, others)
			mostBoth = max(mostBoth, marks+others)

			most = max(most, updates)
		}
	}

	b.StopTimer()
	b.ReportMetric(0, "ns/op") // waits and polling are in the wall time: keep benchstat off it
	b.ReportMetric(microseconds(percentile(fsyncs, 99)), "fsync-p99-µs")
	b.ReportMetric(float64(most), "txn/burst")
	// marks-txn/burst counts sync mark transactions only: an older baseline
	// of that name counted every non-size transaction, so it is comparable
	// with marks-and-other-txn/burst, not with this one.
	b.ReportMetric(float64(mostMarks), "marks-txn/burst")
	b.ReportMetric(float64(mostBoth), "marks-and-other-txn/burst")
	b.ReportMetric(float64(mostOthers), "other-txn/burst")

	// Each fsync calls the engine's Commit once, through timedContent.
	if err := steps.wired("engine-commit", len(fsyncs), "fsyncs"); err != nil {
		b.Fatal(err)
	}

	steps.report(b)
}

// benchB5AppendInterval appends with no fsync, at the benchmark's existence
// age, then counts the existence commits of the bench's files from the end of
// the writes until every size is committed, and checks their shape, with
// the composition's one journal.
//
// It also checks RFC 8 §15.4 B5, at most one group commit due by age per
// journal per existence interval, on the cut-offs the engine reports from
// the first write until every size is committed (intervalsOf). How many
// pairs of group commits that judged, and how many it could not, is reported:
// a run that judged none proves nothing about the interval.
//
// decision: RFC 8 §5.2 commits every file synced since the last group commit
// together, one transaction per bounded batch, and the 64 writers fit one
// batch of benchMaxFiles, so a whole round is one commit of every file. A
// group commit taken just before the window may begin its transaction inside
// it, followed by the next round for the files written after its take: that
// is legal, and so is a round that misses a file which went an age or more
// between two writes, as it does on a slow host. appendIntervalError tells
// both from a round split in two by the files each commit's cut-off must and
// may take, from the cut-offs the engine reports and each file's writes
// (roundSpans). The widest gap between a file's writes is reported; it picks
// the message only when the commits cannot be paired with cut-offs.
func benchB5AppendInterval(b *testing.B) {
	if benchWriters > benchMaxFiles {
		b.Fatalf("%d writers do not fit one batch of %d files: a whole round would be several commits", benchWriters, benchMaxFiles)
	}

	c := composeBenchOn(b, benchWriters, benchExistenceAge, 0, benchBurstSettings(b, b5Bursts), nil)
	ctx := b.Context()
	data := make([]byte, mib)

	// Best effort: a timed append that takes a spare, at a stream's first write
	// or at a roll, can set the pool to work again, and that work is part of
	// what the run measures.
	c.settlePool(b)

	var pairs intervals

	b.ResetTimer()

	for i := range b.N {
		c.cutOffs.take()

		started := time.Now()

		// since is when each file's last write began, zero before its first,
		// gap the longest any file went between two writes, from one's start to
		// the next one's end, so at least as long as between their staging.
		// Each writer owns its slot.
		since, gap := make([]time.Time, benchWriters), make([]time.Duration, benchWriters)
		calls := make([]writeSpan, b5Bursts*benchWriters)

		for k := range b5Bursts {
			off := int64(i*b5Bursts+k) * mib
			if err := together(ctx, benchWriters, func(ctx context.Context, w int) error {
				begun := time.Now()
				ref := vfs.Anonymous(c.files[w])
				_, err := c.fs.Write(ctx, c.admin, ref, off, data, vfs.Unstable)
				ended := time.Now()
				calls[k*benchWriters+w] = writeSpan{begun: begun, ended: ended}

				if !since[w].IsZero() {
					gap[w] = max(gap[w], ended.Sub(since[w]))
				}

				since[w] = begun

				return err
			}); err != nil {
				b.Fatalf("burst %d of run %d: a write refused: %v", k+1, i+1, err)
			}
		}

		widest := slices.Max(gap)

		writes := time.Since(started)

		// The creates and the write phase's commits are before the window.
		commits, took := c.txns.window(func() {
			c.awaitSizes(b, int64((i+1)*b5Bursts)*mib, 30*time.Second+10*benchExistenceAge)
		})

		b.Logf(
			"run %d: existence commits %v in a window of %v, after writes of %v, "+
				"widest gap between a file's writes %v",
			i+1,
			commits,
			took,
			writes,
			widest,
		)

		reported := c.cutOffs.take()
		if len(reported) == 0 {
			b.Fatalf("run %d: no existence commit reached the cut-off recorder", i+1)
		}

		n, err := intervalsOf(reported, calls, benchExistenceAge)
		pairs.judged += n.judged
		pairs.unjudged += n.unjudged

		b.Logf(
			"run %d: %d existence commits since the first write, %d pairs of group commits "+
				"judged and %d not, %d batch splits so far",
			i+1, len(reported), n.judged, n.unjudged, c.splits(),
		)

		if err := errors.Join(
			err,
			appendIntervalError(
				commits,
				benchWriters,
				roundSpans(len(commits), reported, calls, benchWriters, benchExistenceAge/cutOffLate),
				widest,
				benchExistenceAge,
			),
		); err != nil {
			b.Fatalf("run %d: %v; window %v, writes %v", i+1, err, took, writes)
		}
	}

	b.StopTimer()
	b.ReportMetric(0, "ns/op") // waits and polling are in the wall time: keep benchstat off it
	b.ReportMetric(float64(pairs.judged), "judged-pairs")
	b.ReportMetric(float64(pairs.unjudged), "unjudged-pairs")
}

// benchB5Overwrite overwrites committed content: each burst's fsyncs cost at
// most one transaction per batch or marks write, never one per file, and with
// no conflicting writer no batch splits (burstTxnError). The count per burst
// is reported.
func benchB5Overwrite(b *testing.B) {
	c := composeBenchOn(b, benchWriters, benchExistenceAge, 0, benchBurstSettings(b, b5Bursts), nil)
	ctx := b.Context()
	data := make([]byte, mib)

	for k := range b5Bursts {
		if err := together(ctx, benchWriters, func(ctx context.Context, w int) error {
			ref := vfs.Anonymous(c.files[w])
			_, err := c.fs.Write(ctx, c.admin, ref, int64(k)*mib, data, vfs.Unstable)

			return err
		}); err != nil {
			b.Fatalf("the content to overwrite: a write refused: %v", err)
		}
	}

	c.awaitSizes(b, b5Bursts*mib, 30*time.Second+10*benchExistenceAge)
	c.settlePool(b)

	var fsyncs []time.Duration

	steps := stepTotals{}

	most := 0

	b.ResetTimer()

	for i := range b.N {
		for k := range b5Bursts {
			if err := together(ctx, benchWriters, func(ctx context.Context, w int) error {
				ref := vfs.Anonymous(c.files[w])
				_, err := c.fs.Write(ctx, c.admin, ref, int64(k)*mib, data, vfs.Unstable)

				return err
			}); err != nil {
				b.Fatalf("burst %d of run %d: a write refused: %v", k+1, i+1, err)
			}

			c.counts.TakeUpdates()
			c.txns.take()
			splits := c.splits()

			took := make([]time.Duration, benchWriters)

			c.steps.openWindow()

			if err := together(ctx, benchWriters, func(ctx context.Context, w int) error {
				start := time.Now()
				ctx = c.steps.withCallStart(ctx)
				_, err := c.fs.Commit(ctx, c.admin, vfs.Anonymous(c.files[w]), 0, 0)
				took[w] = time.Since(start)

				return err
			}); err != nil {
				b.Fatalf("burst %d of run %d: an fsync failed: %v", k+1, i+1, err)
			}

			steps.add(c.steps.closeWindow())

			updates := c.counts.TakeUpdates().Updates
			committed := c.txns.takeTxns()
			engine, mixed := existenceCounts(committed)
			splits = c.splits() - splits

			fsyncs = append(fsyncs, took...)

			b.Logf(
				"burst %d of run %d: %d store transactions, %d committed "+
					"(%d existence, %d mixed), %d splits",
				k+1,
				i+1,
				updates,
				len(committed),
				engine,
				mixed,
				splits,
			)

			// decision: RFC 8 §15.4 counts one transaction per batch or marks
			// write, and how many of them a burst forms depends on when each
			// Sync returns, so the count per burst is reported; what fails is a
			// split, since nothing conflicts with the burst's batches here, or
			// as many transactions as fsynced files, one per file. A group
			// commit of the existence timer that lands in the burst is one
			// batch more, inside the same bound.
			if err := burstTxnError(len(committed), splits, 0, benchWriters); err != nil {
				b.Fatalf("burst %d of run %d: overwrites: %v", k+1, i+1, err)
			}

			most = max(most, updates)
		}
	}

	b.StopTimer()
	b.ReportMetric(0, "ns/op") // waits and polling are in the wall time: keep benchstat off it
	b.ReportMetric(microseconds(percentile(fsyncs, 99)), "fsync-p99-µs")
	b.ReportMetric(float64(most), "txn/burst")

	// Each fsync calls the engine's Commit once, through timedContent.
	if err := steps.wired("engine-commit", len(fsyncs), "fsyncs"); err != nil {
		b.Fatal(err)
	}

	if err := steps.composed(); err != nil {
		b.Fatal(err)
	}

	steps.report(b)
}
