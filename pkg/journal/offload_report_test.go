package journal

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestOffload_ReportMarksBlockByBlock is the RFC's sixteen-block example: a
// pass over sixteen extents reports the blocks whose commits landed in the
// order they landed — block 3 before the blocks before it — and the upload
// of a later block then fails. Every extent reported so far stays marked
// while the callback runs, the failure takes back nothing, the unreported
// rest stays dirty for a later call, and the pass's counters name the bytes
// offered and the bytes marked.
func TestOffload_ReportMarksBlockByBlock(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)

	// Sixty-four extents of 4 KiB, one write each — sixteen blocks of four
	// extents, the RFC's sixteen-block pass at a smaller scale — so a
	// report's marks answer block by block.
	const pieces, size = 64, 4 << 10
	whole := Extent{Off: 0, Len: pieces * size}
	var through Version
	for i := range int64(pieces) {
		p := bytes.Repeat([]byte{'a' + byte(i%26)}, size)
		through = offloadWrite(t, h, id, i*size, p)
	}
	before := j.Stats().Counters

	// block b covers [16b, 16b+16) KiB; the callback reports block 3 first,
	// then blocks 4 to 8, and fails on block 9 before reporting it.
	block := func(b int64) Extent { return Extent{Off: b * 4 * size, Len: 4 * size} }
	own := errors.New("block 9's upload failed")
	err = h.Offload(t.Context(), id, through, 0, 0, func(_ context.Context, _ Offer, report func([]Extent) error) error {
		if err := report([]Extent{block(3)}); err != nil {
			return fmt.Errorf("report of block 3: %w", err)
		}
		// Block 3 reported alone is evictable at once: its 16 KiB are
		// marked while the callback still runs and nothing else is.
		if got := markedRanges(t, j, id); !slices.Equal(got, []Extent{block(3)}) {
			return fmt.Errorf("inside the callback the marked ranges are %+v, want block 3 alone", got)
		}
		for b := int64(4); b <= 8; b++ {
			if err := report([]Extent{block(b)}); err != nil {
				return fmt.Errorf("report of block %d: %w", b, err)
			}
		}
		return own
	})
	if err == nil || !errors.Is(err, own) {
		t.Fatalf("the offload that failed on block 9 returned %v, want the callback's own error", err)
	}

	// Everything reported stays marked, whatever fn returned; the rest stays
	// dirty, and a later call offers exactly that rest.
	if got := markedRanges(t, j, id); !slices.Equal(got, []Extent{{Off: 12 * size, Len: 24 * size}}) {
		t.Fatalf("after the failed pass the marked ranges are %+v, want blocks 3 through 8 alone", got)
	}
	s := j.Stats().Counters
	if got, want := s.OfferedBytes-before.OfferedBytes, uint64(whole.Len); got != want {
		t.Fatalf("OfferedBytes rose by %d over the pass, want %d: one pass over the whole file", got, want)
	}
	if got, want := s.MarkedBytes-before.MarkedBytes, uint64(24*size); got != want {
		t.Fatalf("MarkedBytes rose by %d over the pass, want %d: the six reported blocks alone", got, want)
	}

	var rest []OfferedExtent
	if err := h.Offload(t.Context(), id, through, 0, 0, func(_ context.Context, o Offer, _ func([]Extent) error) error {
		rest = o.Dirty
		return nil
	}); err != nil {
		t.Fatalf("the later offload over the unreported rest: %v", err)
	}
	// The rest is [0,48) and [144,256) KiB, joined per version: the extents
	// before block 3 and from block 9 on, whatever writes cut them into.
	var span []Extent
	for _, d := range rest {
		span = append(span, d.Extent)
	}
	if got, want := joinExtentsLite(span), []Extent{{Off: 0, Len: 12 * size}, {Off: 36 * size, Len: 28 * size}}; !slices.Equal(got, want) {
		t.Fatalf("the later offer covered %+v, want the unreported extents alone %+v", got, want)
	}
}

