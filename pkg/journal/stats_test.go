package journal

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/datapath"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

func TestNextVersionFollowsTheJournalCounter(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)

	floor := Version{Counter: 100}
	if _, err := j.Share(1, 0, floor); err != nil {
		t.Fatalf("Share: %v", err)
	}

	next := Version{Counter: floor.Counter + 1}
	if got := j.NextVersion(); got != next {
		t.Fatalf("NextVersion after attaching a share = %v, want %v", got, next)
	}

	if got, err := j.Draw(); err != nil || got != next {
		t.Fatalf("Draw = %v, %v, want %v, nil", got, err, next)
	}

	next.Counter++
	if got := j.NextVersion(); got != next {
		t.Errorf("NextVersion after Draw = %v, want %v", got, next)
	}

	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := j.NextVersion(); got != (Version{}) {
		t.Errorf("NextVersion after Close = %v, want zero", got)
	}
}

// TestStats_ListsTagsHoldingRecordsWithoutAHandle checks a journal whose share
// handle is closed still lists the tag that holds records, with no limit, and
// the share's figures are the ones its records make.
func TestStats_ListsTagsHoldingRecordsWithoutAHandle(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(5, 1<<20, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	writeReady(t, h, NewFileID([16]byte{1}), "hello")

	attached := j.Stats().Shares[5]
	if attached.Limit != 1<<20 || attached.HeldBytes != 5 || attached.DirtyBytes != 5 || attached.UsedBytes == 0 {
		t.Fatalf("attached share 5 = %+v, want limit 1<<20, held and dirty 5, used > 0", attached)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Handle.Close: %v", err)
	}
	st := j.Stats()
	detached, ok := st.Shares[5]
	if !ok {
		t.Fatalf("Shares = %+v after the handle closed, want tag 5 still listed for its records", st.Shares)
	}
	if detached.Limit != 0 || detached.UsedBytes != attached.UsedBytes {
		t.Fatalf("detached share 5 = %+v, want limit 0 and used %d", detached, attached.UsedBytes)
	}
	if _, ok := st.Shares[0]; ok {
		t.Fatal("Shares lists tag 0")
	}
}

// TestStats_AfterCloseIsZero checks Stats on a closed journal is the zero
// Stats and does not panic, also when it races Close.
func TestStats_AfterCloseIsZero(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	writeReady(t, h, NewFileID([16]byte{1}), "x")

	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 50 {
				_ = j.Stats()
			}
		}()
	}
	close(start)
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()
	if got := j.Stats(); !reflect.DeepEqual(got, Stats{}) {
		t.Fatalf("Stats after Close = %+v, want the zero Stats", got)
	}
}

// TestLossGenerationIsTheFigureStatsServes covers the accessor the engine's
// write verifier reads: it serves the generation Stats reports, follows a
// raise, and reads zero after Close as Stats reads its zero Stats.
func TestLossGenerationIsTheFigureStatsServes(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)

	if got, want := j.LossGeneration(), j.Stats().LossGeneration; got != want {
		t.Fatalf("LossGeneration() = %d on a fresh journal, want the figure Stats serves: %d", got, want)
	}
	raised := j.core.Durability().RaiseCounted(1)
	if raised == 0 {
		t.Fatalf("RaiseCounted(1) = 0, want the generation raised past zero")
	}
	if got, want := j.LossGeneration(), j.Stats().LossGeneration; got != want || got != raised {
		t.Fatalf("LossGeneration() = %d, Stats().LossGeneration = %d after the raise, want both %d", got, want, raised)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := j.LossGeneration(); got != 0 {
		t.Fatalf("LossGeneration() after Close = %d, want 0", got)
	}
}

// TestStats_CountersReadZeroOnAFreshOpen checks a journal that has done
// nothing reports zero counters.
func TestStats_CountersReadZeroOnAFreshOpen(t *testing.T) {
	j := newTestJournal(t)
	if got := j.Stats().Counters; got != (Counters{}) {
		t.Fatalf("Counters on a fresh journal = %+v, want zero", got)
	}
}

// TestStats_ConvertsTheCoresFigures checks the public Stats carries what the
// core's figures say, and that its maps and slices are the caller's.
func TestStats_ConvertsTheCoresFigures(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	writeReady(t, h, NewFileID([16]byte{1}), "hello")

	st := j.Stats()
	if st.Counters.WrittenBytes != 5 || st.HeldBytes != 5 || st.Files != 1 || st.VersionLimit != openLimit {
		t.Fatalf("Stats = written %d held %d files %d limit %v, want 5, 5, 1, %v", st.Counters.WrittenBytes, st.HeldBytes, st.Files, st.VersionLimit, openLimit)
	}
	if len(st.SyncDuration.Counts) != len(st.SyncDuration.Bounds)+1 {
		t.Fatalf("histogram has %d counts for %d bounds, want one more", len(st.SyncDuration.Counts), len(st.SyncDuration.Bounds))
	}
	want := maps.Clone(st.Shares)
	clear(st.Shares)
	st.SyncDuration.Bounds[0], st.SyncDuration.Counts[0] = -1, 99
	again := j.Stats()
	if !maps.Equal(again.Shares, want) || again.SyncDuration.Bounds[0] == -1 || again.SyncDuration.Counts[0] == 99 {
		t.Fatalf("a caller's change reached the next Stats: shares %+v want %+v", again.Shares, want)
	}
}

