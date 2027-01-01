//go:build engine_offload

package conformance

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The restart rows of RFC 8 §15.1: a journal lost and acknowledged, a second
// device beside a refused one, the metadata reconcile and the reseed. Every
// leg runs over the real journal on a real directory, crashed through its
// seam.

const (
	// retryEvery is the interval a refused device's open is retried at, for
	// an unsuitable journal (RFC 8 §2.5).
	retryEvery = 30 * time.Second
	// rangeRetryEvery is the interval a journal with an unread range is
	// retried at (RFC 8 §2.5).
	rangeRetryEvery = 60 * time.Second
	// farAbove is how many unstable writes the journal reports, none committed,
	// before its device is lost, so a raise to the floor alone would reissue
	// their versions.
	farAbove = 64
	// importedVersion is the counter of the ref the bind rows import, far
	// above any version the fixture's journal issues.
	importedVersion = 1 << 40
	// notYet is how long a row waits to see that a held call has not
	// answered, or that a state has not come about.
	notYet = 100 * time.Millisecond
	// retryPoll is the pause between a row's advances of the clock while it
	// watches for a retry that must not come.
	retryPoll = 5 * time.Millisecond
)

// §4.1 verifier inputs, the offloaded loss: an extent already offloaded and
// then lost from the journal reads from the remote store, and the write
// verifier is the one the writes before the loss answered: no unstable write
// was lost.
func TestRFC8A_VerifierUnchangedByAnOffloadedLoss(t *testing.T) {
	f := offloadFixture(t)
	ctx := bounded(t)
	_, id := f.File("a")
	const n = 4 * mebi
	p := pattern(n, 60)
	before, err := f.E.Write(ctx, f.Share.ID, id, 0, p, engine.WriteOpts{Done: func() {}})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := f.E.Commit(ctx, f.Share.ID, id, 0, n); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	ageOut(f)
	offPass(t, f)
	if got, want := f.Offloaded(id), []entity.Extent{{Length: n}}; !slices.Equal(got, want) {
		t.Fatalf("the journal marks %v, want %v offloaded", got, want)
	}

	f.FailReads(f.SegmentHolding(p[:pageSize]))
	gets := countGets(t, f.Remote())
	got := make([]byte, n)
	if _, err := readInto(t, f, id, 0, got); err != nil || !bytes.Equal(got, p) {
		t.Errorf("the offloaded extent lost from the journal reads %v, or other than its bytes, want them from the remote store", err)
	}
	if gets.Load() == 0 {
		t.Error("the read of the extent lost from the journal issued no get: no loss reached the read")
	}

	_, other := f.File("b")
	after, err := f.E.Write(ctx, f.Share.ID, other, 0, []byte("after"), engine.WriteOpts{Done: func() {}})
	if err != nil {
		t.Fatalf("write after the loss: %v", err)
	}
	if after != before {
		t.Errorf("the verifier after losing an offloaded extent is %x, want the %x from before it", after, before)
	}
}

// §2.5 journal gone, the acknowledgement: two shares written without offload
// on one device whose journal directory is deleted are refused until the
// loss is acknowledged; then both serve, journal_lost clears, and the
// unoffloaded extent reads Lost, never zeros. A loss acknowledged while the
// journal is only missing, the journal then reattached and opened by the
// retry, consumes the acknowledgement: losing it again raises journal_lost.
// The replicated rejoin is the cluster stage's.
func TestRFC8A_JournalGoneAcknowledged(t *testing.T) {
	f := enginetest.New(t)
	ctx := bounded(t)
	_, file := f.File("f")
	p := []byte("unoffloaded")
	offWrite(t, f, file, 0, p)
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind the second share: %v", err)
	}
	// A file the store holds, so its existence commits before the restart.
	if err := boundedWrite(t, f, f.Second.ID, secondOf(t, f, "s"), 0, []byte("second")); err != nil {
		t.Fatalf("write to the second share: %v", err)
	}

	f.RestartAfter(func() {
		if err := os.RemoveAll(f.Dir); err != nil {
			t.Fatalf("delete the journal: %v", err)
		}
	})
	shares := []engine.Share{f.Share, f.Second}
	for _, sh := range shares {
		if got := f.E.Stats().Shares[sh.ID]; got.Refused == nil {
			t.Fatalf("share %v serves over the deleted journal; the leg needs it refused", sh.ID)
		}
	}
	if !raised(f, "journal_lost") {
		t.Fatal("journal_lost is not raised; the leg needs the loss reported")
	}

	if err := f.AcknowledgeLoss(f.Dir); err != nil {
		t.Fatalf("acknowledge the lost journal: %v", err)
	}
	settled(t, "both shares serve after the acknowledgement", func() bool {
		f.Clock.Advance(retryEvery)
		return serves(f, f.Share.ID) && serves(f, f.Second.ID)
	})
	if raised(f, "journal_lost") {
		t.Error("journal_lost is still raised after the acknowledgement")
	}
	if _, err := f.E.Read(ctx, f.Share.ID, file, 0, make([]byte, len(p))); !errors.Is(err, vfserr.ErrLost) {
		t.Errorf("a read of the unoffloaded extent after the acknowledgement = %v, want ErrLost, never zeros", err)
	}

	away := f.Dir + ".away"
	f.RestartAfter(func() {
		if err := os.Rename(f.Dir, away); err != nil {
			t.Fatalf("take the journal away: %v", err)
		}
	})
	if !raised(f, "journal_lost") {
		t.Fatal("journal_lost is not raised for the missing journal")
	}
	if err := f.AcknowledgeLoss(f.Dir); err != nil {
		t.Fatalf("acknowledge the missing journal: %v", err)
	}
	if err := os.Rename(away, f.Dir); err != nil {
		t.Fatalf("reattach the journal: %v", err)
	}
	settled(t, "the reattached journal opens on the retry", func() bool {
		f.Clock.Advance(retryEvery)
		return serves(f, f.Share.ID) && !raised(f, "journal_lost")
	})

	f.RestartAfter(func() {
		if err := os.RemoveAll(f.Dir); err != nil {
			t.Fatalf("delete the journal again: %v", err)
		}
	})
	if !raised(f, "journal_lost") {
		t.Error("journal_lost is not raised for a loss after the reattached open; that open consumed the acknowledgement")
	}
}

// §2.5 attach after a device loss, the acknowledgement: unstable writes with
// the store stalled, so none commits, leave the journal's versions far above
// the share's floor; the device is destroyed and its loss acknowledged. The
// attach to the new journal, whose counter starts at 0, raises the counter
// above the share's version limit S‖id‖vl as well as its floor, so no version
// the lost journal reported is issued again, writes the limit as a tracked
// max-write and changes the incarnation and the verifier, and a write after
// it reads back; a share whose rm row reads offloaded is not attached.
func TestRFC8A_AttachAfterDeviceLossAcknowledged(t *testing.T) {
	t.Run("the attach", func(t *testing.T) { attachAfterDeviceLoss(t) })
	t.Run("a share whose rm row reads offloaded", func(t *testing.T) { attachBesideARemoval(t, true) })
	// The twin, with no removal recorded: the second share attaches, so the
	// leg above fails for the removal and not for the fixture.
	t.Run("a share whose rm row reads nothing", func(t *testing.T) { attachBesideARemoval(t, false) })
}

// attachBesideARemoval loses the device under both shares and attaches the
// first to a new journal, handing Start both, the second's rm row reading
// offloaded when removed is set; it asserts the second attached exactly when
// it was not removed.
func attachBesideARemoval(t *testing.T, removed bool) {
	f := enginetest.New(t)
	if err := f.E.Bind(bounded(t), f.Second); err != nil {
		t.Fatalf("Bind the second share: %v", err)
	}
	if err := boundedWrite(t, f, f.Second.ID, secondOf(t, f, "s"), 0, []byte("second")); err != nil {
		t.Fatalf("write to the second share: %v", err)
	}
	f.CrashAllAfter(func() {
		if err := os.RemoveAll(f.Dir); err != nil {
			t.Fatalf("destroy the device: %v", err)
		}
		if removed {
			removeOffloaded(t, f, f.Second)
		}
	})
	opens := f.ShareOpens(f.Second.Tag)
	if err := f.AcknowledgeLoss(f.Dir); err != nil {
		t.Fatalf("acknowledge the lost device: %v", err)
	}
	// One attach decides every share on the device.
	settled(t, "the first share attaches to the new journal", func() bool {
		f.Clock.Advance(retryEvery)
		return serves(f, f.Share.ID)
	})
	f.Clock.Advance(retryEvery) // a retry after the attach changes nothing it decided
	if !removed {
		settled(t, "the second share attaches beside the first", func() bool { return serves(f, f.Second.ID) })
		return
	}
	if serves(f, f.Second.ID) || f.ShareOpens(f.Second.Tag) != opens {
		t.Errorf("the attach after the loss attached a share whose rm row reads offloaded: served %v, its tag opened %d more times", serves(f, f.Second.ID), f.ShareOpens(f.Second.Tag)-opens)
	}
}

