//go:build journal_conformance && journal_bench

package conformance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The offload-side benchmarks of RFC 1 §9.6: J4, the offer over files of many
// small extents and of few large ones, with the placement index's insertion
// cost beside its 10^6-extent point lookups and the row that measures the pin
// bounds R18 settles; J5, reclamation under load, release and repack while
// J1's burst runs; J8, the eviction-heavy cage whose repack write
// amplification is §7.1's gate; and J7, RFC 28 §4.3's row, the reseed on
// real marks after a reopen. Each is manual-tier, recorded but not gated, its
// figures read only beside the same device's raw twin and the J1 row of the
// same shape, never against another host's.

// jbOfferShape is one J4 offer file: extents writes of a block at a stride,
// which leaves every write its own index piece.
type jbOfferShape struct {
	extents int
	block   int64
	stride  int64
}

// jbOfferSizes returns one offer-file of each shape J4 names, at the scale's
// own sizes: many extents of a 4 KiB block at an 8 KiB stride, and a few of a
// large one at a double stride, both files the same bytes, so the two
// figures compare per extent over the same content.
func jbOfferSizes(b *testing.B) (many, few jbOfferShape) {
	b.Helper()

	if os.Getenv(benchScaleEnv) == "small" {
		return jbOfferShape{extents: 256, block: 4 << 10, stride: 8 << 10},
			jbOfferShape{extents: 4, block: 256 << 10, stride: 512 << 10}
	}
	return jbOfferShape{extents: 4096, block: 4 << 10, stride: 8 << 10},
		jbOfferShape{extents: 16, block: 1 << 20, stride: 2 << 20}
}

// jbOpenFull is jbOpen with the journal itself and its directory answered,
// for the rows that call Repack and read Stats on it, and with maxBytes as
// the journal's configured capacity: zero keeps the settings' own.
func jbOpenFull(b *testing.B, streams int, maxBytes int64) (dir string, j *journal.Journal, sink jbJournal) {
	b.Helper()

	root := jbBase(b)
	dir = filepath.Join(root, fmt.Sprintf("journal-%d", time.Now().UnixNano()))
	if err := os.Mkdir(dir, 0o700); err != nil {
		b.Fatalf("bench: journal directory: %v", err)
	}
	settings := journal.Settings{Streams: streams}
	if maxBytes > 0 {
		settings.MaxBytes = maxBytes
	}
	var pool journaltest.SparesWait
	opts := []journal.Option{
		journal.WithClock(jbClock{origin: time.Now()}),
		journal.WithSettings(settings),
		journaltest.WithSparesReady(&pool),
	}
	ctx := b.Context()
	id, err := journal.Init(ctx, dir, jbInstall, opts...)
	if err != nil {
		b.Fatalf("bench: journal init: %v", err)
	}
	j, err = journal.Open(ctx, dir, journal.Version{}, id, nil, opts...)
	if err != nil {
		b.Fatalf("bench: journal open: %v", err)
	}
	b.Cleanup(func() { _ = j.Close() })
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		b.Fatalf("bench: version limit: %v", err)
	}
	// The pool gate jbOpen waits by: a write that rolls before the pool
	// refilled is refused for a spare, and these rows build their files
	// before the timer, untimed, but must not refuse for one the pool has
	// yet to make. A capped journal may never hold the gate's footprint, so
	// there one wait of the pool to its own target is all the readiness the
	// cage rows can ask: their own refusals are part of the shape.
	if maxBytes <= 0 {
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
	} else if wait := pool.WaitSpares(b.Context()); wait != nil {
		b.Logf("bench: the capped pool's wait ended: %v", wait)
	}
	// The cage rows read their own starting footprint, for a refusal against
	// the journal maximum is judged against where the pool held the journal
	// at before the row's own load began.
	if maxBytes > 0 {
		st := j.Stats()
		b.Logf("bench: the cage holds %d of %d bytes, %d spares, reserve %d", st.UsedBytes, st.MaxBytes, st.Spares, st.RepackReserveBytes)
	}
	h, err := j.Share(journaltest.Tag(0), 0, journal.Version{})
	if err != nil {
		b.Fatalf("bench: share: %v", err)
	}
	b.Cleanup(func() { _ = h.Close() })
	return dir, j, jbJournal{b: b, h: h, pool: pool, refused: new(atomic.Int64)}
}

