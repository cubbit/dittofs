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
		b := durable(t, f, n)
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
// over the header-only records epic 9b appends — release, offloaded, hold,
// unhold and stamp; the unmark has a row of its own below — on a sealed
// segment read by its catalog and on an active one the open scans: the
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
			flipKindMatrix(t, k)
		}
	}
}

// TestDamage_BitFlipUnmark is the matrix's unmark row: a flipped unmark
// record must leave its extent dirty — RFC 28 section 3.3 clears the bit an
// unread unmark decided, the safe direction, and a bit no record justifies
// would let eviction drop content whose only copy is here (section 3.2) —
// never let the offloaded record before it set the bit again.
func TestDamage_BitFlipUnmark(t *testing.T) {
	for _, k := range flipKinds {
		if k.kind == kindUnmark {
			flipKindMatrix(t, k)
		}
	}
}

// flipKindMatrix runs k's sampled flips on both sites, each a subtest.
func flipKindMatrix(t *testing.T, k kindSite) {
	t.Helper()

	var offs []int
	for w := 0; w < raw.RecordHeaderSize; w += 8 {
		offs = append(offs, w)
	}
	for b := 0; b < k.body; b++ {
		offs = append(offs, raw.RecordHeaderSize+b)
	}
	for _, scanned := range []bool{false, true} {
		site := "catalogued"
		if scanned {
			site = "scanned"
		}
		for _, off := range offs {
			t.Run(fmt.Sprintf("%s/%s/byte_%d", k.name, site, off), func(t *testing.T) {
				flipKindRecord(t, k, scanned, off)
			})
		}
	}
}

// flipKindRecord appends k's record over a synced write of file 0, flips
// bit off%8 of byte off of it — on a closed journal, or on the open one's
// active segment for scanned — opens the journal again and checks what the
// open serves.
func flipKindRecord(t *testing.T, k kindSite, scanned bool, off int) {
	t.Helper()

	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	p := distinct(1, 4096)
	v := write(t, h, id, 0, p)
	syncFile(t, h, id)
	k.make(t, h, id, v)
	syncFile(t, h, id)

	where := fmt.Sprintf("bit %d of byte %d of the %s record", off%8, off, k.name)
	var err error
	if scanned {
		name, at := recordOf(t, f, k.kind)
		flipBit(t, f, name, at+int64(off), uint(off%8))
		err = f.TryCrash()
	} else {
		f.Shutdown()
		name, at := recordOf(t, f, k.kind)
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
	if k.kind == kindOffloaded || k.kind == kindUnmark {
		for _, e := range entries(t, f, id) {
			if e.Kind == journal.EntryHeld && e.Offloaded {
				t.Fatalf("after %s the extent %+v reads offloaded, want it dirty: a lost %s record costs a redundant offload, never a bit no record sets", where, e.Extent, k.name)
			}
		}
	}
}