// attachAfterDeviceLoss is the attach leg of the row above.
func attachAfterDeviceLoss(t *testing.T) {
	f := enginetest.New(t)
	ctx := bounded(t)
	h, file := f.File("f")
	share := []entity.ShareID{f.Share.ID}

	// farAbove unstable writes with the store stalled, so none commits and the
	// journal reports versions far past what the store recorded.
	f.Stall()
	var before vfserr.Verifier
	for i := range int64(farAbove) {
		v, err := f.E.Write(ctx, f.Share.ID, file, i*pageSize, pattern(pageSize, 70), engine.WriteOpts{Done: func() {}})
		if err != nil {
			t.Fatalf("an unstable write with the store stalled: %v", err)
		}
		before = v
	}
	reported, err := f.E.Draw(ctx, f.Share.ID, file)
	if err != nil {
		t.Fatalf("draw: %v", err)
	}
	limits, err := f.FS.Store.Lifecycle().VersionLimits(ctx, share)
	if err != nil {
		t.Fatalf("the share's version limit: %v", err)
	}
	limit := limits[f.Share.ID]
	shard, err := f.FS.Store.Shard(ctx, f.Share.Shard)
	if err != nil {
		t.Fatalf("the share's shard: %v", err)
	}

	// The device dies with the process: nothing the stalled store owes is
	// waited for, and the stall ends before the attach, whose commits it would block.
	f.CrashAfter(func() {
		f.Unstall()
		if err := os.RemoveAll(f.Dir); err != nil {
			t.Fatalf("destroy the device: %v", err)
		}
	})
	if got := f.E.Stats().Shares[f.Share.ID]; got.Refused == nil {
		t.Fatal("the share serves over the destroyed device; the leg needs it refused")
	}

	if err := f.AcknowledgeLoss(f.Dir); err != nil {
		t.Fatalf("acknowledge the lost device: %v", err)
	}
	settled(t, "the share attaches to the new journal", func() bool {
		f.Clock.Advance(retryEvery)
		return serves(f, f.Share.ID)
	})
	drawn, err := f.E.Draw(ctx, f.Share.ID, file)
	if err != nil {
		t.Fatalf("draw after the attach: %v", err)
	}
	if drawn.Counter() <= limit.Counter() || drawn.Counter() <= reported.Counter() {
		t.Errorf("the new journal's first version %d is not above the share's limit %d and the lost journal's last reported %d: it reissues a version the lost journal reported", drawn.Counter(), limit.Counter(), reported.Counter())
	}
	after, err := f.FS.Store.Lifecycle().VersionLimits(ctx, share)
	if err != nil {
		t.Fatalf("the share's version limit after the attach: %v", err)
	}
	if got := after[f.Share.ID]; got.Counter() < drawn.Counter() {
		t.Errorf("the share's limit after the attach is %d, below the version %d drawn: the attach wrote no limit covering it", got.Counter(), drawn.Counter())
	}
	now, err := f.FS.Store.Shard(ctx, f.Share.Shard)
	if err != nil {
		t.Fatalf("the share's shard after the attach: %v", err)
	}
	if now.Incarnation <= shard.Incarnation {
		t.Errorf("the shard's incarnation after the attach is %d, want above %d", now.Incarnation, shard.Incarnation)
	}
	p := []byte("after the attach")
	v, err := f.E.Write(ctx, f.Share.ID, file, 0, p, engine.WriteOpts{Done: func() {}})
	if err != nil {
		t.Fatalf("a write after the attach: %v", err)
	}
	if v == before {
		t.Errorf("a write after the attach answers the verifier %x from before the loss", v)
	}
	if got := offRead(t, f, file, 0, int64(len(p))); !bytes.Equal(got, p) {
		t.Errorf("the write after the attach reads %q, want %q", got, p)
	}
	if c := f.Committed(h); c.Size < int64(len(p)) {
		t.Errorf("the file's committed size after the attach is %d, want at least %d", c.Size, len(p))
	}
}

