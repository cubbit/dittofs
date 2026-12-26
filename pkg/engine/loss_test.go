package engine_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// A corrupt loss of one file's write raises that file's loss sequence alone,
// and LossSeq reads it with no Commit; an offloaded loss raises nothing; a
// gap in the ring raises every file, one with no event of its own included.
func TestTheLossSequence(t *testing.T) {
	u := newUnit(t)
	f, g := entity.NewFileID(), entity.NewFileID()
	u.write(t, f, 0, []byte("held"))
	u.write(t, g, 0, []byte("held"))
	u.lose(f, 0, 4)
	if s := u.e.LossSeq(u.share.ID, f); s != 1 {
		t.Errorf("f's sequence after its loss is %d, want 1", s)
	}
	if s := u.e.LossSeq(u.share.ID, g); s != 0 {
		t.Errorf("g's sequence after f's loss is %d, want 0", s)
	}

	u.j.Report(journal.LossEvent{File: journal.NewFileID(g), Extent: journal.Extent{Len: 4}, Reason: journal.LossCorrupt, Offloaded: true})
	if s := u.e.LossSeq(u.share.ID, g); s != 0 {
		t.Errorf("g's sequence after an offloaded loss is %d, want 0", s)
	}

	h := entity.NewFileID()
	u.j.Report(journal.LossEvent{SeqNum: 10, File: journal.NewFileID(f), Reason: journal.LossStale})
	if s := u.e.LossSeq(u.share.ID, h); s == 0 {
		t.Error("after a gap in the ring, a file with no event of its own is not raised")
	}
	if s := u.e.LossSeq(u.share.ID, f); s <= 1 {
		t.Errorf("after a gap in the ring, f's sequence is %d, want above its own 1", s)
	}
}

