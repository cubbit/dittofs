package journaltest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// parent is the test an attemptTB reports to, keeping what it reports.
type parent struct {
	testing.TB
	errors []string
}

func (p *parent) Errorf(format string, args ...any) {
	p.errors = append(p.errors, fmt.Sprintf(format, args...))
}

var errNoJournal = errors.New("no journal")

// A fixture failing inside a sequence ends the sequence with its message as
// the error, and the test goes on.
func TestAttemptFailureEndsOnlyTheSequence(t *testing.T) {
	a := &attemptTB{TB: t, parent: t.TempDir()}
	reached := false
	err := a.guard(func() {
		a.Fatalf("fixture: init: %v", errNoJournal)
		reached = true
	})
	if err == nil || err.Error() != "fixture: init: no journal" || !errors.Is(err, errNoJournal) || reached {
		t.Fatalf("guard returned %v, ran past the failure %t", err, reached)
	}
	if err := a.guard(func() {}); err != nil {
		t.Fatalf("a sequence that reports nothing returned %v", err)
	}
}

// What a sequence opened is closed when it ends, last opened first, and its
// directory removed; a failure while closing reaches the test.
func TestAttemptCleanupsRunWhenTheSequenceEnds(t *testing.T) {
	p := &parent{TB: t}
	a := &attemptTB{TB: p, parent: t.TempDir()}
	dir := a.TempDir()
	var order []int
	a.Cleanup(func() { order = append(order, 1) })
	a.Cleanup(func() { a.Errorf("fixture: close: %v", "stuck") })
	a.Cleanup(func() { order = append(order, 3) })

	a.finish()

	if !slices.Equal(order, []int{3, 1}) {
		t.Fatalf("cleanups ran in order %v, want [3 1]", order)
	}
	if len(p.errors) != 1 || !strings.Contains(p.errors[0], "fixture: close: stuck") {
		t.Fatalf("the test was told %q", p.errors)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the sequence's directory is still there: %v", err)
	}
}

// A generated data-path sequence runs over a DataPathTargets journal, and the
// sequence reaches several files through both shares, which Reach counts.
func TestDataPathReached(t *testing.T) {
	open, reached := DataPathTargets(t)
	steps := model.GenerateWithin(model.DefaultSeed, model.DefaultSteps, model.DataPathOps)
	model.CheckDataPath(t, fmt.Sprintf("data-path-seed-%d.txt", model.DefaultSeed), steps, open,
		fmt.Sprintf("drawn from seed %d, %d steps", model.DefaultSeed, model.DefaultSteps))
	if r := reached(); !t.Failed() {
		r.CheckTwoOfEach(t)
	}
}

// CheckTwoOfEach holds every sequence's journal to the floor, so a short
// journal fails even when another sequence's journal reaches two of each.
func TestCheckTwoOfEachFailsAShortSequenceJournal(t *testing.T) {
	open, reached := DataPathTargets(t)
	run := func(steps ...model.Step) {
		t.Helper()
		tgt, done, err := open()
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		err = model.RunDataPath(t.Context(), tgt, steps)
		done()
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	}
	run(model.Step{Op: model.OpWrite, File: 0, Share: 0, Len: 8})
	run(model.Step{Op: model.OpWrite, File: 0, Share: 0, Len: 8},
		model.Step{Op: model.OpWrite, File: 1, Share: 1, Len: 8})

	rec := &errorRecorder{TB: t}
	reached().CheckTwoOfEach(rec)
	if len(rec.errors) != 3 {
		t.Fatalf("the check reported %q, want the short journal's three failures", rec.errors)
	}
	for _, err := range rec.errors {
		if !strings.Contains(err, "journal 1") {
			t.Fatalf("failure %q does not name the short journal 1", err)
		}
	}
}

