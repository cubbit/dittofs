package journal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
)

// offloadWrite writes p at off through h, waiting out a spare refusal as
// writeAtReady does, and returns the version.
func offloadWrite(t *testing.T, h *Handle, id FileID, off int64, p []byte) Version {
	t.Helper()
	return writeAtReady(t, h, id, off, p)
}

// offloadFill fills p at off through h at version v, reading the file's
// change version first, as a caller that found the extent missing would.
func offloadFill(t *testing.T, h *Handle, id FileID, off int64, p []byte, v Version) {
	t.Helper()
	buf := make([]byte, 1)
	_, _, _, asOf, err := h.ReadAt(t.Context(), id, off, buf)
	if err != nil {
		t.Fatalf("read the change version at %d: %v", off, err)
	}
	if err := h.Fill(t.Context(), id, off, p, asOf, v); err != nil {
		var ns *NoSpaceError
		if errors.As(err, &ns) && ns.Limit == LimitSpare {
			if werr := h.j.core.WaitSpares(t.Context()); werr != nil {
				t.Fatalf("WaitSpares after a fill refused at the spare limit: %v", werr)
			}
			if err := h.Fill(t.Context(), id, off, p, asOf, v); err != nil {
				t.Fatalf("fill %d bytes at %d: %v", len(p), off, err)
			}
			return
		}
		t.Fatalf("fill %d bytes at %d: %v", len(p), off, err)
	}
}

// joinHeld sorts held by offset and joins the neighbours that touch at one
// version, so a check compares what was carried whatever records it was cut
// into. Empty input answers empty, never a panic: an offer that carried
// nothing is a finding a check asserts on, not one it crashes past.
func joinHeld(hs []Held) []Held {
	if len(hs) == 0 {
		return nil
	}
	out := slices.Clone(hs)
	slices.SortFunc(out, func(a, b Held) int {
		if a.Extent.Off < b.Extent.Off {
			return -1
		}
		if a.Extent.Off > b.Extent.Off {
			return 1
		}
		return 0
	})
	j := 0
	for i := 1; i < len(out); i++ {
		last := &out[j]
		if last.Version == out[i].Version && last.Extent.Off+last.Extent.Len == out[i].Extent.Off {
			last.Extent.Len += out[i].Extent.Len
			continue
		}
		j++
		out[j] = out[i]
	}
	return out[:j+1]
}

// joinOffered joins the offered extents that touch at one version, so a
// check compares what was offered whatever records it was cut into. Empty
// input answers empty, never a panic: an offer that carried nothing is a
// finding a check asserts on, not one it crashes past.
func joinOffered(os []OfferedExtent) []OfferedExtent {
	if len(os) == 0 {
		return nil
	}
	out := slices.Clone(os)
	slices.SortFunc(out, func(a, b OfferedExtent) int {
		if a.Extent.Off < b.Extent.Off {
			return -1
		}
		if a.Extent.Off > b.Extent.Off {
			return 1
		}
		return 0
	})
	j := 0
	for i := 1; i < len(out); i++ {
		last := &out[j]
		if last.Version == out[i].Version && last.Extent.Off+last.Extent.Len == out[i].Extent.Off {
			last.Extent.Len += out[i].Extent.Len
			continue
		}
		j++
		out[j] = out[i]
	}
	return out[:j+1]
}

// offeredAt reads n bytes at off through the offer's reader.
func offeredAt(t *testing.T, o Offer, off, n int64) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := o.Offered.ReadAt(buf, off); err != nil {
		t.Fatalf("Offered.ReadAt(%d, %d) = %v, want nil", off, n, err)
	}
	return buf
}

// heldBits maps each held entry of the file that overlaps e to whether its
// offloaded bit is set, in offset order.
func heldBits(t *testing.T, j *Journal, id FileID, e Extent) []bool {
	t.Helper()
	es, err := j.Inspect().File(id)
	if err != nil {
		t.Fatalf("inspect the file: %v", err)
	}
	var bits []bool
	for _, en := range es {
		if en.Kind != EntryHeld || en.Extent.Off >= e.Off+e.Len || e.Off >= en.Extent.Off+en.Extent.Len {
			continue
		}
		bits = append(bits, en.Offloaded)
	}
	return bits
}

