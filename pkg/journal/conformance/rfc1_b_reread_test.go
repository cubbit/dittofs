//go:build journal_conformance

package conformance

import (
	"bytes"
	"errors"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// rereadEvery is RFC 28 §3.3's period: while the journal reports a range as
// unread, it re-reads the range this often.
const rereadEvery = 60 * time.Second

// TestRFC1B_TheUnreadRangeIsReRead checks RFC 28 §3.3's re-read of a reported
// range: a held record whose reads fail past the bounded retry is reported
// unread in the per-segment report. The device heals and nothing touches the
// record: just under 60 s on the journal's clock it is still reported, so no
// re-read reached it, and past 60 s the journal's own re-read reads and
// verifies its bytes, the range leaves the report and the file reads back.
func TestRFC1B_TheUnreadRangeIsReRead(t *testing.T) {
	f := journaltest.New(t)
	h, id := f.Share(0), journaltest.File(0)
	p := pattern("reread", 4<<10)
	write(t, h, id, 0, p)
	syncFiles(t, h, id)
	seg := segmentOf(t, f, id, 0)
	armed := f.Armed(rereadEvery)
	if err := f.Seam.Schedule(kit.Failing(kit.OpRead, segmentName(seg), 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule the read failure: %v", err)
	}
	if _, _, err := readAt(t, h, id, 0, len(p)); !errors.Is(err, journal.ErrUnreadable) {
		t.Fatalf("a read of a record whose reads fail = %v, want ErrUnreadable", err)
	}
	if !unreadReported(f, seg) {
		t.Fatalf("the per-segment report does not name segment %d's range as unread after the read failed", seg)
	}

	select {
	case <-armed:
	case <-time.After(backgroundWait):
		t.Fatalf("the journal armed no %v re-read within %v of reporting the range", rereadEvery, backgroundWait)
	}
	f.Seam.SetFault(nil)
	f.Advance(rereadEvery - time.Second)
	if !unreadReported(f, seg) {
		t.Fatalf("the range left the report %v after the mark, before the 60 s re-read was due", rereadEvery-time.Second)
	}
	f.Advance(time.Second)
	eventually(t, "the range left the report after the 60 s re-read of a healed device", func() bool {
		return !unreadReported(f, seg)
	})
	if got := f.J.Stats().SuspectSegments; got != 0 {
		t.Errorf("SuspectSegments after the re-read = %d, want 0", got)
	}
	if got, _, err := readAt(t, h, id, 0, len(p)); err != nil || !bytes.Equal(got, p) {
		t.Errorf("a read after the re-read = %v, bytes equal %v; want nil and the write's bytes", err, bytes.Equal(got, p))
	}
}

// unreadReported reports whether the per-segment report names seg suspect
// with an unread range.
func unreadReported(f *journaltest.Fixture, seg journal.SegmentID) bool {
	segs := f.J.Inspect().Segments()
	i := slices.IndexFunc(segs, func(s journal.SegmentInfo) bool { return s.ID == seg })
	return i >= 0 && segs[i].Suspect && len(segs[i].UnreadRanges) > 0
}
