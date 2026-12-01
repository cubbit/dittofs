package datapath

import (
	"bytes"
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestReadAtUnreadRecordFailsThenServesOnceItReads holds RFC 28 §3.3's unread
// rule at ReadAt: a record no read returns its bytes of is unread, never a
// record that does not verify, so a read of its extent fails with
// ErrUnreadable and serves nothing — never the older write it superseded. The
// failure keeps the record and its segment suspect, and the access that
// finally gets the bytes clears it, so the next read serves without a reopen.
// The fault fails every read of the segment, so the first read spends the
// bound's three attempts and the one after it a single attempt, as a record
// already unread takes.
func TestReadAtUnreadRecordFailsThenServesOnceItReads(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// An older write under the record the read will fail, so serving it would
	// be visible: the unread record's bytes must never be replaced by it.
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 2), 2); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	rec := recordOf(t, c, f, 0).Record
	if rec.Offset == 0 {
		t.Fatalf("the index holds no record at offset 0, want the newest write there")
	}
	name := format.SegmentName(rec.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("ReadAt of an unread extent got err %v, want one matching ErrUnreadable", err)
	}
	if n != 0 || len(held) != 0 || !bytes.Equal(p, sentinels(4<<10)) {
		t.Fatalf("the unread read served %d bytes, held %v, and left p %v: it must serve nothing", n, held, !bytes.Equal(p, sentinels(4<<10)))
	}
	if len(missing) != 0 {
		t.Errorf("the unread read reported missing %v, want none: unread is never reported missing but by its offloaded bit", missing)
	}
	if got := c.Unread().SuspectSegments(); got != 1 {
		t.Errorf("SuspectSegments after the failed read got %d, want 1: the failed read holds the record and keeps its segment suspect", got)
	}

	// The fault still fails: an access of a record already unread makes one
	// attempt and answers the same, the record still held.
	if _, _, _, _, err := c.ReadAt(context.Background(), s, f, 0, sentinels(4<<10)); !errors.Is(err, core.ErrUnreadable) {
		t.Fatalf("a second access got err %v, want one matching ErrUnreadable", err)
	}

	// Let the device read: the next access clears the record and serves its
	// bytes, the newer write rather than the one under it.
	seam.SetFault(nil)
	p = sentinels(4 << 10)
	n, missing, _, _, err = c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt once the device read got err %v, want nil", err)
	}
	if n != 4<<10 || len(missing) != 0 {
		t.Fatalf("ReadAt once the device read served %d bytes with missing %v, want 4096 and none", n, missing)
	}
	if !bytes.Equal(p, pattern(4<<10, 2)) {
		t.Errorf("the served bytes are not the newest write's: the read served the record under it or zeros")
	}
	if got := c.Unread().SuspectSegments(); got != 0 {
		t.Errorf("SuspectSegments after the record read got %d, want 0", got)
	}
}

// TestReadAtUnreadOffloadedRecordReadsMissing holds RFC 28 §3.3's exception:
// an unread record whose own offloaded bit is set is the content its ref
// names, so a read of its extent reports the extent missing — resolving as
// Remote — never ErrUnreadable, and no bytes of an older record are served in
// its place.
func TestReadAtUnreadOffloadedRecordReadsMissing(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// A fill enters the journal already offloaded, so its record's extent has
	// the offloaded bit set — the exception's own setup.
	if err := c.Fill(context.Background(), s, f, 0, pattern(4<<10, 3), c.Index().AsOf(f), core.Version{Counter: 1}); err != nil {
		t.Fatalf("Fill: %v", err)
	}
	rec := recordOf(t, c, f, 0).Record
	name := format.SegmentName(rec.Segment)
	if err := seam.Schedule(kit.Failing(kit.OpRead, name, 0, syscall.EIO)); err != nil {
		t.Fatalf("fixture: schedule: %v", err)
	}

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt of an unread offloaded extent got err %v, want nil with the extent missing", err)
	}
	if n != 0 || len(held) != 0 {
		t.Errorf("the read served %d bytes, held %v, want none", n, held)
	}
	want := []core.Extent{{Off: 0, Len: 4 << 10}}
	if len(missing) != 1 || missing[0] != want[0] {
		t.Errorf("missing got %v, want %v: an unread offloaded record resolves as Remote", missing, want)
	}
	if !bytes.Equal(p, sentinels(4<<10)) {
		t.Errorf("the read touched p, want it untouched")
	}
}