// jbOfferFile writes shape's extents to id and syncs them, leaving a held
// file whose dirty content is every write the file holds.
func jbOfferFile(b *testing.B, sink jbJournal, id journal.FileID, shape jbOfferShape) {
	b.Helper()

	p := make([]byte, shape.block)
	for i := range shape.extents {
		if _, _, err := jbWriteWait(b.Context(), sink.pool, sink.h, id, int64(i)*shape.stride, p); err != nil {
			b.Fatalf("bench: build the offer file, extent %d: %v", i, err)
		}
	}
	if _, err := sink.h.Sync(b.Context(), id); err != nil {
		b.Fatalf("bench: sync the offer file: %v", err)
	}
}

// BenchmarkJ4_Offer times one Offload call over a file of the named shape,
// through every version, at a limit that covers the file, its callback
// returning at once: the offer's own assembly — the walk of the file's dirty
// pieces in offset order, the pin of each segment the extents ride, the
// Oldest and Newest bounds — is the whole timed region, so the row reads
// straight as its ns per offered extent against the proposed 1 µs. The
// extent count each offer gathered is reported beside it, so a shape that
// stopped gathering is read as one.
func BenchmarkJ4_Offer(b *testing.B) {
	_, _, sink := jbOpenFull(b, 1, 0)
	many, few := jbOfferSizes(b)
	for _, row := range []struct {
		name  string
		id    journal.FileID
		shape jbOfferShape
	}{
		{"many-small-extents", journaltest.File(0), many},
		{"few-large-extents", journaltest.File(1), few},
	} {
		jbOfferFile(b, sink, row.id, row.shape)
		through := journal.Version{Counter: 1 << 62}
		limit := int64(row.shape.extents) * row.shape.block
		b.Run(row.name, func(b *testing.B) {
			b.ReportAllocs()
			var total int64
			b.ResetTimer()
			var spent time.Duration
			for range b.N {
				start := time.Now()
				err := sink.h.Offload(b.Context(), row.id, through, limit, 0, func(_ context.Context, o journal.Offer, _ func([]journal.Extent) error) error {
					total += int64(len(o.Dirty))
					return nil
				})
				spent += time.Since(start)
				if err != nil {
					b.Fatalf("bench: offload: %v", err)
				}
			}
			b.StopTimer()
			if total < int64(b.N) {
				b.Fatalf("bench: the offers gathered %d extents over %d iterations, want at least one each", total, b.N)
			}
			b.ReportMetric(float64(spent)/float64(total), "ns/offered-extent")
		})
	}
}

// BenchmarkJ4_IndexInsertion times a write that inserts a fresh piece into a
// file holding a strided index of n extents — the write path's own index
// insertion, the J4 clause beside J3's point lookups — against the proposed
// 2 µs at 10^6. The insertion's record appends to the journal's active
// segment as any write's does, so the figure carries the stream's own lock.
func BenchmarkJ4_IndexInsertion(b *testing.B) {
	for _, n := range jbSizes(b).extents {
		b.Run(fmt.Sprintf("extents=1e%d", jbDecades(n)), func(b *testing.B) {
			b.ReportAllocs()
			_, _, sink := jbOpenFull(b, 1, 0)
			id := journaltest.File(0)
			p := make([]byte, jbPointExtent)
			for i := range n {
				if _, _, err := jbWriteWait(b.Context(), sink.pool, sink.h, id, int64(i)*jbPointStride, p); err != nil {
					b.Fatalf("bench: build the index, extent %d: %v", i, err)
				}
			}
			// The insertions walk the strides the index does not hold yet,
			// each insert its own fresh piece, never the one before's.
			var parked time.Duration
			var waits int64
			next := int64(n) * jbPointStride
			b.ResetTimer()
			for range b.N {
				park, waitCount, err := jbWriteWait(b.Context(), sink.pool, sink.h, id, next, p)
				if err != nil {
					b.Fatalf("bench: insert at %d: %v", next, err)
				}
				parked += park
				waits += waitCount
				next += jbPointStride
			}
			b.StopTimer()
			b.ReportMetric(float64(parked.Microseconds())/1e3/float64(b.N), "spare-wait-ms/iter")
			b.ReportMetric(float64(waits)/float64(b.N), "spare-waits/iter")
		})
	}
}

