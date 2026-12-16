//go:build journal_conformance

package conformance

import (
	"fmt"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The kind codes RFC 28 §2.3's record table spells, one constant per kind the
// flip matrix visits: the byte the raw header carries and the raw fixtures
// compare, named here because the conformance checks may not import the
// journal's internal packages.
const (
	kindRelease   uint8 = 3
	kindOffloaded uint8 = 8
	kindUnmark    uint8 = 9
	kindHold      uint8 = 11
	kindUnhold    uint8 = 12
	kindStamp     uint8 = 13
)

// cutBodyBytes is the width of the cut a hold, unhold or stamp record's
// body carries, the bytes the flip matrix visits beside the header's words.
const cutBodyBytes = 8

// kindSite is one header-only kind of the flip matrix: the record it
// appends over a synced write of file 0, and its body's width in bytes —
// cutBodyBytes where the record's body carries a cut, zero where it has
// none.
type kindSite struct {
	name string
	kind uint8
	body int
	make func(t *testing.T, h *journal.Handle, id journal.FileID, v journal.Version)
}

var flipKinds = []kindSite{
	{"release", kindRelease, 0, func(t *testing.T, h *journal.Handle, id journal.FileID, v journal.Version) {
		mark(t, h, id, ext(0, 4096), v)
		release(t, h, id, ext(0, 4096))
	}},
	{"offloaded", kindOffloaded, 0, func(t *testing.T, h *journal.Handle, id journal.FileID, v journal.Version) {
		mark(t, h, id, ext(0, 4096), v)
	}},
	{"unmark", kindUnmark, 0, func(t *testing.T, h *journal.Handle, id journal.FileID, v journal.Version) {
		mark(t, h, id, ext(0, 4096), v)
		unmark(t, h, id, ext(0, 4096))
	}},
	{"hold", kindHold, cutBodyBytes, func(t *testing.T, h *journal.Handle, id journal.FileID, v journal.Version) {
		hold(t, h, 7, id, v)
	}},
	{"unhold", kindUnhold, cutBodyBytes, func(t *testing.T, h *journal.Handle, id journal.FileID, v journal.Version) {
		hold(t, h, 7, id, v)
		unhold(t, h, 7)
	}},
	{"stamp", kindStamp, cutBodyBytes, func(t *testing.T, h *journal.Handle, id journal.FileID, v journal.Version) {
		if err := h.Stamp(t.Context(), id, v, 7); err != nil {
			t.Fatalf("stamp: %v", err)
		}
	}},
}

// recordOf returns the segment file name and offset of the last record of
// kind in the fixture's directory.
func recordOf(t *testing.T, f *journaltest.Fixture, kind uint8) (string, int64) {
	t.Helper()

	var name string
	at := int64(-1)
	for _, n := range names(t, f) {
		b, ok := segmentImage(t, f, n, false)
		if !ok {
			continue
		}
		for off := int64(raw.SegmentHeaderSize); off+raw.RecordHeaderSize <= int64(len(b)); off += 8 {
			if h, ok := rawParseReconcile(t, f, b[off:]); ok && h.Kind == kind {
				name, at = n, off
			}
		}
	}
	if at < 0 {
		t.Fatalf("precondition: no record of kind %d on disk", kind)
	}
	return name, at
}

// TestDamage_BitFlipHeaderOnlyKinds checks RFC 28 section 4.4's bit flips
// over the header-only records the journal appends — release, offloaded, hold,
// unhold and stamp; the unmark has a row of its own below — over a journal
// shut cleanly and one crashed, each open scanning the active segment: the
// flipped record fails its checksum, the open proceeds, and the file's read
// returns the bytes written or reads missing, never other bytes. A lost
// offloaded record leaves the extent dirty, so a flip only ever costs a
// redundant offload.
//
// decision: the flips are sampled, one per field rather than every bit: a
// bit of each byte of the cut a hold, unhold or stamp body carries, and one
// bit of each 8-byte word of the 96-byte header, each a fixture of its own,
// since a record the open drops stays dropped once its bytes are put back.
// One checksum covers the header and one the body, so every bit of a field
// meets the same check; the sampling bounds the matrix to a few hundred
// opens. Overturned by a record field whose damage some check other than a
// checksum decides, which would need every bit of it flipped.
func TestDamage_BitFlipHeaderOnlyKinds(t *testing.T) {
	for _, k := range flipKinds {
		if k.kind != kindUnmark {
			flipKindMatrix(t, k, false)
		}
	}
}

// TestDamage_BitFlipUnmark is the matrix's unmark row with nothing proving
// the unmark synced: it is the last record of the newest segment, which no
// later record, sync mark or seal covers. Both sites are the scan's — the
// journal shut cleanly and the journal crashed, each open walking the active
// segment — so a flipped header fails its checksum and the walk steps over
// it. RFC 28 section 3.3's torn-tail paragraph rules it: the record is
// treated as never written, no range is counted, the segment is not Damaged
// and no reconcile is owed, and the offloaded record before it justifies the
// bit, so the extent reads offloaded.
func TestDamage_BitFlipUnmark(t *testing.T) {
	for _, k := range flipKinds {
		if k.kind == kindUnmark {
			flipKindMatrix(t, k, false)
		}
	}
}

// TestDamage_BitFlipUnmarkProven is the same flips with a synced record
// written after the unmark, whose synced-through proves the flipped record
// synced: the corrupt-run paragraph of RFC 28 section 3.3 rules it, for an
// unmark as for every kind — the range counted, the segment Damaged and the
// metadata reconcile owed. Nothing feeds a header that failed its checksum,
// and a segment-local clear of the bit could not be complete, since an unmark
// can outrank an offloaded record in another segment; the reconcile
// re-establishes the unmark's effect, and section 3.2's reseed clears only a
// bit no ref justifies.
func TestDamage_BitFlipUnmarkProven(t *testing.T) {
	for _, k := range flipKinds {
		if k.kind == kindUnmark {
			flipKindMatrix(t, k, true)
		}
	}
}

// TestDamage_BitFlipUnmarkCatalogued is the unmark's one site read by its
// catalog: the unmark sits in a segment sealed full and named by its
// successor, so the open reads it by the footer's entries, and a flipped
// header there has no word to hold its entry to — the entry stands in for it
// and the unmark feeds on that word. The extent reads dirty, the safe
// direction, whichever field of the header flipped.
func TestDamage_BitFlipUnmarkCatalogued(t *testing.T) {
	for w := 0; w < raw.RecordHeaderSize; w += 8 {
		t.Run(fmt.Sprintf("unmark/byte_%d", w), func(t *testing.T) {
			f := journaltest.New(t)
			h, id := f.Share(0), journaltest.File(0)
			p := distinct(1, 4096)
			v := write(t, h, id, 0, p)
			syncFile(t, h, id)
			mark(t, h, id, ext(0, 4096), v)
			unmark(t, h, id, ext(0, 4096))
			syncFile(t, h, id)
			// Fill the unmark's own stream until it rolls: a filler file
			// placed by the room would land on the other stream and leave
			// the unmark active.
			unmarkSeg := entryAt(t, f, id, 0).Location.Segment
			const size = 64 << 10
			fillBase := int64(1 << 20)
			rolled := false
			for n := 0; n <= 2*journaltest.FixtureSegmentCap/size; n++ {
				off := fillBase + int64(n)*int64(size)
				write(t, h, id, off, pattern(fmtTag("fill", 0, 0, off), size))
				if entryAt(t, f, id, off).Location.Segment != unmarkSeg {
					rolled = true
					break
				}
			}
			if !rolled {
				t.Fatalf("the unmark's segment %d never rolled", unmarkSeg)
			}
			f.Shutdown()

			name, at := recordOf(t, f, kindUnmark)
			if name != segmentName(unmarkSeg) {
				t.Fatalf("precondition: the unmark is in %s, want the sealed segment %s", name, segmentName(unmarkSeg))
			}
			flipBit(t, f, name, at+int64(w), uint(w%8))
			if err := f.TryReopen(); err != nil {
				t.Fatalf("the open after bit %d of byte %d of the unmark record: %v, want it to proceed past the record", w%8, w, err)
			}
			if f.J.Stats().Recovery.CatalogSegments == 0 {
				t.Fatalf("precondition: recovery read no segment by its catalog: %+v", f.J.Stats().Recovery)
			}
			got, missing := readBack(t, f.Share(0), id, 0, int64(len(p)))
			if len(missing) != 0 || !slices.Equal(got, p) {
				t.Fatalf("the read after bit %d of byte %d of the unmark record = %d bytes missing %v, want the %d bytes written", w%8, w, len(got), missing, len(p))
			}
			held := 0
			for _, e := range entries(t, f, id) {
				if e.Kind != journal.EntryHeld {
					continue
				}
				held++
				if e.Offloaded {
					t.Fatalf("after bit %d of byte %d of the unmark record the extent %+v reads offloaded, want it dirty: the unmark's entry stands for its rotted header", w%8, w, e.Extent)
				}
			}
			if held == 0 {
				t.Fatalf("after bit %d of byte %d of the unmark record the file holds %d extents, want at least one held for the dirty claim to judge", w%8, w, held)
			}
		})
	}
}

// flipKindMatrix runs k's sampled flips on both sites, each a subtest.
func flipKindMatrix(t *testing.T, k kindSite, proven bool) {
	t.Helper()

	var offs []int
	for w := 0; w < raw.RecordHeaderSize; w += 8 {
		offs = append(offs, w)
	}
	for b := 0; b < k.body; b++ {
		offs = append(offs, raw.RecordHeaderSize+b)
	}
	for _, scanned := range []bool{false, true} {
		site := "shutdown"
		if scanned {
			site = "crashed"
		}
		for _, off := range offs {
			t.Run(fmt.Sprintf("%s/%s/byte_%d", k.name, site, off), func(t *testing.T) {
				flipKindRecord(t, k, scanned, proven, off)
			})
		}
	}
}

// flipKindRecord appends k's record over a synced write of file 0, flips
// bit off%8 of byte off of it — on a closed journal, or on the open one's
// active segment for scanned — opens the journal again and checks what the
// open serves.
func flipKindRecord(t *testing.T, k kindSite, scanned, proven bool, off int) {
	t.Helper()

	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	p := distinct(1, 4096)
	v := write(t, h, id, 0, p)
	syncFile(t, h, id)
	k.make(t, h, id, v)
	syncFile(t, h, id)
	if proven {
		// A synced record after the flipped one: its synced-through is the
		// proof the flipped record synced.
		write(t, h, id, int64(len(p)), distinct(2, 4096))
		syncFile(t, h, id)
	}

	where := fmt.Sprintf("bit %d of byte %d of the %s record", off%8, off, k.name)
	var (
		err  error
		name string
		at   int64
	)
	if scanned {
		name, at = recordOf(t, f, k.kind)
		flipBit(t, f, name, at+int64(off), uint(off%8))
		err = f.TryCrash()
	} else {
		f.Shutdown()
		name, at = recordOf(t, f, k.kind)
		flipBit(t, f, name, at+int64(off), uint(off%8))
		err = f.TryReopen()
	}
	if err != nil {
		t.Fatalf("the open after %s: %v, want it to proceed past the record", where, err)
	}
	got, missing := readBack(t, f.Share(0), id, 0, int64(len(p)))
	for i := range got {
		inMissing := slices.ContainsFunc(missing, func(e journal.Extent) bool {
			return e.Off <= int64(i) && int64(i) < e.Off+e.Len
		})
		if !inMissing && got[i] != p[i] {
			t.Fatalf("the read after %s served byte %d as %#x, want the %#x written or the byte missing", where, i, got[i], p[i])
		}
	}
	if k.kind == kindOffloaded {
		for _, e := range entries(t, f, id) {
			if e.Kind == journal.EntryHeld && e.Offloaded {
				t.Fatalf("after %s the extent %+v reads offloaded, want it dirty: a lost %s record costs a redundant offload, never a bit no record sets", where, e.Extent, k.name)
			}
		}
	}
	if k.kind == kindUnmark {
		rec := f.J.Stats().Recovery
		counted := slices.ContainsFunc(rec.Ranges, func(r journal.NamedRange) bool { return segmentName(r.Segment) == name && r.Start <= at && at < r.End })
		damaged := slices.ContainsFunc(f.J.Inspect().Segments(), func(si journal.SegmentInfo) bool { return segmentName(si.ID) == name && si.Damaged })
		if proven {
			if !rec.Owed || !counted || !damaged {
				t.Fatalf("after %s the counted ranges are %+v, owed %v, damaged %v, want a range of %s over the record at %d, the reconcile owed and the segment Damaged", where, rec.Ranges, rec.Owed, damaged, name, at)
			}
			return
		}
		// decision: a flipped unmark nothing proves synced is an unproven
		// tail, which RFC 28 section 3.3's torn-tail paragraph treats as never
		// written: no range, no damage, nothing owed, and the extent reads
		// offloaded, the durable word of the offloaded record before it. Unmark
		// now waits for its record before returning, but a synced-then-flipped
		// unmark is still indistinguishable from an unsynced one when no marks
		// reach the open: the bytes that would name it are gone, and the later
		// Sync's marks are the only proof. Overturned by a recovery that can
		// prove the unmark from the record alone.
		if rec.Owed || counted || damaged {
			t.Fatalf("after %s the counted ranges are %+v, owed %v, damaged %v, want the unproven tail treated as never written: no range, not Damaged, nothing owed", where, rec.Ranges, rec.Owed, damaged)
		}
		offloaded := false
		for _, e := range entries(t, f, id) {
			if e.Kind == journal.EntryHeld && e.Offloaded {
				offloaded = true
			}
		}
		if !offloaded {
			t.Fatalf("after %s the extent reads dirty, want it offloaded: the offloaded record before the never-written unmark justifies the bit", where)
		}
	}
}