// A journal that does not open after a crash is the journal's failure, which
// the model reports as a divergence; a crash that could not be made is not.
func TestAFailedOpenIsAReopenError(t *testing.T) {
	a := &attemptTB{TB: t, parent: t.TempDir()}
	open := reopened(a.guard(func() { a.Fatalf("fixture: open: %v", errNoJournal) }))
	var re model.ReopenError
	if !errors.As(open, &re) || !errors.Is(open, errNoJournal) {
		t.Fatalf("a failed open returned %v", open)
	}
	for _, msg := range []string{"fixture: attach share %d: %v", "fixture: close a handle: %d %v"} {
		err := reopened(a.guard(func() { a.Fatalf(msg, 1, errNoJournal) }))
		if !errors.As(err, &re) {
			t.Fatalf("%q returned %v, want a reopen error", msg, err)
		}
	}
	crash := reopened(a.guard(func() { a.Fatalf("fixture: crash: %v", errNoJournal) }))
	if errors.As(crash, &re) || crash == nil {
		t.Fatalf("a failed crash returned %v", crash)
	}
}

// spendOnce is a fixture target whose next write, once armed, has its first
// attempt draw a version from the real journal and be refused for want of a
// spare, as a write whose roll found the pool empty is: the fault fires
// inside the fixture's own retry, which then calls the journal again.
type spendOnce struct {
	*fixtureTarget
	armed bool
	// draws is how many versions the armed attempt draws before it is refused
	// or, with succeed, before it goes on to the real write.
	draws int
	// prefix, when above zero, is how many bytes of the armed write the
	// attempt appends and syncs, as a refused multi-piece write leaves its
	// first piece on disk, before it is refused: the attempt draws its one
	// version by that append instead of by a bare draw.
	prefix int
	// succeed lets the armed attempt go on to the real write after drawing
	// instead of returning a refusal.
	succeed bool
}

func (x *spendOnce) Share(i int) model.Handle {
	return spendingHandle{x.fixtureTarget.Share(i).(spareRetry), x}
}

type spendingHandle struct {
	spareRetry
	x *spendOnce
}

func (h spendingHandle) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (v journal.Version, err error) {
	// An armed write tear fires as spareRetry's WriteAt lets it: only once the
	// journal's own goroutines are still, and only in a call to the journal's
	// write, never in the prefix the refused attempt appends below.
	if err := h.f.QuiesceForWrite(); err != nil {
		return journal.Version{}, err
	}
	err = h.retry(func() error {
		if h.x.armed {
			h.x.armed = false
			if h.x.prefix > 0 {
				// A real append of the prefix, then a sync that makes it
				// durable: a fault over the real journal. The journal's
				// own refused write leaves the same record, unnamed by the
				// index; here the retry that follows covers it at once.
				if _, err := h.Handle.WriteAt(ctx, id, off, p[:h.x.prefix], mtime); err != nil {
					return err
				}
				if _, err := h.Handle.Sync(ctx, id); err != nil {
					return err
				}
				return &journal.NoSpaceError{Limit: journal.LimitSpare, Missing: 1, Unit: journal.UnitSegments}
			}
			for range max(h.x.draws, 1) {
				if _, err := h.f.J.Draw(); err != nil {
					return err
				}
			}
			if !h.x.succeed {
				return &journal.NoSpaceError{Limit: journal.LimitSpare, Missing: 1, Unit: journal.UnitSegments}
			}
		}
		h.f.inWrite.Store(true)
		defer h.f.inWrite.Store(false)
		v, err = h.Handle.WriteAt(ctx, id, off, p, mtime)
		return err
	})
	return v, err
}

// A write whose first attempt spent a version before the spare pool refused
// it, and whose retry the version limit then refuses, is judged against the
// counter the spent version left: the limit leaves the write no version, so
// the refusal is right, and the counter stands one above the spent version.
func TestARetriedAttemptsSpentVersionCountsAgainstTheLimit(t *testing.T) {
	open, _ := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer done()
	x := &spendOnce{fixtureTarget: tgt.(*fixtureTarget)}
	r := model.StartRun(t.Context(), x, model.New(), false)

	write := model.Step{Op: model.OpWrite, Len: 8, Byte: 1}
	for i, s := range []model.Step{write, write, {Op: model.OpSetVersionLimit, Off: 2}} {
		if err := r.Step(s); err != nil {
			t.Fatalf("step %d %+v: %v", i, s, err)
		}
	}
	// The limit is two above the highest issued: the spent attempt takes the
	// first of the two, and the limit refuses the retry the second.
	x.armed = true
	if err := r.Step(write); err != nil {
		t.Fatalf("the write whose first attempt spent a version: %v, want the limit's refusal judged right", err)
	}
	if got, want := x.Spent(), (journal.Version{Counter: 3}); got != want {
		t.Fatalf("Spent() = %v, want %v, the version the refused attempt drew", got, want)
	}
	if err := r.Step(model.Step{Op: model.OpDraw}); err != nil {
		t.Fatalf("a draw after the spent version: %v, want the limit's refusal and the counter one above it", err)
	}
}