// §2.5 metadata reconcile, single node. Each leg reopens a journal owing the
// reconcile. The replica and promotion legs are the cluster stage's, the
// snapshot capture's visit RFC 12's, and the stranded tag's salvage export
// during the reconcile the salvage export's, which adds its leg here.
func TestRFC8A_MetadataReconcile(t *testing.T) {
	t.Run("pieces below their version", func(t *testing.T) {
		f := refsFixture(t)
		ctx := bounded(t)
		const n, at = 4 * mebi, mebi
		_, over := f.File("overwrite")
		_, ref := f.File("ref")
		_, hole := f.File("hole")
		ht, trunc := f.File("truncate")
		_, late := f.File("late")
		_, held := f.File("held")
		content := map[entity.FileID][]byte{}
		for i, id := range []entity.FileID{over, ref, hole, trunc, late, held} {
			content[id] = pattern(n, 90+uint64(i))
			offWrite(t, f, id, 0, content[id])
		}
		ageOut(f)
		offPass(t, f)
		page := pattern(pageSize, 99)
		offWrite(t, f, over, at, page)
		if _, _, err := f.E.Commit(ctx, f.Share.ID, over, at, pageSize); err != nil {
			t.Fatalf("Commit the overwrite: %v", err)
		}
		if err := f.E.Deallocate(ctx, f.Share.ID, hole, at, pageSize); err != nil {
			t.Fatalf("Deallocate: %v", err)
		}
		if err := f.E.Truncate(ctx, f.Share.ID, trunc, n/2); err != nil {
			t.Fatalf("Truncate: %v", err)
		}
		loss := lossesOf(f, over, ref, hole, trunc)

		entered, release := f.HoldNextVisit(held)
		f.ReopenOwingReconcile()
		recv(t, entered, "the reconcile's visit of the held file")
		// Past late's size, above its applied version, while the reconcile runs.
		tail := pattern(pageSize, 98)
		if err := boundedWrite(t, f, f.Share.ID, late, n, tail); err != nil {
			t.Fatalf("a write past late's size during the reconcile: %v", err)
		}
		release()
		settled(t, "the reconcile ends", func() bool { return !raised(f, "journal_unreconciled") })

		want := bytes.Clone(content[over])
		copy(want[at:], page)
		if got := offRead(t, f, over, 0, n); !bytes.Equal(got, want) {
			t.Error("the overwritten file reads other than its refs with the overwrite at its record's version kept")
		}
		if got := offRead(t, f, ref, 0, n); !bytes.Equal(got, content[ref]) {
			t.Error("the file whose journal piece lies below its ref reads other than its ref")
		}
		wantHole := bytes.Clone(content[hole])
		clear(wantHole[at : at+pageSize])
		if got := offRead(t, f, hole, 0, n); !bytes.Equal(got, wantHole) {
			t.Error("the deallocated file reads other than zeros in its hole and its ref elsewhere")
		}
		if c := f.Committed(ht); c.Size != n/2 {
			t.Errorf("the truncated file's size is %d, want %d", c.Size, n/2)
		}
		if got := offRead(t, f, trunc, 0, n/2); !bytes.Equal(got, content[trunc][:n/2]) {
			t.Error("the truncated file reads other than its first half")
		}
		if got := offRead(t, f, late, n, pageSize); !bytes.Equal(got, tail) {
			t.Error("the piece written past the size during the reconcile was dropped")
		}
		now := lossesOf(f, over, ref, hole, trunc)
		if now[over] <= loss[over] {
			t.Errorf("the overwritten file's loss sequence is %d, want above %d", now[over], loss[over])
		}
		for _, id := range []entity.FileID{ref, hole, trunc} {
			if now[id] != loss[id] {
				t.Errorf("file %v's loss sequence moved from %d to %d; only the overwrite-record case raises it", id, loss[id], now[id])
			}
		}
	})

	t.Run("a deleted file with held content", func(t *testing.T) {
		f := refsFixture(t)
		ctx := bounded(t)
		_, gone := f.File("gone")
		offWrite(t, f, gone, 0, pattern(mebi, 100))
		if _, err := f.FS.Store.Namespace().Unlink(ctx, f.FS.Admin, f.FS.Root, []byte("gone"), nil); err != nil {
			t.Fatalf("Unlink: %v", err)
		}
		retry, err := f.E.Delete(ctx, f.Share.ID, gone)
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := recv(t, retry, "the release's prune"); err != nil {
			t.Fatalf("the release's prune: %v", err)
		}

		f.ReopenOwingReconcile()
		settled(t, "the reconcile ends", func() bool { return !raised(f, "journal_unreconciled") })
		if st := f.E.Stats().Journals[f.Dir].Stats; st == nil || st.HeldBytes != 0 {
			t.Errorf("after the reconcile the journal holds %+v of the pruned file, want none", st)
		}
	})

	t.Run("operations visit first", func(t *testing.T) {
		f := refsFixture(t, atRowMax())
		rowMax(t, f)
		ctx := bounded(t)
		const n = mebi
		_, filler := f.File("eviction filler")
		var evictable []entity.FileID // every offloaded file of the leg, set below
		full := make(chan struct{})
		signalFull := sync.OnceFunc(func() { close(full) })
		ops := []struct {
			name   string
			evicts bool // the engine's eviction on occupancy: it fills the journal, so it runs last
			do     func(ctx context.Context, id, other entity.FileID) error
		}{
			{name: "read", do: func(ctx context.Context, id, _ entity.FileID) error {
				_, err := f.E.Read(ctx, f.Share.ID, id, 0, make([]byte, pageSize))
				return err
			}},
			{name: "write", do: func(ctx context.Context, id, _ entity.FileID) error {
				return boundedWrite(t, f, f.Share.ID, id, 0, []byte("w"))
			}},
			{name: "truncate", do: func(ctx context.Context, id, _ entity.FileID) error {
				return f.E.Truncate(ctx, f.Share.ID, id, pageSize)
			}},
			{name: "deallocate", do: func(ctx context.Context, id, _ entity.FileID) error {
				return f.E.Deallocate(ctx, f.Share.ID, id, 0, pageSize)
			}},
			{name: "delete", do: func(ctx context.Context, id, _ entity.FileID) error {
				_, err := f.E.Delete(ctx, f.Share.ID, id)
				return err
			}},
			{name: "clone into", do: func(ctx context.Context, id, other entity.FileID) error {
				return f.E.Clone(ctx, f.Share.ID, other, f.Share.ID, id, vfserr.Extent{Len: pageSize})
			}},
			{name: "offload offer", do: func(ctx context.Context, _, _ entity.FileID) error {
				return f.RunPass(ctx, f.Share.ID)
			}},
			{name: "copy source", do: func(ctx context.Context, id, other entity.FileID) error {
				_, _, err := f.E.Copy(ctx, f.Share.ID, id, f.Share.ID, other, []vfserr.Extent{{Len: pageSize}})
				return err
			}},
			{name: "clone source", do: func(ctx context.Context, id, other entity.FileID) error {
				return f.E.Clone(ctx, f.Share.ID, id, f.Share.ID, other, vfserr.Extent{Len: pageSize})
			}},
			// The journal is filled until the engine evicts the file, which it
			// may do only once the file's visit has ended.
			{name: "eviction on occupancy", evicts: true, do: func(ctx context.Context, id, _ entity.FileID) error {
				others := func() bool {
					for _, o := range evictable {
						if o != id && len(f.Offloaded(o)) > 0 {
							return false
						}
					}
					return true
				}
				return evictByFilling(ctx, t, f, filler, func() bool { return len(f.Offloaded(id)) == 0 }, others, signalFull)
			}},
		}
		files := make([]entity.FileID, len(ops))
		others := make([]entity.FileID, len(ops))
		handles := make([]entity.Handle, len(ops))
		for i, op := range ops {
			handles[i], files[i] = f.File(op.name)
			_, others[i] = f.File(op.name + " other")
			offWrite(t, f, files[i], 0, pattern(n, 110+uint64(i)))
			offWrite(t, f, others[i], 0, pattern(n, 130+uint64(i)))
		}
		ageOut(f)
		offPass(t, f)
		evictable = append(slices.Clone(files), others...)

		_, slow := f.File("slow")
		offWrite(t, f, slow, 0, pattern(n, 150))
		// Every hold is armed before the reopen, whose walk starts at once: a
		// file's visit is held whether the walk or the operation begins it, and
		// the operation must wait for it either way.
		entered := make([]<-chan struct{}, len(ops))
		release := make([]func(), len(ops))
		for i := range ops {
			entered[i], release[i] = f.HoldNextVisit(files[i])
		}
		slowEntered, slowRelease := f.HoldNextVisit(slow)
		defer slowRelease()
		f.ReopenOwingReconcile()
		for i, op := range ops {
			done := make(chan error, 1)
			go func() { done <- op.do(ctx, files[i], others[i]) }()
			recv(t, entered[i], op.name+"'s visit of its file")
			if op.evicts {
				// Full with the held file left: only its visit keeps it from eviction.
				recv(t, full, "the journal full with the held file's extents left")
				if len(f.Offloaded(files[i])) == 0 {
					t.Error("the engine evicted the file's extents before its visit ended")
				}
			}
			notAnswered(t, done, op.name+" before its file's visit ended")
			if c := f.Committed(handles[i]); c.Size != n {
				t.Errorf("%s: the file's metadata while its visit runs reads size %d, want %d", op.name, c.Size, n)
			}
			release[i]()
			if err := recv(t, done, op.name+" after its visit"); err != nil {
				t.Errorf("%s after its file's visit: %v, want it to proceed", op.name, err)
			}
		}

		recv(t, slowEntered, "the slow file's visit")
		// A deadline already past on the engine's clock: the visit outlasts it.
		bctx := enginetest.ClockDeadline{Context: ctx, At: f.Clock.Now()}
		if _, err := f.E.Read(bctx, f.Share.ID, slow, 0, make([]byte, pageSize)); !errors.Is(err, vfserr.ErrDelay) {
			t.Errorf("a read whose visit outlasts its deadline = %v, want ErrDelay", err)
		}
	})

	t.Run("a group commit during the reconcile", func(t *testing.T) {
		f := refsFixture(t)
		ctx := bounded(t)
		_, held := f.File("held")
		_, busy := f.File("busy")
		offWrite(t, f, held, 0, pattern(mebi, 160))
		offWrite(t, f, busy, 0, pattern(mebi, 161))

		entered, release := f.HoldNextVisit(held)
		f.ReopenOwingReconcile()
		opened := f.OpenedWithMarks()
		recv(t, entered, "the reconcile's visit of the held file")
		if err := boundedWrite(t, f, f.Share.ID, busy, mebi, pattern(pageSize, 162)); err != nil {
			t.Fatalf("a write during the reconcile: %v", err)
		}
		if _, _, err := f.E.Commit(ctx, f.Share.ID, busy, mebi, pageSize); err != nil {
			t.Fatalf("Commit during the reconcile: %v", err)
		}
		marks := f.RecordedMarks()
		changed := 0
		for _, m := range opened {
			if !slices.Contains(marks, m) {
				changed++
			}
		}
		if changed != 1 {
			t.Errorf("the group commit during the reconcile moved %d streams' marks from %v to %v, want the synced stream's alone, the idle one's recovered mark kept", changed, opened, marks)
		}
		release()
		settled(t, "the reconcile ends", func() bool { return !raised(f, "journal_unreconciled") })
		if got := f.RecordedMarks(); !slices.Equal(got, marks) {
			t.Errorf("the reconcile wrote marks: %v after it, %v before", got, marks)
		}
	})

	t.Run("a clone left before its phase 1", func(t *testing.T) {
		f := refsFixture(t)
		ctx := bounded(t)
		const n = mebi
		_, src := f.File("src")
		_, dst := f.File("dst")
		p := pattern(n, 170)
		offWrite(t, f, src, 0, p)
		held, releaseClone := f.HoldNextClone()
		go func() { _ = f.E.Clone(ctx, f.Share.ID, src, f.Share.ID, dst, vfserr.Extent{Len: n}) }()
		recv(t, held, "the clone's phase 1")

		entered, release := f.HoldNextVisit(src)
		f.ReopenOwingReconcile() // returns with the source's visit held: start waits for no visit
		releaseClone()
		recv(t, entered, "the source's visit")
		bctx := enginetest.ClockDeadline{Context: ctx, At: f.Clock.Now()}
		if _, err := f.E.Read(bctx, f.Share.ID, dst, 0, make([]byte, pageSize)); !errors.Is(err, vfserr.ErrDelay) {
			t.Errorf("a read of the clone's destination while its source's visit is held = %v, want ErrDelay: the re-make must wait for the visit", err)
		}
		_, other := f.File("other")
		if err := boundedWrite(t, f, f.Share.ID, other, 0, []byte("served")); err != nil {
			t.Errorf("a write while the clone's source waits for its visit: %v, want the share served", err)
		}
		release()
		if got := offRead(t, f, dst, 0, n); !bytes.Equal(got, p) {
			t.Error("the re-made clone reads other than its source")
		}
	})

	t.Run("a failed metadata read", func(t *testing.T) {
		f := refsFixture(t)
		_, id := f.File("a")
		p := pattern(mebi, 180)
		offWrite(t, f, id, 0, p)
		failing := &keyReads{id: id}
		failing.on.Store(true)
		f.FaultStore(failing)

		f.ReopenOwingReconcile()
		settled(t, "journal_unreconciled names the share", func() bool {
			return shareRaised(f, f.Share.ID, "journal_unreconciled")
		})
		bctx := enginetest.ClockDeadline{Context: bounded(t), At: f.Clock.Now()}
		if _, err := f.E.Read(bctx, f.Share.ID, id, 0, make([]byte, pageSize)); !errors.Is(err, vfserr.ErrDelay) {
			t.Errorf("a read of the file whose visit failed = %v, want ErrDelay while it stays gated", err)
		}
		failing.on.Store(false)
		settled(t, "the retried visit completes", func() bool {
			f.Clock.Advance(enginetest.Settings.OffloadRetryMax)
			return !shareRaised(f, f.Share.ID, "journal_unreconciled")
		})
		if got := offRead(t, f, id, 0, mebi); !bytes.Equal(got, p) {
			t.Error("the file reads other than its bytes after its retried visit")
		}
	})

	t.Run("a refused DropOlder", func(t *testing.T) {
		f := refsFixture(t)
		_, id := f.File("a")
		offWrite(t, f, id, 0, pattern(mebi, 190))
		ageOut(f)
		offPass(t, f)
		offWrite(t, f, id, 0, pattern(mebi, 191))
		full := &seamRefusal{op: "write", err: syscall.ENOSPC}
		f.Seam.SetFault(full)
		full.on.Store(true)
		t.Cleanup(func() { full.on.Store(false) })

		f.ReopenOwingReconcile()
		settled(t, "journal_unreconciled on the journal after the refused DropOlder", func() bool {
			return journalRaised(f, "journal_unreconciled")
		})
		if _, err := f.E.Read(bounded(t), f.Share.ID, id, 0, make([]byte, pageSize)); err != nil {
			t.Errorf("a read of the file whose DropOlder was refused: %v, want it ungated", err)
		}
		full.on.Store(false)
		settled(t, "Reconciled succeeds once repack returns headroom", func() bool {
			f.Clock.Advance(enginetest.Settings.OffloadRetryMax)
			return !journalRaised(f, "journal_unreconciled")
		})
	})

	t.Run("a crash with a share unattached", func(t *testing.T) {
		f := refsFixture(t, enginetest.WithRefusedSecond())
		ctx := bounded(t)
		if err := f.E.Bind(ctx, f.Second); err != nil {
			t.Fatalf("Bind the second share: %v", err)
		}
		if err := boundedWrite(t, f, f.Second.ID, secondOf(t, f, "s"), 0, []byte("unattached")); err != nil {
			t.Fatalf("write to the second share: %v", err)
		}
		_, id := f.File("a")
		offWrite(t, f, id, 0, []byte("attached"))

		f.ReopenOwingReconcile()
		f.RefuseFirstServeSecond()
		settled(t, "every attached share is visited", func() bool { return f.E.Stats().Journals[f.Dir].ReseedFilesRemaining == 0 })
		// The reseed visits the file after any start, so the check is that the
		// reconcile is owed while the visit runs. Armed with no process running.
		var entered <-chan struct{}
		var release func()
		f.CrashAfter(func() { entered, release = f.HoldNextVisit(id) })
		defer release()
		recv(t, entered, "the visit of the reconcile owed again after the crash")
		if !raised(f, "journal_unreconciled") {
			t.Error("journal_unreconciled is not raised while the reconcile owed again visits")
		}
	})

	t.Run("read-only mid-reconcile", func(t *testing.T) {
		f := refsFixture(t)
		_, held := f.File("held")
		offWrite(t, f, held, 0, pattern(mebi, 200))
		entered, release := f.HoldNextVisit(held)
		f.ReopenOwingReconcile()
		recv(t, entered, "the reconcile's visit")
		f.FailNextSync()
		_, other := f.File("other")
		// The write's failed sync turns the journal read-only: its answer is the row's input.
		_ = boundedWrite(t, f, f.Share.ID, other, 0, []byte("turns the journal read-only"))
		release() // one hold per file: the first is released before the next is armed
		var again <-chan struct{}
		var releaseAgain func()
		f.CrashAfter(func() { again, releaseAgain = f.HoldNextVisit(held) })
		defer releaseAgain()
		recv(t, again, "the visit of the file after the crash")
		// Every start's reseed visits held files; only an owed reconcile raises this.
		if !raised(f, "journal_unreconciled") {
			t.Error("the open after the journal turned read-only mid-reconcile does not owe the reconcile again")
		}
	})

	t.Run("a drop the journal did not record", func(t *testing.T) {
		f := refsFixture(t)
		ctx := bounded(t)
		_, id := f.File("a")
		v6 := pattern(pageSize, 206)
		offWrite(t, f, id, 0, v6)
		ageOut(f)
		offPass(t, f)
		// No headroom: DropOlder drops v6 in memory and records nothing.
		full := &seamRefusal{op: "write", err: syscall.ENOSPC}
		f.Seam.SetFault(full)
		full.on.Store(true)
		f.ReopenOwingReconcile()
		settled(t, "the reconcile visits the file", func() bool {
			return f.E.Stats().Journals[f.Dir].ReseedFilesRemaining == 0
		})
		full.on.Store(false)

		f.FailNextWindow()
		v10 := pattern(pageSize, 210)
		_ = boundedWrite(t, f, f.Share.ID, id, 0, v10)
		_, _, _ = f.E.Commit(ctx, f.Share.ID, id, 0, pageSize)
		f.Crash()
		got := make([]byte, pageSize)
		if _, err := f.E.Read(ctx, f.Share.ID, id, 0, got); !errors.Is(err, vfserr.ErrLost) {
			t.Errorf("a read of the overwrite lost in its failed window = %v, want ErrLost, never the v6 the reconcile dropped unrecorded", err)
		}
	})
}