// TestOffload_AssemblesDirtyExtentsAtOrBelowThrough checks that the offer
// carries the held extents whose version is at or below Through, in offset
// order, each with its own version and no stamp, leaving the write above
// Through out, that the limit caps the call with a prefix, and that a read
// straddling an offered extent and the gap beside it fails whole.
func TestOffload_AssemblesDirtyExtentsAtOrBelowThrough(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	v1 := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'a'}, 4<<10))
	v2 := offloadWrite(t, h, id, 8<<10, bytes.Repeat([]byte{'b'}, 4<<10))
	v3 := offloadWrite(t, h, id, 16<<10, bytes.Repeat([]byte{'c'}, 4<<10))

	var o Offer
	if err := h.Offload(t.Context(), id, v2, 0, 0, func(_ context.Context, got Offer, _ func([]Extent) error) error {
		o = got
		// A read whose bytes straddle an offered extent and the gap beside it
		// fails whole, rather than returning the bytes it can: the offer ends
		// at the offered extents (RFC 1 s3.3), a read outside them fails.
		if _, err := o.Offered.ReadAt(make([]byte, 4<<10), 2<<10); !errors.Is(err, ErrNotOffered) {
			return fmt.Errorf("a read straddling the offered extents and the gap between them = %v, want ErrNotOffered", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("Offload through the second write: %v", err)
	}
	want := []OfferedExtent{
		{Extent: Extent{Off: 0, Len: 4 << 10}, Version: v1},
		{Extent: Extent{Off: 8 << 10, Len: 4 << 10}, Version: v2},
	}
	if !slices.Equal(o.Dirty, want) {
		t.Fatalf("the offer through the second write carried %+v, want %+v", o.Dirty, want)
	}
	if o.Oldest != v1 || o.Newest != v2 {
		t.Fatalf("the offer's versions run %v..%v, want %v..%v", o.Oldest, o.Newest, v1, v2)
	}
	for _, d := range o.Dirty {
		if d.Stamped || d.Cut != 0 {
			t.Fatalf("offered %+v stamped, want every extent offered with Stamped false", d)
		}
	}

	// A limit of 6 KiB covers the first extent whole and the second's first
	// 2 KiB: the larger extent is offered as a prefix ending at the limit.
	var prefix []byte
	if err := h.Offload(t.Context(), id, v3, 6<<10, 0, func(_ context.Context, got Offer, _ func([]Extent) error) error {
		o = got
		prefix = offeredAt(t, o, 8<<10, 2<<10)
		if _, err := o.Offered.ReadAt(make([]byte, 1), 8<<10+2<<10); !errors.Is(err, ErrNotOffered) {
			t.Fatalf("a read past the artificial end behind the limit = %v, want ErrNotOffered", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("Offload with a limit: %v", err)
	}
	want = []OfferedExtent{
		{Extent: Extent{Off: 0, Len: 4 << 10}, Version: v1},
		{Extent: Extent{Off: 8 << 10, Len: 2 << 10}, Version: v2},
	}
	if !slices.Equal(o.Dirty, want) {
		t.Fatalf("the limited offer carried %+v, want %+v", o.Dirty, want)
	}
	if !bytes.Equal(prefix, bytes.Repeat([]byte{'b'}, 2<<10)) {
		t.Fatalf("the limited offer served %q for the prefix, want the extent's first bytes", prefix)
	}
}

// TestOffload_OfferIsFrozenAndMarksOnlyOfferedVersions is the RFC's own
// example: a write over an offered extent while the callback runs changes
// what ReadAt serves, never what the offer returns or marks.
func TestOffload_OfferIsFrozenAndMarksOnlyOfferedVersions(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	const size = 256 << 10
	old := make([]byte, size)
	for i := range old {
		old[i] = byte('a' + i%26)
	}
	v1 := offloadWrite(t, h, id, 0, old)
	rewritten := bytes.Repeat([]byte{'z'}, 64<<10)

	var o Offer
	var after Version
	report := func([]Extent) error { return nil }
	if err := h.Offload(t.Context(), id, v1, 0, 0, func(_ context.Context, got Offer, rep func([]Extent) error) error {
		o, report = got, rep
		// The next offer runs through the version this write actually
		// carries: a write the spare pool refused once is retried by
		// offloadWrite, and the refused take spends the version it drew, so
		// the retried write's version can sit one above the first draw's.
		after = offloadWrite(t, h, id, 64<<10, rewritten)

		if got := offeredAt(t, o, 0, size); !bytes.Equal(got, old) {
			t.Fatalf("the offer's reader returned other bytes after a write over an offered extent, want the bytes it was offered")
		}
		buf := make([]byte, 64<<10)
		if _, _, _, _, err := h.ReadAt(t.Context(), id, 64<<10, buf); err != nil {
			t.Fatalf("ReadAt during the offer: %v", err)
		}
		if !bytes.Equal(buf, rewritten) {
			t.Fatalf("ReadAt during the offer returned the offered bytes, want the superseding write's")
		}
		if _, err := o.Offered.ReadAt(make([]byte, 1), size); !errors.Is(err, ErrNotOffered) {
			t.Fatalf("a read outside the offered extents = %v, want ErrNotOffered", err)
		}
		return rep([]Extent{{Off: 0, Len: size}})
	}); err != nil {
		t.Fatalf("Offload: %v", err)
	}

	// The report marked the offered bytes around the superseding write and
	// left its bytes dirty, so a later offer through its version carries
	// them.
	es, err := j.Inspect().File(id)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	for _, e := range es {
		if e.Kind != EntryHeld {
			continue
		}
		switch {
		case e.Extent.Off < 64<<10 || e.Extent.Off >= 128<<10:
			if !e.Offloaded {
				t.Fatalf("held entry %+v of the offered extent left dirty, want it marked offloaded", e)
			}
		default:
			if e.Offloaded {
				t.Fatalf("held entry %+v of the superseding write marked offloaded, want its bit unset", e)
			}
		}
	}
	var next Offer
	if err := h.Offload(t.Context(), id, after, 0, 0, func(_ context.Context, got Offer, _ func([]Extent) error) error {
		next = got
		return nil
	}); err != nil {
		t.Fatalf("Offload of the superseding write: %v", err)
	}
	if got, want := joinOffered(next.Dirty), []OfferedExtent{{Extent: Extent{Off: 64 << 10, Len: 64 << 10}, Version: next.Newest}}; !slices.Equal(got, want) {
		t.Fatalf("the next offer carried %+v, want only the superseding write's extent %+v", got, want)
	}

	// The offer ends with the callback: both its reader and its report fail.
	if _, err := o.Offered.ReadAt(make([]byte, 1), 0); !errors.Is(err, ErrOfferEnded) {
		t.Fatalf("a read after the callback returned = %v, want ErrOfferEnded", err)
	}
	if err := report([]Extent{{Off: 0, Len: 4 << 10}}); !errors.Is(err, ErrOfferEnded) {
		t.Fatalf("a report after the callback returned = %v, want ErrOfferEnded", err)
	}
}

// TestOffload_ReportIntersectsAndRejectsUnoffered checks that a report marks
// the offered part of what it names, and that one naming an extent nothing
// of which was offered is refused and marks nothing.
func TestOffload_ReportIntersectsAndRejectsUnoffered(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'a'}, 4<<10))

	var reportErr error
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, rep func([]Extent) error) error {
		reportErr = rep([]Extent{{Off: 1 << 20, Len: 4 << 10}})
		return nil
	}); err != nil {
		t.Fatalf("Offload: %v", err)
	}
	if !errors.Is(reportErr, ErrNotOffered) {
		t.Fatalf("a report naming an extent nothing of which was offered = %v, want ErrNotOffered", reportErr)
	}
	if got := heldBits(t, j, id, Extent{Off: 0, Len: 4 << 10}); slices.Equal(got, []bool{true}) {
		t.Fatalf("the refused report marked the offer's extent offloaded, want it left dirty")
	}

	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, rep func([]Extent) error) error {
		// Half in the offered extent, half past it: the offered half marks.
		return rep([]Extent{{Off: 2 << 10, Len: 4 << 10}})
	}); err != nil {
		t.Fatalf("Offload: %v", err)
	}
	es, err := j.Inspect().File(id)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	for _, e := range es {
		if e.Kind != EntryHeld {
			continue
		}
		wantSet := e.Extent.Off >= 2<<10
		if e.Offloaded != wantSet {
			t.Fatalf("held entry %+v has its offloaded bit %v, want %v: a partial report marks the intersection", e, e.Offloaded, wantSet)
		}
	}
}

