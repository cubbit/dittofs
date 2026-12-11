//go:build journal_conformance

package conformance

import (
	"bytes"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// TestDetachedSeal_AKillWhileTheLeftSegmentsSealIsParkedReopens kills the
// process while the seal a roll left behind is parked at its first sync: the
// successor's records survive in the cache, its header slot still zeros, for
// the header naming the left segment is written only once that seal is
// durable; the left segment's records stand whole with no seal marker after
// them. The reopen judges the left segment as the newest of its stream and
// the headerless successor's records as never acknowledged, and the write a
// sync acknowledged before the roll reads back whole.
//
// The fixture is unwatched: the killed journal's goroutines outlive the dead
// view, the kill rows' own rule.
func TestDetachedSeal_AKillWhileTheLeftSegmentsSealIsParkedReopens(t *testing.T) {
	f := journaltest.NewUnwatched(t)
	h := f.Share(0)
	acked := journaltest.File(0)
	want := bytes.Repeat([]byte{0xa1}, 4096)
	write(t, h, acked, 0, want)
	if _, err := h.Sync(t.Context(), acked); err != nil {
		t.Fatalf("the acknowledging sync: %v", err)
	}

	// The left segment is the one the acknowledged write's stream appends
	// to now; the hold parks its next sync, the seal's first step.
	var left journal.SegmentID
	for _, s := range f.J.Inspect().Segments() {
		if !s.Sealed && s.Allocated > 0 && s.HeldBytes > 0 {
			left = s.ID
		}
	}
	if left == 0 {
		t.Fatalf("no unsealed segment holds the acknowledged write: %+v", f.J.Inspect().Segments())
	}
	held := f.Seam.HoldFirst(t, kit.OpSync, segmentName(left))

	// Writes of the same file past the cap roll its stream: the roll returns
	// into the successor while the left segment's seal parks.
	chunk := make([]byte, 64<<10)
	for off := int64(4096); off < 4096+journaltest.FixtureSegmentCap; off += int64(len(chunk)) {
		write(t, h, acked, off, chunk)
	}
	select {
	case <-held.Reached():
	case <-time.After(10 * time.Second):
		t.Fatal("the left segment's seal did not reach its first sync within 10s of the roll")
	}

	f.Kill()
	held.Release()

	r := read(t, f.Share(0), acked, 0, int64(len(want)))
	if len(r.missing) != 0 || !bytes.Equal(r.p[:r.n], want) {
		t.Fatalf("the acknowledged write read back %d bytes, missing %v, want the whole %d it was acknowledged with", r.n, r.missing, len(want))
	}
}

// behindScript is reorderScript with the seal behind the split write's roll
// parked at its step-th sync rather than waited out: spare-making parked, two
// synced records, then four unsynced writes across both streams, the third
// crossing the segment cap so it is split into a record per segment. It
// returns the hold parking spare-making, the hold parking the seal, both to be
// released once the cut has landed, and the four unsynced writes as the index
// places them.
func behindScript(t *testing.T, tb testing.TB, d *driven, step int) (spares, seal *kit.Hold, writes []pieced) {
	t.Helper()

	const size = 64 << 10
	awaitSettledSpare(t, d.f, func() { d.writeSynced(0, 2, 0, journaltest.FixtureSegmentCap) })
	if err := d.f.TryReopen(); err != nil {
		t.Fatalf("%s: reopen: %v", d.label, err)
	}

	d.f.WaitSpares()
	spares = d.f.Seam.Hold(tb, kit.OpCreate, "*.spare.tmp")

	d.writeSynced(0, 0, 0, size)
	d.writeSynced(1, 1, 0, size)
	recs := []rec{
		d.write(0, 0, size, pattern(fmtTag("c", 0, 0, size), size)),
		d.write(1, 1, size, pattern(fmtTag("e", 1, 1, size), size)),
	}

	// The segment the split write leaves is the one its stream appends to
	// now. The seal's syncs of it are its first and second from here on: no
	// Sync names a file past this point.
	left := entryAt(t, d.f, recs[0].id, size).Location.Segment
	seal = d.f.Seam.HoldFirst(tb, kit.OpSync, segmentName(left))
	recs = append(recs, d.write(0, 0, 2*size, pattern(fmtTag("g", 0, 0, 2*size), journaltest.FixtureSegmentCap)))
	awaitHold(t, d.label, seal, "the seal's first sync")
	if step == 2 {
		second := d.f.Seam.HoldFirst(tb, kit.OpSync, segmentName(left))
		seal.Release()
		seal = second
		awaitHold(t, d.label, seal, "the seal's second sync")
	}
	recs = append(recs, d.write(1, 1, 2*size, pattern(fmtTag("h", 1, 1, 2*size), size)))

	for _, r := range recs {
		writes = append(writes, piecesOf(t, d.label, d.f, r.share, r.id, r.extent))
	}
	if len(writes[2].pieces) < 2 {
		t.Fatalf("precondition: %s: the write of the segment cap's size is placed as %+v, not split into a record per segment", d.label, writes[2].pieces)
	}
	if got := entryAt(t, d.f, recs[2].id, writes[2].pieces[0].Off).Location.Segment; got != left {
		t.Fatalf("precondition: %s: the split write's first piece sits in segment %d, want the parked seal's %d", d.label, got, left)
	}
	return spares, seal, writes
}

// awaitHold fails the test unless a call reaches hold within backgroundWait.
func awaitHold(t *testing.T, where string, hold *kit.Hold, what string) {
	t.Helper()

	select {
	case <-hold.Reached():
	case <-time.After(backgroundWait):
		t.Fatalf("%s: %s was not reached within %v", where, what, backgroundWait)
	}
}

// TestDetachedSeal_APowerCutWhileTheSealIsBehindKeepsAPrefix cuts power while
// the seal a roll left behind is parked at each of its two syncs, keeping each
// subset of the unsynced writes in turn: the successor's records may reach the
// device while the left segment's last records do not. Whatever the subset, a
// write split at the segment cap comes back only as a prefix of its pieces,
// and every write a returned Sync covered reads back.
func TestDetachedSeal_APowerCutWhileTheSealIsBehindKeepsAPrefix(t *testing.T) {
	for _, step := range []int{1, 2} {
		t.Run(fmt.Sprintf("at the seal's sync %d", step), func(t *testing.T) {
			var k int
			for mask := uint64(0); ; mask++ {
				iterate(t, func(tb testing.TB) {
					label := fmt.Sprintf("the cut at the seal's sync %d keeping the unsynced writes %#b", step, mask)
					f := journaltest.NewUnwatchedWith(tb, func(s *journal.Settings) { s.SpareTarget = parkedSpares })
					d := &driven{t, tb, label, f, model.New()}
					spares, seal, writes := behindScript(t, tb, d, step)

					n := d.f.Seam.Unsynced()
					switch {
					case mask == 0 && n < 2:
						t.Fatalf("precondition: the script left %d unsynced seam writes, want at least two", n)
					case mask == 0 && n > maxReorderedWrites:
						t.Fatalf("precondition: the script left %d unsynced seam writes, above the %d whose subsets this check enumerates", n, maxReorderedWrites)
					case mask == 0:
						k = n
					case n != k:
						t.Fatalf("precondition: the script left %d unsynced seam writes, %d on its first run: the subsets are not of one set", n, k)
					}

					// The cut lands with the seal still parked. Spare-making is
					// let go into the dead storage, so the open after it finds
					// its pool unparked; the dead journal is abandoned, never
					// closed, and its parked seal is let go only once the open
					// has run, so its failure on the dead view reaches nothing
					// the open reads.
					if err := d.f.Seam.Crash(kit.Keeping(mask)); err != nil {
						t.Fatalf("%s: %v", label, err)
					}
					spares.Release()
					if err := d.f.TryCrashInFlight(); err != nil {
						t.Fatalf("%s: the open after the cut: %v", label, err)
					}
					seal.Release()
					d.crashed()
					for _, w := range writes {
						wantWholePieces(t, label, d.f.Share(w.share), w)
					}
				})
				if mask+1 >= 1<<k {
					break
				}
			}
			t.Logf("every subset of the %d unsynced writes kept", k)
		})
	}
}

// TestDetachedSeal_ASealThatFailsBehindTheRollEndsTheSuccessor fails the
// first sync of the seal a roll left behind, with EIO and with EROFS. The
// left segment and its successor both end, neither sealed, and the successor
// is never synced, so nothing on disk can claim the seal that failed; the
// write a Sync acknowledged before the roll reads back after a power cut. On
// EROFS the stream stops: a later write and a later Sync are refused.
func TestDetachedSeal_ASealThatFailsBehindTheRollEndsTheSuccessor(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
	}{{"EIO", syscall.EIO}, {"EROFS", syscall.EROFS}} {
		t.Run(c.name, func(t *testing.T) {
			f := journaltest.NewUnwatched(t)
			h, id := f.Share(0), journaltest.File(0)
			acked := distinct(1, 4096)
			write(t, h, id, 0, acked)
			syncFile(t, h, id)
			left := segmentOf(t, f, id, 0)

			held := f.Seam.HoldFirst(t, kit.OpSync, segmentName(left))
			chunk := distinct(2, 64<<10)
			end := int64(4096)
			for ; end < 4096+journaltest.FixtureSegmentCap; end += int64(len(chunk)) {
				write(t, h, id, end, chunk)
			}
			awaitHold(t, c.name, held, "the seal's first sync")
			succ := segmentOf(t, f, id, end-1)
			if succ == left {
				t.Fatalf("precondition: the writes past the cap stayed in segment %d", left)
			}
			syncs := f.Seam.CallsFor(kit.OpSync, segmentName(succ))

			schedule(t, f, kit.Failing(kit.OpSync, segmentName(left), 1, c.err))
			held.Release()
			eventually(t, fmt.Sprintf("the successor %d to end once its predecessor's seal failed", succ), func() bool {
				return ownedSegment(t, f, succ).Failed
			})
			if s := ownedSegment(t, f, left); s.Sealed || !s.Failed {
				t.Fatalf("the left segment %d after its seal failed: %+v, want failed and not sealed", left, s)
			}
			if s := ownedSegment(t, f, succ); s.Sealed {
				t.Fatalf("the successor %d after its predecessor's seal failed is sealed: %+v", succ, s)
			}

			_, serr := h.Sync(t.Context(), id)
			stub(t, "Sync", serr)
			if c.err == syscall.EROFS {
				if serr == nil {
					t.Fatalf("a Sync after the seal behind failed with EROFS returned nil, want a refusal")
				}
				if _, werr := h.WriteAt(t.Context(), id, end, chunk, 0); werr == nil {
					t.Fatalf("a write after the seal behind failed with EROFS returned nil, want the stopped stream's refusal")
				}
			}
			if got := f.Seam.CallsFor(kit.OpSync, segmentName(succ)); got != syncs {
				t.Fatalf("the successor %d was synced %d times after its predecessor's seal failed, want none: a sync of it would claim that seal", succ, got-syncs)
			}

			f.Seam.SetFault(nil)
			f.CrashInFlight()
			wantBytes(t, f.Share(0), id, 0, acked, "the write a Sync acknowledged before the roll")
		})
	}
}
