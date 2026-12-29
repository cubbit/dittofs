package engine

import (
	"fmt"
	"iter"
	"maps"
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

// evSealed is a sealed segment of evSeg bytes holding held bytes.
func evSealed(id journal.SegmentID, held int64) journal.SegmentInfo {
	return journal.SegmentInfo{ID: id, Sealed: true, Allocated: evSeg, HeldBytes: held}
}

// evHeld is a held entry at off, evEntry long, in seg, with the offloaded
// bit set as offloaded says.
func evHeld(seg journal.SegmentID, off int64, offloaded bool) journal.IndexEntry {
	return journal.IndexEntry{
		Kind:      journal.EntryHeld,
		Extent:    journal.Extent{Off: off, Len: evEntry},
		Location:  journal.RecordRef{Segment: seg},
		Offloaded: offloaded,
	}
}

// evOne yields the entries of test file 1 alone.
func evOne(es ...journal.IndexEntry) iter.Seq2[journal.FileID, []journal.IndexEntry] {
	return maps.All(map[journal.FileID][]journal.IndexEntry{evFile(1): es})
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

	retained := evHeld(1, 0, true)
	retained.Kind = journal.EntryRetained
	stranded := evHeld(1, 0, true)
	stranded.Tag = strandedTag

	for _, c := range []struct {
		name  string
		seg   journal.SegmentInfo
		entry journal.IndexEntry
	}{
		{name: "dirty bytes only", seg: evSealed(1, evEntry), entry: evHeld(1, 0, false)},
		{name: "an active segment of offloaded bytes", seg: journal.SegmentInfo{ID: 1, Allocated: evSeg, HeldBytes: evEntry}, entry: evHeld(1, 0, true)},
		{name: "a damaged segment", seg: func() journal.SegmentInfo { s := evSealed(1, evEntry); s.Damaged = true; return s }(), entry: evHeld(1, 0, true)},
		{name: "a retired segment", seg: func() journal.SegmentInfo { s := evSealed(1, evEntry); s.Retired = true; return s }(), entry: evHeld(1, 0, true)},
		{name: "a suspect segment", seg: func() journal.SegmentInfo { s := evSealed(1, evEntry); s.Suspect = true; return s }(), entry: evHeld(1, 0, true)},
		{name: "a retained entry", seg: evSealed(1, 0), entry: retained},
		{name: "a stranded tag", seg: evSealed(1, evEntry), entry: stranded},
		{name: "an entry of a segment the inspection does not list", seg: evSealed(2, 0), entry: evHeld(1, 0, true)},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := journalStats{Segments: []journal.SegmentInfo{c.seg}, Entries: evOne(c.entry), Stranded: []journal.ShareTag{strandedTag}}
			if got := evict(testNow, s, evSeg); len(got) != 0 {
				t.Errorf("evict = %v, want no unit", got)
			}
		})
	}
}

