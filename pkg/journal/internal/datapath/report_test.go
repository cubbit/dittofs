package datapath

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// spanNote is one span the recording tracer saw: the op, the attributes it
// opened with, and the error its end was called with.
type spanNote struct {
	op    core.SpanOp
	attrs map[string]slog.Value
	err   error
}

// recordSpans returns a Tracer that records every span it opens, safe for
// concurrent use.
func recordSpans() (core.Tracer, *sync.Mutex, *[]spanNote) {
	var mu sync.Mutex
	notes := []spanNote{}
	return func(ctx context.Context, op core.SpanOp, attrs ...slog.Attr) (context.Context, func(err error)) {
		note := spanNote{op: op, attrs: map[string]slog.Value{}}
		for _, a := range attrs {
			note.attrs[a.Key] = a.Value
		}
		return ctx, func(err error) {
			mu.Lock()
			defer mu.Unlock()
			note.err = err
			notes = append(notes, note)
		}
	}, &mu, &notes
}

// offerOf wraps a served slice in the offer file the intersection reads,
// start-sorted with its coverage built, as the assembly leaves it.
func offerOf(served []offerPlacement) *offerFile {
	sorted := slices.Clone(served)
	slices.SortFunc(sorted, func(a, b offerPlacement) int { return cmp.Compare(a.extent.Off, b.extent.Off) })
	return &offerFile{served: sorted, cover: spansOf(sorted)}
}

// reportOffered reports the dirty extents of every offer the call assembled,
// the report a caller that offloaded everything it was offered makes.
func reportOffered(offers []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
	for _, o := range offers {
		var es []core.Extent
		for _, d := range o.Dirty {
			es = append(es, d.Extent)
		}
		if err := report(o.ID, es); err != nil {
			return err
		}
	}
	return nil
}

// TestOffload_ReportBelowHalfTheHeadroomAppendsNoRecord checks the
// below-half rule at the exhausted headroom, the rule's own edge: a report
// still marks the extents — the counter rises, the bits sit set in memory —
// while the offloaded record it would append is dropped rather than refused,
// and nothing is drawn: a crash may lose the bits, the safe direction.
func TestOffload_ReportBelowHalfTheHeadroomAppendsNoRecord(t *testing.T) {
	ctx := context.Background()
	c, s, f := removalAtTheLimit(t)

	const size = 4096
	v, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1)
	if err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync before the drain, so the offer's own sync waits on nothing: %v", err)
	}
	drainHeadroom(t, c, s)
	draws, marked := c.headroom.Draws(), c.Stats().Counters.MarkedBytes

	// The limit bounds the offer to the write this test made, so the report
	// names its extent alone whatever the fixture's warm write left dirty.
	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, size, 0, func(_ context.Context, offers []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		for _, o := range offers {
			if err := report(o.ID, []core.Extent{{Off: 0, Len: size}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("the offload whose marks the exhausted headroom draws nothing for: %v", err)
	}

	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("headroom_draws = %d after a report below half the headroom, want %d: no offloaded record drew", got, draws)
	}
	if got := c.Stats().Counters.MarkedBytes; got != marked+size {
		t.Fatalf("MarkedBytes = %d after the report, want %d: the bits are set in memory though no record appended", got, marked+size)
	}
	for _, p := range c.index.Held(f) {
		if p.Extent.Off < size && p.Extent.Off+p.Extent.Len > 0 && !p.Offloaded {
			t.Fatalf("held piece %+v below half the headroom is unmarked, want its bit set in memory", p)
		}
	}
}

// TestOffload_RepeatReportDrawsOnce checks the headroom side of the repeat
// guard at the limit, where draws are what a mark costs: a first report of
// the pass draws once for its record, and the repeats after it — the whole
// extent again, an overlapping half, an overlapping pair in one list — draw
// nothing and append nothing, whatever bytes a repeat report names.
func TestOffload_RepeatReportDrawsOnce(t *testing.T) {
	ctx := context.Background()
	c, s, f := removalAtTheLimit(t)

	const size = 4096
	v, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1)
	if err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync, so the pass's own offer has no window to wait on: %v", err)
	}
	draws := c.headroom.Draws()

	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, size, 0, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		if err := report(f, []core.Extent{{Off: 0, Len: size}}); err != nil {
			return err
		}
		between := c.headroom.Draws()
		for _, es := range [][]core.Extent{
			{{Off: 0, Len: size}},
			{{Off: size / 2, Len: size / 2}},
			{{Off: 0, Len: size}, {Off: size / 4, Len: size}},
		} {
			if err := report(f, es); err != nil {
				return err
			}
		}
		if got := c.headroom.Draws(); got != between {
			t.Errorf("the repeat reports drew %d headroom records, want 0: no mark was left to move", got-between)
		}
		return nil
	}); err != nil {
		t.Fatalf("the offload that reports and repeats itself: %v", err)
	}
	if got := c.headroom.Draws() - draws; got != 1 {
		t.Fatalf("the pass drew %d headroom records, want 1: the marking report's own alone", got)
	}
}

