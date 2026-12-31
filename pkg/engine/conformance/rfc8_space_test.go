//go:build engine_offload

package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The local-space and isolation rows of RFC 8 §15.2: eviction on occupancy,
// the refusal loop, repack's reserve, the pacing law, a removal during the
// reconcile, and cold reads on one share against another's latency.

const (
	// fileSize is the bytes of each file the rows fill the journal with.
	fileSize = 4 * mebi
	// pacingTolerance is the pacing law's allowed error, a fraction of the
	// delay it predicts (RFC 8 §15.2).
	pacingTolerance = 0.1
	// paceStep is how far the test clock moves each time a paced write is
	// found still waiting.
	paceStep = 100 * time.Millisecond
	// rowJournalMax and rowSegmentCap are the journal maximum, and the
	// segment cap under it, the rows that fill the journal run with, so it
	// fills and its engine evicts and repacks on occupancy: the journal's own
	// fixture maximum, 64 segments of 1 MiB.
	rowJournalMax = 64 * mebi
	rowSegmentCap = mebi
	// recordSlack bounds the journal bytes a page's record takes beyond the
	// page; a record's header is far below a page.
	recordSlack = pageSize
	// noRepackThreshold is a repack threshold no row's unreclaimed bytes reach.
	noRepackThreshold = 0.99
	// samples is the operations each latency measurement times.
	samples = 200
)

// §10 occupancy triggers eviction: a journal at its maximum with filled,
// offloaded content and nothing dirty or released evicts and accepts a
// write. An engine triggering on dirty plus unreclaimed bytes sees no
// pressure, and the write is refused.
func TestRFC8B_OccupancyTriggersEviction(t *testing.T) {
	f := offloadFixture(t, atRowMax())
	fillWithFilled(t, f)
	st := journalOf(t, f)
	if st.DirtyBytes != 0 || st.UnreclaimedBytes != 0 {
		t.Fatalf("the full journal holds %d dirty and %d unreclaimed bytes; the row needs neither", st.DirtyBytes, st.UnreclaimedBytes)
	}
	evicted := f.E.Stats().EvictedBytes

	_, id := f.File("new")
	if err := boundedWrite(t, f, f.Share.ID, id, 0, pattern(fileSize, 300)); err != nil {
		t.Errorf("a write into the journal full of filled, offloaded content: %v, want it accepted once eviction makes room", err)
	}
	if got := f.E.Stats().EvictedBytes; got <= evicted {
		t.Errorf("engine_evicted_bytes_total is %d after the write, want above %d: eviction did not start", got, evicted)
	}
}

// §10.2 refusal loop: a write at capacity succeeds after the engine evicts
// and repacks, both with offloaded content spread over every segment and with
// dirty content and the remote available. An engine that evicts without
// repacking frees nothing.
func TestRFC8B_RefusalLoop(t *testing.T) {
	t.Run("offloaded content over every segment", func(t *testing.T) {
		f := offloadFixture(t, atRowMax())
		ids := fillInterleaved(t, f)
		ageOut(f)
		offPass(t, f)
		for _, id := range ids {
			if len(f.Offloaded(id)) == 0 {
				t.Fatalf("file %v is not offloaded; the leg needs every segment's content offloaded", id)
			}
		}
		before := f.E.Stats()
		repacked := journalOf(t, f).Counters.RepackedBytes

		_, id := f.File("new")
		if err := boundedWrite(t, f, f.Share.ID, id, 0, pattern(fileSize, 310)); err != nil {
			t.Errorf("a write at capacity over offloaded content: %v, want it accepted after eviction and repack", err)
		}
		if got := f.E.Stats().EvictedBytes; got <= before.EvictedBytes {
			t.Errorf("engine_evicted_bytes_total is %d, want above %d", got, before.EvictedBytes)
		}
		if got := journalOf(t, f).Counters.RepackedBytes; got <= repacked {
			t.Errorf("the journal repacked %d bytes, want above %d: eviction alone frees no segment", got, repacked)
		}
	})

	t.Run("dirty content with the remote available", func(t *testing.T) {
		f := offloadFixture(t, atRowMax())
		fillInterleaved(t, f)
		ageOut(f)
		before := f.E.Stats()

		repacked := journalOf(t, f).Counters.RepackedBytes
		_, id := f.File("new")
		written := make(chan error, 1)
		go func() { written <- boundedWrite(t, f, f.Share.ID, id, 0, pattern(fileSize, 320)) }()
		offPass(t, f)
		if err := recv(t, written, "the write at capacity"); err != nil {
			t.Errorf("a write at capacity over dirty content: %v, want it accepted after offload, eviction and repack", err)
		}
		after := f.E.Stats()
		if after.OffloadPasses["done"] <= before.OffloadPasses["done"] {
			t.Errorf("engine_offload_passes_total{result=done} is %d, want above %d", after.OffloadPasses["done"], before.OffloadPasses["done"])
		}
		if after.EvictedBytes <= before.EvictedBytes {
			t.Errorf("engine_evicted_bytes_total is %d, want above %d", after.EvictedBytes, before.EvictedBytes)
		}
		if got := journalOf(t, f).Counters.RepackedBytes; got <= repacked {
			t.Errorf("the journal repacked %d bytes, want above %d: eviction alone frees no segment", got, repacked)
		}
	})
}

