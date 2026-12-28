package engine

import (
	"fmt"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

const (
	evSeg   = 1 << 20  // a test segment's allocation, in bytes
	evEntry = 64 << 10 // one test entry's length, in bytes
)

// evFile is the test file n.
func evFile(n byte) journal.FileID { return journal.NewFileID([16]byte{n}) }

// sealed is a sealed segment of evSeg bytes holding held bytes.
func sealed(id journal.SegmentID, held int64) journal.SegmentInfo {
	return journal.SegmentInfo{ID: id, Sealed: true, Allocated: evSeg, HeldBytes: held}
}

// entry is a held entry of file f at off, evEntry long, in seg, with the
// offloaded bit set as offloaded says.
func entry(f byte, seg journal.SegmentID, off int64, offloaded bool) indexEntry {
	return indexEntry{File: evFile(f), Entry: journal.IndexEntry{
		Kind:      journal.EntryHeld,
		Extent:    journal.Extent{Off: off, Len: evEntry},
		Location:  journal.RecordRef{Segment: seg},
		Offloaded: offloaded,
	}}
}

// segmentsOf is the segment each unit names, in unit order.
func segmentsOf(units []evictUnit) []journal.SegmentID {
	var ids []journal.SegmentID
	for _, u := range units {
		ids = append(ids, u.segment)
	}
	return ids
}

// unitBytes is the bytes the units release.
func unitBytes(units []evictUnit) int64 {
	var n int64
	for _, u := range units {
		for _, e := range u.extents {
			n += e.Len
		}
	}
	return n
}

// Only an offloaded held entry of a sealed or failed segment, healthy and of
// a tag not stranded, is ever released, whatever the need.
func TestEvictLeavesOut(t *testing.T) {
	const strandedTag journal.ShareTag = 7

	retained := entry(1, 1, 0, true)
	retained.Entry.Kind = journal.EntryRetained
	stranded := entry(1, 1, 0, true)
	stranded.Entry.Tag = strandedTag

	for _, c := range []struct {
		name  string
		seg   journal.SegmentInfo
		entry indexEntry
	}{
		{name: "dirty bytes only", seg: sealed(1, evEntry), entry: entry(1, 1, 0, false)},
		{name: "an active segment of offloaded bytes", seg: journal.SegmentInfo{ID: 1, Allocated: evSeg, HeldBytes: evEntry}, entry: entry(1, 1, 0, true)},
		{name: "a damaged segment", seg: func() journal.SegmentInfo { s := sealed(1, evEntry); s.Damaged = true; return s }(), entry: entry(1, 1, 0, true)},
		{name: "a retired segment", seg: func() journal.SegmentInfo { s := sealed(1, evEntry); s.Retired = true; return s }(), entry: entry(1, 1, 0, true)},
		{name: "a suspect segment", seg: func() journal.SegmentInfo { s := sealed(1, evEntry); s.Suspect = true; return s }(), entry: entry(1, 1, 0, true)},
		{name: "a retained entry", seg: sealed(1, 0), entry: retained},
		{name: "a stranded tag", seg: sealed(1, evEntry), entry: stranded},
		{name: "an entry of a segment the inspection does not list", seg: sealed(2, 0), entry: entry(1, 1, 0, true)},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := journalStats{Segments: []journal.SegmentInfo{c.seg}, Entries: []indexEntry{c.entry}, Stranded: []journal.ShareTag{strandedTag}}
			if got := evict(testNow, s, evSeg); len(got) != 0 {
				t.Errorf("evict = %v, want no unit", got)
			}
		})
	}
}

// A failed segment that never sealed is evicted from, as its bytes are
// reclaimable; a need of zero releases nothing.
func TestEvictFailedSegmentAndZeroNeed(t *testing.T) {
	s := journalStats{
		Segments: []journal.SegmentInfo{{ID: 1, Failed: true, Allocated: evSeg, HeldBytes: evEntry}},
		Entries:  []indexEntry{entry(1, 1, 0, true)},
	}
	if got := segmentsOf(evict(testNow, s, 1)); !slices.Equal(got, []journal.SegmentID{1}) {
		t.Errorf("evict over a failed segment names segments %v, want [1]", got)
	}
	if got := evict(testNow, s, 0); len(got) != 0 {
		t.Errorf("evict with a need of 0 = %v, want no unit", got)
	}
}