// TestOffload_ReportOnAReadOnlyJournalMarksInMemory checks the read-only half
// of the marking: offload goes on uploading over a read-only journal, and its
// report sets the bits in memory only — no refusal, no record, no draw.
func TestOffload_ReportOnAReadOnlyJournalMarksInMemory(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	const size = 4096
	if _, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1); err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync before the journal turned read-only: %v", err)
	}

	// The EROFS turn of TestCore_EROFSTurnsJournalReadOnly: every segment
	// create the pool's refill makes fails, so the next spare-taking write
	// turns the journal read-only. The refusal that carries it is either the
	// spare limit's, before the EROFS is met, or the read-only one itself.
	awaitSettledSpares(t, c, 2*testStreams)
	if err := seam.Schedule(kit.Failing(kit.OpCreate, "*", 0, syscall.EROFS)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	hold := make([]byte, 4*testSegmentCap+roomAfter(0))
	_, err := c.WriteAt(ctx, s, testFile(2), 0, hold, 1)
	if err != nil && !errors.Is(err, core.ErrJournalReadOnly) {
		var ns *core.NoSpaceError
		if !errors.As(err, &ns) || ns.Limit != core.LimitSpare {
			t.Fatalf("the write that turns the journal read-only: %v", err)
		}
	}
	waitIn(t, 30e9, "the journal to turn read-only", func() bool {
		return c.Durability().Admit() != nil
	})
	draws, marked := c.headroom.Draws(), c.Stats().Counters.MarkedBytes

	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: core.Version{Counter: 1}}}, 0, 0, func(_ context.Context, offers []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		return reportOffered(offers, report)
	}); err != nil {
		t.Fatalf("the offload over the read-only journal: %v", err)
	}

	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("headroom_draws = %d after a report on a read-only journal, want %d: no record was drawn", got, draws)
	}
	if got := c.Stats().Counters.MarkedBytes; got != marked+size {
		t.Fatalf("MarkedBytes = %d after the report, want %d: the bits are set in memory only", got, marked+size)
	}
	for _, pl := range c.index.Held(f) {
		if pl.Extent.Off < size && pl.Extent.Off+pl.Extent.Len > 0 && !pl.Offloaded {
			t.Fatalf("held piece %+v on the read-only journal is unmarked, want its bit set in memory", pl)
		}
	}
}

