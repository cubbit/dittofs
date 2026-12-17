package durability

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestLossRecordIsPinnedUntilItsRegistration: a loss record's append pins its
// segment inside the append, and the pin holds until the registration names
// the record, so no seal can retire the segment before the record is live.
func TestLossRecordIsPinnedUntilItsRegistration(t *testing.T) {
	var tr *reclaim.Tracker
	var checked, held bool
	var at core.SegmentID
	var rec reclaim.Rec
	r := newRigConfigured(t, 1, func(c *Config) {
		tr = reclaim.New(c.Index, nil)
		c.Pinner = tr
		c.LossRegistered = func(l Loss, seq core.Seq, loc segment.Location) {
			at, held, checked = loc.Segment, tr.Held(loc.Segment), true
			rec = reclaim.Rec{
				Kind: format.KindLoss, File: l.File, Seg: loc.Segment, Ext: l.Extent,
				Pair: index.Numbers{Version: l.Version, Seq: seq}, Seq: seq, Named: l.Seq,
				Tag: l.Share, Loc: loc,
			}
			tr.Register(rec)
		}
	})
	r.d.Start(r.streams)
	if _, err := r.d.Lose(context.Background(), Loss{
		Share: 1, File: file(1), Extent: core.Extent{Len: 4}, Version: core.Version{Counter: 1},
		Seq: 1, Reason: core.LossStale,
	}); err != nil {
		t.Fatalf("Lose: %v", err)
	}
	if !checked {
		t.Fatal("the loss registration hook never ran")
	}
	if !held {
		t.Fatalf("segment %d reads as unheld at the loss record's registration, want it pinned since the append", at)
	}
	if !tr.Held(at) {
		t.Fatalf("segment %d reads as unheld after the loss record's registration, want the record holding it", at)
	}
	tr.Unregister(rec)
	if tr.Held(at) {
		t.Fatalf("segment %d reads as held once the loss record's registration is released, want the append's pin released too", at)
	}
}

// TestReappendContentPinsItsNewSegmentUntilRepointed: a failed window's content
// re-append pins the segment its copy lands in inside the append, before the
// repoint names the record at the new place.
func TestReappendContentPinsItsNewSegmentUntilRepointed(t *testing.T) {
	prof.Watch(t, prof.Options{})
	var tr *reclaim.Tracker
	var checked, held bool
	var seg core.SegmentID
	f := file(1)
	fr := newFailRig(t, func(fr *failRig) {
		tr = reclaim.New(fr.ix, nil)
		fr.d.pinner = tr
		fr.d.afterAppend = func() {
			if checked {
				return
			}
			checked = true
			seg, _ = fr.streams.For(f).OpenSegment()
			held = tr.Held(seg)
		}
	})
	a, v := fr.publish(t, f, 0, "aaaa")
	fr.failSyncKeepingPages(t, a.Segment, errors.New("sync boom"))
	if err := mustReturn(t, "Sync", fr.syncAsync(context.Background(), f)); err != nil {
		t.Fatalf("Sync = %v, want nil", err)
	}
	if got := fr.awaitResolved(t); got != a.Segment {
		t.Fatalf("resolved segment %d, want %d", got, a.Segment)
	}
	if !checked {
		t.Fatal("the re-append's after-append hook never ran")
	}
	if !held {
		t.Fatalf("segment %d reads as unheld right after the content re-append, want it pinned until its repoint", seg)
	}
	placed, ok := fr.ix.Lookup(f, 0)
	if !ok || placed.Version != v {
		t.Fatalf("Lookup = %+v, %v, want the re-appended record at version %v", placed, ok, v)
	}
	if _, _, err := fr.ix.LoseSuperseded(f, core.Extent{Len: 4}, placed.Version, placed.Seq); err != nil {
		t.Fatalf("LoseSuperseded: %v", err)
	}
	if tr.Held(placed.Record.Segment) {
		t.Fatalf("segment %d reads as held after its piece left the index, want the re-append's pin released", placed.Record.Segment)
	}
}