// TestStats_NoFieldReportsAnOffloadedBit checks no public statistic is named
// for, or typed as, an extent's offloaded bit: a count of dirty bytes is the
// only way the bit shows.
func TestStats_NoFieldReportsAnOffloadedBit(t *testing.T) {
	for _, ty := range []reflect.Type{reflect.TypeOf(Stats{}), reflect.TypeOf(Counters{}), reflect.TypeOf(ShareStats{})} {
		for i := range ty.NumField() {
			f := ty.Field(i)
			if strings.Contains(strings.ToLower(f.Name), "offloaded") || strings.Contains(strings.ToLower(f.Type.String()), "offloaded") {
				t.Errorf("%s.%s reports an offloaded bit", ty.Name(), f.Name)
			}
		}
	}
}

// TestStatsFromDistinct hands the conversion a core Stats whose every value is
// different, so an assignment to the wrong public field fails.
func TestStatsFromDistinct(t *testing.T) {
	at := time.Unix(1700000000, 0)
	boom := errors.New("sync boom")
	ro := errors.New("read-only cause")
	in := datapath.Stats{
		MaxBytes: 1, UsedBytes: 2, ReservedBytes: 3, HeldBytes: 4, DirtyBytes: 5,
		OldestDirty: at, Files: 6, ExtentCount: 7, DropRanges: 8, Segments: 9, Sealed: 10, Spares: 23, AllSpares: 28,
		SparesTarget: 25, HeadroomSparesTarget: 26, ReconcileSparesTarget: 27,
		SparesReady:      true,
		SparesError:      boom,
		UnreclaimedBytes: 11, HeadroomBytes: 12, RepackReserveBytes: 13, PinnedSegments: 14,
		OpenDescriptors: 15, DescriptorLimit: 16, DamagedSegments: 17,
		LastSyncError:  &durability.SyncFailure{Err: boom, At: at.Add(time.Second)},
		SyncDuration:   durability.Histogram{Bounds: []time.Duration{1, 2}, Counts: []uint64{3, 4, 5}, Sum: 6},
		RemovalMarkers: 18, VersionLimit: Version{Counter: 19}, VersionsLeft: 20, NextVersion: Version{Counter: 21},
		ExtentLimit: 22,
		Counters: datapath.Counters{
			WrittenBytes: 101, FilledBytes: 102, FillRefused: 103, OfferedBytes: 104, MarkedBytes: 105,
			ReleasedBytes: 106, FreedBytes: 107, RepackedBytes: 108, ReservationRefused: 109, Syncs: 110,
			SyncFailures: 111, SyncReappendedBytes: 112, HeadroomDraws: 113, CorruptExtentsDataLoss: 114,
			CorruptExtentsRepairable: 115, StaleExtents: 116, SupersededExtents: 117, TornTails: 118,
			ScanResyncs: 119, IndexRefusals: 120, SegmentReopens: 121, SpareRefusals: 122, DoubleRetires: 123,
			UnlinkFailures: 124, AcknowledgedExtentsDataLoss: 125, AcknowledgedExtentsRepairable: 126,
		},
		Losses:         []LossEvent{{SeqNum: 1, Share: 7, Extent: Extent{Off: 8, Len: 9}}, {SeqNum: 2}},
		LossGeneration: 24,
		TagConflicts:   []index.Conflict{{File: NewFileID([16]byte{1}), Tags: [2]ShareTag{3, 4}}},
		Shares:         map[ShareTag]datapath.ShareStats{5: {Limit: 31, UsedBytes: 32, ReservedBytes: 33, HeldBytes: 34, DirtyBytes: 35, UnreclaimedBytes: 36}},
		ReadOnly:       ReadOnlyState{ReadOnly: true, Err: ro, SpareMade: true, Check: boom},
	}
	got := statsFrom(in)

	want := Stats{
		MaxBytes: 1, UsedBytes: 2, ReservedBytes: 3, HeldBytes: 4, DirtyBytes: 5,
		OldestDirty: at, Files: 6, ExtentCount: 7, DropRanges: 8, Segments: 9, Sealed: 10, Spares: 23, AllSpares: 28,
		SparesTarget: 25, HeadroomSparesTarget: 26, ReconcileSparesTarget: 27,
		SparesReady:      true,
		SparesError:      boom,
		UnreclaimedBytes: 11, HeadroomBytes: 12, RepackReserveBytes: 13, PinnedSegments: 14,
		OpenDescriptors: 15, DescriptorLimit: 16, DamagedSegments: 17,
		LastSyncError:  &SyncFailure{Err: boom, At: at.Add(time.Second)},
		SyncDuration:   Histogram{Bounds: []time.Duration{1, 2}, Counts: []uint64{3, 4, 5}, Sum: 6},
		RemovalMarkers: 18, VersionLimit: Version{Counter: 19}, VersionsLeft: 20, NextVersion: Version{Counter: 21},
		ExtentLimit: 22,
		Counters: Counters{
			WrittenBytes: 101, FilledBytes: 102, FillRefused: 103, OfferedBytes: 104, MarkedBytes: 105,
			ReleasedBytes: 106, FreedBytes: 107, RepackedBytes: 108, ReservationRefused: 109, Syncs: 110,
			SyncFailures: 111, SyncReappendedBytes: 112, HeadroomDraws: 113, CorruptExtentsDataLoss: 114,
			CorruptExtentsRepairable: 115, StaleExtents: 116, SupersededExtents: 117, TornTails: 118,
			ScanResyncs: 119, IndexRefusals: 120, SegmentReopens: 121, SpareRefusals: 122, DoubleRetires: 123,
			UnlinkFailures: 124, AcknowledgedExtentsDataLoss: 125, AcknowledgedExtentsRepairable: 126,
		},
		Losses:         []LossEvent{{SeqNum: 1, Share: 7, Extent: Extent{Off: 8, Len: 9}}, {SeqNum: 2}},
		LossGeneration: 24,
		TagConflicts:   []TagConflict{{File: NewFileID([16]byte{1}), Tags: [2]ShareTag{3, 4}}},
		Shares:         map[ShareTag]ShareStats{5: {Limit: 31, UsedBytes: 32, ReservedBytes: 33, HeldBytes: 34, DirtyBytes: 35, UnreclaimedBytes: 36}},
		ReadOnly:       ReadOnlyState{ReadOnly: true, Err: ro, SpareMade: true, Check: boom},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("statsFrom =\n%+v\nwant\n%+v", got, want)
	}

	// Recovery is a field no core figure feeds, so it stays zero: no
	// counted ranges and no reconcile owed over a statsFrom conversion.
	if !reflect.DeepEqual(got.Recovery, RecoveryStats{}) {
		t.Errorf("Recovery = %+v, want zero: no counted ranges, no reconcile owed", got.Recovery)
	}

}