// TestOffload_PassCarriesASpan checks that every offload pass the caller asks
// for ends with one offload_pass span naming the files it offered, the bytes
// it offered and the bytes its reports marked, ending with the pass's own
// error — whatever the callback returned.
func TestOffload_PassCarriesASpan(t *testing.T) {
	ctx := context.Background()
	tracer, mu, notes := recordSpans()
	c, _ := newTestCore(t, func(o *coreOptions) { o.tracer = tracer })
	s := mustShare(t, c, 1)
	f := testFile(1)
	const size = 4096
	if _, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1); err != nil {
		t.Fatalf("the dirty write: %v", err)
	}

	own := errors.New("the ninth block failed")
	err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: core.Version{Counter: 1}}}, 0, 0, func(_ context.Context, offers []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		if err := reportOffered(offers, report); err != nil {
			return err
		}
		return own
	})
	if err == nil || !errors.Is(err, own) {
		t.Fatalf("the offload returned %v, want the callback's own error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var passed []spanNote
	for _, n := range *notes {
		if n.op == core.SpanOffloadPass {
			passed = append(passed, n)
		}
	}
	if len(passed) != 1 {
		t.Fatalf("the pass opened %d offload_pass spans, want exactly one", len(passed))
	}
	n := passed[0]
	if n.err == nil || !errors.Is(n.err, own) {
		t.Errorf("the span ended with %v, want the callback's own error", n.err)
	}
	if got := n.attrs["files"]; got.Int64() != 1 {
		t.Errorf("the span's files attribute is %v, want 1", got)
	}
	if got := n.attrs["offered_bytes"]; got.Int64() != size {
		t.Errorf("the span's offered_bytes attribute is %v, want %d", got, size)
	}
	if got := n.attrs["marked_bytes"]; got.Int64() != size {
		t.Errorf("the span's marked_bytes attribute is %v, want %d, got %v", got, size, got)
	}
}

// TestOffload_IntersectedNeverScansTheOffer is the report-cost side of the
// intersection: over an offer of 150,000 placements — the RFC §3.3 example's
// file — a report of a few extents finds its own and only its own, from
// whichever side of the offer they lie, its answer is exact at the piece
// level including a report that straddles pieces forward and backward, and
// the placements it read stay fenced: the binary search plus its own pieces,
// never the offer's others, however many a repeated or overlapping report
// names.
func TestOffload_IntersectedNeverScansTheOffer(t *testing.T) {
	const n = 150_000
	const piece = 4096
	served := make([]offerPlacement, n)
	for i := range n {
		served[i] = offerPlacement{
			extent:  core.Extent{Off: int64(i) * piece, Len: piece},
			version: core.Version{Counter: uint64(i + 1)},
			dirty:   true,
		}
	}

	// Four extents of a middle block, reported alone with the report's own
	// edges inside pieces: the marks answer exactly the pieces it covers,
	// cut at its edges, at their own versions.
	at := int64(97*4*piece) + piece/2
	got, visited, err := intersected(offerOf(served), []core.Extent{{Off: at, Len: 4 * piece}})
	if err != nil {
		t.Fatalf("a report of four extents of a 150,000-placement offer: %v", err)
	}
	// The fence counts both halves of the cost: every interval the search
	// probes — one descent over 150,000, at most its log2 rounded up, 18 —
	// and every placement the walk reads, no more than the report's own
	// pieces and the one their end sits in: five. A linear search for the
	// first interval probes the 388 before it, and a walk from the start
	// reads them.
	if visited > 18+5 {
		t.Fatalf("the report of one block probed and read %d of the offer's 150,000 placements, want at most the search's descent plus its own five", visited)
	}
	want := []reportMark{
		{e: core.Extent{Off: at, Len: piece / 2}, v: core.Version{Counter: uint64(at/piece + 1)}},
	}
	for i := at/piece + 1; i < (at+4*piece)/piece; i++ {
		want = append(want, reportMark{
			e: core.Extent{Off: i * piece, Len: piece},
			v: core.Version{Counter: uint64(i + 1)},
		})
	}
	last := at + 4*piece
	want = append(want, reportMark{
		e: core.Extent{Off: (last / piece) * piece, Len: last - (last/piece)*piece},
		v: core.Version{Counter: uint64(last/piece + 1)},
	})
	if !slices.Equal(got, want) {
		t.Fatalf("the four reported extents marked %+v, want %+v", got, want)
	}

	// A report straddling piece edges backward and forward cuts every piece
	// it touches, joining none.
	got, _, err = intersected(offerOf(served), []core.Extent{{Off: 10*piece + 100, Len: 2*piece - 50}})
	if err != nil {
		t.Fatalf("a report straddling three pieces: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("a report straddling three pieces marked %d, want 3: the cut pieces are its own", len(got))
	}

	// A neighbour is touched but never marked, and a report of nothing but
	// neighbours and gaps answers ErrNotOffered.
	neighbour := slices.Clone(served[:10])
	for i := range neighbour {
		neighbour[i].dirty = false
	}
	if got, _, err := intersected(offerOf(neighbour), []core.Extent{{Off: 0, Len: 5 * piece}}); err != nil || got != nil {
		t.Fatalf("a report of neighbours marked %+v with err %v, want nothing and nil", got, err)
	}
	if _, _, err := intersected(offerOf(neighbour), []core.Extent{{Off: 11 * piece, Len: piece}}); !errors.Is(err, core.ErrNotOffered) {
		t.Fatalf("a report past the offer's end = %v, want ErrNotOffered", err)
	}

	// A placement whose record did not verify answers unoffered, alone and
	// beside good placements: no report ever marks it.
	bad := slices.Clone(served[:20])
	bad[7].bad = true
	if got, _, err := intersected(offerOf(bad), []core.Extent{{Off: 7 * piece, Len: piece}}); !errors.Is(err, core.ErrNotOffered) {
		t.Fatalf("a report over only a corrupt record's placement = %+v, %v, want ErrNotOffered", got, err)
	}
	got, _, err = intersected(offerOf(bad), []core.Extent{{Off: 6 * piece, Len: 2 * piece}})
	if err != nil || len(got) != 1 || got[0].e.Off != 6*piece {
		t.Fatalf("a report over a good piece beside a corrupt one marked %+v, %v, want the good one alone", got, err)
	}

	// A widened neighbour overlapping a dirty placement — the one shape the
	// assembly can leave overlapping, guarded here so disjointness is never
	// load-bearing: the walk above the search finds both, the report exact.
	straddled := []offerPlacement{
		{extent: core.Extent{Off: 0, Len: 2 * piece}, version: core.Version{Counter: 1}, dirty: true},
		{extent: core.Extent{Off: piece, Len: piece}, version: core.Version{Counter: 2}}, // a neighbour
		{extent: core.Extent{Off: 3 * piece, Len: piece}, version: core.Version{Counter: 3}, dirty: true},
	}
	gotOverlap, _, err := intersected(offerOf(straddled), []core.Extent{{Off: 0, Len: 4 * piece}})
	if err != nil {
		t.Fatalf("a report over an overlapping neighbour: %v", err)
	}
	wantOverlap := []reportMark{
		{e: core.Extent{Off: 0, Len: 2 * piece}, v: core.Version{Counter: 1}},
		{e: core.Extent{Off: 3 * piece, Len: piece}, v: core.Version{Counter: 3}},
	}
	if !slices.Equal(gotOverlap, wantOverlap) {
		t.Fatalf("a report over an overlapping neighbour marked %+v, want %+v", gotOverlap, wantOverlap)
	}
}

// TestOffload_ReportMarksInMemoryWhenTheJournalTurnsMidReport pins the
// in-memory marking across the transition: the journal turns read-only
// between a mark's admission and its append — the report's second extent's
// append meets an EROFS the storage wrap observes — and the report answers
// nil with the pieces marked in memory, as one that arrived after the
// transition does, rather than failing having marked nothing.
func TestOffload_ReportMarksInMemoryWhenTheJournalTurnsMidReport(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	const size = 4096
	two := core.Extent{Off: 0, Len: 2 * size}
	v, err := c.WriteAt(ctx, s, f, 0, make([]byte, 2*size), 1)
	if err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync before the pass, so the offer's own sync waits on nothing: %v", err)
	}

	marked := c.Stats().Counters.MarkedBytes
	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, 0, 0, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		if err := report(f, []core.Extent{{Off: 0, Len: size}}); err != nil {
			return err
		}
		// Everything from here fails with EROFS, and the first write that
		// meets it — the second report's record append — turns the journal
		// read-only before the append returns.
		if err := seam.Schedule(kit.Failing(kit.OpWrite, "*", 0, syscall.EROFS)); err != nil {
			return err
		}
		if err := report(f, []core.Extent{{Off: size, Len: size}}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("the offload whose journal turned read-only mid-report: %v", err)
	}

	if c.Durability().Admit() == nil {
		t.Fatal("the journal did not turn read-only: the fault schedule met no write")
	}
	if got := c.Stats().Counters.MarkedBytes; got != marked+2*size {
		t.Fatalf("MarkedBytes = %d after the report, want +%d: both pieces marked in memory, the second over the read-only transition", got, marked+2*size)
	}
	for _, pl := range c.index.Held(f) {
		if pl.Extent.Off < two.Len && pl.Extent.Off+pl.Extent.Len > 0 && !pl.Offloaded {
			t.Fatalf("held piece %+v is unmarked after the mid-report transition, want its bit set in memory", pl)
		}
	}
}

// TestOffload_ReportWhoseAppendFailsMarksNothing pins the failed-append rule
// on an ordinary write failure, as against the read-only paths that mark in
// memory: a report of two touching extents — two records — whose second
// append fails answers that failure and sets no bit, the first record having
// landed with nothing marked, and the next pass offers the extent dirty again.
func TestOffload_ReportWhoseAppendFailsMarksNothing(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	const size = 4096
	v, err := c.WriteAt(ctx, s, f, 0, make([]byte, 2*size), 1)
	if err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync before the pass, so the offer's own sync waits on nothing: %v", err)
	}
	marked := c.Stats().Counters.MarkedBytes

	boom := errors.New("the second record's write failed")
	var reported error
	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, 0, 0, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		// The first record's write passes; the second one's fails.
		if err := seam.Schedule(kit.FailingFrom(kit.OpWrite, "*", 2, 1, boom)); err != nil {
			return err
		}
		reported = report(f, []core.Extent{{Off: 0, Len: size}, {Off: size, Len: size}})
		return nil
	}); err != nil {
		t.Fatalf("the offload whose report's append failed: %v", err)
	}
	if c.ReadOnlyRefusal() != nil {
		t.Fatal("the failed write turned the journal read-only: the leg needs an ordinary failure")
	}
	if !errors.Is(reported, boom) {
		t.Fatalf("the report whose second append failed answered %v, want the write's failure", reported)
	}
	if got := c.Stats().Counters.MarkedBytes; got != marked {
		t.Fatalf("MarkedBytes rose by %d over the failed report, want 0: a failed append marks nothing", got-marked)
	}
	for _, pl := range c.index.Held(f) {
		if pl.Offloaded {
			t.Fatalf("held piece %+v is marked after the failed report, want every bit unset", pl)
		}
	}
	var dirty int64
	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, 0, 0, func(_ context.Context, offers []Offer, _ func(id core.FileID, offloaded []core.Extent) error) error {
		for _, o := range offers {
			for _, d := range o.Dirty {
				dirty += d.Extent.Len
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("the pass after the failed report: %v", err)
	}
	if dirty != 2*size {
		t.Fatalf("the pass after the failed report offered %d dirty bytes, want %d: nothing was marked", dirty, 2*size)
	}
}

// TestOffload_OfferedBytesCountOnlyASyncedOffer pins the counter's point of
// counting: the pass's offered bytes enter offered_bytes only once the
// pre-callback sync has returned — the journal's own promise it handed the
// caller the bytes — so a pass the sync refused counts nothing, its callback
// never seeing a byte.
func TestOffload_OfferedBytesCountOnlyASyncedOffer(t *testing.T) {
	ctx := context.Background()
	c, seam := newTestCore(t)
	s := mustShare(t, c, 2)
	f := testFile(1)
	const size = 4096
	if _, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1); err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	offered := c.Stats().Counters.OfferedBytes
	boom := errors.New("sync boom")
	if err := seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 0, boom)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: core.Version{Counter: 1}}}, 0, 0, func(context.Context, []Offer, func(core.FileID, []core.Extent) error) error {
		t.Fatal("the callback ran over a pass whose sync failed")
		return nil
	}); err == nil || !errors.Is(err, boom) && !errors.Is(err, core.ErrSyncFailed) {
		t.Fatalf("the pass whose sync failed returned %v, want the sync's failure", err)
	}
	if got := c.Stats().Counters.OfferedBytes; got != offered {
		t.Fatalf("OfferedBytes rose by %d over the refused pass, want 0: its bytes never reached a callback", got-offered)
	}
}