// A superseded loss reports no write lost (RFC 8 §5.1): its event, over a
// pending write's own version and extent, raises no file's loss sequence and
// marks nothing of the write lost, so the write commits charged and reads
// back, whether the event says its record was synced or not, live or found
// at open.
func TestASupersededLossRaisesNothingAndLosesNoPendingWrite(t *testing.T) {
	u := newUnit(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	const n = 4
	v := u.j.NextVersion()
	u.write(t, f, 0, []byte("kept"))
	for _, atOpen := range []bool{false, true} {
		for _, synced := range []bool{false, true} {
			u.j.Report(journal.LossEvent{File: journal.NewFileID(f), Extent: journal.Extent{Len: n}, Version: v,
				Reason: journal.LossSuperseded, Synced: synced, AtOpen: atOpen})
		}
	}
	if s := u.e.LossSeq(u.share.ID, f); s != 0 {
		t.Errorf("f's loss sequence after a superseded loss of its pending write is %d, want 0", s)
	}
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != n || got.Charged == 0 {
		t.Errorf("size %d, charged %d; want size %d charged: a superseded loss marks no run lost", got.Size, got.Charged, n)
	}
	buf := make([]byte, n)
	if _, err := u.e.Read(t.Context(), u.share.ID, f, 0, buf); err != nil || string(buf) != "kept" {
		t.Errorf("a read of the write: %q, %v; want %q", buf, err, "kept")
	}
}

// A loss the journal reports between a batch's capture and its sync is
// drained before the batch commits: the write commits lost, charging
// nothing, and a read of it answers ErrLost.
func TestALossBeforeTheBatchsSyncCommitsTheWriteLost(t *testing.T) {
	u, jh := newHookedUnit(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	u.write(t, f, 0, []byte("lost"))
	var once sync.Once
	jh.sync.set(func([]journal.FileID) { once.Do(func() { u.lose(f, 0, 4) }) })
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 4 || got.Charged != 0 {
		t.Errorf("size %d, charged %d; want size 4 charging nothing", got.Size, got.Charged)
	}
	if _, err := u.e.Read(t.Context(), u.share.ID, f, 0, make([]byte, 4)); !errors.Is(err, vfserr.ErrLost) {
		t.Errorf("a read of the lost write: %v, want ErrLost", err)
	}
}

// A corrupt loss whose event the journal publishes after a drain saw the
// generation it raised is still applied by the next drain: the write commits
// lost, charging nothing, and its file's sequence is raised.
func TestALossPublishedAfterItsGenerationIsDrained(t *testing.T) {
	u := newUnit(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	u.write(t, f, 0, []byte("lost"))
	publish := u.j.LoseLater(journal.NewFileID(f), journal.Extent{Len: 4}, journal.LossCorrupt)
	_ = u.e.LossSeq(u.share.ID, f) // a drain between the raise and the event
	publish()
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 4 || got.Charged != 0 {
		t.Errorf("size %d, charged %d; want size 4 charging nothing", got.Size, got.Charged)
	}
	if s := u.e.LossSeq(u.share.ID, f); s != 1 {
		t.Errorf("f's sequence after its loss is %d, want 1", s)
	}
}

// A journal's device lost whole, with writers running: every write accepted
// gets its Done exactly once, none is left pending, a write after the loss is
// answered unavailable with no Done, and every file's sequence is raised.
func TestADeviceLostWhole(t *testing.T) {
	u := newUnit(t)
	fs := make([]entity.FileID, 16)
	for i := range fs {
		fs[i] = entity.NewFileID()
	}
	var accepted, dones atomic.Int64
	var perWrite sync.Map // the count of each write's Done calls
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range fs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				key := [2]int{i, n}
				calls := new(atomic.Int32)
				perWrite.Store(key, calls)
				_, err := u.e.Write(t.Context(), u.share.ID, fs[i], int64(n), []byte("x"), engine.WriteOpts{Done: func() { calls.Add(1); dones.Add(1) }})
				if errors.Is(err, vfserr.ErrUnavailable) {
					return // the device is lost: refused, with no Done
				}
				if err != nil {
					t.Error(err)
					return
				}
				accepted.Add(1)
			}
		}()
	}
	eventually(t, "the writers are running", func() bool { return accepted.Load() >= 200 })
	u.e.LostWhole(u.rec)
	close(stop)
	wg.Wait()
	if a, d := accepted.Load(), dones.Load(); a != d {
		t.Errorf("%d writes accepted, %d Dones; want one each", a, d)
	}
	perWrite.Range(func(k, v any) bool {
		if n := v.(*atomic.Int32).Load(); n > 1 {
			t.Errorf("write %v's Done ran %d times", k, n)
		}
		return true
	})
	if n := u.e.FileEntries(); n != 0 {
		t.Errorf("%d files still hold pending writes", n)
	}
	for _, f := range fs {
		if s := u.e.LossSeq(u.share.ID, f); s == 0 {
			t.Errorf("file %v's sequence is not raised", f)
		}
	}
	// The lost journal is synced no more: a sync after the loss is refused.
	if err := u.e.SyncFile(t.Context(), u.share.ID, u.create(t, "after")); !errors.Is(err, journal.ErrClosed) {
		t.Errorf("a sync after the device was lost: %v, want the journal closed", err)
	}
	// So no Commit answers a verifier past the loss.
	if _, _, err := u.e.Commit(t.Context(), u.share.ID, u.create(t, "commit after"), 0, 0); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("a Commit after the device was lost: %v, want ErrUnavailable", err)
	}
}