// §2.5 Bind takes over the reconcile's handle: share S, here the second
// share, unattached by a reopen owing the reconcile and holding an imported
// ref above the journal's counter, is bound while the reconcile visits its
// files.
func TestRFC8A_BindTakesOverTheReconcilesHandle(t *testing.T) {
	// reopened is S written to, S's imported ref above the journal's counter,
	// arm's holds set, and the journal reopened owing the reconcile, S left
	// unattached. Every hold is armed before the reopen, whose walk starts at
	// once and could otherwise pass the held point first.
	reopened := func(t *testing.T, arm func(f *enginetest.Fixture, visited, unvisited entity.FileID)) (*enginetest.Fixture, entity.FileID, entity.FileID) {
		f := enginetest.New(t)
		if err := f.E.Bind(bounded(t), f.Second); err != nil {
			t.Fatalf("Bind S: %v", err)
		}
		visited, unvisited := secondOf(t, f, "visited"), secondOf(t, f, "unvisited")
		for _, id := range []entity.FileID{visited, unvisited} {
			if err := boundedWrite(t, f, f.Second.ID, id, 0, []byte("before the reopen")); err != nil {
				t.Fatalf("write to S: %v", err)
			}
		}
		f.ImportRef(f.Second.ID, visited, importedVersion)
		if arm != nil {
			arm(f, visited, unvisited)
		}
		f.ReopenOwingReconcile()
		return f, visited, unvisited
	}

	t.Run("the takeover", func(t *testing.T) {
		// Both of S's files are held, and whichever the walk visits first is
		// the one in its visit; the other stays unvisited and gated.
		var enteredA, enteredB <-chan struct{}
		var releaseA, releaseB func()
		f, imported, other := reopened(t, func(f *enginetest.Fixture, a, b entity.FileID) {
			enteredA, releaseA = f.HoldNextVisit(a)
			enteredB, releaseB = f.HoldNextVisit(b)
		})
		defer releaseA() // release is idempotent: the row releases both again below
		defer releaseB()
		ctx := bounded(t)
		unvisited := other
		select {
		case <-enteredA:
		case <-enteredB:
			unvisited = imported
		case <-time.After(backstop):
			t.Fatal("the reconcile visited neither of S's files")
		}
		opens := f.ShareOpens(f.Second.Tag)
		if err := f.E.Bind(ctx, f.Second); err != nil {
			t.Fatalf("Bind S during the reconcile: %v", err)
		}
		if got := f.ShareOpens(f.Second.Tag); got != opens {
			t.Errorf("Bind during the reconcile opened S's tag %d more times, want it to take over the reconcile's handle", got-opens)
		}
		limits, err := f.FS.Store.Lifecycle().VersionLimits(ctx, []entity.ShareID{f.Second.ID})
		if err != nil {
			t.Fatalf("S's version limit: %v", err)
		}
		if got := limits[f.Second.ID].Counter(); got <= importedVersion {
			t.Errorf("S's limit when Bind returned is %d, want it written above the imported ref's %d before S serves", got, uint64(importedVersion))
		}
		// A file made after the reopen owes no visit, so its draw is not gated.
		if v, err := f.E.Draw(ctx, f.Second.ID, secondOf(t, f, "fresh")); err != nil || v.Counter() <= importedVersion {
			t.Errorf("a version drawn on S after the takeover = %v, %v; want above the imported ref's %d", v.Counter(), err, uint64(importedVersion))
		}
		bctx := enginetest.ClockDeadline{Context: ctx, At: f.Clock.Now()}
		if _, err := f.E.Read(bctx, f.Second.ID, unvisited, 0, make([]byte, 1)); !errors.Is(err, vfserr.ErrDelay) {
			t.Errorf("a read of S's unvisited file after the takeover = %v, want it still gated", err)
		}
		releaseA()
		releaseB()
		settled(t, "the reconcile ends", func() bool { return !raised(f, "journal_unreconciled") })
		p := []byte("after the takeover")
		if err := boundedWrite(t, f, f.Second.ID, imported, 0, p); err != nil {
			t.Fatalf("write to S after the reconcile released its handle: %v", err)
		}
		got := make([]byte, len(p))
		if _, err := f.E.Read(ctx, f.Second.ID, imported, 0, got); err != nil || !bytes.Equal(got, p) {
			t.Errorf("S reads %q, %v after the reconcile released its handle; want the new write %q served over the imported ref", got, err, p)
		}
	})

	t.Run("the limit write fails during the visit", func(t *testing.T) {
		var entered <-chan struct{}
		var release func()
		f, _, _ := reopened(t, func(f *enginetest.Fixture, visited, _ entity.FileID) {
			entered, release = f.HoldNextVisit(visited)
		})
		ctx := bounded(t)
		recv(t, entered, "the reconcile's visit of S's file")
		f.FailUpdatesSetting(limitKeyOf(f.Second.ID))
		if err := f.E.Bind(ctx, f.Second); err == nil {
			t.Fatal("Bind S with its limit write failing succeeded")
		}
		f.Heal()
		release()
		settled(t, "the reconcile ends", func() bool { return !raised(f, "journal_unreconciled") })
		if err := f.E.Drop(ctx, f.Second.ID, f.Second.Tag); err != nil {
			t.Errorf("Forget S's tag after the reconcile closed the failed Bind's handle: %v", err)
		}
	})

	t.Run("the limit write fails after the visit", func(t *testing.T) {
		f, _, _ := reopened(t, nil)
		ctx := bounded(t)
		settled(t, "S's visit ends", func() bool { return f.E.Stats().Journals[f.Dir].ReseedFilesRemaining == 0 })
		f.FailUpdatesSetting(limitKeyOf(f.Second.ID))
		if err := f.E.Bind(ctx, f.Second); err == nil {
			t.Fatal("Bind S with its limit write failing succeeded")
		}
		if _, ok := f.E.Stats().Journals[f.Dir].TagShares[f.Second.Tag]; ok {
			t.Error("the failed Bind after S's visit left S's handle open")
		}
	})

	t.Run("a failed Bind at the mark check", func(t *testing.T) {
		var entered <-chan struct{}
		var release func()
		f, _, _ := reopened(t, func(f *enginetest.Fixture, _, _ entity.FileID) {
			entered, release = f.HoldReconcileAfterMarkCheck()
		})
		ctx := bounded(t)
		recv(t, entered, "the reconcile's mark check at the end of S's visit")
		f.FailUpdatesSetting(limitKeyOf(f.Second.ID))
		if err := f.E.Bind(ctx, f.Second); err == nil {
			t.Fatal("Bind S with its limit write failing succeeded")
		}
		release()
		if _, ok := f.E.Stats().Journals[f.Dir].TagShares[f.Second.Tag]; ok {
			t.Error("the failed Bind at the mark check left S's handle open: it did not see the visit ended")
		}
	})

	for _, failed := range []bool{false, true} {
		name := "Bind before the close"
		if failed {
			name = "a retried Bind after a failed Bind"
		}
		t.Run(name, func(t *testing.T) {
			var entered <-chan struct{}
			var release func()
			f, visited, _ := reopened(t, func(f *enginetest.Fixture, _, _ entity.FileID) {
				entered, release = f.HoldReconcileBeforeClose()
			})
			ctx := bounded(t)
			if failed {
				f.FailUpdatesSetting(limitKeyOf(f.Second.ID))
				if err := f.E.Bind(ctx, f.Second); err == nil {
					t.Fatal("Bind S with its limit write failing succeeded")
				}
				f.Heal()
			}
			recv(t, entered, "the reconcile's close of S's handle")
			opens := f.ShareOpens(f.Second.Tag)
			bound := make(chan error, 1)
			go func() { bound <- f.E.Bind(ctx, f.Second) }()
			notAnswered(t, bound, "Bind S before the reconcile's close returned")
			release()
			if err := recv(t, bound, "Bind S after the close"); err != nil {
				t.Fatalf("Bind S after the reconcile's close: %v, want served and never ErrDelay", err)
			}
			if got := f.ShareOpens(f.Second.Tag); got != opens+1 {
				t.Errorf("Bind after the close opened S's tag %d times, want once: S is served through a handle opened after the close", got-opens)
			}
			if _, err := f.E.Read(ctx, f.Second.ID, visited, 0, make([]byte, 1)); err != nil {
				t.Errorf("S's next read after the Bind: %v, want served", err)
			}
		})
	}

	t.Run("Drop after a failed Bind", func(t *testing.T) {
		var entered <-chan struct{}
		var release func()
		f, _, _ := reopened(t, func(f *enginetest.Fixture, _, _ entity.FileID) {
			entered, release = f.HoldReconcileBeforeClose()
		})
		ctx := bounded(t)
		f.FailUpdatesSetting(limitKeyOf(f.Second.ID))
		if err := f.E.Bind(ctx, f.Second); err == nil {
			t.Fatal("Bind S with its limit write failing succeeded")
		}
		f.Heal()
		recv(t, entered, "the close of the failed Bind's handle")
		dropped := make(chan error, 1)
		go func() { dropped <- f.E.Drop(ctx, f.Second.ID, f.Second.Tag) }()
		notAnswered(t, dropped, "Drop S before the close returned")
		release()
		if err := recv(t, dropped, "Drop S"); err != nil {
			t.Errorf("Drop S after the close: %v, want the whole-tag Forget to succeed", err)
		}
	})
}

