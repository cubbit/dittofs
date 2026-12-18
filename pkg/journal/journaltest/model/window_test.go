package model

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// failedWindow is a sequence that fails one window: files 0 and 2 share a
// stream of the played journal, file 1 does not. The window holds the two
// unsynced writes of the first stream, over bytes the first file's synced
// write held before.
const failedWindow = `
write f=0 off=0 len=16 b=1
sync f=0
write f=0 off=0 len=8 b=2
write f=2 off=0 len=8 b=3
write s=1 f=1 off=0 len=8 b=4
fail_window
sync f=0
read f=0 len=16
read f=2 len=8
sync f=0
sync f=2
sync f=2
sync s=1 f=1
`

// A failed window drops the unsynced writes of its stream at once, serves
// what they superseded again, and reports the failure once to each file
// that lost a write, to the next Sync naming it.
func TestAFailedWindowDropsItsWritesAndIsReportedOnce(t *testing.T) {
	p := newPlayed(t)
	if err := runText(t, p, failedWindow); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range p.ring {
		got = append(got, fmtStep(Step{Op: OpWrite, File: int(ev.File.Bytes()[15] - '0'), Off: ev.Extent.Off, Len: ev.Extent.Len, Byte: byte(ev.Version.Counter)}))
	}
	want := []string{"write len=8 b=2", "write f=2 len=8 b=3"}
	if !slices.Equal(got, want) {
		t.Fatalf("the played window lost %q, want %q", got, want)
	}
}

// A fill re-places offloaded bytes as a new unsynced record at the same
// extent and version. A failed window drops that fill, not the durable
// offloaded record underneath it.
func TestAFailedWindowDropsTheUnsyncedFillOverAnOffloadedRecord(t *testing.T) {
	m := New()
	id, tag := fileOf(0), tagOf(0)
	ok(t, m.WriteAt(tag, id, 0, []byte("12345678"), 0, ver(1), nil))
	ok(t, m.Offer(tag, id, ver(1), 0, 0, offerOf(m, id, 1, 1, dirty(0, 8, 1))))
	ok(t, m.Report(tag, id, []journal.Extent{ext(0, 8)}, nil))
	ok(t, m.EndOffer(tag, id, journal.Version{}, nil, nil))
	ok(t, m.Release(tag, id, []journal.Extent{ext(0, 8)}, nil))
	ok(t, m.Fill(tag, id, 0, []byte("refilled"), m.maxSeen, ver(1), nil))
	ok(t, m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: ext(0, 8), Version: ver(1), Reason: journal.LossFailedWindow, Offloaded: true}))

	var writes, fills int
	for _, r := range m.files[id].recs {
		switch r.kind {
		case kindWrite:
			writes++
			if r.dropped {
				t.Errorf("the durable offloaded write was dropped")
			}
		case kindFill:
			fills++
			if !r.dropped {
				t.Errorf("the unsynced fill was not dropped")
			}
		}
	}
	if writes == 0 || fills == 0 {
		t.Fatalf("the model holds %d write and %d fill records, want both", writes, fills)
	}
}

// The played journal reports the unsynced fill's loss and the model accepts
// it, so a sequence that offloads and refills before a failed window runs to
// the end: the durable offloaded write stays and the unsynced fill drops.
func TestPlayedAgreesOnAnUnsyncedFillOverADurableOffloadedWrite(t *testing.T) {
	p := newPlayed(t)
	if err := runText(t, p, `
write off=135 len=1 b=214
offload off=45 len=1 b=239 pick=217
fail_window
release
read off=181 len=1
fill f=2
sync
`); err != nil {
		t.Fatalf("the played journal self-refused: %v", err)
	}
	var durableWrite, droppedFill bool
	var writeRec *record
	for _, r := range p.j.files[fileOf(0)].recs {
		switch {
		case r.kind == kindWrite && r.ver == ver(1):
			if r.dropped {
				t.Fatal("the durable offloaded write was dropped")
			}
			durableWrite, writeRec = r.durable, r
		case r.kind == kindFill && r.dropped:
			droppedFill = true
		}
	}
	if !durableWrite || !droppedFill {
		t.Fatalf("after the failed window the durable write was durable %v and the fill was dropped %v, want both", durableWrite, droppedFill)
	}
	if writeRec == nil || !p.j.files[fileOf(0)].recordOffloaded(writeRec, ext(135, 1)) {
		t.Fatal("the durable v1 write did not survive offloaded")
	}
	loss := slices.IndexFunc(p.ring, func(ev journal.LossEvent) bool {
		return ev.File == fileOf(0) && ev.Extent == ext(135, 1) && ev.Version == ver(1) && ev.Reason == journal.LossFailedWindow
	})
	if loss < 0 {
		t.Fatalf("the failed window's losses %+v name no fill at [135,136) version 1", p.ring)
	}
}