// TestOffload_WidenCarriesNeighboursFrozen checks that widen carries the
// offloaded held extents contiguous with an offered dirty extent, counted in
// the offer's bounds, frozen while they are overwritten and released, and
// that a report naming them changes no bit.
func TestOffload_WidenCarriesNeighboursFrozen(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	left := bytes.Repeat([]byte{'l'}, 64<<10)
	middle := bytes.Repeat([]byte{'m'}, 64<<10)
	right := bytes.Repeat([]byte{'r'}, 64<<10)
	v := offloadWrite(t, h, id, 64<<10, middle)
	offloadFill(t, h, id, 0, left, v)
	offloadFill(t, h, id, 128<<10, right, v)

	var o Offer
	if err := h.Offload(t.Context(), id, v, 0, 64<<10, func(_ context.Context, got Offer, rep func([]Extent) error) error {
		o = got
		want := []Held{
			{Extent: Extent{Off: 0, Len: 64 << 10}, Version: v},
			{Extent: Extent{Off: 128 << 10, Len: 64 << 10}, Version: v},
		}
		if got := joinHeld(o.Neighbours); !slices.Equal(got, want) {
			t.Fatalf("the widened offer carried neighbours %+v, want %+v", got, want)
		}
		if o.Oldest != v || o.Newest != v {
			t.Fatalf("the widened offer's versions run %v..%v, want %v..%v", o.Oldest, o.Newest, v, v)
		}
		offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'x'}, 64<<10))
		// The overwrite's behind-seal lifts retained pieces; sync it before
		// the first read, or the lift can land between the two reads.
		if _, err := h.Sync(t.Context(), id); err != nil {
			t.Fatalf("sync the overwrite: %v", err)
		}
		if got := offeredAt(t, o, 0, 64<<10); !bytes.Equal(got, left) {
			t.Fatalf("the offer's reader returned other bytes for a neighbour overwritten during the offer")
		}
		if got := offeredAt(t, o, 128<<10, 64<<10); !bytes.Equal(got, right) {
			t.Fatalf("the offer's reader returned other bytes for a neighbour after an overwrite")
		}
		before, err := j.Inspect().File(id)
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		if err := rep([]Extent{{Off: 0, Len: 64 << 10}, {Off: 128 << 10, Len: 64 << 10}}); err != nil {
			t.Fatalf("report naming the neighbours: %v", err)
		}
		after, err := j.Inspect().File(id)
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		if !slices.EqualFunc(before, after, func(a, b IndexEntry) bool {
			return a.Kind == b.Kind && a.Extent == b.Extent && a.Version == b.Version && a.Offloaded == b.Offloaded
		}) {
			t.Fatalf("a report naming the neighbours changed the index: %+v, then %+v", before, after)
		}
		return nil
	}); err != nil {
		t.Fatalf("Offload with widen: %v", err)
	}
}