// §10.3 repack reserve: with one share at its limit with dirty bytes and
// another's segments holding only released bytes, repack of those segments
// proceeds and frees space for a third share's writes. A repack that
// reserves against its share's limit is refused.
func TestRFC8B_RepackReserveOverReleasedSegments(t *testing.T) {
	// No repack is due in the background, so the one the third share's write
	// needs is the only repack the row can see. RFC 8 §10.3 has the engine
	// request one when the journal is at capacity; one that repacks near
	// capacity is correct too, and the epic building repack checks that edge
	// when it turns this row green.
	quiet := enginetest.Settings
	quiet.RepackThreshold = noRepackThreshold
	f := offloadFixture(t, atRowMax(), enginetest.WithEngineSettings(quiet))
	ctx := bounded(t)
	max := rowMax(t, f)

	f.Second.Limit = max / 2
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind the second share at half the journal: %v", err)
	}
	up := remoteDown(t, f.Remote())
	full := secondOf(t, f, "full")
	if _, err := fillUntilRefused(t, f, f.Second.ID, full, 0); !errors.Is(err, vfserr.ErrDelay) {
		t.Fatalf("filling the second share with the remote down: %v, want it refused retry-later at its limit", err)
	}
	up()

	var released []entity.FileID
	for i := int64(0); i*fileSize < max/2-fileSize; i++ {
		_, id := f.File("released" + string(rune('a'+i)))
		offWrite(t, f, id, 0, pattern(fileSize, 330+uint64(i)))
		released = append(released, id)
	}
	ageOut(f)
	offPass(t, f)
	for _, id := range released {
		if err := f.Evict(id); err != nil {
			t.Fatalf("Evict %v: %v", id, err)
		}
	}
	// The journal's free bytes filled with dirty bytes the remote cannot take,
	// a page at a time while a page and its record still fit, so only a
	// repack of the released segments makes room for the third share.
	remoteDown(t, f.Remote())
	repacked := journalOf(t, f).Counters.RepackedBytes
	_, filler := f.File("filler")
	page := pattern(pageSize, 335)
	free := func() int64 { st := journalOf(t, f); return st.MaxBytes - st.UsedBytes }
	for off := int64(0); free() >= pageSize+recordSlack; off += pageSize {
		if err := boundedWrite(t, f, f.Share.ID, filler, off, page); err != nil {
			t.Fatalf("filling the journal's free bytes, at %d with %d free: %v", off, free(), err)
		}
	}
	if got := journalOf(t, f).Counters.RepackedBytes; got != repacked {
		t.Fatalf("the journal repacked %d bytes while its free bytes were filled, want none", got-repacked)
	}

	third, root := addThird(t, f)
	_, file := f.FS.Create(t, f.FS.Admin, root, "third", metadata.Regular(0o644))
	if err := boundedWrite(t, f, third.ID, file.ID, 0, pattern(fileSize, 340)); err != nil {
		t.Errorf("a third share's write with the released segments repackable: %v, want accepted", err)
	}
	if got := journalOf(t, f).Counters.RepackedBytes; got <= repacked {
		t.Errorf("the journal repacked %d bytes, want above %d: the released segments were not repacked", got, repacked)
	}
}

