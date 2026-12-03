package datapath

import (
	"context"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestTheOfferNeverServesACachedTailHold is the offer's arm of the rule a read
// serves by: a Content ref the tail proof held — Direct, its first read the
// buffered one that found the device gone — may be cleared by nothing a
// buffered read answers, and an offer reads its records through that same
// buffered path. The plant: a synced write whose ref is armed Direct, the
// device's own reads failed at the seam, so the page cache serves the record
// whole while the device holds nothing. The offer must refuse the record —
// carry none of it, clear nothing, leave its extent dirty for a later call —
// failing no other part of the pass: the file's other record is offered and
// served whole beside the refusal.
func TestTheOfferNeverServesACachedTailHold(t *testing.T) {
	const recLen = 16
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)

	// Two records on one file: the left one gets the tail hold, the right
	// one proves the refusal fails no other part of the pass.
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(recLen, 1), 1); err != nil {
		t.Fatal(err)
	}
	vr, err := c.WriteAt(context.Background(), s, f, recLen, pattern(recLen, 2), 2)
	if err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	left := recordOf(t, c, f, 0).Record
	name := format.SegmentName(left.Segment)
	// The device refuses its own reads from here on: the buffered path may
	// serve whatever the page cache kept, but nothing below proves the
	// left record on the device.
	if err := seam.Schedule(kit.Failing(kit.OpReadDirect, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fail the device's reads: %v", err)
	}
	ref := unread.Ref{
		SegmentRange: core.SegmentRange{Segment: left.Segment, Off: int64(left.Offset),
			Len: format.RecordSize(format.KindWrite, recLen)},
		Kind:   unread.Content,
		File:   f,
		Direct: true,
	}
	c.Unread().Mark(ref)

	err = c.OffloadMany(context.Background(), s, []Capture{{ID: f, Through: vr}}, 0, 0,
		func(ctx context.Context, offers []Offer, report func(core.FileID, []core.Extent) error) error {
			if len(offers) != 1 || offers[0].ID != f {
				t.Fatalf("the call offered %+v, want one offer of %v alone", offers, f)
			}
			o := offers[0]
			if len(o.Dirty) != 1 || o.Dirty[0].Extent.Off != recLen || o.Dirty[0].Extent.Len != recLen {
				t.Fatalf("the offer carried %+v, want only the right record's extent: the left one is held by its tail hold and not carried", o.Dirty)
			}
			buf := make([]byte, recLen)
			if _, err := o.Offered.ReadAt(buf, recLen); err != nil {
				t.Fatalf("read the carried record through the offer: %v", err)
			}
			if want := pattern(recLen, 2); string(buf) != string(want) {
				t.Fatalf("the offer served %q beside the tail hold, want %q: the refused record fails no other part of the pass", buf, want)
			}
			buf = make([]byte, recLen)
			if _, err := o.Offered.ReadAt(buf, 0); err == nil {
				t.Fatal("the offer served the cached tail hold's bytes, want a refusal: the page cache is all that holds the record and nothing synced it")
			}
			return report(f, []core.Extent{o.Dirty[0].Extent})
		})
	if err != nil {
		t.Fatalf("the offload over a cached tail hold failed whole: %v; want it to carry the right record and refuse the left", err)
	}

	// The hold stands unread and unserved, the left extent stays dirty — a
	// tail hold's clear belongs to the next open alone — and the reported
	// right extent took its mark.
	if !c.Unread().Unread(ref) {
		t.Fatalf("the offer's read cleared the tail hold: a cached read may never clear a write the device lost")
	}
	if heldOffloaded(t, c, f, 0) {
		t.Fatal("the left extent was marked offloaded beside its refused record, want it dirty: nothing proved it on the device")
	}
	if !heldOffloaded(t, c, f, recLen) {
		t.Fatal("the right extent was left dirty, want it marked: a reported extent is the pass's to mark")
	}
}