// joinExtentsLite sorts es by offset and joins the ones that touch, whoever
// sized their versions: the byte coverage a comparison of offers needs.
func joinExtentsLite(es []Extent) []Extent {
	out := slices.Clone(es)
	slices.SortFunc(out, func(a, b Extent) int {
		return cmp.Compare(a.Off, b.Off)
	})
	j := 0
	for i := 1; i < len(out); i++ {
		last := &out[j]
		if last.Off+last.Len == out[i].Off {
			last.Len += out[i].Len
			continue
		}
		j++
		out[j] = out[i]
	}
	return out[:j+1]
}

// markedRanges returns the held byte ranges of file id, in offset order and
// joined where they touch, whose offloaded bit is set — the extents a report
// has marked, whatever records the index cut them into.
func markedRanges(t *testing.T, j *Journal, id FileID) []Extent {
	t.Helper()
	es, err := j.Inspect().File(id)
	if err != nil {
		t.Fatalf("inspect the file: %v", err)
	}
	var held []Held
	for _, e := range es {
		if e.Kind == EntryHeld && e.Offloaded {
			held = append(held, Held{Extent: e.Extent})
		}
	}
	return extentsOfJoin(joinHeld(held))
}

// extentsOfJoin strips the versions joinHeld keeps, for a plain extent
// comparison.
func extentsOfJoin(hs []Held) []Extent {
	out := make([]Extent, len(hs))
	for i, h := range hs {
		out[i] = h.Extent
	}
	return out
}

// TestOffload_ReportPartialThenWiderMarksTheRest is a regression guard: a
// pass that reports a block and then a wider one covering it marks
// everything the wider report names — the first block's bytes included, then
// the rest — and never leaves the uploaded remainder dirty. A guard that
// took the already-marked prefix as the whole answer would mark the block
// alone and drop the rest silently.
func TestOffload_ReportPartialThenWiderMarksTheRest(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	const size = 8 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'w'}, size))

	before := j.Stats().Counters
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, report func([]Extent) error) error {
		if err := report([]Extent{{Off: 0, Len: size / 2}}); err != nil {
			return fmt.Errorf("the block report: %w", err)
		}
		if err := report([]Extent{{Off: 0, Len: size}}); err != nil {
			return fmt.Errorf("the wider report over the same pass: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("the offload that reports a block and then a wider block: %v", err)
	}

	// The wider report marked its rest: the whole extent is marked, the
	// counter rose by all its bytes, and a later pass offers nothing of it.
	if got := markedRanges(t, j, id); !slices.Equal(got, []Extent{{Off: 0, Len: size}}) {
		t.Fatalf("after the partial and wider reports the marked ranges are %+v, want the whole extent", got)
	}
	s := j.Stats().Counters
	if got, want := s.MarkedBytes-before.MarkedBytes, uint64(size); got != want {
		t.Fatalf("MarkedBytes rose by %d, want %d: the wider report marked its rest", got, want)
	}
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, o Offer, _ func([]Extent) error) error {
		if len(o.Dirty) != 0 {
			t.Errorf("the later pass offered %+v, want nothing: the whole extent is marked", o.Dirty)
		}
		return nil
	}); err != nil {
		t.Fatalf("the later pass over the marked extent: %v", err)
	}
}