// An attempt refused for want of a spare has spent at most the one version
// the journal draws per call. One that spent two is the journal breaking its
// own rule, and the step fails naming it rather than the model absorbing the
// burn.
func TestARefusedAttemptThatSpentTwoVersionsFailsTheStep(t *testing.T) {
	open, _ := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer done()
	x := &spendOnce{fixtureTarget: tgt.(*fixtureTarget), armed: true, draws: 2}
	r := model.StartRun(t.Context(), x, model.New(), false)

	err = r.Step(model.Step{Op: model.OpWrite, Len: 8, Byte: 1})
	if err == nil || !strings.Contains(err.Error(), "multi-version burn") {
		t.Fatalf("a refused attempt that drew two versions: got %v, want a failure naming the multi-version burn", err)
	}
}

// A successful attempt that draws a version before the call's own has spent
// two versions for one call: the at-most-one-spend check fails the step
// naming the burn rather than the model booking the extra version as a
// phantom refused attempt.
func TestASuccessfulAttemptThatSpentTwoVersionsFailsTheStep(t *testing.T) {
	open, _ := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer done()
	x := &spendOnce{fixtureTarget: tgt.(*fixtureTarget), armed: true, draws: 1, succeed: true}
	r := model.StartRun(t.Context(), x, model.New(), false)

	err = r.Step(model.Step{Op: model.OpWrite, Len: 8, Byte: 1})
	if err == nil || !strings.Contains(err.Error(), "multi-version burn") {
		t.Fatalf("a successful attempt that spent two versions: got %v, want a failure naming the multi-version burn", err)
	}
}

func (h spendingHandle) Reserve(n int64, writes int) (model.Reservation, error) {
	res, err := h.spareRetry.Reserve(n, writes)
	if err != nil {
		return nil, err
	}
	return spendingReservation{res.(spareRetryReservation), h.x}, nil
}

// spendingReservation is a reservation whose next write, once armed, has its
// first attempt draw its held version for real and be refused for want of a
// spare: the draw is a write of the same bytes to a file the model never
// names, as the journal draws before the roll that the pool then refuses.
// That write lands and is accepted, consuming its bytes and entries, where a
// true refusal returns them; no test compares or crashes after it, so the
// phantom record is only ever the burn.
type spendingReservation struct {
	spareRetryReservation
	x *spendOnce
}

func (r spendingReservation) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (v journal.Version, err error) {
	err = r.retry(func() error {
		if r.x.armed {
			r.x.armed = false
			if _, err := r.Reservation.WriteAt(ctx, journal.NewFileID([16]byte{15: 0xEE}), 0, p, mtime); err != nil {
				return err
			}
			return &journal.NoSpaceError{Limit: journal.LimitSpare, Missing: 1, Unit: journal.UnitSegments}
		}
		v, err = r.Reservation.WriteAt(ctx, id, off, p, mtime)
		return err
	})
	return v, err
}

// A write whose first attempt appended its first piece and was then refused
// for want of a spare leaves that piece on disk at the version the attempt
// drew, while the retry's whole write carries a later one. A crash that loses
// the retry and keeps the synced piece shows the piece's bytes at the burned
// version, which the model allows: the journal appended it, though no call
// returned it.
func TestACrashMayKeepTheFirstPieceOfARefusedWrite(t *testing.T) {
	x, r := spending(t)
	x.prefix = 4
	x.armed = true
	steps(t, r, plainWrite, model.Step{Op: model.OpCrash}, model.Step{Op: model.OpReopen})
	if err := r.Compare(); err != nil {
		t.Fatalf("compare after a crash that kept a refused write's first piece: %v, want a state the crash allows", err)
	}
}

