package model

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

func readOnlyMarkModel(t *testing.T) *Model {
	t.Helper()
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.Sync(shareA, []journal.FileID{fid(1)}, nil))
	ok(t, m.Offer(shareA, fid(1), ver(1), 0, 0, offerOf(m, fid(1), 1, 1, dirty(0, 4, 1))))
	ok(t, m.WriteAt(shareB, fid(2), 0, fill('B', 4), 0, journal.Version{}, errStopped))
	ok(t, m.Report(shareA, fid(1), []journal.Extent{ext(0, 4)}, nil))
	ok(t, m.EndOffer(shareA, fid(1), journal.Version{}, nil, nil))
	ok(t, m.CrashOf(CrashReordered))
	ok(t, m.Reopen(ver(10)))
	return m
}

// A read-only offload report sets its bits in memory alone, so no crash may
// leave the mark on the device.
func TestAReadOnlyMarkCannotSurviveACrash(t *testing.T) {
	// The honest journal: the report marked nothing on the device.
	j := New()
	ok(t, j.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, j.Sync(shareA, []journal.FileID{fid(1)}, nil))
	if err := readOnlyMarkModel(t).Compare(t.Context(), shareA, modelView{j, shareA}); err != nil {
		t.Fatalf("the model rejected a journal that lost the memory-only mark: %v", err)
	}

	// A journal that shows the mark recovered is not in a state the crash allows.
	withMark := New()
	ok(t, withMark.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, withMark.Sync(shareA, []journal.FileID{fid(1)}, nil))
	ok(t, withMark.Offer(shareA, fid(1), ver(1), 0, 0, offerOf(withMark, fid(1), 1, 1, dirty(0, 4, 1))))
	ok(t, withMark.Report(shareA, fid(1), []journal.Extent{ext(0, 4)}, nil))
	ok(t, withMark.EndOffer(shareA, fid(1), journal.Version{}, nil, nil))
	diverged(t, readOnlyMarkModel(t).Compare(t.Context(), shareA, modelView{withMark, shareA}))
}

// A memory-only mark is no record, so the read-only transition cannot have
// undone it, and a bare refusal is not the answer for it.
func TestAMemoryOnlyMarkIsNotAnUndoneRecord(t *testing.T) {
	m := New()
	ok(t, m.WriteAt(shareA, fid(1), 0, fill('A', 4), 0, ver(1), nil))
	ok(t, m.Sync(shareA, []journal.FileID{fid(1)}, nil))
	ok(t, m.Offer(shareA, fid(1), ver(1), 0, 0, offerOf(m, fid(1), 1, 1, dirty(0, 4, 1))))
	ok(t, m.WriteAt(shareB, fid(2), 0, fill('B', 4), 0, journal.Version{}, errStopped))
	ok(t, m.Report(shareA, fid(1), []journal.Extent{ext(0, 4)}, nil))
	ok(t, m.EndOffer(shareA, fid(1), journal.Version{}, nil, nil))
	diverged(t, m.Sync(shareA, []journal.FileID{fid(1)}, errStopped))
}
