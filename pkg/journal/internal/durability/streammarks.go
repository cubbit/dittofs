package durability

import (
	"cmp"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// SeedMarks sets the figure of each stream's last completed sync to what the
// open recovered of it, one mark per stream. It is called once, before the
// layer serves, and the figure only rises from there.
func (d *Durability) SeedMarks(marks []core.SyncMark) {
	m := slices.Clone(marks)
	slices.SortFunc(m, func(a, b core.SyncMark) int { return cmp.Compare(a.Stream, b.Stream) })
	d.lastMarks.Store(&m)
}

// Marks returns the figure: per stream, the mark of its last completed sync,
// or, until the stream's next sync after an open, what that open recovered of
// it, ordered by stream. The slice belongs to the caller. It reads one atomic
// pointer, so it takes no lock a write holds.
//
// decision: the figure follows the marks Sync returns, so a sync no caller
// named a file for, the timer's, raises nothing: a mark proves the records a
// call named, not the stream's whole synced prefix. It never falls after the
// seed, which is the open's own lowering of what the device lost.
func (d *Durability) Marks() []core.SyncMark {
	if p := d.lastMarks.Load(); p != nil {
		return slices.Clone(*p)
	}
	return nil
}

// MarksView returns Marks without copying; the caller must not mutate or
// retain the slice, which a concurrent RaiseMarks may replace.
func (d *Durability) MarksView() []core.SyncMark {
	if p := d.lastMarks.Load(); p != nil {
		return *p
	}
	return nil
}

// RaiseMarks raises each stream's entry of the figure to the mark given for
// it where that mark is newer, and adds a stream the figure has no entry for.
// A mark not newer than the entry changes nothing. Concurrent calls merge:
// each retries over the figure it lost the swap to.
func (d *Durability) RaiseMarks(marks []core.SyncMark) {
	if len(marks) == 0 {
		return
	}
	for {
		old := d.lastMarks.Load()
		var cur []core.SyncMark
		if old != nil {
			cur = *old
		}
		changed := false
		for _, m := range marks {
			i, found := slices.BinarySearchFunc(cur, m.Stream, func(e core.SyncMark, s uint32) int { return cmp.Compare(e.Stream, s) })
			if !found || d.markNewer(m, cur[i]) {
				changed = true
				break
			}
		}
		if !changed {
			return
		}
		next := slices.Clone(cur)
		for _, m := range marks {
			i, found := slices.BinarySearchFunc(next, m.Stream, func(e core.SyncMark, s uint32) int { return cmp.Compare(e.Stream, s) })
			switch {
			case !found:
				next = slices.Insert(next, i, m)
			case d.markNewer(m, next[i]):
				next[i] = m
			}
		}
		if d.lastMarks.CompareAndSwap(old, &next) {
			return
		}
	}
}

// figurePast reports that the figure holds its stream's mark in another
// segment than m's, which m does not raise.
//
// decision: a Sync returns no mark for a removal record in a sealed segment
// the figure is past, so a loss of that record later goes uncounted. The
// figure holds one mark per stream and only rises, so no caller could ever
// record the record's own, and one that waits until it has would wait for
// ever. Withdraw this if the figure comes to hold a stream's earlier marks.
func (d *Durability) figurePast(m core.SyncMark) bool {
	for _, e := range d.Marks() {
		if e.Stream == m.Stream {
			return e.Segment != m.Segment && !d.markNewer(m, e)
		}
	}
	return false
}

// markNewer reports that a is a later mark of a stream than b.
//
// In one segment the mark synced through further is later, whatever the
// sequence numbers of the records it names: a sequence number is drawn before
// the append, so two files of a stream can place their records in the
// opposite order. Across segments the mark in the segment the stream appends
// to now is later, since a stream only moves forward: a copy the open or a
// failed window made lands in the segment the stream takes next, and a
// segment the stream left is behind it. While the stream's last segment is
// sealing or sealed and reports no open segment, a mark naming that last
// segment is still later than one of a segment before it: a removal record
// proved while its segment seals must not be dropped. When neither mark is
// the open segment nor the stream's last one, the stream's first-seen segment
// order places them within its history; beyond that horizon, nothing orders
// them and the entry the figure holds stays.
//
// decision: neither segment ids nor sequence numbers order marks across
// segments. An id says when a segment was made, not when its records were
// appended, a spare made early being used after a copy segment made later;
// and a re-appended copy keeps its record's number, so a copy's mark carries a
// lower one than the ended segment's last. The stream's own segment order
// (markOrderHistory segments, oldest evicted) orders a mark across segments
// where it remembers both; a pair beyond the history is left on the entry the
// figure holds. Overturned if a stream can append to a segment other than the
// one it reports open.
func (d *Durability) markNewer(a, b core.SyncMark) bool {
	if a.Segment == b.Segment {
		if a.Through != b.Through {
			return a.Through > b.Through
		}
		if a.Offset != b.Offset {
			return a.Offset > b.Offset
		}
		return a.Sequence > b.Sequence
	}
	if open, ok := d.openSegmentOf(a.Stream); ok {
		switch uint64(open) {
		case a.Segment:
			return true
		case b.Segment:
			return false
		}
	}
	if oa, ok := d.segmentOrderOf(a.Stream, core.SegmentID(a.Segment)); ok {
		if ob, ok := d.segmentOrderOf(a.Stream, core.SegmentID(b.Segment)); ok {
			return oa > ob
		}
	}
	if last, ok := d.lastSegmentOf(a.Stream); ok {
		switch uint64(last) {
		case a.Segment:
			return true
		case b.Segment:
			return false
		}
	}
	return false
}

// segmentOrderOf returns the order in which the stream first saw seg, when
// the stream remembers it.
func (d *Durability) segmentOrderOf(no uint32, seg core.SegmentID) (uint64, bool) {
	d.mu.Lock()
	st := d.made[no]
	d.mu.Unlock()
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	o, ok := st.segOrder[seg]
	st.mu.Unlock()
	return o, ok
}

// lastSegmentOf is the newest segment the stream is known to have reached,
// whether or not it is still open: a segment a seal closed reports no open
// segment, and a mark proved there still has to raise the figure past an
// older one. It is false for a stream the layer does not know.
func (d *Durability) lastSegmentOf(no uint32) (core.SegmentID, bool) {
	d.mu.Lock()
	st := d.made[no]
	d.mu.Unlock()
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	seg, ok := st.lastSeg, st.haveLast
	st.mu.Unlock()
	return seg, ok
}

// openSegmentOf is the segment the stream appends to, false before Start, for
// a stream the layer has none of, and while the stream's segment is sealing,
// sealed or ended.
func (d *Durability) openSegmentOf(stream uint32) (core.SegmentID, bool) {
	streams := d.streams.Load()
	if streams == nil || int(stream) >= streams.Len() {
		return 0, false
	}
	return streams.Stream(int(stream)).OpenSegment()
}