// A drain that finds the events already applied by a drain still marking
// their writes waits for it: the batch's own drain cannot run ahead
// and commit a write that drain marks lost as written.
func TestAConcurrentDrainWaitsForTheMarks(t *testing.T) {
	u := newUnit(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	u.write(t, f, 0, []byte("lost"))
	u.lose(f, 0, 4)
	committed := make(chan error, 1)
	var once sync.Once
	u.e.OnDrain(func() {
		once.Do(func() {
			go func() { committed <- u.e.CommitExistence(context.Background(), u.share.ID, f) }()
			time.Sleep(50 * time.Millisecond) // the batch's sync and drain run meanwhile
		})
	})
	_ = u.e.LossSeq(u.share.ID, f) // the first drain, held after it read the ring
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Charged != 0 {
		t.Errorf("charged %d: the lost write was committed as written", got.Charged)
	}
}

// A loss marks lost only the write whose record it dropped: an older write
// under the lost extent is still committed as written, and charges the bytes
// [4, 8) it still holds; the lost run [0, 4) over it holds none and charges
// nothing (RFC 8 §5.1).
func TestALossMarksOnlyItsRecordsWrite(t *testing.T) {
	u := newUnit(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	u.write(t, f, 0, make([]byte, 8))
	u.write(t, f, 0, []byte("newe"))
	u.lose(f, 0, 4)
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 8 || got.Charged != 4 {
		t.Errorf("size %d, charged %d; want the older write committed as written, size 8 charging its 4 bytes past the lost run", got.Size, got.Charged)
	}
}

// A corrupt loss of part of a pending write marks only that part lost: the
// write commits whole at its version, size 8, charging the 4 bytes the
// journal kept, which read back, while the lost runs read as lost. Two losses
// of one write, or one drained before the write's insert, mark their runs
// alike.
func TestAPartialLossMarksOnlyItsRuns(t *testing.T) {
	for _, c := range []struct {
		name  string
		lost  [][2]int64 // the runs lost, as offset and length
		early bool       // the loss is drained between WriteAt and the insert
	}{
		{"one run", [][2]int64{{4, 4}}, false},
		{"two runs", [][2]int64{{0, 2}, {6, 2}}, false},
		{"before the insert", [][2]int64{{4, 4}}, true},
		{"two runs before the insert", [][2]int64{{0, 2}, {6, 2}}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			u, jh := newHookedUnit(t)
			h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
			f := made.ID
			lose := func() {
				for _, r := range c.lost {
					u.lose(f, r[0], r[1])
				}
				u.e.LossSeq(u.share.ID, f) // drains the losses
			}
			if c.early {
				var once sync.Once
				jh.written.set(func() { once.Do(lose) })
			}
			u.write(t, f, 0, []byte("12345678"))
			if !c.early {
				lose()
			}
			if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
				t.Fatal(err)
			}
			got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
			if err != nil {
				t.Fatal(err)
			}
			if got.Size != 8 || got.Charged != 4 {
				t.Errorf("size %d, charged %d; want size 8 charging the 4 bytes kept", got.Size, got.Charged)
			}
			at := int64(0)
			for _, r := range append(c.lost, [2]int64{8, 0}) {
				if r[0] > at {
					p := make([]byte, r[0]-at)
					if _, err := u.e.Read(t.Context(), u.share.ID, f, at, p); err != nil || string(p) != "12345678"[at:r[0]] {
						t.Errorf("read [%d, %d): %q, %v; want the bytes kept", at, r[0], p, err)
					}
				}
				if r[1] > 0 {
					if _, err := u.e.Read(t.Context(), u.share.ID, f, r[0], make([]byte, r[1])); !errors.Is(err, vfserr.ErrLost) {
						t.Errorf("read of the lost run [%d, %d): %v, want ErrLost", r[0], r[0]+r[1], err)
					}
				}
				at = r[0] + r[1]
			}
		})
	}
}

// A pending write's lost run leaves the overlay at once, though the overlay
// was read before the loss, and stays out of it once a later write lands.
func TestAPartialLossLeavesTheOverlay(t *testing.T) {
	u, _ := newHookedUnit(t)
	_, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	check := func(step string, want int64) {
		t.Helper()
		o, pending, err := u.e.Overlay(t.Context(), u.share.ID, f)
		if err != nil || !pending {
			t.Fatalf("%s: overlay pending %v, %v; want one pending", step, pending, err)
		}
		if got := o.WrittenPast(0); got != want {
			t.Errorf("%s: the overlay holds %d written bytes, want %d", step, got, want)
		}
	}
	u.write(t, f, 0, []byte("12345678"))
	check("one write", 8)
	u.lose(f, 4, 4)
	u.e.LossSeq(u.share.ID, f) // drains the loss
	check("half of it lost", 4)
	u.write(t, f, 8, []byte("12345678"))
	check("a later write", 12)
}