// §10.2.1 pacing law: with M, the share's dirty plus unreclaimed bytes, held
// half-way between its soft threshold S, half its limit L, and L, at the
// measured drain rate r, a write of n bytes is delayed n / 2r within 10 %;
// below S it is not delayed. The delay is read from engine_pacing_seconds,
// which records the delay the law computed, not the time the write waited on
// the fixture's test clock, so the clock's paceStep advances cannot move it
// past the tolerance; the write's wait is advanced on that clock, never slept.
func TestRFC8B_PacingLaw(t *testing.T) {
	f := offloadFixture(t)
	ctx := bounded(t)
	const limit, n = 32 * mebi, mebi

	f.Second.Limit = limit
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind the second share at %d bytes: %v", limit, err)
	}
	// Nothing drains with the remote down, so M stays where the row puts it.
	remoteDown(t, f.Remote())

	_, below := f.File("below")
	paced := f.E.Stats().PacingSeconds
	if err := boundedWrite(t, f, f.Share.ID, below, 0, pattern(n, 350)); err != nil {
		t.Fatalf("a write below the soft threshold: %v", err)
	}
	if got := f.E.Stats().PacingSeconds; got.Total != paced.Total {
		t.Errorf("a write below the soft threshold was delayed %v, want 0", got.Total-paced.Total)
	}

	id := secondOf(t, f, "paced")
	for off := int64(0); off < limit*3/4; off += n {
		if err := pacedWrite(t, f, f.Second.ID, id, off, pattern(n, 360)); err != nil {
			t.Fatalf("filling the share to three quarters of its limit, at %d: %v", off, err)
		}
	}
	r := f.MeasuredDrain()
	before := f.E.Stats().PacingSeconds
	if err := pacedWrite(t, f, f.Second.ID, id, limit*3/4, pattern(n, 361)); err != nil {
		t.Fatalf("the measured write: %v", err)
	}
	got := (f.E.Stats().PacingSeconds.Total - before.Total).Seconds()
	want := float64(n) / (2 * r)
	if math.Abs(got-want) > pacingTolerance*want {
		t.Errorf("a write of %d bytes half-way between S and L at r = %.0f B/s was delayed %.3fs, want %.3fs within %.0f%%", n, r, got, want, 100*pacingTolerance)
	}
}

// §2.3 removal during a reconcile: with a journal reopened owing a reconcile
// over shares S and T and the visit of one of S's files held, removing S
// has Unbind cancel and wait for S's visit and Drop close S's handle only
// after it, no DropOlder runs on a closed handle, and the reconcile finishes
// T's files, calls Reconciled, and journal_unreconciled clears. Drop is called
// once Unbind has returned, so it cannot close the handle during the visit
// Unbind waited for; a DropOlder on a closed handle fails its visit, which
// leaves journal_unreconciled raised, so its clearing is that leg's check.
func TestRFC8B_RemovalDuringAReconcile(t *testing.T) {
	f := enginetest.New(t)
	ctx := bounded(t)
	_, s1 := f.File("s1")
	_, s2 := f.File("s2")
	for _, id := range []entity.FileID{s1, s2} {
		offWrite(t, f, id, 0, []byte("on S"))
	}
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind T: %v", err)
	}
	tf := secondOf(t, f, "t")
	if err := boundedWrite(t, f, f.Second.ID, tf, 0, []byte("on T")); err != nil {
		t.Fatalf("write to T: %v", err)
	}

	entered, release := f.HoldNextVisit(s1)
	f.ReopenOwingReconcile()
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind T after the reopen: %v", err)
	}
	recv(t, entered, "the reconcile's visit of S's file")

	unbound := make(chan error, 1)
	go func() { unbound <- f.E.Unbind(ctx, f.Share.ID, false) }()
	notAnswered(t, unbound, "Unbind S while S's visit is held")
	release()
	if err := recv(t, unbound, "Unbind S"); err != nil {
		t.Fatalf("Unbind S: %v", err)
	}
	if err := f.E.Drop(ctx, f.Share.ID, f.Share.Tag); err != nil {
		t.Errorf("Drop S after its visit ended: %v", err)
	}
	settled(t, "journal_unreconciled clears", func() bool { return !raised(f, "journal_unreconciled") })
	got := make([]byte, len("on T"))
	if _, err := f.E.Read(ctx, f.Second.ID, tf, 0, got); err != nil || !bytes.Equal(got, []byte("on T")) {
		t.Errorf("T's file reads %q, %v after the reconcile, want %q", got, err, "on T")
	}
}