// jbDecades names a count by its power of ten, the sub-benchmark key the J3
// rows and these share.
func jbDecades(n int) int {
	d := 0
	for n >= 10 {
		n /= 10
		d++
	}
	return d
}

// BenchmarkJ4_PinsBesideRepack measures the offer's pin bounds where their
// decision marker names: a journal held at its limit, itself a cage of
// eight segments, a file of strided 64 KiB extents filling it, and a repack
// pass running beside every offer — 4 MiB of small extents per call, the
// shape whose 64-KiB blocks the 64-per-offer bound gathers. The row reports
// the run's highest pinned-segments figure and the offers that gathered less
// than their limit while dirty content remained — the two figures the pin
// bounds' decision marker reads its keep-or-change from — beside the
// release and repack figures of the churn itself.
func BenchmarkJ4_PinsBesideRepack(b *testing.B) {
	const (
		pinBenchBlock = 64 << 10
		pinBenchLimit = 4 << 20
	)
	// decision: the cage is six segments at either scale, above the pool's
	// own four-segment baseline of three spares and the opening active
	// segment, so it holds at its limit without refusing the pool its
	// targets; the fill's refusal comes from the journal limit alone.
	cage := int64(6 * journaltest.SegmentCap)
	_, j, sink := jbOpenFull(b, 1, cage)
	id := journaltest.File(0)

	p := make([]byte, pinBenchBlock)
	// The file fills the cage: extents of 64 KiB at a 128 KiB stride, each
	// write its own record, until the journal refuses its whole capacity —
	// a spare's refusal is waited out and retried, for it is the pool's
	// own refill, not the cage's limit.
	var off int64
	for {
		err := journaltest.RetrySpare(func() error {
			_, e := sink.h.WriteAt(b.Context(), id, off, p, 0)
			return e
		})
		var ns *journal.NoSpaceError
		if errors.As(err, &ns) && ns.Limit == journal.LimitJournal {
			break
		}
		if err != nil {
			b.Fatalf("bench: fill the journal at %d: %v", off, err)
		}
		off += 2 * pinBenchBlock
	}
	if off < 2*journaltest.SegmentCap {
		b.Fatalf("bench: the journal stopped taking file bytes after %d, want the fill to have crossed two segments before its refusal", off)
	}
	if found := jbFillPins(b, sink, j, id, pinBenchLimit); !found {
		b.Fatalf("bench: the pin row never offered a dirty extent")
	}

	var (
		pins   int
		shorts int64
	)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var gathered int64
		err := sink.h.Offload(b.Context(), id, journal.Version{Counter: 1 << 62}, pinBenchLimit, 0, func(_ context.Context, o journal.Offer, _ func([]journal.Extent) error) error {
			if p := j.Stats().PinnedSegments; p > pins {
				pins = p
			}
			for _, d := range o.Dirty {
				gathered += d.Extent.Len
			}
			return nil
		})
		b.StopTimer()
		if err != nil && !errors.Is(err, journal.ErrNoSpace) {
			b.Fatalf("bench: offer: %v", err)
		}
		if err == nil && gathered > 0 && gathered < pinBenchLimit {
			shorts++
		}
		if _, rerr := j.Repack(b.Context(), journaltest.SegmentCap, journal.RepackScope{}); rerr != nil && !errors.Is(rerr, journal.ErrClosed) {
			b.Fatalf("bench: repack: %v", rerr)
		}
		b.StartTimer()
	}
	b.StopTimer()
	b.ReportMetric(float64(pins), "max-pinned-segments")
	b.ReportMetric(float64(shorts)/float64(b.N), "short-offers/iter")
}