// TestOffload_ReportRacingTheCallbacksReturn checks the report rule "once
// fn has returned fails and marks nothing" at the two reports a pass can
// outlive.
// Both legs assert only after the report's own goroutine has answered, so
// neither can pass before its race resolves. Leg 1: a report parked behind
// the file's append domain — a seam-held write of the same file owns it —
// is refused once the domain hands it through, whichever check catches it
// by the ordering, and nothing is marked or drawn. Leg 2, which drives the
// refused-after-landing half on its own: a report parked mid-append at
// fn's return — the release held until OffloadMany itself has returned,
// so the parked append cannot bypass the late check by the hold firing
// early — lands its record, is then refused by the late check, and sets
// no bit. Deleting the late check fails leg 2 alone; deleting the marks
// nothing half fails both.
func TestOffload_ReportRacingTheCallbacksReturn(t *testing.T) {
	ctx := context.Background()

	// Leg 1: refused at the decision point, asserted after the race.
	c, seam := newTestCore(t)
	s := mustShare(t, c, 2)
	f := testFile(1)
	const size = 4096
	v, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1)
	if err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync before the pass: %v", err)
	}
	marked, draws := c.Stats().Counters.MarkedBytes, c.headroom.Draws()

	held := make(chan *kit.Hold)
	inFlight := make(chan struct{})
	answered := make(chan error, 1)
	passOut := make(chan error, 1)
	go func() {
		passOut <- c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, 0, 0, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
			// The hold arms here, past the pass's own sync: the first
			// device write it stops is the held write below.
			hold := seam.Hold(t, kit.OpWrite, "*")
			held <- hold
			written := make(chan error, 1)
			go func() {
				_, werr := c.WriteAt(ctx, s, f, 64<<10, make([]byte, 4096), 1)
				written <- werr
			}()
			<-hold.Reached() // the held write owns the file's append domain

			// The report: past the entry check while the pass still runs,
			// parked behind the held write on the same domain. Its answer
			// arrives on answered, which the leg waits for before it
			// asserts anything.
			go func() { close(inFlight); answered <- report(f, []core.Extent{{Off: 0, Len: size}}) }()
			return nil
		})
	}()
	hold := within(t, held, "leg 1's write hold")
	within(t, inFlight, "leg 1's report start")
	if err := within(t, passOut, "leg 1's pass"); err != nil { // fn returned and ended is set; the report still parks
		t.Fatalf("the pass of leg 1: %v", err)
	}
	hold.Release()
	if got := within(t, answered, "leg 1's parked report"); !errors.Is(got, core.ErrOfferEnded) {
		t.Fatalf("the parked report answered %v, want ErrOfferEnded: the decision point refused it", got)
	}
	if got := c.Stats().Counters.MarkedBytes; got != marked {
		t.Fatalf("MarkedBytes rose by %d over the report the pass outlived, want 0", got-marked)
	}
	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("headroom_draws moved by %d over the same report, want 0", got-draws)
	}

	// Leg 2: mid-append at fn's return, the record completes — the release
	// held until the pass itself returned, so the parked append is past
	// every check ended could fail it on.
	c2, seam2 := newTestCore(t)
	s2 := mustShare(t, c2, 2)
	f2 := testFile(3)
	if _, err := c2.WriteAt(ctx, s2, f2, 0, make([]byte, size), 1); err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c2.Sync(ctx, s2, f2); err != nil {
		t.Fatalf("Sync before the pass: %v", err)
	}
	marked2 := c2.Stats().Counters.MarkedBytes

	held2 := make(chan *kit.Hold)
	passOut2 := make(chan error, 1)
	appendAnswer := make(chan error, 1)
	go func() {
		passOut2 <- c2.OffloadMany(ctx, s2, []Capture{{ID: f2, Through: core.Version{Counter: 1}}}, 0, 0, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
			hold := seam2.Hold(t, kit.OpWrite, "*")
			held2 <- hold
			go func() {
				appendAnswer <- report(f2, []core.Extent{{Off: 0, Len: size}})
			}()
			<-hold.Reached() // the report's record append has parked
			return nil       // fn returns with the report mid-append
		})
	}()
	hold2 := within(t, held2, "leg 2's write hold")
	if err := within(t, passOut2, "leg 2's pass"); err != nil {
		t.Fatalf("the pass whose report was mid-append: %v", err)
	}
	// The pass has returned — ended is set — and only now does the release
	// let the parked append run: its record lands, and the late check the
	// marking opens with refuses the rest, so the report marks nothing and
	// answers the refusal, the landed record following the decision the
	// report loop names.
	hold2.Release()
	if err := within(t, appendAnswer, "leg 2's mid-append report"); !errors.Is(err, core.ErrOfferEnded) {
		t.Fatalf("the mid-append report answered %v, want ErrOfferEnded: the late check refuses it, its landed record the safe direction", err)
	}
	if got := c2.Stats().Counters.MarkedBytes; got != marked2 {
		t.Fatalf("MarkedBytes rose by %d over the mid-append report the pass outlived, want 0: its record landed, its bits set nothing", got-marked2)
	}
}