// TestOffload_ReportAppendsOffloadedRecordSurvivingReopen checks the record
// side of the marking: a report appends an offloaded record naming the extent
// and the version it marked, and once the record is durable a reopen rebuilds
// the bit from it. With the marking in memory alone — no record — a reopen
// leaves the extent dirty.
func TestOffload_ReportAppendsOffloadedRecordSurvivingReopen(t *testing.T) {
	f := newAssembledJournal(t)
	j := f.open(t)
	withLimit(t, j)
	h := shareOf(t, j, 1)
	id := fileOf(9)
	const size = 4 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'z'}, size))
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, report func([]Extent) error) error {
		return report([]Extent{{Off: 0, Len: size}})
	}); err != nil {
		t.Fatalf("Offload with a report: %v", err)
	}
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync after the pass, making the offloaded record durable: %v", err)
	}
	if got := heldBits(t, j, id, Extent{Off: 0, Len: size}); !slices.Equal(got, []bool{true}) {
		t.Fatalf("the extent is not marked in memory after its report: %v", got)
	}

	// The process ends and the next one opens the same directory: the
	// offloaded record on disk is the only thing that can set the bit again,
	// so the reopened journal answers from it.
	f.killJournal(t, j)
	j2 := f.open(t)
	if got := heldBits(t, j2, id, Extent{Off: 0, Len: size}); !slices.Equal(got, []bool{true}) {
		t.Fatalf("after the reopen the extent's offloaded bit is %v, want it rebuilt from the offloaded record", got)
	}

	// The reopened journal keeps the counters' meaning: they reset on open,
	// and the record the last pass left marks no byte for this one.
	if got := j2.Stats().Counters.MarkedBytes; got != 0 {
		t.Fatalf("the reopened journal's MarkedBytes is %d, want 0: counters reset on open", got)
	}
}

// TestOffload_ReportRecordSurvivesARepack checks the offloaded record's
// liveness: the report registers its record, so a repack that retires the
// segment holding it carries it forward, and a reopen after the repack still
// rebuilds the bit from it. A record the repack dropped would leave the
// extent dirty at the reopen.
func TestOffload_ReportRecordSurvivesARepack(t *testing.T) {
	f := newAssembledJournal(t)
	j := f.open(t)
	withLimit(t, j)
	h := shareOf(t, j, 1)
	id := fileOf(9)
	const size = 4 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'z'}, size))
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, report func([]Extent) error) error {
		return report([]Extent{{Off: 0, Len: size}})
	}); err != nil {
		t.Fatalf("Offload with a report: %v", err)
	}
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync after the pass, making the offloaded record durable: %v", err)
	}

	// A segment's worth of the same file's later bytes, on the same stream,
	// seals the segment holding the record, so a repack can select it.
	offloadWrite(t, h, id, 1<<30, bytes.Repeat([]byte{'y'}, openSegmentCap))
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync of the bytes that seal the record's segment: %v", err)
	}
	src := sealedSegmentOf(t, j, 1)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("wait the pool before the repack: %v", err)
	}
	if _, err := j.Repack(t.Context(), 1<<30, RepackScope{Segments: []SegmentID{src}}); err != nil {
		t.Fatalf("the repack over the record's segment: %v", err)
	}
	if _, err := j.core.Set().State(core.SegmentID(src)); err == nil {
		t.Fatalf("the repack left segment %d in the set: nothing was carried", src)
	}

	f.killJournal(t, j)
	j2 := f.open(t)
	if got := heldBits(t, j2, id, Extent{Off: 0, Len: size}); !slices.Equal(got, []bool{true}) {
		t.Fatalf("after the repack and the reopen the extent's offloaded bit is %v, want it rebuilt from the record the repack carried", got)
	}
}