// jbFillPins is the pin row's precondition check: the filled cage still
// offers at least one dirty extent at the limit.
func jbFillPins(b *testing.B, sink jbJournal, j *journal.Journal, id journal.FileID, limit int64) bool {
	b.Helper()

	found := false
	err := sink.h.Offload(b.Context(), id, journal.Version{Counter: 1 << 62}, limit, 0, func(_ context.Context, o journal.Offer, _ func([]journal.Extent) error) error {
		found = len(o.Dirty) > 0
		return nil
	})
	if err != nil && !errors.Is(err, journal.ErrNoSpace) {
		b.Fatalf("bench: the precondition offer: %v", err)
	}
	return found
}

// jbEvictor runs the engine's eviction loop on id until done closes: it
// offers the file through every version at a 4 MiB limit, reads every
// offered extent, reports everything, and releases what it reported in one
// call; it then writes a fresh 64 KiB at a rotating offset, so the next round
// has new content to offer. A release the headroom refuses is dropped: the
// next round offers the same content again. Every repackEvery rounds one
// repack pass within a segment budget runs, and a round runs only once the
// journal's writers have written another round's limit of bytes — the
// engine's own shape, eviction at the pace of the load — polled by a short
// sleep, so an idle journal evicts nothing. Its unwonted errors reach the
// caller through errs once done closed.
func jbEvictor(j *journal.Journal, h *journal.Handle, id journal.FileID, done <-chan struct{}, repackEvery int, errs chan<- error, notes chan<- string) {
	ctx := context.Background()
	through := journal.Version{Counter: 1 << 62}
	const (
		evictWrite     = 64 << 10
		evictLimit     = 4 << 20
		evictPollSleep = time.Millisecond
	)
	var (
		round          int
		off            int64
		releasedBytes  int64
		relErr, offErr error
	)
	written := j.Stats().Counters.WrittenBytes
	poll := time.NewTicker(evictPollSleep)
	defer poll.Stop()
	for {
		select {
		case <-done:
			notes <- fmt.Sprintf("%d rounds, released %d bytes, release err %v, offload err %v", round, releasedBytes, relErr, offErr)
			return
		default:
		}
		// The first round runs unpaced, so the eviction always has its own
		// batch to read, report and release; every round after it waits for
		// the load to write another round's limit of bytes.
		if round > 0 {
			if w := j.Stats().Counters.WrittenBytes; w-written >= evictLimit {
				written = w
			} else {
				<-poll.C
				continue
			}
		}
		if _, werr := h.WriteAt(ctx, id, off, make([]byte, evictWrite), 0); werr != nil && !errors.Is(werr, journal.ErrNoSpace) && !errors.Is(werr, journal.ErrClosed) {
			errs <- fmt.Errorf("write: %w", werr)
		}
		off = (off + evictWrite) % (evictLimit * 8)
		if round%repackEvery == 0 {
			if _, err := j.Repack(ctx, journaltest.SegmentCap, journal.RepackScope{}); err != nil && !errors.Is(err, journal.ErrClosed) {
				errs <- fmt.Errorf("repack: %w", err)
			}
		}
		var offered []journal.Extent
		err := h.Offload(ctx, id, through, evictLimit, 0, func(_ context.Context, o journal.Offer, report func([]journal.Extent) error) error {
			for _, d := range o.Dirty {
				offered = append(offered, d.Extent)
				buf := make([]byte, d.Extent.Len)
				if _, err := o.Offered.ReadAt(buf, d.Extent.Off); err != nil {
					return fmt.Errorf("read offered %v: %w", d.Extent, err)
				}
			}
			if len(offered) == 0 {
				return nil
			}
			return report(offered)
		})
		if err == nil {
			if rerr := h.Release(ctx, id, offered); rerr != nil {
				relErr = rerr
				if !errors.Is(rerr, journal.ErrNoSpace) && !errors.Is(rerr, journal.ErrClosed) {
					errs <- fmt.Errorf("release: %w", rerr)
				}
			} else {
				for _, e := range offered {
					releasedBytes += e.Len
				}
			}
		} else {
			offErr = err
			if !errors.Is(err, journal.ErrNoSpace) && !errors.Is(err, journal.ErrClosed) {
				errs <- fmt.Errorf("offload: %w", err)
			}
		}
		round++
	}
}