// A corrupt loss drained between a write's WriteAt and its insert finds no
// pending write to mark, so the insert applies it: the batch commits the
// write lost, charging nothing, a read answers ErrLost, and Done runs once.
func TestALossBeforeTheWritesInsertCommitsItLost(t *testing.T) {
	u, jh := newHookedUnit(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	var once sync.Once
	jh.written.set(func() {
		once.Do(func() {
			u.lose(f, 0, 4)
			u.e.LossSeq(u.share.ID, f) // drains the loss
		})
	})
	var dones atomic.Int32
	if _, err := u.e.Write(t.Context(), u.share.ID, f, 0, []byte("lost"), engine.WriteOpts{Done: func() { dones.Add(1) }}); err != nil {
		t.Fatal(err)
	}
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 4 || got.Charged != 0 {
		t.Errorf("size %d, charged %d; want size 4 charging nothing", got.Size, got.Charged)
	}
	if _, err := u.e.Read(t.Context(), u.share.ID, f, 0, make([]byte, 4)); !errors.Is(err, vfserr.ErrLost) {
		t.Errorf("a read of the lost write: %v, want ErrLost", err)
	}
	if n := dones.Load(); n != 1 {
		t.Errorf("Done ran %d times, want once", n)
	}
}

// A journal device lost whole drops every failing file, and each that
// existence_commit_failing named is logged cleared, as any clear is.
func TestALostDeviceLogsEachFailingFileCleared(t *testing.T) {
	c := &conflicting{}
	logs := newLogRecorder()
	u := newUnit(t, onCommit(c.commit), func(d *engine.Deps) { d.Logger = slog.New(logs) })
	f := committedFile(t, u, "a", 4)
	c.on.Store(true)
	u.write(t, f, 0, []byte("over"))
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_ = u.e.CommitExistence(ctx, u.share.ID, f)
	if !u.e.Failing(u.rec, f) {
		t.Fatal("existence_commit_failing does not name the failing file")
	}
	u.e.LostWhole(u.rec)
	cleared := 0
	for _, r := range logs.records() {
		if r.Level == slog.LevelInfo && r.Message == "existence_commit_failing cleared" {
			cleared++
		}
	}
	if cleared != 1 {
		t.Errorf("%d cleared lines at Info after the device was lost, want one for the failing file", cleared)
	}
}

// A corrupt loss of a write never synced drops the write, as a failed
// window's does, whether drained while the write is pending or between its
// WriteAt and its insert: the file commits as it was before the write, size
// and modification time, nothing more charged, Done runs once, and the next
// Commit answers the raised sequence and a verifier other than the write's.
func TestAnUnsyncedCorruptLossDropsTheWrite(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending", true: "before the insert"}[early], func(t *testing.T) {
			u, jh := newHookedUnit(t)
			h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
			f := made.ID
			u.write(t, f, 0, []byte("held"))
			if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
				t.Fatal(err)
			}
			before, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
			if err != nil {
				t.Fatal(err)
			}
			lose := func() {
				u.j.LoseUnsynced(journal.NewFileID(f), journal.Extent{Off: 4, Len: 4})
				u.e.LossSeq(u.share.ID, f) // drains the loss
			}
			if early {
				var once sync.Once
				jh.written.set(func() { once.Do(lose) })
			}
			u.clock.Advance(time.Since(u.clock.Now()) + time.Hour) // the write's mtime is past the file's
			var dones atomic.Int32
			v, err := u.e.Write(t.Context(), u.share.ID, f, 4, []byte("more"), engine.WriteOpts{Done: func() { dones.Add(1) }})
			if err != nil {
				t.Fatal(err)
			}
			if !early {
				lose()
			}
			cv, seq, err := u.e.Commit(t.Context(), u.share.ID, f, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if cv == v || seq != 1 {
				t.Errorf("Commit answered verifier %x, sequence %d; want other than the write's %x, and 1", cv, seq, v)
			}
			if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
				t.Fatal(err)
			}
			got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
			if err != nil {
				t.Fatal(err)
			}
			if got.Size != before.Size || !got.Modify.Equal(before.Modify) || got.Charged != before.Charged {
				t.Errorf("size %d, mtime %v, charged %d; want the file as before the write: %d, %v, %d",
					got.Size, got.Modify, got.Charged, before.Size, before.Modify, before.Charged)
			}
			if n := dones.Load(); n != 1 {
				t.Errorf("Done ran %d times, want once", n)
			}
			p := make([]byte, 8)
			n, err := u.e.Read(t.Context(), u.share.ID, f, 0, p)
			if err != nil || n != 4 || string(p[:n]) != "held" {
				t.Errorf("read: %d %q, %v; want the 4 held bytes and no lost run", n, p[:n], err)
			}
		})
	}
}

// A corrupt loss of a write never synced that names only part of the write,
// as one of the records of a write split across segments, drops nothing: the
// journal still serves the other pieces, so the write commits with the run
// the loss names lost and the rest overwriting what was there.
func TestAPartialUnsyncedCorruptLossLosesItsRun(t *testing.T) {
	u := newUnit(t)
	h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
	f := made.ID
	u.write(t, f, 0, []byte("aaaaaaaa"))
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	u.write(t, f, 0, []byte("bbbbbbbbcccc"))
	u.j.LoseUnsynced(journal.NewFileID(f), journal.Extent{Off: 8, Len: 4})
	u.e.LossSeq(u.share.ID, f) // drains the loss
	if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
		t.Fatal(err)
	}
	got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 12 {
		t.Errorf("size %d, want 12: the write commits", got.Size)
	}
	p := make([]byte, 8)
	if _, err := u.e.Read(t.Context(), u.share.ID, f, 0, p); err != nil || string(p) != "bbbbbbbb" {
		t.Errorf("read of [0, 8): %q, %v; want the write's bbbbbbbb", p, err)
	}
	if _, err := u.e.Read(t.Context(), u.share.ID, f, 8, make([]byte, 4)); !errors.Is(err, vfserr.ErrLost) {
		t.Errorf("read of [8, 12): %v, want ErrLost", err)
	}
}