// A write whose first attempt appended its first piece and was refused for
// want of a spare, and whose retry an armed tear then cut, leaves the piece on
// disk at the version the refused attempt drew, below the torn attempt's own.
// A crash that keeps the synced piece and loses the torn record shows the
// piece's bytes at that burned version, which the model allows: the torn call
// spent it on an attempt the journal appended and refused.
func TestACrashMayKeepTheFirstPieceOfARefusedWriteWhoseRetryTore(t *testing.T) {
	x, r := spending(t)
	steps(t, r, plainWrite, model.Step{Op: model.OpTornWrite})
	x.prefix = 4
	x.armed = true
	steps(t, r, plainWrite)
	if r.Note() != "torn" {
		t.Fatalf("the retried write's note = %q, want %q: the tear met no attempt of it", r.Note(), "torn")
	}
	steps(t, r, model.Step{Op: model.OpCrash}, model.Step{Op: model.OpReopen})
	if err := r.Compare(); err != nil {
		t.Fatalf("compare after a crash that kept the first piece of a refused attempt below a torn retry: %v, want a state the crash allows", err)
	}
}

// spending runs steps through a spendOnce over a fresh fixture journal.
func spending(t *testing.T) (*spendOnce, *model.Run) {
	t.Helper()
	open, _ := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(done)
	x := &spendOnce{fixtureTarget: tgt.(*fixtureTarget)}
	return x, model.StartRun(t.Context(), x, model.New(), false)
}

func steps(t *testing.T, r *model.Run, ss ...model.Step) {
	t.Helper()
	for i, s := range ss {
		if err := r.Step(s); err != nil {
			t.Fatalf("step %d %+v: %v", i, s, err)
		}
	}
}

var (
	plainWrite = model.Step{Op: model.OpWrite, Len: 8, Byte: 1}
	reservedWr = model.Step{Op: model.OpReservationWrite, Len: 8, Byte: 2}
)

// A reservation write whose first attempt drew its held version before the
// spare pool refused it has spent the version: the retry finds the
// reservation exhausted, which is the journal's right answer for a
// reservation of one write.
func TestARefusedReservationWriteSpendsItsHeldVersion(t *testing.T) {
	x, r := spending(t)
	steps(t, r, model.Step{Op: model.OpReserve, Off: 1024, Len: 1})
	x.armed = true
	if err := r.Step(reservedWr); err != nil {
		t.Fatalf("the retry of a reservation write whose first attempt spent the held version: %v, want ErrReservationExhausted judged right", err)
	}
}

// The version a refused reservation write spent leaves the version limit one
// fewer held and one more spent: a plain write after it has the version the
// limit leaves, and the one after that is refused, both as the journal
// answers.
func TestASpentReservationVersionLeavesTheLimitItsHeldCount(t *testing.T) {
	x, r := spending(t)
	steps(t, r, plainWrite, plainWrite,
		model.Step{Op: model.OpReserve, Off: 1024, Len: 2},
		model.Step{Op: model.OpSetVersionLimit, Off: 4})
	x.armed = true
	steps(t, r, reservedWr, plainWrite, plainWrite)
}

// Advance moves the clock past the sync bound until the journal's timer syncs
// a segment no Sync named: the one pin that the timer runs, since a single
// advance can fire nothing before the worker has seen the record. It asserts
// that a sync the seam counted ran, and nothing about when it ended.
func TestAdvanceRunsTheTimersSync(t *testing.T) {
	open, _ := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	x := tgt.(*fixtureTarget)

	if _, err := tgt.Share(0).WriteAt(t.Context(), File(0), 0, []byte("unsynced"), 0); err != nil {
		t.Fatalf("write: %v", err)
	}
	seg, ok := x.f.newestSegment()
	if !ok {
		t.Fatal("the write holds no content")
	}
	name := format.SegmentName(seg)
	if n := x.f.Seam.CallsFor(kit.OpSync, name); n != 0 {
		t.Fatalf("%d syncs of %s before any advance or Sync, want none", n, name)
	}
	// The timer is armed once the journal's worker has seen the record: the
	// advance waits on the clock holding a timer, and repeats until the
	// seam's own count shows the sync. The deadline is a backstop.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if x.f.Pending() == 0 {
			runtime.Gosched()
			continue
		}
		tgt.Advance(1)
		if x.f.Seam.CallsFor(kit.OpSync, name) > 0 {
			return
		}
	}
	t.Fatal("no sync within the deadline of the clock moving: the timer never ran")
}