// A failed window drops only unsynced records: an offloaded record an offer
// made durable is not lost, whatever the event's Offloaded flag says.
func TestAFailedWindowDoesNotDropADurableOffloadedRecord(t *testing.T) {
	m := New()
	id, tag := fileOf(0), tagOf(0)
	ok(t, m.WriteAt(tag, id, 0, []byte("12345678"), 0, ver(1), nil))
	ok(t, m.Offer(tag, id, ver(1), 0, 0, offerOf(m, id, 1, 1, dirty(0, 8, 1))))
	ok(t, m.Report(tag, id, []journal.Extent{ext(0, 8)}, nil))
	ok(t, m.EndOffer(tag, id, journal.Version{}, nil, nil))
	err := m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: ext(0, 8), Version: ver(1), Reason: journal.LossFailedWindow, Offloaded: true})
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "a Sync returned for") {
		t.Fatalf("got %v, want a divergence naming the synced record", err)
	}
}

// An event that calls dirty bytes offloaded is refused: the flag is the
// journal's word that the bytes are in the remote tier, and the model checks
// it against the offloaded bits its own reports set.
func TestAFailedWindowClaimingDirtyBytesOffloadedDiverges(t *testing.T) {
	m := New()
	id, tag := fileOf(0), tagOf(0)
	ok(t, m.WriteAt(tag, id, 0, []byte("dirty"), 0, ver(1), nil))
	err := m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: ext(0, 5), Version: ver(1), Reason: journal.LossFailedWindow, Offloaded: true})
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "holds those bytes dirty") {
		t.Fatalf("got %v, want a divergence naming the dirty bytes", err)
	}
}

// A fill superseded over part of its extent by a newer dirty write, both in
// one failed window, is reported first at its whole extent offloaded, before
// the write's own loss: the flag belongs to the dropped fill record's bytes,
// not to the dirty write currently served over them.
func TestAFailedWindowReportsAFillSupersededByADirtyWrite(t *testing.T) {
	m := New()
	id, tag := fileOf(2), tagOf(1)
	ok(t, m.Fill(tag, id, 0, []byte("fill"), m.maxSeen, version{}, nil))
	ok(t, m.WriteAt(tag, id, 0, []byte("W"), 0, ver(3), nil))
	ok(t, m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: ext(0, 4), Version: version{}, Reason: journal.LossFailedWindow, Offloaded: true}))
	ok(t, m.Lose(journal.LossEvent{SeqNum: 2, Share: tag, File: id, Extent: ext(0, 1), Version: ver(3), Reason: journal.LossFailedWindow}))
	if st := m.current(id); st.holds() {
		t.Fatalf("after the window the file holds %v, want nothing", heldSpans(t, m, id))
	}
}

// A fill's bytes are offloaded by construction; a write's only where marks
// of its version cover them.
func TestRecordOffloadedChecksAFillOrAMatchingMark(t *testing.T) {
	m := New()
	id, tag := fileOf(0), tagOf(0)
	ok(t, m.WriteAt(tag, id, 0, fill('W', 8), 0, ver(1), nil))
	ok(t, m.Fill(tag, id, 8, fill('F', 4), ver(1), ver(2), nil))
	f := m.files[id]
	var write, fillRec *record
	for _, r := range f.recs {
		switch r.kind {
		case kindWrite:
			write = r
		case kindFill:
			fillRec = r
		}
	}
	if write == nil || fillRec == nil {
		t.Fatal("the model holds no write and fill record")
	}
	if !f.recordOffloaded(fillRec, ext(8, 4)) {
		t.Fatal("a fill's bytes are not offloaded")
	}
	if f.recordOffloaded(write, ext(0, 8)) {
		t.Fatal("an unmarked write's bytes are offloaded")
	}
	m.append(f, &record{kind: kindMark, ext: ext(0, 2), ver: ver(1)})
	m.append(f, &record{kind: kindMark, ext: ext(2, 4), ver: ver(1)})
	if !f.recordOffloaded(write, ext(0, 4)) {
		t.Fatal("a marked write's covered bytes are not offloaded")
	}
	if f.recordOffloaded(write, ext(0, 8)) {
		t.Fatal("a write's bytes are offloaded past its mark")
	}
	m.append(f, &record{kind: kindMark, ext: ext(4, 4), ver: ver(2)})
	if f.recordOffloaded(write, ext(4, 4)) {
		t.Fatal("a mark of another version offloaded the write")
	}
}

