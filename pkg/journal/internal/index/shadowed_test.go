package index

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// The rebuild hands over each piece of a record a same-version copy of a
// higher sequence number took over, and only those: a record a copy covers
// in part is answered over the covered piece, never over the piece it still
// serves itself.
func TestRebuildTakesTheShadowedPiecesOfARecord(t *testing.T) {
	ix := New(1 << 20)
	b := newRebuilder(&ix.fs, &Counters{})
	whole, part := fid(1), fid(2)
	v := Numbers{Version: core.Version{Counter: 5}}
	for _, r := range []Record{
		// whole: S [0,16) in segment 2, its copy [0,16) in segment 3.
		{Kind: RecWrite, File: whole, Tag: 1, Segment: 2, At: 64, Off: 0, Len: 16, Numbers: Numbers{Version: v.Version, Seq: 10}},
		{Kind: RecWrite, File: whole, Tag: 1, Segment: 3, At: 64, Off: 0, Len: 16, Numbers: Numbers{Version: v.Version, Seq: 20}},
		// part: S [0,16) in segment 2, a copy of its [0,8) alone in segment 3.
		{Kind: RecWrite, File: part, Tag: 1, Segment: 2, At: 128, Off: 0, Len: 16, Numbers: Numbers{Version: v.Version, Seq: 11}},
		{Kind: RecWrite, File: part, Tag: 1, Segment: 3, At: 128, Off: 0, Len: 8, Numbers: Numbers{Version: v.Version, Seq: 21}},
	} {
		if err := b.Feed(r); err != nil {
			t.Fatalf("Feed: %v", err)
		}
	}
	if err := b.Finish(core.Version{}); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	got := ix.TakeShadowed()
	if ps := got[whole]; len(ps) != 1 || ps[0].Seq != 10 || ps[0].Extent != (core.Extent{Off: 0, Len: 16}) || ps[0].Record != (RecordAt{Segment: 2, Offset: 64}) {
		t.Errorf("TakeShadowed()[whole] = %+v, want S's [0,16) at seq 10 in segment 2", ps)
	}
	if ps := got[part]; len(ps) != 1 || ps[0].Seq != 11 || ps[0].Extent != (core.Extent{Off: 0, Len: 8}) {
		t.Errorf("TakeShadowed()[part] = %+v, want S's covered [0,8) at seq 11 alone, never its [8,16)", ps)
	}
	if again := ix.TakeShadowed(); len(again) != 0 {
		t.Errorf("a second TakeShadowed() = %+v, want nothing", again)
	}
}