// §2.5 unsuitable journal at start, two devices: one device's directory
// refused by the platform's checks leaves Start succeeding with the other
// device's share served. A Start that failed on the refusal would stop every
// share of the node.
func TestRFC8A_UnsuitableJournalAtStartBesideAServedDevice(t *testing.T) {
	// refusedAtStart is two shares on two devices, written to, restarted with
	// the first device's opens refused.
	refusedAtStart := func(t *testing.T) (*enginetest.Fixture, entity.FileID, entity.FileID, map[string]int64) {
		f := enginetest.New(t, enginetest.WithDevices(2))
		_, a := f.File("a")
		offWrite(t, f, a, 0, []byte("first device"))
		if err := f.E.Bind(bounded(t), f.Second); err != nil {
			t.Fatalf("Bind the second share: %v", err)
		}
		b := secondOf(t, f, "b")
		if err := boundedWrite(t, f, f.Second.ID, b, 0, []byte("second device")); err != nil {
			t.Fatalf("write to the second device: %v", err)
		}
		var dir map[string]int64
		f.RestartAfter(func() {
			f.RefuseOpens(true)
			dir = dirFiles(t, f.Dir) // before Start, so a Start that writes the directory is seen
		})
		t.Cleanup(func() { f.RefuseOpens(false) })
		return f, a, b, dir
	}

	t.Run("start and the cleared check", func(t *testing.T) {
		f, a, b, dir := refusedAtStart(t)
		ctx := bounded(t)
		if !serves(f, f.Second.ID) {
			t.Error("the other device's share is not served")
		}
		if got, want := f.E.Stats().Shares[f.Second.ID].Device, f.DeviceOf(f.Second.ID); got != want || got == f.Dir {
			t.Errorf("the served share's device is %q, want its own %q, not the refused %q", got, want, f.Dir)
		}
		if got := f.E.Stats().Shares[f.Share.ID]; got.Device != f.Dir || !errors.Is(got.Refused, journalUnsuitable) {
			t.Errorf("the refused share: device %q, refused %v; want %q and the rule", got.Device, got.Refused, f.Dir)
		}
		if !raised(f, "journal_unsuitable") {
			t.Error("journal_unsuitable is not raised")
		}
		if now := dirFiles(t, f.Dir); !maps.Equal(now, dir) {
			t.Errorf("the refused directory changed: %v, was %v", now, dir)
		}
		shard, err := f.FS.Store.Shard(ctx, f.Share.Shard)
		if err != nil {
			t.Fatal(err)
		}
		before, err := f.E.Write(ctx, f.Second.ID, b, 0, []byte("x"), engine.WriteOpts{Done: func() {}})
		if err != nil {
			t.Fatalf("a write to the served share: %v", err)
		}
		f.RefuseOpens(false)
		settled(t, "the refused share attaches", func() bool {
			f.Clock.Advance(retryEvery)
			return serves(f, f.Share.ID)
		})
		if got := offRead(t, f, a, 0, int64(len("first device"))); !bytes.Equal(got, []byte("first device")) {
			t.Errorf("the attached share reads %q", got)
		}
		if now, err := f.FS.Store.Shard(ctx, f.Share.Shard); err != nil || now.Incarnation <= shard.Incarnation {
			t.Errorf("the shard's incarnation after the attach is %d (%v), want above %d", now.Incarnation, err, shard.Incarnation)
		}
		if v, err := f.E.Write(ctx, f.Share.ID, a, 0, []byte("y"), engine.WriteOpts{Done: func() {}}); err != nil || v == before {
			t.Errorf("a write after the attach answers %x, %v; want a verifier other than %x", v, err, before)
		}
		if raised(f, "journal_unsuitable") {
			t.Error("journal_unsuitable is still raised after the attach")
		}
	})

	t.Run("Close with a retry pending", func(t *testing.T) {
		f, _, _, dir := refusedAtStart(t)
		if err := f.E.Close(bounded(t)); err != nil {
			t.Fatalf("Close: %v", err)
		}
		f.RefuseOpens(false)
		// Close has returned, so no goroutine of the engine is left to act on the advance.
		f.Clock.Advance(2 * retryEvery)
		if now := dirFiles(t, f.Dir); !maps.Equal(now, dir) {
			t.Errorf("the directory changed after Close with the retry pending: %v, was %v", now, dir)
		}
	})

	t.Run("a failed start transaction", func(t *testing.T) {
		f := enginetest.New(t, enginetest.WithDevices(2))
		_, a := f.File("a")
		offWrite(t, f, a, 0, []byte("first device"))
		if err := f.E.Bind(bounded(t), f.Second); err != nil {
			t.Fatalf("Bind the second share: %v", err)
		}
		if err := boundedWrite(t, f, f.Second.ID, secondOf(t, f, "b"), 0, []byte("second device")); err != nil {
			t.Fatalf("write to the second device: %v", err)
		}
		var dir map[string]int64
		// The first device refused and the served device's shard's incarnation
		// write failed: that write is start step 2's, the start transaction.
		err := f.RestartAllAnsweringStart(func() {
			f.RefuseOpensOn(f.Dir, true)
			f.FailUpdatesSetting(shardKeyOf(f.Second.Shard))
			dir = dirFiles(t, f.Dir)
		})
		if !errors.Is(err, enginetest.ErrMatchedUpdate) {
			t.Errorf("Start with its start transaction failing = %v, want the injected %v", err, enginetest.ErrMatchedUpdate)
		}
		f.FailUpdatesSetting(nil)
		f.RefuseOpensOn(f.Dir, false)
		// The failed start's engine is kept running, so a retry it armed would
		// open the directory, on its own goroutine, once the clock reaches it.
		// No clock reaches that goroutine's open: a bounded wait, advancing the
		// clock past each retry, is the assertion that none comes.
		opens := len(f.JournalOpenTimes())
		for end := time.Now().Add(notYet); time.Now().Before(end); time.Sleep(retryPoll) {
			f.Clock.Advance(retryEvery)
		}
		if got := len(f.JournalOpenTimes()) - opens; got != 0 {
			t.Errorf("opens of the refused directory after the failed Start = %d, want 0", got)
		}
		if now := dirFiles(t, f.Dir); !maps.Equal(now, dir) {
			t.Errorf("the directory changed after the failed Start: %v, was %v", now, dir)
		}
	})

	t.Run("an emptied directory", func(t *testing.T) {
		f, _, _, _ := refusedAtStart(t)
		names, err := os.ReadDir(f.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range names {
			if err := os.RemoveAll(f.Dir + string(os.PathSeparator) + e.Name()); err != nil {
				t.Fatal(err)
			}
		}
		f.RefuseOpens(false)
		settled(t, "journal_lost replaces journal_unsuitable", func() bool {
			f.Clock.Advance(retryEvery)
			return raised(f, "journal_lost")
		})
		if raised(f, "journal_unsuitable") {
			t.Error("journal_unsuitable is still raised beside journal_lost")
		}
		if serves(f, f.Share.ID) {
			t.Error("the share over the emptied directory is attached, want it left as a lost device")
		}
		if now := dirFiles(t, f.Dir); len(now) != 0 {
			t.Errorf("the retried open created %v in the emptied directory", now)
		}
	})

	t.Run("Unbind with a retry pending", func(t *testing.T) {
		f, _, _, _ := refusedAtStart(t)
		if err := f.E.Unbind(bounded(t), f.Share.ID, false); !errors.Is(err, vfserr.ErrDelay) {
			t.Errorf("Unbind of the refused share = %v, want ErrDelay", err)
		}
		f.RefuseOpens(false)
		settled(t, "the refused share attaches", func() bool {
			f.Clock.Advance(retryEvery)
			return serves(f, f.Share.ID)
		})
		if err := f.E.Unbind(bounded(t), f.Share.ID, false); err != nil {
			t.Errorf("Unbind once the share serves: %v", err)
		}
	})

	t.Run("a failed recovery", func(t *testing.T) {
		f, _, _, _ := refusedAtStart(t)
		seg := f.SegmentHolding([]byte("first device"))
		f.FailReads(seg)
		reads := f.Seam.CallsFor("read", seg)
		f.RefuseOpens(false)
		f.Clock.Advance(retryEvery)
		settled(t, "the retried open's recovery reads the failing segment", func() bool {
			return f.Seam.CallsFor("read", seg) > reads && errors.Is(f.E.Stats().Shares[f.Share.ID].Refused, syscall.EIO)
		})
		if serves(f, f.Share.ID) {
			t.Error("the share attached over a recovery that failed on I/O")
		}
		if !raised(f, "journal_unsuitable") {
			t.Error("journal_unsuitable is not raised naming the recovery's error")
		}
		f.HealReads()
		settled(t, "the next retry attaches the share", func() bool {
			f.Clock.Advance(retryEvery)
			return serves(f, f.Share.ID)
		})
	})
}

// §2.5 refused match: over two devices, a share whose shard names no
// device's journal, one whose shard names the zero identity and one whose
// shards name both devices' journals are each refused at the start under
// share_journal_unmatched, while a share that matches serves. A read of a
// refused share answers ErrDelay with DelayFrozen, and a Bind of it, or of a
// new share with the same refusal, answers ErrUnavailable and is not retried,
// the new share's publishing nothing. Corrected shards leave every Bind
// refused until the next start, which attaches the shares and clears the
// condition; a refused share's removal clears it too and leaves no journal
// holding its tag.
func TestRFC8A_RefusedMatch(t *testing.T) {
	const unmatched = "share_journal_unmatched"
	// refusedAtStart is the fixture over two devices, its first share
	// written and placed on a foreign journal, and two shares added and
	// placed on the zero identity and on both journals, restarted; it
	// answers the first share's file, the zero and split shares and the
	// second device's journal identity.
	refusedAtStart := func(t *testing.T) (f *enginetest.Fixture, a entity.FileID, zero, split engine.Share, second journal.JournalID) {
		f = enginetest.New(t, enginetest.WithDevices(2))
		_, a = f.File("a")
		offWrite(t, f, a, 0, []byte("refused"))
		if err := f.E.Bind(bounded(t), f.Second); err != nil {
			t.Fatalf("Bind the second share: %v", err)
		}
		second, err := f.FS.Store.Lifecycle().JournalID(t.Context(), f.Node, entity.JournalDir(f.DeviceOf(f.Second.ID)))
		if err != nil {
			t.Fatalf("the second device's journal identity: %v", err)
		}
		zero = enginetest.AddShare(t, f.FS.Store, "zero", 0)
		split = enginetest.AddShare(t, f.FS.Store, "split", 0)
		f.RestartAfter(func() {
			f.Place(f.Share, journal.JournalID{0xee})
			f.Place(zero, journal.JournalID{})
			f.Place(split, f.Journal)
			other := split
			other.Shard = entity.ShardLimit - 1 // a second shard of its share
			f.Place(other, second)
		})
		return f, a, zero, split, second
	}
	// refused checks share s is refused under the condition, naming want.
	refused := func(t *testing.T, f *enginetest.Fixture, s entity.ShareID, want string) {
		t.Helper()
		if got := f.E.Stats().Shares[s].Refused; got == nil || !strings.Contains(got.Error(), want) {
			t.Errorf("share %v: refused %v, want a refusal naming %q", s, got, want)
		}
		if c, ok := shareCondition(f, s, unmatched); !ok || c.Cause == nil || !strings.Contains(c.Cause.Error(), want) {
			t.Errorf("share %v: %s is %+v (raised %v), want it naming %q", s, unmatched, c, ok, want)
		}
	}
	const (
		noJournal = "they name ee"
		zeroID    = "they name none, and the node has 2 devices"
		twoIDs    = "name more than one journal"
	)
	attached := func(f *enginetest.Fixture, s engine.Share) bool {
		for _, j := range f.E.Stats().Journals {
			if j.TagShares[s.Tag] == s.ID {
				return true
			}
		}
		return false
	}

	t.Run("start, Bind and the next start", func(t *testing.T) {
		f, a, zero, split, second := refusedAtStart(t)
		if !serves(f, f.Second.ID) {
			t.Error("the matching share is not served")
		}
		refused(t, f, f.Share.ID, noJournal)
		refused(t, f, zero.ID, zeroID)
		refused(t, f, split.ID, twoIDs)
		if _, err := f.E.Read(bounded(t), f.Share.ID, a, 0, make([]byte, 1)); !delayed(err, vfserr.DelayFrozen) {
			t.Errorf("Read of a refused share = %v, want ErrDelay with DelayFrozen", err)
		}
		for _, s := range []engine.Share{f.Share, zero, split} {
			if err := f.E.Bind(bounded(t), s); !errors.Is(err, vfserr.ErrUnavailable) {
				t.Errorf("Bind of share %v refused at start = %v, want ErrUnavailable", s.ID, err)
			}
		}

		// New shares with the same refusals: each Bind answers
		// ErrUnavailable, publishes nothing and raises the condition.
		late := map[string]engine.Share{}
		for _, c := range []struct {
			name, share string
			place       func(s engine.Share)
		}{
			{noJournal, "late-foreign", func(s engine.Share) { f.Place(s, journal.JournalID{0xee}) }},
			{zeroID, "late-zero", func(s engine.Share) { f.Place(s, journal.JournalID{}) }},
			{twoIDs, "late-split", func(s engine.Share) {
				f.Place(s, f.Journal)
				s.Shard = entity.ShardLimit - 2 // a second shard of its share
				f.Place(s, second)
			}},
		} {
			name := c.name
			s := enginetest.AddShare(t, f.FS.Store, c.share, 0)
			c.place(s)
			late[name] = s
			if err := f.E.Bind(bounded(t), s); !errors.Is(err, vfserr.ErrUnavailable) {
				t.Errorf("Bind of a new share (%s) = %v, want ErrUnavailable", name, err)
			}
			if attached(f, s) {
				t.Errorf("the refused Bind of a new share (%s) published it", name)
			}
			refused(t, f, s.ID, name)
		}

		// Not retried: the clock moving attaches none of them.
		f.Clock.Advance(2 * rangeRetryEvery)
		for _, s := range []engine.Share{f.Share, zero, split, late[noJournal], late[zeroID], late[twoIDs]} {
			if attached(f, s) {
				t.Errorf("share %v attached with no new start, want its refusal kept", s.ID)
			}
		}

		// Corrected shards: a Bind still answers ErrUnavailable, the share
		// refused at start and the new one alike.
		f.Place(f.Share, f.Journal)
		f.Place(late[noJournal], f.Journal)
		for _, s := range []engine.Share{f.Share, late[noJournal]} {
			if err := f.E.Bind(bounded(t), s); !errors.Is(err, vfserr.ErrUnavailable) {
				t.Errorf("Bind of share %v once its shard matches = %v, want ErrUnavailable until the next start", s.ID, err)
			}
		}

		f.RestartAfter(func() {
			f.Place(zero, f.Journal)
			other := split
			other.Shard = entity.ShardLimit - 1
			f.Place(other, f.Journal)
			f.Place(late[zeroID], f.Journal)
			lateOther := late[twoIDs]
			lateOther.Shard = entity.ShardLimit - 2
			f.Place(lateOther, f.Journal)
		})
		for _, s := range []engine.Share{zero, split, late[noJournal], late[zeroID], late[twoIDs]} {
			if err := f.E.Bind(bounded(t), s); err != nil {
				t.Errorf("Bind of share %v after the next start = %v, want it attached", s.ID, err)
			}
		}
		for _, s := range []engine.Share{f.Share, zero, split, late[noJournal], late[zeroID], late[twoIDs]} {
			if !attached(f, s) || shareRaised(f, s.ID, unmatched) || f.E.Stats().Shares[s.ID].Refused != nil {
				t.Errorf("share %v after the next start: attached %v, stats %+v; want it attached, no refusal and no %s",
					s.ID, attached(f, s), f.E.Stats().Shares[s.ID], unmatched)
			}
		}
		if got := offRead(t, f, a, 0, int64(len("refused"))); !bytes.Equal(got, []byte("refused")) {
			t.Errorf("the share refused before reads back %q, want %q", got, "refused")
		}
	})

	t.Run("removal", func(t *testing.T) {
		f, _, _, _, _ := refusedAtStart(t)
		refused(t, f, f.Share.ID, noJournal)
		if err := f.E.Drop(bounded(t), f.Share.ID, f.Share.Tag); err != nil {
			t.Fatalf("Drop of the refused share: %v", err)
		}
		if shareRaised(f, f.Share.ID, unmatched) {
			t.Errorf("%s still raised for the removed share", unmatched)
		}
		for dir, j := range f.E.Stats().Journals {
			if j.Stats == nil {
				t.Fatalf("device %s's journal has no figures", dir)
			}
			if _, held := j.Stats.Shares[f.Share.Tag]; held {
				t.Errorf("device %s's journal still holds the removed share's tag %d", dir, f.Share.Tag)
			}
		}
	})
}

// §2.5 unread range at start: a range of one of two device journals
// unreadable at the seam leaves Start succeeding, the other journal's share
// served, and the first's shares unattached with journal_range_unreadable
// naming the segment and range, retried at 60 s.
func TestRFC8A_UnreadRangeAtStart(t *testing.T) {
	// No other wait of the engine is 60 s, so a 60 s After is the range's retry.
	off60 := enginetest.Settings
	off60.ExistenceAge, off60.OffloadRetryMax, off60.RemovalRescan = 2*rangeRetryEvery, 2*rangeRetryEvery, 2*rangeRetryEvery
	unread := func(t *testing.T) (*enginetest.Fixture, entity.FileID, []byte, string, <-chan struct{}) {
		f := enginetest.New(t, enginetest.WithDevices(2), enginetest.WithEngineSettings(off60))
		_, a := f.File("a")
		p := pattern(pageSize, 220)
		offWrite(t, f, a, 0, p)
		if _, _, err := f.E.Commit(bounded(t), f.Share.ID, a, 0, int64(len(p))); err != nil {
			t.Fatalf("Commit the first device's write: %v", err)
		}
		if err := f.E.Bind(bounded(t), f.Second); err != nil {
			t.Fatalf("Bind the second share: %v", err)
		}
		if err := boundedWrite(t, f, f.Second.ID, secondOf(t, f, "b"), 0, []byte("second device")); err != nil {
			t.Fatalf("write to the second device: %v", err)
		}
		seg := f.SegmentHolding(p)
		retry := f.Clock.Armed(rangeRetryEvery) // before the restart, whose open arms the retry
		f.RestartAfter(func() { f.FailReads(seg) })
		if !serves(f, f.Second.ID) {
			t.Error("the other journal's share is not served")
		}
		if serves(f, f.Share.ID) {
			t.Error("the share over the unread range is attached")
		}
		if c, ok := shareCondition(f, f.Share.ID, "journal_range_unreadable"); !ok || !bytes.Contains([]byte(c.Detail+c.Subject.Name), []byte(seg)) {
			t.Errorf("journal_range_unreadable is %+v (raised %v), want it naming segment %s and the range", c, ok, seg)
		}
		return f, a, p, seg, retry
	}

	t.Run("the range reads again", func(t *testing.T) {
		f, a, p, _, retry := unread(t)
		// The retry waits exactly 60 s on the clock: an engine with another
		// interval never arms this wait.
		recv(t, retry, "the open's 60 s retry armed")
		f.HealReads() // readable now, so only the interval keeps the share unattached
		opens := f.JournalOpenTimes()
		refused := opens[len(opens)-1] // the restart's open, which met the unread range
		f.Clock.Advance(rangeRetryEvery - time.Second)
		f.Clock.Advance(time.Second)
		settled(t, "the share attaches at the 60 s retry", func() bool { return serves(f, f.Share.ID) })
		// Every open after the refused one ran on the clock; the first is the retry.
		if later := f.JournalOpenTimes()[len(opens):]; len(later) == 0 || later[0].Before(refused.Add(rangeRetryEvery)) {
			t.Errorf("the opens after the refused one at %v ran at %v, want the first at or after %v", refused, later, refused.Add(rangeRetryEvery))
		}
		if got := offRead(t, f, a, 0, int64(len(p))); !bytes.Equal(got, p) {
			t.Error("the share reads other than its bytes after the range read again")
		}
	})

	t.Run("the range acknowledged", func(t *testing.T) {
		f, a, p, seg, _ := unread(t)
		loss := f.E.LossSeq(f.Share.ID, a)
		// FailReads fails every read of the segment, so the unread range is all of it.
		if err := f.AcknowledgeRange(f.Dir, seg, 0, f.Seam.DurableBytes(seg)); err != nil {
			t.Fatalf("acknowledge the unread range: %v", err)
		}
		settled(t, "the share attaches once the range is acknowledged", func() bool {
			f.Clock.Advance(rangeRetryEvery)
			return serves(f, f.Share.ID)
		})
		if got := f.E.LossSeq(f.Share.ID, a); got <= loss {
			t.Errorf("the file's loss sequence after the acknowledged range is %d, want above %d", got, loss)
		}
		if _, err := readInto(t, f, a, 0, make([]byte, len(p))); !errors.Is(err, vfserr.ErrLost) {
			t.Errorf("a read of the acknowledged range = %v, want ErrLost, nothing stale served", err)
		}
	})

	t.Run("unsuitable on the retry", func(t *testing.T) {
		f, _, _, _, _ := unread(t)
		f.RefuseOpens(true)
		t.Cleanup(func() { f.RefuseOpens(false) })
		f.Clock.Advance(rangeRetryEvery)
		settled(t, "the condition switches to unsuitable storage", func() bool {
			return raised(f, "journal_unsuitable") && !raised(f, "journal_range_unreadable")
		})
		f.RefuseOpens(false)
		f.HealReads()
		settled(t, "the share attaches on the unsuitable interval", func() bool {
			f.Clock.Advance(retryEvery)
			return serves(f, f.Share.ID)
		})
	})
}

// §2.5 reseed gates offer and eviction.
func TestRFC8A_ReseedGatesOfferAndEviction(t *testing.T) {
	t.Run("an unsynced commit record with the journal full", func(t *testing.T) {
		f := refsFixture(t, atRowMax())
		r := f.Remote()
		const n = 4 * mebi
		_, a := f.File("a")
		_, b := f.File("b")
		pa, pb := pattern(n, 230), pattern(n, 231)
		offWrite(t, f, a, 0, pa)
		offWrite(t, f, b, 0, pb)
		ageOut(f)
		offPass(t, f)
		puts := len(stored(t, r))
		// The report's record was never synced, so the crash loses it.
		entered, release := f.HoldNextVisit(b)
		f.Crash()
		recv(t, entered, "the reseed's visit of b")
		_, filler := f.File("filler")
		_, _ = fillUntilRefused(t, f, f.Share.ID, filler, 0) // the refusal is the row's input: the journal is full
		if got := f.Offloaded(b); len(got) != 0 {
			t.Errorf("b has extents %v marked before the reseed visited it", got)
		}
		// With every get refused, b reads only if its extent is still in the
		// journal: an eviction of it before its visit fails the read.
		gets, stop := refuseGets(t, r)
		got := make([]byte, n)
		if _, err := readInto(t, f, b, 0, got); err != nil || !bytes.Equal(got, pb) {
			t.Errorf("b reads %v, or other than its bytes, from the journal while the reseed holds its visit", err)
		}
		noGet(t, gets, "a read of b before its visit")
		stop()
		release()
		settled(t, "the reseed ends", func() bool { return f.E.Stats().Journals[f.Dir].ReseedFilesRemaining == 0 })
		if got := len(stored(t, r)); got != puts {
			t.Errorf("the store holds %d objects after the reseed, want the %d from before the crash: a block was put again", got, puts)
		}
		evictMarked(t, f, b, n)
		if got := offRead(t, f, b, 0, n); !bytes.Equal(got, pb) {
			t.Error("b reads other than its bytes after the reseed")
		}
	})

	t.Run("a bit whose ref was deleted", func(t *testing.T) {
		f := refsFixture(t)
		const n = 4 * mebi
		_, a := f.File("a")
		p := pattern(n, 240)
		offWrite(t, f, a, 0, p)
		ageOut(f)
		offPass(t, f)
		if got := f.Offloaded(a); len(got) == 0 {
			t.Fatal("the journal marks nothing; the leg needs a's bits set")
		}
		mismatches := f.E.Stats().LedgerMismatches
		f.DropRefs(a)
		putEntered, releasePuts := holdPuts(t, f.Remote())
		f.Restart()
		passed := goPass(t, f)
		recv(t, putEntered, "the re-offer's put")
		if got := f.E.Stats().LedgerMismatches; got <= mismatches {
			t.Errorf("engine_ledger_mismatches_total is %d once the re-offer puts, want above %d", got, mismatches)
		}
		if got := f.Offloaded(a); len(got) != 0 {
			t.Errorf("a's bits %v are still set after the reseed; want them cleared with Unmark", got)
		}
		// With the re-offer's put held and every get refused, a reads only from
		// the journal: an eviction before the offer commits fails the read.
		gets, stop := refuseGets(t, f.Remote())
		got := make([]byte, n)
		if _, err := readInto(t, f, a, 0, got); err != nil || !bytes.Equal(got, p) {
			t.Errorf("a reads %v, or other than its bytes, from the journal before its re-offer committed", err)
		}
		noGet(t, gets, "a read of a before its re-offer committed")
		stop()
		releasePuts()
		if err := recv(t, passed, "the re-offer's pass"); err != nil {
			t.Fatalf("the re-offer's pass: %v", err)
		}
		evictMarked(t, f, a, n)
		if got := offRead(t, f, a, 0, n); !bytes.Equal(got, p) {
			t.Error("a reads other than its bytes after the re-offer")
		}
	})
}

// refsFixture is a fixture composing the carver, the chain, the syncer and
// the block reference records, with opts after them.
func refsFixture(t *testing.T, opts ...enginetest.Option) *enginetest.Fixture {
	t.Helper()
	return enginetest.New(t, append([]enginetest.Option{
		enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer(), enginetest.WithRefs(),
	}, opts...)...)
}

// journalUnsuitable is the refusal a journal gives for a directory the
// platform's checks refuse, as the fixture's RefuseOpens answers it.
var journalUnsuitable = journal.ErrUnsuitableStorage

// raised reports whether Stats raises condition name on any journal, share
// or the node.
func raised(f *enginetest.Fixture, name string) bool {
	st := f.E.Stats()
	conds := slices.Clone(st.Node.Conditions)
	for _, j := range st.Journals {
		conds = append(conds, j.Conditions...)
	}
	for _, s := range st.Shares {
		conds = append(conds, s.Conditions...)
	}
	return slices.ContainsFunc(conds, func(c engine.Condition) bool { return c.Name == name })
}

// shareCondition is condition name as Stats raises it on share s.
func shareCondition(f *enginetest.Fixture, s entity.ShareID, name string) (engine.Condition, bool) {
	for _, c := range f.E.Stats().Shares[s].Conditions {
		if c.Name == name {
			return c, true
		}
	}
	return engine.Condition{}, false
}

// shareRaised reports whether Stats raises condition name on share s.
func shareRaised(f *enginetest.Fixture, s entity.ShareID, name string) bool {
	_, ok := shareCondition(f, s, name)
	return ok
}

// serves reports whether the engine reports share s bound and not refused.
func serves(f *enginetest.Fixture, s entity.ShareID) bool {
	st, ok := f.E.Stats().Shares[s]
	return ok && st.Refused == nil
}

// dirFiles is each file of dir and its size.
func dirFiles(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	out := map[string]int64{}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatalf("stat %s: %v", e.Name(), err)
		}
		out[e.Name()] = info.Size()
	}
	return out
}