// jbEvictorStart starts jbEvictor on id and answers the func that stops it,
// logs the loop's own count of rounds and released bytes, and reports its
// errors, which the caller defers so the loop runs beside the whole timed
// region. The stop closes done and then WAITS for the loop's goroutine to
// exit before it closes and drains errs: a round already past done's check
// can still send what it met, and closing errs ahead of that exit would
// have the send land on a closed channel while the round keeps using a
// journal the timed region is otherwise done with.
func jbEvictorStart(b *testing.B, j *journal.Journal, h *journal.Handle, id journal.FileID, repackEvery int) (stop func()) {
	b.Helper()

	done, errs := make(chan struct{}), make(chan error, 16)
	notes := make(chan string, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		jbEvictor(j, h, id, done, repackEvery, errs, notes)
	}()
	return func() {
		close(done)
		<-exited
		close(errs)
		for err := range errs {
			b.Errorf("bench: the eviction loop: %v", err)
		}
		// The loop's goroutine answered its exit above, so its note is
		// already sent; the wait below is a backstop only.
		select {
		case note := <-notes:
			b.Logf("bench: the eviction loop stopped: %s", note)
		case <-time.After(2 * time.Second):
			b.Logf("bench: the eviction loop never answered its stop")
		}
	}
}

// BenchmarkJ5_ReclaimUnderLoad is J1's burst with reclamation running beside
// it: one eviction loop appending, reading, reporting and releasing its own
// file's content and a repack pass every few rounds, over the same one-stream
// journal the burst writes to. The row's figure is the burst's own
// p99-write-µs, read beside the J1 row of the same block: the target is
// J1's p99 at most 1.5× J1 alone, judged with benchstat over the two rows of
// the same run.
func BenchmarkJ5_ReclaimUnderLoad(b *testing.B) {
	sc := jbSizes(b)
	for _, blk := range jbBlocks {
		if !slices.Contains(sc.blocks, blk.name) {
			continue
		}
		b.Run(blk.name, func(b *testing.B) {
			_, j, sink := jbOpenFull(b, 1, 0)
			stop := jbEvictorStart(b, j, sink.h, journaltest.File(jbWriters), 4)
			defer stop()
			jbBurst(b, sink, jbSpec{writers: jbWriters, block: blk.bytes, span: sc.burstStreamed / jbWriters})
		})
	}
}

// BenchmarkJ8_RepackAmplification is the eviction-heavy cage: J1's 4 KiB
// sequential burst against a capacity a fraction of what the run writes,
// while the eviction loop reads, reports and releases the very files the
// writers are streaming to — the engine's continuous offload — and a repack
// pass runs every few rounds. The row reports the cage's repack write
// amplification, RepackedBytes per ReleasedBytes, beside J1's own p99 and
// throughputs: RFC 1 §7.1's ponytail names this figure the gate for freeing
// whole records at release, and its first measured result decides.
//
// decision: the cage sits at twenty segments at either scale, above the
// journal's own footprint of about five segments — three spares and the
// reserve beside the opening active segment — plus the seating a rolled
// write or a repack pass needs, so its live-content room is about fifteen
// segments and a run's counts at the full sizes write past it; the eviction
// loop's release refusals are dropped rather than retried, so the row
// measures the amplification of a journal the eviction is keeping up with
// rather than wedging at its limit: an eviction that cannot keep up parks
// the writers on the pool, a shape the J1 rows time. Shrink the cage when a
// workload that wedges needs its own amplification figure.
func BenchmarkJ8_RepackAmplification(b *testing.B) {
	cage := int64(20 * journaltest.SegmentCap)
	_, j, sink := jbOpenFull(b, 1, cage)
	sc := jbSizes(b)
	before := j.Stats()
	stop := jbEvictorStart(b, j, sink.h, journaltest.File(jbWriters), 4)
	jbBurst(b, sink, jbSpec{writers: jbWriters, block: 4 << 10, span: sc.burstStreamed / jbWriters})
	stop()
	after := j.Stats()
	if released := after.Counters.ReleasedBytes - before.Counters.ReleasedBytes; released > 0 {
		b.ReportMetric(float64(after.Counters.RepackedBytes-before.Counters.RepackedBytes)/float64(released), "repacked-per-released")
		b.ReportMetric(float64(released)/float64(b.N), "released-bytes/iter")
	} else {
		b.Errorf("bench: the cage released nothing over %d iterations of %d writers' bursts", b.N, jbWriters)
	}
}