// §1.1 no cross-share slowdown, cold reads: one share saturated with writes
// and cold reads adds no wait on an engine lock to the other share's writes
// and reads. The engine_lock_wait_seconds series records no more contended
// takes while the other share is loaded than in the unloaded baseline.
//
// decision: the row asserts the lock-wait half of RFC 8 §15's check and only
// logs the p99 write and read latencies, as TestRFC8B_NoCrossShareSlowdown
// does and for the same reason: both shares share one device journal and
// the host's CPU, so a wall-clock bound measures the host, not a cross-share
// point. The ceiling is the areas the engine instruments. Assert latency
// when the row can run each share on its own journal.
func TestRFC8B_NoCrossShareSlowdownColdReads(t *testing.T) {
	const loaders = 4
	f := enginetest.New(t, enginetest.WithSpares(loaders+1+2), enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer())
	ctx := bounded(t)
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind the loaded share: %v", err)
	}
	cold := make([]entity.FileID, loaders)
	for i := range cold {
		cold[i] = secondOf(t, f, "cold"+string(rune('a'+i)))
		if err := boundedWrite(t, f, f.Second.ID, cold[i], 0, pattern(mebi, 370+uint64(i))); err != nil {
			t.Fatalf("write the loaded share's cold file: %v", err)
		}
	}
	ageOut(f)
	if err := f.RunPass(ctx, f.Second.ID); err != nil {
		t.Fatalf("offload the loaded share: %v", err)
	}
	_, warm := f.File("warm")
	offWrite(t, f, warm, 0, pattern(samples*pageSize, 380))

	baseW, baseR, baseWaits := latencies(t, f, warm)
	gets := countGets(t, f.Remote())
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i, id := range cold {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, buf := pattern(pageSize, 390+uint64(i)), make([]byte, mebi)
			for k := 0; ; k++ {
				select {
				case <-stop:
					return
				default:
				}
				// Evicted each round, so every read of the file is cold.
				if err := f.EvictOn(f.Second.Tag, id); err != nil {
					t.Errorf("evict a loaded share's file: %v", err)
					return
				}
				if _, err := f.E.Read(ctx, f.Second.ID, id, 0, buf); err != nil {
					t.Errorf("a loading cold read: %v", err)
					return
				}
				if _, err := f.E.Write(ctx, f.Second.ID, id, mebi+int64(k%256)*pageSize, p, engine.WriteOpts{Done: func() {}}); err != nil {
					t.Errorf("a loading write: %v", err)
					return
				}
			}
		}()
	}
	loadW, loadR, loadWaits := latencies(t, f, warm)
	close(stop)
	wg.Wait()

	if gets.Load() == 0 {
		t.Error("the loaded share's reads issued no get: they were not cold")
	}
	if loadWaits.Count > baseWaits.Count {
		t.Errorf("file_state lock waits under the other share's writes and cold reads: %d contended takes, want at most the baseline's %d", loadWaits.Count, baseWaits.Count)
	}
	t.Logf("p99 write latency %v loaded, %v baseline; p99 read latency %v loaded, %v baseline", p99Of(loadW), p99Of(baseW), p99Of(loadR), p99Of(baseR))
}