// lossesOf is each file's loss sequence on the fixture's share.
func lossesOf(f *enginetest.Fixture, ids ...entity.FileID) map[entity.FileID]uint64 {
	out := make(map[entity.FileID]uint64, len(ids))
	for _, id := range ids {
		out[id] = f.E.LossSeq(f.Share.ID, id)
	}
	return out
}

// shardKeyOf matches shard id's record key, SH‖id, which holds its
// incarnation.
func shardKeyOf(id entity.ShardID) func(key []byte) bool {
	shard := keys.Uint64([]byte{keys.KindSH}, uint64(id))
	return func(key []byte) bool { return bytes.Equal(key, shard) }
}

// limitKeyOf matches share s's version limit key, S‖s‖vl.
func limitKeyOf(s entity.ShareID) func(key []byte) bool {
	limit := append(keys.ID([]byte{keys.KindS}, s[:]), keys.SVl)
	return func(key []byte) bool { return bytes.Equal(key, limit) }
}

// removeOffloaded deletes share s and records its shard's removal at
// offloaded, so its rm row reads offloaded. The share is one the engine has not bound.
func removeOffloaded(t *testing.T, f *enginetest.Fixture, s engine.Share) {
	t.Helper()
	ctx := bounded(t)
	sh, _, err := f.FS.Store.ControlPlane().Share(ctx, s.ID)
	if err != nil {
		t.Fatalf("read share %v: %v", s.ID, err)
	}
	if err := f.FS.Store.ControlPlane().DeleteShare(ctx, s.ID, entity.SnapshotsDelete, sh.Generation); err != nil {
		t.Fatalf("delete share %v: %v", s.ID, err)
	}
	if _, _, err := f.FS.Store.Nodes().ContinueRemoval(ctx, s.ID); err != nil {
		t.Fatalf("continue share %v's removal: %v", s.ID, err)
	}
	if err := f.FS.Store.Nodes().RecordShardRemoval(ctx, s.ID, s.Shard, entity.TagOffloaded); err != nil {
		t.Fatalf("record share %v's removal offloaded: %v", s.ID, err)
	}
}