// Of three sealed segments, a need two of them cover takes the two whose live
// fraction after eviction is lowest, each with every offloaded entry it holds,
// rather than the oldest entries scattered over all three.
func TestEvictTakesEmptiestSegmentsWhole(t *testing.T) {
	// Segment 1 is the oldest and fullest: two offloaded entries and much
	// dirty; 2 and 3 hold two offloaded entries each and little else, 3 the
	// least.
	s := journalStats{
		Segments: []journal.SegmentInfo{
			sealed(1, 2*evEntry+evSeg/2),
			sealed(2, 3*evEntry),
			sealed(3, 2*evEntry),
		},
		Entries: []indexEntry{
			entry(1, 1, 0, true), entry(1, 1, evEntry, true),
			entry(2, 2, 0, true), entry(3, 2, 0, true), entry(2, 2, 2*evEntry, false),
			entry(4, 3, evEntry, true), entry(4, 3, 0, true),
		},
	}

	units := evict(testNow, s, 3*evEntry)

	if got, want := segmentsOf(units), []journal.SegmentID{3, 2, 2}; !slices.Equal(got, want) {
		t.Fatalf("evict names segments %v, want %v", got, want)
	}
	if got, want := unitBytes(units), int64(4*evEntry); got != want {
		t.Errorf("evict releases %d bytes, want %d: both segments' offloaded entries whole", got, want)
	}
	if got, want := units[0].extents, []journal.Extent{{Off: 0, Len: evEntry}, {Off: evEntry, Len: evEntry}}; !slices.Equal(got, want) {
		t.Errorf("segment 3's unit extents = %v, want %v, in offset order", got, want)
	}
	if got, want := []journal.FileID{units[1].file, units[2].file}, []journal.FileID{evFile(2), evFile(3)}; !slices.Equal(got, want) {
		t.Errorf("segment 2's unit files = %v, want %v, one unit per file", got, want)
	}
}

// Two segments of equal live fraction are taken lower ID first: the higher
// one holds a fresh fill and a repack copy, which are newer bytes, and evict
// reads age only from the append order.
func TestEvictEqualFractionTakesLowerIDFirst(t *testing.T) {
	s := journalStats{
		Segments: []journal.SegmentInfo{sealed(5, 2*evEntry), sealed(4, 2*evEntry)},
		Entries: []indexEntry{
			entry(1, 5, 0, true), // the fresh fill
			entry(2, 5, 0, true), // the repack copy
			entry(3, 4, 0, true), entry(3, 4, evEntry, true),
		},
	}
	if got, want := segmentsOf(evict(testNow, s, evEntry)), []journal.SegmentID{4}; !slices.Equal(got, want) {
		t.Errorf("evict names segments %v, want %v", got, want)
	}
}

// A journal whose every sealed segment is two-thirds dirty still evicts its
// offloaded bytes: the live fraction ranks segments and excludes none.
func TestEvictMostlyDirtySegments(t *testing.T) {
	const third = evSeg / 3

	var s journalStats
	for id := journal.SegmentID(1); id <= 3; id++ {
		s.Segments = append(s.Segments, journal.SegmentInfo{ID: id, Sealed: true, Allocated: evSeg, HeldBytes: 3 * third})
		s.Entries = append(s.Entries,
			indexEntry{File: evFile(byte(id)), Entry: journal.IndexEntry{Kind: journal.EntryHeld, Extent: journal.Extent{Len: 2 * third}, Location: journal.RecordRef{Segment: id}}},
			indexEntry{File: evFile(byte(id)), Entry: journal.IndexEntry{Kind: journal.EntryHeld, Extent: journal.Extent{Off: 2 * third, Len: third}, Location: journal.RecordRef{Segment: id}, Offloaded: true}},
		)
	}
	if got, want := unitBytes(evict(testNow, s, 3*third)), int64(3*third); got != want {
		t.Errorf("evict releases %d bytes, want %d: every segment's offloaded third", got, want)
	}
}

// A need smaller than one entry releases the whole entry, never a part.
func TestEvictNeverSplitsAnEntry(t *testing.T) {
	for _, need := range []int64{1, evEntry - 1, evEntry} {
		t.Run(fmt.Sprint(need), func(t *testing.T) {
			s := journalStats{Segments: []journal.SegmentInfo{sealed(1, evEntry)}, Entries: []indexEntry{entry(1, 1, 0, true)}}
			units := evict(testNow, s, need)
			if len(units) != 1 || !slices.Equal(units[0].extents, []journal.Extent{{Off: 0, Len: evEntry}}) {
				t.Errorf("evict(need %d) = %v, want one unit of the whole entry [0, %d)", need, units, evEntry)
			}
		})
	}
}

// repackDue answers true once unreclaimed bytes reach the threshold of the
// maximum, and at capacity with nothing unreclaimed; never for a journal with
// no maximum.
func TestRepackDue(t *testing.T) {
	const (
		maxBytes  = 100 << 20
		threshold = 0.25
		at        = maxBytes / 4 // threshold × maxBytes
	)
	for _, c := range []struct {
		name              string
		max, used, unrecl int64
		want              bool
	}{
		{name: "one byte below the threshold", max: maxBytes, used: maxBytes / 2, unrecl: at - 1},
		{name: "at the threshold", max: maxBytes, used: maxBytes / 2, unrecl: at, want: true},
		{name: "at capacity with nothing unreclaimed", max: maxBytes, used: maxBytes, want: true},
		{name: "no maximum", used: maxBytes, unrecl: maxBytes},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := journalStats{MaxBytes: c.max, UsedBytes: c.used, UnreclaimedBytes: c.unrecl, RepackThreshold: threshold}
			if got := repackDue(s); got != c.want {
				t.Errorf("repackDue(max %d, used %d, unreclaimed %d) = %v, want %v", c.max, c.used, c.unrecl, got, c.want)
			}
		})
	}
}