// evictByFilling writes filler a file's worth at a time until evicted
// holds. A write refused for the journal's capacity, with the journal within
// a write of its maximum and others reporting every other evictable file gone,
// is the point at which only the target's eviction can make room: full, when
// not nil, is called then, and the target evicted before it is an error. A
// write that fails any other way is answered as its error.
func evictByFilling(ctx context.Context, t *testing.T, f *enginetest.Fixture, filler entity.FileID, evicted, others func() bool, full func()) error {
	t.Helper()
	p := pattern(fileSize, 140)
	signalled := false
	for off := int64(0); ; {
		if evicted() {
			if full != nil && !signalled {
				return errors.New("the target was evicted before the journal was full with only it left")
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := boundedWrite(t, f, f.Share.ID, filler, off, p)
		if err == nil {
			off += fileSize
			continue
		}
		if !delayed(err, vfserr.DelayCapacity) {
			return fmt.Errorf("a fill write at %d: %w", off, err)
		}
		if st := f.E.Stats().Journals[f.Dir].Stats; full != nil && !signalled && st != nil && st.UsedBytes+fileSize > st.MaxBytes && others() {
			signalled = true
			full()
		}
		time.Sleep(10 * time.Millisecond) // the refusal is relieved by eviction, which the engine runs on its own
	}
}

// atRowMax runs a row at rowJournalMax over rowSegmentCap.
func atRowMax() enginetest.Option { return enginetest.WithJournalMax(rowJournalMax, rowSegmentCap) }

// rowMax is the running journal's maximum, failing the row unless it is the
// rowJournalMax atRowMax set.
func rowMax(t *testing.T, f *enginetest.Fixture) int64 {
	t.Helper()
	if got := journalMax(t, f); got != rowJournalMax {
		t.Fatalf("the journal's maximum is %d, want the row's %d", got, rowJournalMax)
	}
	return rowJournalMax
}

// journalOf is the journal's own snapshot of the fixture's device.
func journalOf(t *testing.T, f *enginetest.Fixture) journal.Stats {
	t.Helper()
	st := f.E.Stats().Journals[f.Dir].Stats
	if st == nil {
		t.Fatal("no journal is open on the fixture's device")
	}
	return *st
}

// fillWithFilled fills the journal to its maximum with filled, offloaded
// content: each file written, offloaded, evicted, and read back cold, so its
// extents are installed by the fill.
func fillWithFilled(t *testing.T, f *enginetest.Fixture) {
	t.Helper()
	max := rowMax(t, f)
	var ids []entity.FileID
	for i := uint64(0); int64(len(ids)+1)*fileSize <= max; i++ {
		_, id := f.File("filled" + string(rune('a'+i)))
		offWrite(t, f, id, 0, pattern(fileSize, 400+i))
		ageOut(f)
		offPass(t, f)
		evictMarked(t, f, id, fileSize)
		ids = append(ids, id)
	}
	for _, id := range ids {
		offRead(t, f, id, 0, fileSize)
	}
}

// fillInterleaved writes files a page at a time in turn until the journal
// refuses, so every segment holds pages of every file, and answers them.
func fillInterleaved(t *testing.T, f *enginetest.Fixture) []entity.FileID {
	t.Helper()
	const files = 8
	ids := make([]entity.FileID, files)
	for i := range ids {
		_, ids[i] = f.File("interleaved" + string(rune('a'+i)))
	}
	p := pattern(pageSize, 410)
	for off := int64(0); ; off += pageSize {
		for _, id := range ids {
			if err := boundedWrite(t, f, f.Share.ID, id, off, p); err != nil {
				return ids
			}
		}
	}
}

// addThird adds a third share to the fixture's store, bound with no limit,
// and answers it and its root.
func addThird(t *testing.T, f *enginetest.Fixture) (engine.Share, entity.Handle) {
	t.Helper()
	ctx := bounded(t)
	s := enginetest.AddShare(t, f.FS.Store, "third", 0)
	s.Namespace = f.Share.Namespace
	if _, err := f.FS.Store.ControlPlane().SetGrant(ctx, entity.ShareGrant{Share: s.ID, Principal: f.FS.Admin.Principal, Access: entity.AccessAdmin}, 0); err != nil {
		t.Fatalf("grant on the third share: %v", err)
	}
	if err := f.E.Bind(ctx, s); err != nil {
		t.Fatalf("Bind the third share: %v", err)
	}
	root, _, err := f.FS.Store.Files().Root(ctx, f.FS.Admin, s.ID)
	if err != nil {
		t.Fatalf("the third share's root: %v", err)
	}
	return s, root
}

// pacedWrite writes p at off of file id of share s, moving the test clock
// while the write waits out its pacing delay, which runs on that clock.
func pacedWrite(t *testing.T, f *enginetest.Fixture, s entity.ShareID, id entity.FileID, off int64, p []byte) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- boundedWrite(t, f, s, id, off, p) }()
	for deadline := time.Now().Add(backstop); time.Now().Before(deadline); {
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Millisecond):
			f.Clock.Advance(paceStep)
		}
	}
	t.Fatalf("a paced write of %d bytes at %d: not answered within %v", len(p), off, backstop)
	return nil
}

// latencies times samples writes and samples reads of a page of file id on
// the fixture's share, and answers them with the file_state lock waits the
// engine recorded meanwhile.
func latencies(t *testing.T, f *enginetest.Fixture, id entity.FileID) (writes, reads []time.Duration, waits engine.Series) {
	t.Helper()
	p, buf := pattern(pageSize, 430), make([]byte, pageSize)
	before := f.E.Stats().FileStateLockWaits
	for i := range int64(samples) {
		start := time.Now()
		offWrite(t, f, id, i*pageSize, p)
		writes = append(writes, time.Since(start))
		start = time.Now()
		if _, err := f.E.Read(bounded(t), f.Share.ID, id, i*pageSize, buf); err != nil {
			t.Fatalf("a measured read: %v", err)
		}
		reads = append(reads, time.Since(start))
	}
	after := f.E.Stats().FileStateLockWaits
	return writes, reads, engine.Series{Count: after.Count - before.Count, Total: after.Total - before.Total}
}

// p99Of is the 99th percentile of ds.
func p99Of(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[len(s)*99/100]
}