// A loss claiming offloaded bytes the file no longer holds is refused, even
// when the dropped record is a fill whose own bytes carry the bit.
func TestAFailedWindowClaimingReleasedBytesOffloadedDiverges(t *testing.T) {
	m := New()
	id, tag := fileOf(0), tagOf(0)
	ok(t, m.Fill(tag, id, 0, fill('F', 4), version{}, version{}, nil))
	ok(t, m.Release(tag, id, []extent{ext(1, 1)}, nil))
	err := m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: ext(0, 4), Version: version{}, Reason: journal.LossFailedWindow, Offloaded: true})
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "does not hold those bytes") {
		t.Fatalf("got %v, want a divergence naming the bytes the file no longer holds", err)
	}
}

// A loss naming a byte held over the dropped fill by a durable write is
// refused: the window does not drop the durable write, so the fill's held
// piece stops where that write begins.
func TestAFailedWindowClaimingBytesOverADurableWriteOffloadedDiverges(t *testing.T) {
	m := New()
	id, tag := fileOf(0), tagOf(0)
	ok(t, m.Fill(tag, id, 0, fill('F', 4), version{}, version{}, nil))
	ok(t, m.WriteAt(tag, id, 2, fill('W', 1), 0, ver(3), nil))
	for _, r := range m.files[id].recs {
		if r.kind == kindWrite {
			r.durable = true
		}
	}
	err := m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: ext(0, 4), Version: version{}, Reason: journal.LossFailedWindow, Offloaded: true})
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "holds those bytes dirty") {
		t.Fatalf("got %v, want a divergence naming the durable write's bytes", err)
	}
}

// failing is a played journal whose answers a test bends: the faults of the
// journal under test, each of which the model must see.
type failing struct {
	*played
	// syncAnswer, when set, replaces the error of every Sync.
	syncAnswer func(ids []journal.FileID, err error) error
	// marks makes a failed sync return a mark, as a success does.
	marks bool
	// losses, when set, replaces the events reported.
	losses func([]journal.LossEvent) []journal.LossEvent
}

func (f failing) Share(i int) Handle { return failingHandle{f.played.Share(i), f} }

func (f failing) Losses() []journal.LossEvent {
	ev := f.played.Losses()
	if f.losses != nil {
		return f.losses(ev)
	}
	return ev
}

type failingHandle struct {
	Handle
	f failing
}

func (h failingHandle) Sync(ctx context.Context, ids ...journal.FileID) ([]journal.SyncMark, error) {
	marks, err := h.Handle.Sync(ctx, ids...)
	if h.f.syncAnswer != nil {
		err = h.f.syncAnswer(ids, err)
	}
	if h.f.marks && err != nil {
		marks = []journal.SyncMark{{Stream: 1, Segment: 1, Through: 8, Offset: 8, Sequence: 1}}
	}
	if err == nil && len(marks) == 0 {
		marks = []journal.SyncMark{{Stream: 1, Segment: 1, Through: 8, Offset: 8, Sequence: 1}}
	}
	return marks, err
}