// TestStats_ServesTheEndedUnreclaimedFigure checks that the journal serves the
// unreclaimed bytes of the segments that take no further append from
// maintained figures: the journal-wide figure counts the superseded bytes a
// sealed segment holds, while the share's field is its record bytes in the
// same segments — the candidate measure a share-scoped pass reads — and
// nothing counts while the segment stays active and takes appends.
func TestStats_ServesTheEndedUnreclaimedFigure(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 256<<10, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := NewFileID([16]byte{'f', 'i', 'g', 'u', 'r', 'e'})

	// A synced write, and a smaller one over its head synced beside it:
	// the first half of the first is superseded, so the segment holds
	// unreclaimed bytes beside its live ones.
	first := bytes.Repeat([]byte{'a'}, 32<<10)
	writeAtReady(t, h, id, 0, first)
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("the first sync: %v", err)
	}
	over := bytes.Repeat([]byte{'b'}, 16<<10)
	writeAtReady(t, h, id, 0, over)
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("the second sync: %v", err)
	}

	// While the segment still takes appends, its unreclaimed bytes count in
	// the share's unreclaimed figure alone: the ended figure reads zero.
	if st := j.Stats(); st.UnreclaimedEndedBytes != 0 || st.Shares[1].UnreclaimedEndedBytes != 0 {
		t.Fatalf("after the superseding sync: UnreclaimedEndedBytes = %d (share %d), want 0 for a segment that still takes appends", st.UnreclaimedEndedBytes, st.Shares[1].UnreclaimedEndedBytes)
	}

	// A write too big for the room the segment has left rolls the stream and
	// seals it: the segment now takes no further append, its unreclaimed
	// bytes enter the journal-wide figure, and its records raise the
	// share's candidate measure a share-scoped pass reads.
	writeAtReady(t, h, id, 40<<10, bytes.Repeat([]byte{'c'}, 40<<10))
	// The seal runs behind the roll; the sync waits it out.
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("the sync after the roll: %v", err)
	}
	st := j.Stats()
	if st.UnreclaimedEndedBytes < 16<<10 {
		t.Fatalf("journal-wide UnreclaimedEndedBytes = %d after the roll sealed the superseding segment, want at least the superseded %d bytes", st.UnreclaimedEndedBytes, 16<<10)
	}
	if got := st.Shares[1].UnreclaimedEndedBytes; got <= 0 {
		t.Fatalf("the share's UnreclaimedEndedBytes = %d after the roll, want its records' bytes in the segment no append reaches; a share-scoped pass reads exactly this candidacy", got)
	}
}