// BenchmarkJ7_Reseed times the reseed on real marks after a reopen: a journal
// built of a whole-file write of 4 KiB extents, once per decade of RFC 28
// §4.3's ladder, closed, reopened in the same open the production start
// makes, and every entry its index holds marked offloaded one call per
// entry. The row's figure is the journal-side ns per extent, read against the
// proposed 1 µs; the reopen's own index build is untimed, as the reseed's
// marks are.
//
// decision: the entries are the reopen's own answer, whose merge the fold
// decides, so the figure times the calls over exactly what the index holds —
// the shape a restarted engine reseeds — never against the written extent
// count. Overturned by an engine reseed that walks its own content list.
func BenchmarkJ7_Reseed(b *testing.B) {
	ladder := []int{10_000, 100_000, 1_000_000, 10_000_000}
	if os.Getenv(benchScaleEnv) == "small" {
		ladder = ladder[:2]
	}
	for _, extents := range ladder {
		b.Run(fmt.Sprintf("extents=1e%d", jbDecades(extents)), func(b *testing.B) {
			b.ReportAllocs()
			dir, j, sink := jbOpenFull(b, 1, 0)
			id := journaltest.File(0)
			p := make([]byte, 4096)
			for off := int64(0); off < int64(extents)*4096; off += int64(len(p)) {
				if _, _, err := jbWriteWait(b.Context(), sink.pool, sink.h, id, off, p); err != nil {
					b.Fatalf("bench: write at %d: %v", off, err)
				}
			}
			if _, err := sink.h.Sync(b.Context(), id); err != nil {
				b.Fatalf("bench: sync: %v", err)
			}
			if err := sink.h.Close(); err != nil {
				b.Fatalf("bench: share close: %v", err)
			}
			if err := j.Close(); err != nil {
				b.Fatalf("bench: close before the reopen: %v", err)
			}
			j, err := jbReopenReseed(b, dir)
			if err != nil {
				b.Fatal(err)
			}
			h, err := j.Share(journaltest.Tag(0), 0, journal.Version{})
			if err != nil {
				b.Fatalf("bench: share: %v", err)
			}
			b.Cleanup(func() { _ = h.Close() })
			es, err := j.Inspect().File(id)
			if err != nil {
				b.Fatalf("bench: inspect: %v", err)
			}
			var held int
			for _, e := range es {
				if e.Kind == journal.EntryHeld {
					held++
				}
			}
			if held == 0 {
				b.Fatalf("bench: the reopened journal holds no entry content for the file, of %d entries", len(es))
			}
			newest := journal.Version{Counter: 1 << 62}
			b.SetBytes(int64(held) * 4096)
			b.ResetTimer()
			for range b.N {
				for _, e := range es {
					if e.Kind != journal.EntryHeld {
						continue
					}
					if merr := h.MarkOffloaded(b.Context(), id, []journal.Extent{e.Extent}, journal.Version{}, newest); merr != nil {
						b.Fatalf("bench: mark %+v: %v", e.Extent, merr)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(int64(b.N)*int64(held)), "ns/reseeded-extent")
		})
	}
}

// jbReopenReseed opens the closed journal of dir the way the production open
// does, answering the reopened journal, and prints the box lines a row's
// figures are recorded with.
func jbReopenReseed(b *testing.B, dir string) (*journal.Journal, error) {
	b.Helper()

	jbPrintBox(b, dir)
	id, _, ferr := journal.ReadFormat(b.Context(), dir)
	if ferr != nil {
		return nil, ferr
	}
	j, oerr := journal.Open(b.Context(), dir, journal.Version{}, id, nil, journal.WithClock(jbClock{origin: time.Now()}))
	if oerr != nil {
		return nil, oerr
	}
	b.Cleanup(func() { _ = j.Close() })
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		return nil, err
	}
	return j, nil
}