// Each way the journal can break what a failed window owes is seen by the
// model, as a divergence naming the rule.
func TestAFailedWindowTheJournalMisreportsDiverges(t *testing.T) {
	synced := func(id journal.FileID) []journal.FileID { return []journal.FileID{id} }
	f0, f2 := fileOf(0), fileOf(2)
	for _, c := range []struct {
		name string
		tgt  func(*played) Target
		text string
		want string
	}{
		{
			"a sync hides the failure", func(p *played) Target {
				return failing{played: p, syncAnswer: func(_ []journal.FileID, _ error) error { return nil }}
			},
			"write f=0 len=8\nfail_window\nsync f=0",
			"no Sync has reported it",
		},
		{
			"a failure no window made", func(p *played) Target {
				return failing{played: p, syncAnswer: func(ids []journal.FileID, err error) error {
					return &journal.SyncError{Files: ids, Err: errors.New("failed")}
				}}
			},
			"write f=0 len=8\nsync f=0",
			"lost a write to a failed window",
		},
		{
			"a failure that omits its file", func(p *played) Target {
				return failing{played: p, syncAnswer: func(_ []journal.FileID, err error) error {
					if err != nil {
						return &journal.SyncError{Err: errors.New("failed")}
					}
					return nil
				}}
			},
			"write f=0 len=8\nfail_window\nsync f=0",
			"omits the file",
		},
		{
			"a failure naming a file that lost nothing", func(p *played) Target {
				return failing{played: p, syncAnswer: func(ids []journal.FileID, err error) error {
					if err != nil {
						return &journal.SyncError{Files: []journal.FileID{f0, f2}, Err: errors.New("failed")}
					}
					return nil
				}}
			},
			"write f=0 len=8\nwrite f=2 len=8\nsync f=2\nwrite f=0 off=16 len=8\nfail_window\nsync f=0",
			"lost no write to a failed window or was already told",
		},
		{
			"a failure told twice", func(p *played) Target {
				return failing{played: p, syncAnswer: func(ids []journal.FileID, err error) error {
					return &journal.SyncError{Files: synced(f0), Err: errors.New("failed")}
				}}
			},
			"write f=0 len=8\nfail_window\nsync f=0\nsync f=0",
			"lost a write to a failed window",
		},
		{
			"a failed sync that returns marks", func(p *played) Target { return failing{played: p, marks: true} },
			"write f=0 len=8\nfail_window\nsync f=0",
			"a failure returns none",
		},
		{
			"a window failed with no loss reported", func(p *played) Target {
				return failing{played: p, losses: func([]journal.LossEvent) []journal.LossEvent { return nil }}
			},
			"write f=0 len=8\nfail_window\nsync f=0",
			"no file it names lost a write",
		},
		{
			"a synced write reported lost", func(p *played) Target {
				return failing{played: p, losses: func([]journal.LossEvent) []journal.LossEvent {
					return []journal.LossEvent{{SeqNum: 1, Share: 1, File: f0, Extent: journal.Extent{Len: 8}, Version: journal.Version{Counter: 1}, Reason: journal.LossFailedWindow}}
				}}
			},
			"write f=0 len=8\nsync f=0\nfail_window\nwrite f=2 len=8",
			"a window loses only what was not synced",
		},
		{
			"a loss naming bytes no write holds", func(p *played) Target {
				return failing{played: p, losses: func(ev []journal.LossEvent) []journal.LossEvent {
					for i := range ev {
						ev[i].Extent.Len += 8
					}
					return ev
				}}
			},
			"write f=0 len=8\nfail_window\nsync f=0",
			"a byte is lost once",
		},
		{
			"a loss reported twice", func(p *played) Target {
				return failing{played: p, losses: func(ev []journal.LossEvent) []journal.LossEvent {
					if len(ev) == 0 {
						return ev
					}
					again := ev[0]
					again.SeqNum += 9
					return append(ev, again)
				}}
			},
			"write f=0 len=8\nfail_window\nsync f=0",
			"a byte is lost once",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := runText(t, c.tgt(newPlayed(t)), c.text)
			if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a divergence containing %q", err, c.want)
			}
		})
	}
}

// A Sync after the failure never makes the dropped writes durable, and the
// model keeps them dropped, and no crash brings them back either.
func TestALaterSyncNeverCoversADroppedWrite(t *testing.T) {
	m := New()
	id, tag := fileOf(0), tagOf(0)
	ok(t, m.WriteAt(tag, id, 0, []byte("window"), 0, journal.Version{Counter: 1}, nil))
	ok(t, m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: journal.Extent{Len: 6}, Version: journal.Version{Counter: 1}, Reason: journal.LossFailedWindow}))

	failed := &journal.SyncError{Files: []journal.FileID{id}, Err: errors.New("failed")}
	ok(t, m.Sync(tag, []journal.FileID{id}, failed))
	ok(t, m.Sync(tag, []journal.FileID{id}, nil))

	r := m.files[id].recs[0]
	if !r.dropped || r.durable || m.current(id).holds() {
		t.Fatalf("after a failed sync and a good one the record is dropped=%v durable=%v held=%v, want it dropped, not durable, and not held", r.dropped, r.durable, m.current(id).holds())
	}
}