// TestOffload_PinCountReturnsToZero checks that an offer pins the segment its
// extent sits in for the callback's lifetime and no longer.
func TestOffload_PinCountReturnsToZero(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	v := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'a'}, 4<<10))
	if got := j.Stats().PinnedSegments; got != 0 {
		t.Fatalf("PinnedSegments = %d before any offer, want 0", got)
	}
	var inside int
	if err := h.Offload(t.Context(), id, v, 0, 0, func(_ context.Context, _ Offer, _ func([]Extent) error) error {
		inside = j.Stats().PinnedSegments
		return nil
	}); err != nil {
		t.Fatalf("Offload: %v", err)
	}
	if inside != 1 {
		t.Fatalf("PinnedSegments = %d inside the callback, want the one segment of the offered extent", inside)
	}
	if got := j.Stats().PinnedSegments; got != 0 {
		t.Fatalf("PinnedSegments = %d after the callback returned, want 0", got)
	}
}

// TestOffload_OffersLiveContentASupersederAboveThroughLeft checks that a
// version at or below Through that a write above Through overwrote is still
// offered, as the file's live content at its own version, and that nothing of
// the newer write is.
func TestOffload_OffersLiveContentASupersederAboveThroughLeft(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	const size = 4 << 10
	old := bytes.Repeat([]byte{'a'}, size)
	v1 := offloadWrite(t, h, id, 0, old)
	v2 := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'b'}, size))

	var o Offer
	var served []byte
	if err := h.Offload(t.Context(), id, v1, 0, 0, func(_ context.Context, got Offer, _ func([]Extent) error) error {
		o = got
		served = offeredAt(t, o, 0, size)
		return nil
	}); err != nil {
		t.Fatalf("Offload through the first write: %v", err)
	}
	want := []OfferedExtent{{Extent: Extent{Off: 0, Len: size}, Version: v1}}
	if got := joinOffered(o.Dirty); !slices.Equal(got, want) {
		t.Fatalf("the offer carried %+v, want the content the write above Through superseded, %+v", got, want)
	}
	if o.Newest != v1 || o.Newest.Compare(v2) >= 0 {
		t.Fatalf("the offer's newest version = %v, want %v: nothing above Through is offered", o.Newest, v1)
	}
	if !bytes.Equal(served, old) {
		t.Fatalf("the offer served other bytes than the superseded version held, want the live content")
	}
}