// parkReport returns the core option that parks the nth offload report (from
// 1) past its entry check and its intersection: reached is closed once that
// report is parked there, and it goes on once release is closed. Every other
// report passes the hook at once.
func parkReport(nth int32, reached, release chan struct{}) func(*coreOptions) {
	var n atomic.Int32
	return func(o *coreOptions) {
		o.afterReportEntry = func() {
			if n.Add(1) == nth {
				close(reached)
				<-release
			}
		}
	}
}

// reportOutlived runs one pass over f whose callback makes the reports first
// names, then starts last on its own goroutine and returns only once that
// report is parked past its entry check — so the report is in flight, past
// every check before the hook, when fn returns. Once the pass has returned
// the report is let go, and its answer is returned.
func reportOutlived(t *testing.T, c *Core, s *Share, capture Capture, widen int64, reached chan struct{}, release func(), first [][]core.Extent, last []core.Extent) error {
	t.Helper()
	f := capture.ID
	answered := make(chan error, 1)
	if err := c.OffloadMany(context.Background(), s, []Capture{capture}, 0, widen, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		for _, es := range first {
			if err := report(f, es); err != nil {
				return err
			}
		}
		go func() { answered <- report(f, last) }()
		select {
		case <-reached:
			return nil
		case <-time.After(watchdog):
			return errors.New("the last report never reached the hook past its entry check")
		}
	}); err != nil {
		t.Fatalf("the pass: %v", err)
	}
	release()
	return within(t, answered, "the report the pass outlived")
}