// A write never synced whose middle a later write overwrote comes back from
// a corrupt record as one event per piece the journal still held, none of
// them covering the write: the write is dropped once its pieces and the
// later write cover it, so the file reads as before it, with the later write
// over it, and its Done runs once, whether the losses drain while the later
// write is pending or between its WriteAt and its insert. A synced record's
// pieces are lost as before, the write committing with their runs lost.
//
// The file is empty before the write, since the fake cuts what a write
// overwrote and so cannot serve it again after the drop.
func TestUnsyncedCorruptPiecesAroundALaterWriteDropTheWrite(t *testing.T) {
	head, tail := journal.Extent{Off: 0, Len: 4}, journal.Extent{Off: 8, Len: 4}
	for _, tc := range []struct {
		name          string
		synced, early bool
		order         []journal.Extent
	}{
		{"unsynced, head first", false, false, []journal.Extent{head, tail}},
		{"unsynced, tail first", false, false, []journal.Extent{tail, head}},
		{"unsynced, before the later write's insert", false, true, []journal.Extent{head, tail}},
		{"synced", true, false, []journal.Extent{head, tail}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, jh := newHookedUnit(t)
			h, made := u.fs.Create(t, u.fs.Admin, u.fs.Root, "a", metadata.Regular(0o644))
			f := made.ID
			var dones atomic.Int32
			if _, err := u.e.Write(t.Context(), u.share.ID, f, 0, []byte("bbbbbbbbbbbb"), engine.WriteOpts{Done: func() { dones.Add(1) }}); err != nil {
				t.Fatal(err)
			}
			lose := func() {
				for _, x := range tc.order {
					if tc.synced {
						u.j.LoseLater(journal.NewFileID(f), x, journal.LossCorrupt)()
					} else {
						u.j.LoseUnsynced(journal.NewFileID(f), x)
					}
				}
				u.e.LossSeq(u.share.ID, f) // drains the losses
			}
			if tc.early {
				var once sync.Once
				jh.written.set(func() { once.Do(lose) })
			}
			u.write(t, f, 4, []byte("cccc"))
			if !tc.early {
				lose()
			}
			if err := u.e.CommitExistence(t.Context(), u.share.ID, f); err != nil {
				t.Fatal(err)
			}
			if n := dones.Load(); n != 1 {
				t.Errorf("Done ran %d times, want once", n)
			}
			got, err := u.fs.Store.Files().Get(t.Context(), u.fs.Admin, h)
			if err != nil {
				t.Fatal(err)
			}
			p := make([]byte, 12)
			n, err := u.e.Read(t.Context(), u.share.ID, f, 0, p)
			if tc.synced {
				if got.Size != 12 || !errors.Is(err, vfserr.ErrLost) {
					t.Errorf("size %d, read %q, %v; want 12 and [0, 4) lost", got.Size, p[:n], err)
				}
				return
			}
			if want := "\x00\x00\x00\x00cccc"; got.Size != 8 || err != nil || string(p[:n]) != want {
				t.Errorf("size %d, read %q, %v; want 8 and %q: the file as before the write, with the later one over it", got.Size, p[:n], err, want)
			}
		})
	}
}

// A corrupt loss of a write never synced comes with no SyncError, so a later
// SyncError of its file that no event covers still raises the file again.
func TestAnUnsyncedCorruptLossLeavesALaterSyncErrorRaising(t *testing.T) {
	u := newUnit(t)
	f := u.create(t, "a")
	u.write(t, f, 0, []byte("lost"))
	u.j.LoseUnsynced(journal.NewFileID(f), journal.Extent{Len: 4})
	if s := u.e.LossSeq(u.share.ID, f); s != 1 {
		t.Fatalf("LossSeq after the loss: %d, want 1", s)
	}
	u.write(t, f, 0, []byte("held"))
	u.failWindow(f, 100, 4) // past what f holds: no event, only the SyncError
	if _, seq, err := u.e.Commit(t.Context(), u.share.ID, f, 0, 0); err != nil || seq != 2 {
		t.Errorf("Commit: sequence %d, %v; want 2", seq, err)
	}
}