// A write a failed window dropped does not come back after a restart: its
// loss records are durable when the failing Sync returns, so no crash finds it
// whole. The content it superseded stays held whichever way the rest goes, and
// a journal serving the dropped bytes is refused.
func TestACrashNeverGivesBackADroppedWrite(t *testing.T) {
	id, tag := fid(1), shareA
	setup := func(t *testing.T) *Model {
		m := New()
		ok(t, m.WriteAt(tag, id, 0, fill('A', 10), 0, ver(1), nil))
		ok(t, m.Sync(tag, []journal.FileID{id}, nil))
		ok(t, m.WriteAt(tag, id, 5, fill('B', 10), 0, ver(2), nil))
		ok(t, m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: journal.Extent{Off: 5, Len: 10}, Version: ver(2), Reason: journal.LossFailedWindow}))
		ok(t, m.Crash())
		ok(t, m.Reopen(ver(10)))
		return m
	}

	back := New()
	ok(t, back.WriteAt(tag, id, 0, fill('A', 10), 0, ver(1), nil))
	ok(t, back.WriteAt(tag, id, 5, fill('B', 10), 0, ver(2), nil))
	lost := New()
	ok(t, lost.WriteAt(tag, id, 0, fill('A', 10), 0, ver(1), nil))

	diverged(t, setup(t).Compare(t.Context(), tag, modelView{back, tag}))

	m := setup(t)
	ok(t, m.Compare(t.Context(), tag, modelView{lost, tag}))
	equalSpans(t, heldSpans(t, m, id), []span{{0, 10, 1, false}})
}

// A restart forgets which files are owed the report of a failed window, as the
// marks live in memory: the next Sync of such a file returns success.
func TestARestartForgetsWhoIsOwedAReport(t *testing.T) {
	id, tag := fid(1), shareA
	m := New()
	ok(t, m.WriteAt(tag, id, 0, fill('A', 10), 0, ver(1), nil))
	ok(t, m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: journal.Extent{Len: 10}, Version: ver(1), Reason: journal.LossFailedWindow}))
	ok(t, m.Crash())
	ok(t, m.Reopen(ver(10)))
	ok(t, m.Compare(t.Context(), tag, modelView{New(), tag}))
	ok(t, m.Sync(tag, []journal.FileID{id}, nil))
}

// A failed window's report is owed to the file, not to the share's tag:
// forgetting the tag drops the file's content, and the next Sync naming the
// file still returns the failure its writer is owed.
func TestAForgetKeepsTheReportAFailedWindowOwes(t *testing.T) {
	id, tag := fid(1), shareA
	m := New()
	ok(t, m.WriteAt(tag, id, 0, fill('A', 10), 0, ver(1), nil))
	ok(t, m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: journal.Extent{Len: 10}, Version: ver(1), Reason: journal.LossFailedWindow}))
	m.Forget(tag)

	diverged(t, m.Sync(tag, []journal.FileID{id}, nil))
	ok(t, m.Sync(tag, []journal.FileID{id}, &journal.SyncError{Files: []journal.FileID{id}, Err: errors.New("failed")}))
	ok(t, m.Sync(tag, []journal.FileID{id}, nil))
}

// A forget drops a file from the index and not the records its segment holds,
// so a failed window that held an unsynced write of a forgotten file reports
// its loss, and the file is owed the failure; an event for a file the model
// never saw written is still a divergence.
func TestAFailedWindowMayLoseAForgottenFilesWrite(t *testing.T) {
	id, tag := fid(1), shareA
	m := New()
	ok(t, m.WriteAt(tag, id, 0, fill('A', 10), 0, ver(1), nil))
	m.Forget(tag)

	lose := func(file journal.FileID, v journal.Version) error {
		return m.Lose(journal.LossEvent{SeqNum: 1, Share: tag, File: file, Extent: journal.Extent{Len: 10}, Version: v, Reason: journal.LossFailedWindow})
	}
	diverged(t, lose(fid(2), ver(1)))
	diverged(t, lose(id, ver(7)))
	ok(t, lose(id, ver(1)))
	diverged(t, m.Sync(tag, []journal.FileID{id}, nil))
}