// A failed segment that never sealed is evicted from, as its bytes are
// reclaimable; a need of zero, or no entries, releases nothing.
func TestEvictFailedSegmentAndZeroNeed(t *testing.T) {
	s := journalStats{
		Segments: []journal.SegmentInfo{{ID: 1, Failed: true, Allocated: evSeg, HeldBytes: evEntry}},
		Entries:  evOne(evHeld(1, 0, true)),
	}
	if got := segmentsOf(evict(testNow, s, 1)); !slices.Equal(got, []journal.SegmentID{1}) {
		t.Errorf("evict over a failed segment names segments %v, want [1]", got)
	}
	if got := evict(testNow, s, 0); len(got) != 0 {
		t.Errorf("evict with a need of 0 = %v, want no unit", got)
	}
	s.Entries = nil
	if got := evict(testNow, s, 1); len(got) != 0 {
		t.Errorf("evict with no entries = %v, want no unit", got)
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
			evSealed(1, 2*evEntry+evSeg/2),
			evSealed(2, 3*evEntry),
			evSealed(3, 2*evEntry),
		},
		Entries: maps.All(map[journal.FileID][]journal.IndexEntry{
			evFile(1): {evHeld(1, 0, true), evHeld(1, evEntry, true)},
			evFile(2): {evHeld(2, 0, true), evHeld(2, 2*evEntry, false)},
			evFile(3): {evHeld(2, 0, true)},
			evFile(4): {evHeld(3, evEntry, true), evHeld(3, 0, true)},
		}),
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

// Segments rank by the fraction of their allocation still held after
// eviction, retained bytes counted and allocations of different sizes
// compared, never by the fraction held before it.
func TestEvictRanksByFractionLeft(t *testing.T) {
	const (
		half  = evSeg / 2
		fifth = evSeg / 5
		tenth = evSeg / 10
	)
	offloaded := func(seg journal.SegmentID, n int64) journal.IndexEntry {
		return journal.IndexEntry{Kind: journal.EntryHeld, Extent: journal.Extent{Len: n}, Location: journal.RecordRef{Segment: seg}, Offloaded: true}
	}
	withRetained := evSealed(1, tenth)
	withRetained.RetainedBytes = half
	large := evSealed(2, evSeg+tenth)
	large.Allocated = 4 * evSeg

	for _, c := range []struct {
		name       string
		segs       []journal.SegmentInfo
		off1, off2 int64 // the offloaded bytes of segments 1 and 2
		first      journal.SegmentID
	}{
		// Segment 1 is half held, all of it offloaded, so empty after; 2 is a
		// fifth held, half of it offloaded, so a tenth after.
		{name: "after, not before", segs: []journal.SegmentInfo{evSealed(1, half), evSealed(2, fifth)}, off1: half, off2: tenth, first: 1},
		// Segment 1's offloaded tenth leaves its retained half; 2 leaves a
		// tenth.
		{name: "retained bytes stay", segs: []journal.SegmentInfo{withRetained, evSealed(2, fifth)}, off1: tenth, off2: tenth, first: 2},
		// Segment 1 keeps 0.4 of its allocation; 2 keeps more bytes, a whole
		// evSeg, but only a quarter of its larger allocation.
		{name: "a fraction, not bytes", segs: []journal.SegmentInfo{evSealed(1, half), large}, off1: tenth, off2: tenth, first: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := journalStats{Segments: c.segs, Entries: maps.All(map[journal.FileID][]journal.IndexEntry{
				evFile(1): {offloaded(1, c.off1)},
				evFile(2): {offloaded(2, c.off2)},
			})}
			if got := segmentsOf(evict(testNow, s, 1)); !slices.Equal(got, []journal.SegmentID{c.first}) {
				t.Errorf("evict names segments %v, want [%d] alone", got, c.first)
			}
		})
	}
}

// Each unit carries the tag of the share whose handle releases it.
func TestEvictUnitCarriesTag(t *testing.T) {
	const tag journal.ShareTag = 3

	e := evHeld(1, 0, true)
	e.Tag = tag
	units := evict(testNow, journalStats{Segments: []journal.SegmentInfo{evSealed(1, evEntry)}, Entries: evOne(e)}, 1)
	if len(units) != 1 || units[0].tag != tag {
		t.Errorf("evict = %v, want one unit with tag %d", units, tag)
	}
}

