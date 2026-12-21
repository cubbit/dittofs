//go:build journal_conformance && journal_bench

package conformance

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The rows that exercise the two durability timers directly: the sync bound
// makes a record durable when no Sync names its file, and the idle seal closes
// an active segment that stopped taking appends past its threshold.

const (
	jbSyncBoundPollPause = time.Millisecond
	jbSyncBoundBackstop  = 5 * journal.SyncBound
	jbIdleSealBlock      = 1 << 20
	// jbIdleSealThreshold matches the journal's default IdleSealBytes, the
	// 16 MiB whose idle seal the row exercises; keep it in step with the default.
	jbIdleSealThreshold = 16 << 20
	jbIdleSealPollPause = 10 * time.Millisecond
	jbIdleSealBackstop  = 3 * journaltest.IdleSealAge
)

// syncBoundTrace records the duration of each sync the journal issues. The
// row never calls Sync, so every span it sees is the sync bound's timer.
type syncBoundTrace struct {
	done chan time.Duration
}

func newSyncBoundTrace() *syncBoundTrace {
	return &syncBoundTrace{done: make(chan time.Duration, 1)}
}

func (t *syncBoundTrace) reset() {
	for {
		select {
		case <-t.done:
		default:
			return
		}
	}
}

func (t *syncBoundTrace) tracer(ctx context.Context, op journal.SpanOp, _ ...slog.Attr) (context.Context, func(error)) {
	if op != journal.SpanSync {
		return ctx, nil
	}
	start := time.Now()
	return ctx, func(error) {
		select {
		case t.done <- time.Since(start):
		default:
		}
	}
}

// BenchmarkJ1_SyncBound writes one block without calling Sync and waits for
// the durability timer to make it durable: the record's completion latency is
// measured at Unsynced returning zero, and the timer's own sync is timed by
// the tracer. durable-wait-ms is the time from the WriteAt return to durable,
// timer-sync-ms the sync span's duration, and timer-syncs/iter the syncs the
// journal counted; a row where the write is already durable or no sync ran
// fails rather than reporting a zero.
func BenchmarkJ1_SyncBound(b *testing.B) {
	b.ReportAllocs()

	tr := newSyncBoundTrace()
	_, j, h, _ := jbOpenWith(b, 1, journaltest.SegmentCap, 0, journal.WithTracer(tr.tracer))
	id := journaltest.File(0)
	p := make([]byte, jbSizes(b).scalingBlock)
	poll := time.NewTicker(jbSyncBoundPollPause)
	defer poll.Stop()
	var waitTotal, syncTotal time.Duration
	var timerSyncs int64

	b.ResetTimer()
	for iter := range b.N {
		off := int64(iter) * int64(len(p))
		before := j.Stats().Counters.Syncs
		tr.reset()
		if _, err := h.WriteAt(b.Context(), id, off, p, 0); err != nil {
			b.Fatalf("bench: write at %d: %v", off, err)
		}
		submitted := time.Now()
		if u := h.Unsynced(id); u == (journal.Unsynced{}) {
			b.Fatalf("bench: the write at %d was durable when WriteAt returned, want it unsynced until the timer", off)
		}
		deadline := submitted.Add(jbSyncBoundBackstop)
		for h.Unsynced(id) != (journal.Unsynced{}) {
			if time.Now().After(deadline) {
				b.Fatalf("bench: the write at %d was not durable within %v", off, jbSyncBoundBackstop)
			}
			select {
			case <-poll.C:
			case <-b.Context().Done():
				b.Fatalf("bench: waiting for durability: %v", b.Context().Err())
			}
		}
		waitTotal += time.Since(submitted)
		syncs := j.Stats().Counters.Syncs - before
		if syncs == 0 {
			b.Fatalf("bench: the write at %d became durable with no sync issued", off)
		}
		timerSyncs += int64(syncs)
		timer := time.NewTimer(jbSyncBoundBackstop)
		select {
		case d := <-tr.done:
			syncTotal += d
			timer.Stop()
		case <-timer.C:
			b.Fatalf("bench: the timer's sync for the write at %d was not timed within %v", off, jbSyncBoundBackstop)
		}
	}
	b.StopTimer()

	b.ReportMetric(float64(waitTotal)/float64(b.N)/float64(time.Millisecond), "durable-wait-ms")
	b.ReportMetric(float64(syncTotal)/float64(b.N)/float64(time.Millisecond), "timer-sync-ms")
	b.ReportMetric(float64(timerSyncs)/float64(b.N), "timer-syncs/iter")
}

// BenchmarkJ1_IdleSeal writes past the default idle-seal threshold into one
// active segment and stops, then waits on the real clock for the idle sealer
// to seal it: idle-seal-ms is the time from the last write's return to the
// segment's seal, and sealed-segments/iter the seals observed. The row writes
// more than its threshold in one segment so no roll can seal it, and never
// calls Sync, so only the idle sealer can close it. The wait is the row's
// measurement: one iteration costs the idle-seal age.
func BenchmarkJ1_IdleSeal(b *testing.B) {
	b.ReportAllocs()

	_, j, h, pool := jbOpen(b, 1)
	sink := jbJournal{b: b, h: h, pool: pool}
	span := int64(jbIdleSealThreshold + jbIdleSealBlock)
	ops := int(span) / jbIdleSealBlock
	p := make([]byte, jbIdleSealBlock)
	poll := time.NewTicker(jbIdleSealPollPause)
	defer poll.Stop()
	var waitTotal time.Duration
	var sealedCount int64

	b.ResetTimer()
	for iter := range b.N {
		base := int64(iter) * span
		before := j.Stats().Sealed
		for i := range ops {
			off := base + int64(i)*jbIdleSealBlock
			if _, err := sink.write(0, off, p); err != nil {
				b.Fatalf("bench: write at %d: %v", off, err)
			}
		}
		last := time.Now()
		deadline := last.Add(jbIdleSealBackstop)
		for j.Stats().Sealed <= before {
			if time.Now().After(deadline) {
				st := j.Stats()
				b.Fatalf("bench: no segment sealed within %v after the last write (sealed %d, want above %d, segments %d)",
					jbIdleSealBackstop, st.Sealed, before, st.Segments)
			}
			select {
			case <-poll.C:
			case <-b.Context().Done():
				b.Fatalf("bench: waiting for the idle seal: %v", b.Context().Err())
			}
		}
		waitTotal += time.Since(last)
		sealedCount += int64(j.Stats().Sealed - before)
	}
	b.StopTimer()

	b.ReportMetric(float64(waitTotal)/float64(b.N)/float64(time.Millisecond), "idle-seal-ms")
	b.ReportMetric(float64(sealedCount)/float64(b.N), "sealed-segments/iter")
}