// stoppedStream is the shortest sequence the fuzz target found that stops a
// stream: the tear ends one segment, the roll after it leaves the next one
// marked as following a failure, and the failed window ends that one before
// any sync of it succeeded, a second segment in a row, so the journal turns
// read-only. The last write, through the other share, is refused for it.
var stoppedStream = []model.Step{
	{Op: model.OpWrite, Share: 0, File: 1, Len: 1},
	{Op: model.OpReopen},
	{Op: model.OpWrite, Share: 1, File: 3, Len: 1},
	{Op: model.OpTornWrite, Off: 1},
	{Op: model.OpRepack},
	{Op: model.OpWrite, Share: 1, File: 3, Len: 1},
	{Op: model.OpWrite, Share: 0, File: 1, Len: 1},
	{Op: model.OpFailWindow},
	{Op: model.OpWrite, Share: 1, File: 3, Len: 1},
	{Op: model.OpSync, Share: 1, File: 3},
	{Op: model.OpWrite, Share: 0, File: 0, Len: 1},
}

// A journal whose stream stopped refuses every later appending call as
// read-only, through either share and through a reservation taken before
// the stop, until it is opened again, and the model
// takes the first refusal as the journal entering that state.
func TestAStoppedStreamTurnsTheJournalReadOnly(t *testing.T) {
	open, _ := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer done()
	r := model.StartRun(t.Context(), tgt, model.New(), true)
	after := []model.Step{
		{Op: model.OpWrite, Share: 1, File: 3, Len: 1},
		{Op: model.OpTruncate, Share: 0, File: 1},
		{Op: model.OpDeallocate, Share: 0, File: 1, Len: 1},
		{Op: model.OpClone, Share: 0, File: 1, Len: 1},
		{Op: model.OpRead, Share: 0, File: 1, Len: 1},
		{Op: model.OpFill, Share: 0, File: 1, Off: 4, Len: 1, Pick: 255},
		{Op: model.OpReserve, Share: 0, Off: 1024, Len: 1},
		{Op: model.OpDelete, Share: 0, File: 1},
		{Op: model.OpRepack},
		{Op: model.OpForget, Share: 1},
		{Op: model.OpSync, Share: 0, File: 1},
		{Op: model.OpReopen},
		{Op: model.OpWrite, Share: 0, File: 0, Len: 1},
	}
	// A reservation taken before the stop is refused its write after it, as
	// every appending call is.
	reserve := []model.Step{{Op: model.OpReserve, Share: 1, Off: 1024, Len: 2}}
	written := []model.Step{{Op: model.OpReservationWrite, Share: 1, File: 3, Len: 1}}
	for i, s := range slices.Concat(stoppedStream[:9], reserve, stoppedStream[9:], written, after) {
		if err := r.Step(s); err != nil {
			t.Fatalf("step %d %+v: %v", i, s, err)
		}
		if err := r.Compare(); err != nil {
			t.Fatalf("compare after step %d %+v: %v", i, s, err)
		}
	}
}

// A record is synced when its segment's stream owes the segment nothing, or
// the segment has no row, or the record starts below the synced point; at or
// past the point it is a record a read-only journal fails.
func TestSyncedReadsTheSegmentsSyncedPoint(t *testing.T) {
	rows := map[journal.SegmentID]int64{1: -1, 2: 100}
	for _, tc := range []struct {
		name string
		loc  journal.RecordRef
		want bool
	}{
		{"a segment owed nothing", journal.RecordRef{Segment: 1, Offset: 500}, true},
		{"a segment with no row", journal.RecordRef{Segment: 3, Offset: 500}, true},
		{"a record below the point", journal.RecordRef{Segment: 2, Offset: 48}, true},
		{"a record at the point", journal.RecordRef{Segment: 2, Offset: 100}, false},
		{"a record past the point", journal.RecordRef{Segment: 2, Offset: 148}, false},
	} {
		if got := synced(tc.loc, rows); got != tc.want {
			t.Errorf("synced(%+v) for %s = %v, want %v", tc.loc, tc.name, got, tc.want)
		}
	}
}

// capacityWrite is a write long enough that a few of them roll the model's
// segments through the pool's spares.
var capacityWrite = model.Step{Op: model.OpWrite, Len: ModelSegmentCap / 2, Byte: 1}