// A dropped record never becomes durable and a crash deletes it, so it is
// nothing a crash leaves uncertain: a file holding more of them than a crash
// search can take must not make every later restart idle.
func TestDroppedRecordsAreNotUncertainAtARestart(t *testing.T) {
	id, tag := fid(1), shareA
	m := New()
	for i := range crashSearchable + 1 {
		off := int64(i) * 10
		ok(t, m.WriteAt(tag, id, off, fill('A', 5), 0, ver(uint64(i+1)), nil))
		ok(t, m.Lose(journal.LossEvent{SeqNum: uint64(i + 1), Share: tag, File: id, Extent: journal.Extent{Off: off, Len: 5}, Version: ver(uint64(i + 1)), Reason: journal.LossFailedWindow}))
	}
	if got := uncertainAt(m.files[id]); got > crashSearchable {
		t.Fatalf("uncertainAt of a file of %d dropped records = %d, want at most %d: a restart would idle", crashSearchable+1, got, crashSearchable)
	}
}

// A loss of a forgotten file's write is judged as any other: a synced one is
// refused, and the bytes of a write are lost once, so a second event for them,
// or one reaching past what the write held, is a divergence.
func TestALossOfAForgottenFilesWriteIsJudgedOnce(t *testing.T) {
	id, tag := fid(1), shareA
	loss := func(off, n int64, mutate func(*journal.LossEvent)) journal.LossEvent {
		ev := journal.LossEvent{SeqNum: 1, Share: tag, File: id, Extent: journal.Extent{Off: off, Len: n}, Version: ver(1), Reason: journal.LossFailedWindow}
		if mutate != nil {
			mutate(&ev)
		}
		return ev
	}
	refused := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrMisuse) {
			t.Fatalf("got %v, want a refusal as misuse", err)
		}
	}
	setup := func(t *testing.T) *Model {
		m := New()
		ok(t, m.WriteAt(tag, id, 0, fill('A', 10), 0, ver(1), nil))
		m.Forget(tag)
		return m
	}

	t.Run("a synced loss is refused", func(t *testing.T) {
		refused(t, setup(t).Lose(loss(0, 10, func(ev *journal.LossEvent) { ev.Synced = true })))
	})
	t.Run("a loss of another reason is refused", func(t *testing.T) {
		refused(t, setup(t).Lose(loss(0, 10, func(ev *journal.LossEvent) { ev.Reason = journal.LossFailedWindow + 1 })))
	})
	t.Run("a second event for the same bytes is refused", func(t *testing.T) {
		m := setup(t)
		ok(t, m.Lose(loss(0, 10, nil)))
		diverged(t, m.Lose(loss(0, 10, nil)))
	})
	t.Run("an event reaching past the write is refused", func(t *testing.T) {
		diverged(t, setup(t).Lose(loss(0, 20, nil)))
	})
	t.Run("two events covering the write once are accepted", func(t *testing.T) {
		m := setup(t)
		ok(t, m.Lose(loss(0, 4, nil)))
		ok(t, m.Lose(loss(4, 6, nil)))
		diverged(t, m.Lose(loss(4, 6, nil)))
	})
}

// A file whose only write a failed window dropped holds nothing, so no share
// holds it: a Sync through another share may name it, and is owed the
// failure's report as the writer's share would be. A file the other share
// still holds is refused instead.
func TestAFailedWindowsReportGoesToAnyShareOnceTheFileHoldsNothing(t *testing.T) {
	id := fid(2)
	lost := journal.LossEvent{SeqNum: 1, Share: shareB, File: id, Extent: ext(1, 1), Version: ver(1), Reason: journal.LossFailedWindow}
	failed := &journal.SyncError{Files: []journal.FileID{id}, Err: errors.New("failed")}

	m := New()
	ok(t, m.WriteAt(shareB, id, 1, fill('A', 1), 0, ver(1), nil))
	ok(t, m.Lose(lost))
	ok(t, m.Sync(shareA, []journal.FileID{id}, failed))
	ok(t, m.Sync(shareA, []journal.FileID{id}, nil))

	held := New()
	ok(t, held.WriteAt(shareB, id, 0, fill('A', 1), 0, ver(1), nil))
	ok(t, held.Sync(shareB, []journal.FileID{id}, nil))
	ok(t, held.WriteAt(shareB, id, 1, fill('A', 1), 0, ver(2), nil))
	ok(t, held.Lose(journal.LossEvent{SeqNum: 1, Share: shareB, File: id, Extent: ext(1, 1), Version: ver(2), Reason: journal.LossFailedWindow}))
	diverged(t, held.Sync(shareA, []journal.FileID{id}, failed))
}