// Two segments of equal live fraction are taken lower ID first: the higher
// one holds a fresh fill and a repack copy, whose content versions are older
// than the lower one's, and evict reads age only from the append order.
func TestEvictEqualFractionTakesLowerIDFirst(t *testing.T) {
	newer := journal.Version{Counter: 9}
	fill, copied := evHeld(5, 0, true), evHeld(5, 0, true)
	fill.Version, copied.Version = journal.Version{Counter: 1}, journal.Version{Counter: 2}
	low, high := evHeld(4, 0, true), evHeld(4, evEntry, true)
	low.Version, high.Version = newer, newer

	s := journalStats{
		Segments: []journal.SegmentInfo{evSealed(5, 2*evEntry), evSealed(4, 2*evEntry)},
		Entries: maps.All(map[journal.FileID][]journal.IndexEntry{
			evFile(1): {fill},
			evFile(2): {copied},
			evFile(3): {low, high},
		}),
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
	entries := map[journal.FileID][]journal.IndexEntry{}
	for id := journal.SegmentID(1); id <= 3; id++ {
		s.Segments = append(s.Segments, journal.SegmentInfo{ID: id, Sealed: true, Allocated: evSeg, HeldBytes: 3 * third})
		entries[evFile(byte(id))] = []journal.IndexEntry{
			{Kind: journal.EntryHeld, Extent: journal.Extent{Len: 2 * third}, Location: journal.RecordRef{Segment: id}},
			{Kind: journal.EntryHeld, Extent: journal.Extent{Off: 2 * third, Len: third}, Location: journal.RecordRef{Segment: id}, Offloaded: true},
		}
	}
	s.Entries = maps.All(entries)
	if got, want := unitBytes(evict(testNow, s, 3*third)), int64(3*third); got != want {
		t.Errorf("evict releases %d bytes, want %d: every segment's offloaded third", got, want)
	}
}

// A need smaller than one entry releases the whole entry, never a part.
func TestEvictNeverSplitsAnEntry(t *testing.T) {
	for _, need := range []int64{1, evEntry - 1, evEntry} {
		t.Run(fmt.Sprint(need), func(t *testing.T) {
			s := journalStats{Segments: []journal.SegmentInfo{evSealed(1, evEntry)}, Entries: evOne(evHeld(1, 0, true))}
			units := evict(testNow, s, need)
			if len(units) != 1 || !slices.Equal(units[0].extents, []journal.Extent{{Off: 0, Len: evEntry}}) {
				t.Errorf("evict(need %d) = %v, want one unit of the whole entry [0, %d)", need, units, evEntry)
			}
		})
	}
}

// repackDue answers true once unreclaimed bytes reach the threshold of the
// maximum, and at capacity with nothing unreclaimed: where one more segment
// would pass the maximum, as the journal refuses one, so a maximum that is
// no multiple of the segment cap is reached short of it. Never for a journal
// with no maximum.
func TestRepackDue(t *testing.T) {
	const (
		segCap    = 256 << 20
		maxBytes  = 12*segCap + segCap/2 // twelve and a half segments
		threshold = 0.25
		at        = int64(threshold * maxBytes)
	)
	for _, c := range []struct {
		name              string
		max, used, unrecl int64
		want              bool
	}{
		{name: "one byte below the threshold", max: maxBytes, used: 6 * segCap, unrecl: at - 1},
		{name: "at the threshold", max: maxBytes, used: 6 * segCap, unrecl: at, want: true},
		{name: "one more segment fits", max: maxBytes, used: 11 * segCap},
		{name: "exactly one segment left", max: 12 * segCap, used: 11 * segCap},
		{name: "twelve segments of twelve and a half, refused", max: maxBytes, used: 12 * segCap, want: true},
		{name: "at a maximum of whole segments", max: 12 * segCap, used: 12 * segCap, want: true},
		{name: "a maximum below one segment", max: segCap / 2, want: true},
		{name: "no maximum", used: maxBytes, unrecl: maxBytes},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := journalStats{MaxBytes: c.max, UsedBytes: c.used, UnreclaimedBytes: c.unrecl, SegmentCap: segCap, RepackThreshold: threshold}
			if got := repackDue(s); got != c.want {
				t.Errorf("repackDue(max %d, used %d, unreclaimed %d, segment cap %d) = %v, want %v", c.max, c.used, c.unrecl, int64(segCap), got, c.want)
			}
		})
	}
}
