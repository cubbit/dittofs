package datapath

import (
	"bytes"
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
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

// TestADeadUnreadRecordStopsCountingSuspect holds R7's second half at the
// selector's own customer: a dead unread content record — one whose bytes
// back no held or retained extent, superseded by a later write the file
// holds — keeps no read failing and leaves the suspect count once the pass
// that judges it dead has run. The unread record is B's, marked unread by a
// failed read; the later write supersedes it, so a read answers the newer
// bytes and the selector prunes the record on its next pass.
func TestADeadUnreadRecordStopsCountingSuspect(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// v1 first: the record the unread gate will mark, superseded in place by
	// the write under it — exactly the shape the RFC's "a dead unread record"
	// row plants (A dead, B over it unread).
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 1), 1); err != nil {
		t.Fatal(err)
	}
	before := recordOf(t, c, f, 0).Record
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 2), 2); err != nil {
		t.Fatal(err)
	}
	c.Unread().Mark(unread.Ref{
		SegmentRange: core.SegmentRange{Segment: before.Segment, Off: int64(before.Offset)},
		Kind:         unread.Content,
		File:         f,
	})
	if got := c.Stats().SuspectSegments; got != 1 {
		t.Fatalf("SuspectSegments with the unread record = %d, want 1", got)
	}
	// The selector reads only sealed and ended rows, so the record's own
	// segment is sealed here, at the ledger's own API — the same row a roll
	// leaves behind — and the write synced, so no open window holds the
	// segment out of the reclaim the pass runs.
	syncFiles(t, c, f)
	if err := c.Set().Seal(before.Segment, true); err != nil {
		t.Fatalf("sealing the dead record's segment: %v", err)
	}
	// The record is dead: the write above superseded its whole extent, so
	// the index holds nothing of it and the reclaim pass judging its segment
	// prunes it. The pass runs from a Repack claim, exactly as the running
	// journal's own reclamation does.
	if _, err := c.Repack(context.Background(), testSegmentCap, reclaim.Scope{}); err != nil {
		t.Fatalf("the pass over the dead record's segment: %v", err)
	}
	if got := c.Stats().SuspectSegments; got != 0 {
		t.Errorf("SuspectSegments after the pass that judged the record dead = %d, want 0", got)
	}
	// And the read still serves the newer bytes: the dead record refuses
	// nothing. No fault was ever armed on the segment — the record was
	// marked unread by hand at the store's own API, as a read's failure
	// would have marked it — so the read's own retry is the device's
	// healthy answer.
	p := sentinels(4 << 10)
	n, missing, _, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil || n != 4<<10 || len(missing) != 0 || !bytes.Equal(p, pattern(4<<10, 2)) {
		t.Fatalf("ReadAt over the dead record served %d bytes missing %v err %v, want the newer write whole", n, missing, err)
	}
	_ = seam
}
