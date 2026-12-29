package reclaim

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// TestSegClassesMirrorsRecs pins the per-segment class index against the
// record registry across registrations, duplicate placements and releases.
func TestSegClassesMirrorsRecs(t *testing.T) {
	tr := New(index.New(1<<20), nil)
	check := func(stage string) {
		t.Helper()
		tr.rm.Lock()
		defer tr.rm.Unlock()
		want := map[core.SegmentID]map[recId]int{}
		for _, rs := range tr.recs {
			for rec, n := range rs {
				if want[rec.Seg] == nil {
					want[rec.Seg] = map[recId]int{}
				}
				want[rec.Seg][identityOf(rec)] += n
			}
		}
		if len(want) != len(tr.segClasses) {
			t.Fatalf("%s: segClasses has %d segments, want %d", stage, len(tr.segClasses), len(want))
		}
		for seg, ws := range want {
			gs := tr.segClasses[seg]
			if len(gs) != len(ws) {
				t.Fatalf("%s: segment %d segClasses has %d classes, want %d", stage, seg, len(gs), len(ws))
			}
			for id, n := range ws {
				if gs[id] != n {
					t.Fatalf("%s: segment %d class count = %d, want %d", stage, seg, gs[id], n)
				}
			}
		}
		for seg := range tr.segClasses {
			if _, ok := want[seg]; !ok {
				t.Fatalf("%s: segClasses names segment %d with no recs", stage, seg)
			}
		}
	}
	rec := func(file byte, seq core.Seq, seg core.SegmentID) Rec {
		var id core.FileID
		var b [16]byte
		b[0] = file
		id = core.NewFileID(b)
		return Rec{Kind: format.KindWrite, File: id, Seg: seg,
			Ext:  core.Extent{Off: 0, Len: 4096},
			Pair: index.Numbers{Version: core.Version{Counter: uint64(seq)}, Seq: seq},
			Seq:  seq}
	}
	a := rec(1, 1, 1)
	aMate := a
	aMate.Seg = 2
	tr.Register(a)
	tr.Register(a)
	tr.Register(aMate)
	check("registrations")
	if busy, release := tr.MarkClassesInFlight(1); busy != nil {
		t.Fatalf("MarkClassesInFlight(1) = %v, want nil", busy)
	} else {
		release()
	}
	check("class marks")
	tr.Unregister(a)
	check("one release")
	tr.Unregister(a)
	tr.Unregister(aMate)
	check("all releases")
	if len(tr.segClasses) != 0 {
		t.Fatalf("segClasses after all releases = %v, want empty", tr.segClasses)
	}
}