// TestOffload_RepeatReportTheCallbackOutlivedIsRefused checks the report
// rule "once fn has returned fails" on a report that would mark nothing: a
// repeat of an extent the pass already marked, held past its entry check
// until fn has returned, answers ErrOfferEnded rather than nil, though its
// marks move no byte and it appends nothing.
func TestOffload_RepeatReportTheCallbackOutlivedIsRefused(t *testing.T) {
	ctx := context.Background()
	reached, hold := make(chan struct{}), make(chan struct{})
	c, _ := newTestCore(t, parkReport(2, reached, hold))
	release := releaser(t, hold)
	s := mustShare(t, c, 2)
	f := testFile(1)
	const size = 4096
	v, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1)
	if err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync before the pass: %v", err)
	}
	marked := c.Stats().Counters.MarkedBytes

	whole := []core.Extent{{Off: 0, Len: size}}
	got := reportOutlived(t, c, s, Capture{ID: f, Through: v}, 0, reached, release, [][]core.Extent{whole}, whole)
	if !errors.Is(got, core.ErrOfferEnded) {
		t.Fatalf("the repeat report the pass outlived answered %v, want ErrOfferEnded", got)
	}
	if moved := c.Stats().Counters.MarkedBytes - marked; moved != size {
		t.Fatalf("MarkedBytes rose by %d over the pass, want %d: the first report's alone", moved, size)
	}
}