// TestOffload_LimitCutsTheLastExtentInOffsetOrder checks that the limit ends
// the offer on whichever extent in offset order it runs out on — held or
// live content a superseder above Through left — and that the artificial end
// is the offer's last, never a lower-offset one.
func TestOffload_LimitCutsTheLastExtentInOffsetOrder(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	id := fileOf(1)
	const size = 4 << 10

	v1 := offloadWrite(t, h, id, 8<<10, bytes.Repeat([]byte{'r'}, size)) // held, dirty
	v2 := offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'a'}, size))
	offloadWrite(t, h, id, 0, bytes.Repeat([]byte{'b'}, size)) // supersedes 2 above through

	// Through the second write: the held extent comes first in offset order,
	// the superseded live content second, and a limit of one and a half
	// extents takes the live content whole and the held extent's first half —
	// not the other way around, which an offset-blind walk would offer.
	var o Offer
	var held []byte
	if err := h.Offload(t.Context(), id, v2, 6<<10, 0, func(_ context.Context, got Offer, _ func([]Extent) error) error {
		o = got
		held = offeredAt(t, o, 8<<10, 2<<10)
		if _, err := o.Offered.ReadAt(make([]byte, 1), 8<<10+2<<10); !errors.Is(err, ErrNotOffered) {
			return fmt.Errorf("a read past the artificial end of the limited offer = %v, want ErrNotOffered", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("Offload with a limit over held and superseded content: %v", err)
	}
	want := []OfferedExtent{
		{Extent: Extent{Off: 0, Len: 4 << 10}, Version: v2},
		{Extent: Extent{Off: 8 << 10, Len: 2 << 10}, Version: v1},
	}
	if got := joinOffered(o.Dirty); !slices.Equal(got, want) {
		t.Fatalf("the limited offer carried %+v, want %+v: the artificial end belongs on the last extent in offset order", got, want)
	}
	if !bytes.Equal(held, bytes.Repeat([]byte{'r'}, 2<<10)) {
		t.Fatalf("the limited offer served %q for the prefix, want the held extent's first bytes", held)
	}
}

// TestOffloadMany_LimitFillsFilesInOrder checks that the limit is spent on
// the files in the order they are named, each filled before the next, the
// live content a write above Through superseded spending it too: a limit
// inside the second file's bytes offers the first whole, a prefix of the
// second, and the third nothing. A limit given to each file afresh offers
// the third some.
func TestOffloadMany_LimitFillsFilesInOrder(t *testing.T) {
	j := newTestJournal(t)
	withLimit(t, j)
	h, err := j.Share(1, 0, Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	const size = 4 << 10
	a, b, c := fileOf(1), fileOf(2), fileOf(3)
	va := offloadWrite(t, h, a, 0, bytes.Repeat([]byte{'a'}, size))
	offloadWrite(t, h, a, 0, bytes.Repeat([]byte{'A'}, size)) // supersedes va above its Through
	vb := offloadWrite(t, h, b, 0, bytes.Repeat([]byte{'b'}, size))
	vc := offloadWrite(t, h, c, 0, bytes.Repeat([]byte{'c'}, size))

	const limit = size + size/2 // a's superseded version whole, half of b's
	var got []Offer
	caps := []Capture{{ID: a, Through: va}, {ID: b, Through: vb}, {ID: c, Through: vc}}
	if err := h.OffloadMany(t.Context(), caps, limit, 0, func(_ context.Context, offers []Offer, _ func(FileID, []Extent) error) error {
		got = offers
		return nil
	}); err != nil {
		t.Fatalf("OffloadMany: %v", err)
	}
	if len(got) != len(caps) {
		t.Fatalf("%d offers, want one per file, %d", len(got), len(caps))
	}
	var spent [3]int64
	for i, o := range got {
		if o.ID != caps[i].ID {
			t.Fatalf("offer %d is file %v, want %v: offers follow the files' order", i, o.ID, caps[i].ID)
		}
		for _, x := range slices.Concat(o.Dirty, o.Superseded) {
			spent[i] += x.Extent.Len
		}
	}
	if want := [3]int64{size, size / 2, 0}; spent != want {
		t.Fatalf("bytes offered per file %v, want %v: each file filled before the next", spent, want)
	}
}