// capacityTarget opens a target whose device refuses every spare the pool
// creates from here on: a fault over the real seam, so the pool that settles
// short is the real one, idle with fewer spares than its targets name once a
// roll has taken one.
func capacityTarget(t *testing.T) (*fixtureTarget, func() Reach) {
	t.Helper()
	open, reached := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(done)
	x := tgt.(*fixtureTarget)
	if err := x.f.Seam.Schedule(kit.Failing(kit.OpCreate, "*.spare.tmp", 0, syscall.ENOSPC)); err != nil {
		t.Fatalf("schedule the full device: %v", err)
	}
	return x, reached
}

// writesToCapacity writes through r until the pool answers its idle-and-short
// refusal, and returns how many writes that took. A write the pool can still
// serve is never refused, so the sequence stays one the model has a rule for.
func writesToCapacity(t *testing.T, x *fixtureTarget, r *model.Run) int {
	t.Helper()
	const bound = 64
	for n := range bound {
		if err := x.f.spares.WaitSpares(t.Context()); atCapacity(err) {
			return n
		}
		if err := r.Step(capacityWrite); err != nil {
			t.Fatalf("write %d: %v", n, err)
		}
	}
	t.Fatalf("the pool was never short after %d writes", bound)
	return 0
}

// A write that waits for the spare pool, once the pool is idle and short,
// ends its sequence as stopped at capacity: the step answers
// model.ErrStoppedAtCapacity and Reach counts the ending.
func TestAWritePastASparePoolAtCapacityStopsTheStep(t *testing.T) {
	x, reached := capacityTarget(t)
	r := model.StartRun(t.Context(), x, model.New(), true)
	writesToCapacity(t, x, r)

	if err := r.Step(model.Step{Op: model.OpTornWrite, Off: 1}); err != nil {
		t.Fatalf("arming the write fault: %v", err)
	}
	if err := r.Step(capacityWrite); !errors.Is(err, model.ErrStoppedAtCapacity) {
		t.Fatalf("the armed write returned %v, want an error matching model.ErrStoppedAtCapacity", err)
	}
	if got := reached().Capacity; got != 1 {
		t.Fatalf("Reach.Capacity = %d, want 1", got)
	}
}

// A wait site fed a pool answer that is not its idle-and-short refusal still
// fails the sequence, as before, rather than ending it: a stopped pool answers
// ErrClosed to the same wait the capacity row ends on.
func TestAWaitSiteFedAClosedPoolFailsAndDoesNotEndTheSequence(t *testing.T) {
	x, _ := capacityTarget(t)
	if err := x.f.J.Close(); err != nil {
		t.Fatalf("close the journal: %v", err)
	}

	var got error
	failed := x.tb.guard(func() { got = x.f.waitSparesOrCapacity() })
	if failed == nil || !errors.Is(failed, journal.ErrClosed) {
		t.Fatalf("the wait on a closed pool failed with %v, want the fixture's failure wrapping journal.ErrClosed", failed)
	}
	if errors.Is(failed, model.ErrStoppedAtCapacity) || errors.Is(got, model.ErrStoppedAtCapacity) {
		t.Fatalf("the wait on a closed pool answered the capacity ending: failure %v, answer %v", failed, got)
	}
}

// The ending is keyed on the pool's idle-and-short refusal alone: the spare
// limit's NoSpaceError, however wrapped, and no other error.
func TestOnlyThePoolsIdleShortRefusalIsCapacity(t *testing.T) {
	short := &journal.NoSpaceError{Limit: journal.LimitSpare, Missing: 1, Unit: journal.UnitSegments}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"the spare refusal", short, true},
		{"the spare refusal wrapped", fmt.Errorf("wait: %w", short), true},
		{"no error", nil, false},
		{"the headroom limit", &journal.NoSpaceError{Limit: journal.LimitHeadroom, Missing: 1, Unit: journal.UnitSegments}, false},
		{"the version limit", &journal.NoSpaceError{Limit: journal.LimitVersion, Missing: 1, Unit: journal.UnitSegments}, false},
		{"a cancelled context", context.Canceled, false},
		{"an expired context", context.DeadlineExceeded, false},
		{"a closed journal", journal.ErrClosed, false},
		{"a device error", syscall.EIO, false},
	} {
		if got := atCapacity(tc.err); got != tc.want {
			t.Errorf("atCapacity(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}
