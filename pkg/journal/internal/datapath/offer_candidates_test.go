package datapath

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// TestDirtyCandidatesNewestContentWinsOverTheWholeSet checks the reduction of
// the dirty content an offer may carry: where pieces overlap — held or
// retained, at whatever start offsets — the higher content version's bytes
// are the ones that survive, cut to the part no newer candidate covers, and
// what comes back is disjoint and in offset order.
//
// The shape the check plants, two overlapping retained pieces at different
// start offsets with a held piece over the middle of the older one, is the
// one an offset-ordered merge decides wrongly: taking the lower-offset
// piece first would carry the older version's bytes where the newer
// retained copy lies. Whether the index ever produces it among pieces that
// pass Through's filter is a question the caller answers; the reduction
// itself holds whatever it is handed.
func TestDirtyCandidatesNewestContentWinsOverTheWholeSet(t *testing.T) {
	var through core.Version
	through.Counter = 5 // every planted version is at or below it
	piece := func(off, n int64, v uint64) index.Piece {
		return index.Piece{
			Extent:  core.Extent{Off: off, Len: n},
			Record:  index.RecordAt{Segment: core.SegmentID(v), Offset: uint32(v)},
			Version: core.Version{Counter: v}, Seq: core.Seq(v),
		}
	}
	retain := func(p index.Piece, by uint64) index.Retained {
		return index.Retained{Piece: p, By: core.Version{Counter: by}}
	}

	// The older retained piece spans [4,16) at v1; the newer one [8,20) at
	// v3; a held piece covers [12,18) at v5; another held piece sits at [0,2)
	// at v2, outside everything.
	held := []index.Piece{piece(12, 6, 5), piece(0, 2, 2)}
	retained := []index.Retained{retain(piece(4, 12, 1), 6), retain(piece(8, 12, 3), 7)}

	got := dirtyCandidates(held, retained, through)
	var out []struct {
		off, n int64
		v      uint64
	}
	for _, c := range got {
		if c.p.Record.Segment == 0 && c.p.Record.Offset == 0 && c.p.Extent.Off != 0 {
			t.Fatalf("candidate %+v holds a zero record", c)
		}
		out = append(out, struct {
			off, n int64
			v      uint64
		}{c.at.Off, c.at.Len, c.p.Version.Counter})
	}
	// The held piece at [12,18)@v5 survives whole; the newer retained piece
	// contributes [8,12)@v3 to its left and [18,20)@v3 to its right; the
	// older one only [4,8)@v1, before the newer copy took over; the
	// untouched held piece keeps [0,2)@v2.
	want := []struct {
		off, n int64
		v      uint64
	}{{0, 2, 2}, {4, 4, 1}, {8, 4, 3}, {12, 6, 5}, {18, 2, 3}}
	if !slices.Equal(out, want) {
		t.Fatalf("the candidates came out %+v, want %+v: newest content wins over the whole set, in offset order", out, want)
	}

	// The same pieces in the other insertion order answer the same: the
	// reduction's rule is on content, not on the slices it reads.
	slices.Reverse(held)
	slices.Reverse(retained)
	if again := dirtyCandidates(held, retained, through); !slices.Equal(got, again) {
		t.Fatalf("the candidates shifted with the input order: %+v, then %+v", got, again)
	}
}