// TestOffload_NeighbourReportTheCallbackOutlivedIsRefused checks the same
// rule on a report that names only a widened neighbour, which marks nothing
// and returns before the file's append domain: held past its entry check
// until fn has returned, it answers ErrOfferEnded rather than nil.
func TestOffload_NeighbourReportTheCallbackOutlivedIsRefused(t *testing.T) {
	ctx := context.Background()
	reached, hold := make(chan struct{}), make(chan struct{})
	c, _ := newTestCore(t, parkReport(2, reached, hold))
	release := releaser(t, hold)
	s := mustShare(t, c, 2)
	f := testFile(1)
	const size = 4096

	// [0,4K) is written and marked by a first pass, the hook's first report,
	// so it is an offloaded piece the second pass widens to.
	v1, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1)
	if err != nil {
		t.Fatalf("the first write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync of the first write: %v", err)
	}
	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v1}}, 0, 0, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		return report(f, []core.Extent{{Off: 0, Len: size}})
	}); err != nil {
		t.Fatalf("the pass that marks the neighbour: %v", err)
	}

	// [4K,8K) is the second pass's dirty extent, [0,4K) its neighbour.
	v2, err := c.WriteAt(ctx, s, f, size, make([]byte, size), 1)
	if err != nil {
		t.Fatalf("the second write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync of the second write: %v", err)
	}
	got := reportOutlived(t, c, s, Capture{ID: f, Through: v2}, size, reached, release, nil, []core.Extent{{Off: 0, Len: size}})
	if !errors.Is(got, core.ErrOfferEnded) {
		t.Fatalf("the neighbour report the pass outlived answered %v, want ErrOfferEnded", got)
	}
}