// errStoreRead is the failure keyReads answers.
var errStoreRead = errors.New("the store's read failed")

// keyReads fails every read of a key holding id, as an unreachable store
// would, while on is set.
type keyReads struct {
	id entity.FileID
	on atomic.Bool
}

func (k *keyReads) At(op string, key []byte) (time.Duration, int, error) {
	if k.on.Load() && (op == "get" || op == "scan") && bytes.Contains(key, k.id[:]) {
		return 0, 0, errStoreRead
	}
	return 0, 0, nil
}

// seamRefusal fails every call of op at the journal's seam with err while on
// is set.
type seamRefusal struct {
	op  string
	err error
	on  atomic.Bool
}

func (s *seamRefusal) At(op string, _ []byte) (time.Duration, int, error) {
	if s.on.Load() && op == s.op {
		return 0, 0, s.err
	}
	return 0, 0, nil
}

// notAnswered fails the row when done answers within notYet: the call it
// answers for must still be waiting on a hold.
func notAnswered(t *testing.T, done <-chan error, what string) {
	t.Helper()
	select {
	case err := <-done:
		t.Errorf("%s: answered %v, want it still waiting", what, err)
	case <-time.After(notYet): // bounded wait is the assertion
	}
}

// journalRaised reports whether Stats raises condition name on the fixture's
// journal itself.
func journalRaised(f *enginetest.Fixture, name string) bool {
	return slices.ContainsFunc(f.E.Stats().Journals[f.Dir].Conditions, func(c engine.Condition) bool { return c.Name == name })
}

// countGets counts the remote store's gets from now on, failing none: it
// records each and passes it to the real store, since the gets reaching the
// remote is the requirement.
func countGets(t *testing.T, r *memory.Wrapper) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	t.Cleanup(r.Inject(memory.Rule{Op: "get", When: func(memory.Match) bool {
		n.Add(1)
		return false
	}}, memory.Fail(remote.ErrTransient)))
	return &n
}