// TestOffload_ReportOfNothingMovesNothing checks the counters' guards and the
// repeat guard: a pass whose callback reports nothing offers its bytes — the
// counter of what was handed to the caller — and marks none; a report naming
// an extent an earlier report of the SAME pass already marked — the offer is
// frozen, so the intersection still admits it — and a list whose own extents
// overlap both appends nothing and draw nothing: the record of a mark is the
// mark's alone; and a later pass never offers a marked extent, refusing its
// report as unoffered.
func TestOffload_ReportOfNothingMovesNothing(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	const size = 8 << 10
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'q'}, size))

	before := j.Stats().Counters
	if err := h.Offload(t.Context(), id, v, 0, 0, func(context.Context, Offer, func([]Extent) error) error { return nil }); err != nil {
		t.Fatalf("Offload reporting nothing: %v", err)
	}
	s := j.Stats().Counters
	if got, want := s.OfferedBytes-before.OfferedBytes, uint64(size); got != want {
		t.Fatalf("OfferedBytes rose by %d over a pass that offered %d bytes", got, want)
	}
	if s.MarkedBytes != before.MarkedBytes {
		t.Fatalf("MarkedBytes rose by %d over a report of nothing", s.MarkedBytes-before.MarkedBytes)
	}

	// The pass that reports marks the extent whole, and the repeat reports
	// inside the same pass — the same extent again, an overlapping half of
	// it in one list, and the re-offer attempt after — draw nothing and
	// append nothing: the offer is frozen, so the intersection admits
	// them, and the recording of what already marks holds them to no bytes;
	// the record of a mark is the mark's alone, and no empty one is spent
	// for a repeat. The pass after it offers nothing — the extent's bit is
	// set — and its report is refused as unoffered.
	markedAt := j.Stats().Counters.MarkedBytes
	var usedAt int64
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, report func([]Extent) error) error {
		if err := report([]Extent{{Off: 0, Len: size}}); err != nil {
			return fmt.Errorf("the marking report: %w", err)
		}
		// The record of the marking report is the mark's own; everything
		// the repeats below append would be on top of it.
		usedAt = j.Stats().Shares[1].UsedBytes
		for _, es := range [][]Extent{
			{{Off: 0, Len: size}},                             // the same extent over again
			{{Off: size / 2, Len: size / 2}},                  // a half of it, overlapping the first
			{{Off: 0, Len: size}, {Off: size / 4, Len: size}}, // two in one list, overlapping each other
		} {
			if err := report(es); err != nil {
				return fmt.Errorf("the repeat report: %w", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("the offload whose callback reports the extent and repeats itself: %v", err)
	}
	if got := markedRanges(t, j, id); !slices.Equal(got, []Extent{{Off: 0, Len: size}}) {
		t.Fatalf("after the marking pass the marked ranges are %+v, want the whole extent", got)
	}
	s = j.Stats().Counters
	if got, want := s.MarkedBytes-markedAt, uint64(size); got != want {
		t.Fatalf("MarkedBytes rose by %d over the repeats, want %d: only the marking report marked", got, want)
	}
	if got := j.Stats().Shares[1].UsedBytes; got != usedAt {
		t.Fatalf("the share's UsedBytes rose by %d over the repeat reports, want 0: no empty offloaded record was appended", got-usedAt)
	}
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, o Offer, report func([]Extent) error) error {
		if len(o.Dirty) != 0 {
			t.Errorf("the pass after the mark offered %+v, want nothing: the extent is offloaded", o.Dirty)
		}
		if err := report([]Extent{{Off: 0, Len: size}}); !errors.Is(err, ErrNotOffered) {
			t.Errorf("a report naming the offloaded extent again = %v, want ErrNotOffered", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("Offload over the already offloaded extent: %v", err)
	}
	after := j.Stats().Counters
	if got, want := after.MarkedBytes-before.MarkedBytes, uint64(size); got != want {
		t.Fatalf("MarkedBytes rose by %d over the whole run, want %d: only the marking report marked", got, want)
	}
	if got, want := after.OfferedBytes-before.OfferedBytes, 2*uint64(size); got != want {
		t.Fatalf("OfferedBytes rose by %d over the passes, want %d: only the first pass offered the extent", got, want)
	}
}

// TestOffload_ReportBelowHalfLosesTheBitsWithACrash is RFC 1 §6's below-half
// crash leg: below half the headroom a report appends no offloaded record,
// so its bits sit in memory alone — the extents evictable at once — and a
// crash that ends the process loses them, the extents reading dirty at the
// next open and offered again, a redundant upload at worst.
func TestOffload_ReportBelowHalfLosesTheBitsWithACrash(t *testing.T) {
	f := newAssembledJournal(t)
	// A journal held at its limit — one segment's footprint already past a
	// small maximum — with a drawing side of twenty records, half of it ten,
	// so eleven truncates of nothing draw it below half.
	settings := func(s *Settings) {
		s.MaxBytes = 6 * openSegmentCap
		s.HeadroomRecords = 40
	}
	// The stock stands on disk before the open, so the first write takes a
	// content spare instead of racing the fill that makes one at a maximum
	// that holds the stock exactly.
	plantSettledStock(t, f, settings)
	j, err := Open(t.Context(), f.dir, Version{}, f.id, nil, f.opts(settings)...)
	if err != nil {
		t.Fatalf("Open at the limit: %v", err)
	}
	t.Cleanup(func() {
		if err := j.Close(); err != nil && !errors.Is(err, ErrClosed) {
			t.Errorf("close the journal: %v", err)
		}
	})
	withLimit(t, j)
	h := shareOf(t, j, 1)
	id := fileOf(9)
	const size = 4 << 10
	v := writeAtReady(t, h, id, 0, bytes.Repeat([]byte{'y'}, size))
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync of the dirty write: %v", err)
	}
	// The truncates of nothing draw one record each while the journal holds
	// its limit; the first that draws proves the park, and eleven put the
	// drawing side below half. A truncation of a file nothing holds makes
	// its record durable and touches no content.
	draws := j.Stats().Counters.HeadroomDraws
	for range 12 {
		if _, err := h.Truncate(t.Context(), id, 1<<40); err != nil {
			t.Fatalf("the drawing truncate: %v", err)
		}
	}
	if got := j.Stats().Counters.HeadroomDraws; got == draws {
		t.Fatal("no truncation drew on the headroom: the journal is not at its limit")
	}

	// The report below half: the bits are set in memory, no record appended.
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, report func([]Extent) error) error {
		return report([]Extent{{Off: 0, Len: size}})
	}); err != nil {
		t.Fatalf("Offload below half the headroom: %v", err)
	}
	if got := markedRanges(t, j, id); !slices.Equal(got, []Extent{{Off: 0, Len: size}}) {
		t.Fatalf("the extent is not marked in memory below half: %+v", got)
	}

	// The process ends; the next one opens the same directory. The bits are
	// gone — no record held them — and the extent is offered dirty again.
	f.killJournal(t, j)
	j2 := f.open(t)
	withLimit(t, j2)
	h2 := shareOf(t, j2, 1)
	if got := heldBits(t, j2, id, Extent{Off: 0, Len: size}); slices.Equal(got, []bool{true}) {
		t.Fatalf("after the crash the extent's offloaded bit survived without a record, want it lost: the safe direction is a redundant upload, never a silent loss")
	}
	if err := h2.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, o Offer, _ func([]Extent) error) error {
		if len(o.Dirty) == 0 {
			t.Fatalf("the offer after the crash carried %v, want the crashed bits' extent dirty again", o.Dirty)
		}
		return nil
	}); err != nil {
		t.Fatalf("the post-crash offer: %v", err)
	}
}

// plantSettledStock makes every spare of the settings set narrows — the
// headroom, the reserve, the reconcile spare and the content class — so the
// open adopts a settled pool. A test whose maximum holds the stock exactly
// then writes without racing the first fill, whose failed makes can leave
// segments accounted at the maximum with no content spare.
func plantSettledStock(t *testing.T, f *assembledJournal, set func(*Settings)) {
	t.Helper()
	s := f.settings(set)
	targets := buildTargets(s)
	ledger := segment.NewSet(core.SegmentCapOf(s), nil)
	maker := segment.NewMaker(f.seam.FS(), ledger, 1<<40, 0, nil)
	for range targets.Headroom + targets.Reserve + targets.Reconcile + targets.Content {
		if _, err := maker.Make(); err != nil {
			t.Fatalf("plant a spare of the settled stock: %v", err)
		}
	}
}