// TestOffload_IntersectedWithOverlappingNeighbours walks the placements
// the assembly leaves: dirty extents with widened neighbours overlapping
// them, sorted by their starts, their ends out of step — the dirty piece
// and a neighbour can share a start, and a long piece can run past a
// later neighbour's end. The answer is checked
// against a brute-force oracle over every 1 KiB report in the range, so
// the search cannot land the walk wherever its key says and skip a
// placement a report lies in: a covering report marks every dirty byte.
func TestOffload_IntersectedWithOverlappingNeighbours(t *testing.T) {
	const piece = int64(4096)
	served := []offerPlacement{
		{extent: core.Extent{Off: 0, Len: piece}, version: core.Version{Counter: 1}, dirty: true},
		{extent: core.Extent{Off: 4 * piece, Len: 8 * piece}, version: core.Version{Counter: 6}, dirty: true},
		{extent: core.Extent{Off: piece, Len: 3 * piece}, version: core.Version{Counter: 2}, dirty: true},
		{extent: core.Extent{Off: piece, Len: piece}, version: core.Version{Counter: 3}},
		{extent: core.Extent{Off: 2 * piece, Len: piece}, version: core.Version{Counter: 4}},
		{extent: core.Extent{Off: 3 * piece, Len: piece}, version: core.Version{Counter: 5}},
		{extent: core.Extent{Off: 4 * piece, Len: 2 * piece}, version: core.Version{Counter: 7}},
		{extent: core.Extent{Off: 9 * piece, Len: piece}, version: core.Version{Counter: 8}, dirty: true},
	}
	slices.SortFunc(served, func(a, b offerPlacement) int { return cmp.Compare(a.extent.Off, b.extent.Off) })
	for off := int64(0); off < 12*piece; off += 1024 {
		e := core.Extent{Off: off, Len: 1024}
		marks, _, err := intersected(offerOf(served), []core.Extent{e})
		if err != nil {
			t.Fatalf("a 1 KiB report at %d over the offered range: %v", off, err)
		}
		var marked int64
		for _, m := range marks {
			marked += m.e.Len
		}
		want := int64(0)
		for _, p := range served {
			if !p.dirty {
				continue
			}
			lo, hi := max(e.Off, p.extent.Off), min(e.Off+e.Len, p.extent.Off+p.extent.Len)
			if lo < hi {
				want += hi - lo
			}
		}
		if marked != want {
			t.Fatalf("a 1 KiB report at %d marked %d bytes, want %d: the search skipped a placement the report lies in", off, marked, want)
		}
	}
}

// TestOffload_TouchingMarksCarryTheirOwnRecords pins the record-per-extent
// line: a report naming two extents that merely touch at one version draws
// and appends one record for each — each extent's record is its own, the
// join-after-a-close rule the marking shares with the index's own joins —
// where extents that overlap still merge into the one that covers both.
func TestOffload_TouchingMarksCarryTheirOwnRecords(t *testing.T) {
	ctx := context.Background()
	c, s, f := removalAtTheLimit(t)

	const size = 8192
	v, err := c.WriteAt(ctx, s, f, 0, make([]byte, size), 1)
	if err != nil {
		t.Fatalf("the dirty write: %v", err)
	}
	if _, err := c.Sync(ctx, s, f); err != nil {
		t.Fatalf("Sync so the pass's own offer has no window to wait on: %v", err)
	}
	draws, marked := c.headroom.Draws(), c.Stats().Counters.MarkedBytes

	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, 0, 0, func(_ context.Context, _ []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		// One call naming the two halves of the one placement: the extents
		// touch at 4 KiB and share the version; each must carry its record.
		return report(f, []core.Extent{{Off: 0, Len: 4 * 1024}, {Off: 4 * 1024, Len: 4 * 1024}})
	}); err != nil {
		t.Fatalf("the offload reporting the placement's two halves: %v", err)
	}

	if got := c.headroom.Draws() - draws; got != 2 {
		t.Fatalf("the two touching extents drew %d headroom records, want 2: each extent's record is its own", got)
	}
	if got := c.Stats().Counters.MarkedBytes - marked; got != size {
		t.Fatalf("MarkedBytes rose by %d, want %d: both halves marked", got, size)
	}
}
