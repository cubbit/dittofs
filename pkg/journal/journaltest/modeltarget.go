package journaltest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// ModelSegmentCap is the segment size of the journals ModelTargets opens:
// small enough that a sequence of a few hundred short writes rolls segments
// and leaves repack sealed segments to work on, and large enough to hold the
// largest record a sequence appends, a write of 1 KiB, with the segment's
// header and footer.
const ModelSegmentCap = 2 << 10

// Reach is what the sequences a ModelTargets or a DataPathTargets journal
// opened reached of the journal, which the journal chooses and the test can
// only observe.
type Reach struct {
	// journals is what each sequence's journal carried, one entry per journal
	// opened, which CheckTwoOfEach and CheckTwoOfEachSweep hold to the
	// two-of-each floor.
	journals []journalCarry
	// Sealed is the most sealed segments one journal had, before a repack or
	// when its sequence ended.
	Sealed int
	// Freed is the bytes every repack freed, over all the sequences.
	Freed int64
	// Crashes is the storage losses the sequences ran: the crash steps that
	// reached the journal, not the ones that found uncertain records and
	// did nothing.
	Crashes int
	// Recorded is the crashes and reopens the sequences ran with marks
	// recorded: the opens they made were handed marks.
	Recorded int
	// Losses is the loss events of failed sync windows the sequences' journals
	// reported to the runs reading them: each a piece of a write a window
	// dropped.
	Losses int
	// Tears is the writes an armed fault tore: the writes that failed with the
	// device's error. A write the fault fired on but kept whole is not one.
	Tears int
	// Capacity is the sequences a write, crash or reopen ended because the
	// spare pool was at capacity: see model.ErrStoppedAtCapacity.
	Capacity int
}

// journalCarry is what one sequence's journal carried: the distinct files and
// shares its calls named, and the distinct append streams its records sat on.
type journalCarry struct {
	files, streams, shares int
}

// CheckTwoOfEach fails tb when any sequence's journal carried fewer than two
// files, two append streams or two shares, the environment floor RFC 1 §9.3
// sets for a check's journals.
func (r Reach) CheckTwoOfEach(tb testing.TB) {
	tb.Helper()
	if len(r.journals) == 0 {
		tb.Errorf("reached: no journal to check")
		return
	}
	for i, j := range r.journals {
		checkTwoOfEach(tb, fmt.Sprintf("journal %d", i+1), j.files, j.streams, j.shares)
	}
}

// CheckTwoOfEachSweep is CheckTwoOfEach for a sweep of generated sequences:
// every journal must carry two files and two shares, and at least one journal
// must carry records on two append streams. A single draw's files can all
// land on one stream through the journal's room-based placement, so the
// stream floor belongs to the sweep rather than to each draw's journal.
func (r Reach) CheckTwoOfEachSweep(tb testing.TB) {
	tb.Helper()
	if len(r.journals) == 0 {
		tb.Errorf("reached: no journal to check")
		return
	}
	mostStreams := 0
	for i, j := range r.journals {
		checkFilesAndShares(tb, fmt.Sprintf("journal %d", i+1), j.files, j.shares)
		mostStreams = max(mostStreams, j.streams)
	}
	if mostStreams < twoOfEach {
		tb.Errorf("reached: no journal's records sit on %d append stream(s), want at least %d", mostStreams, twoOfEach)
	}
}

// recorder counts one sequence journal's calls: the distinct files named, the
// distinct shares served, the append streams the records sat on. The handles'
// wrapper consults it on each call; nothing but the counts depends on it.
type recorder struct {
	files   map[journal.FileID]bool
	shares  map[int]bool
	streams map[uint32]bool
	reach   *Reach
}

// saw counts one call naming file id through share i.
func (r *recorder) saw(i int, id journal.FileID) {
	r.shares[i] = true
	r.files[id] = true
}

// sawStream counts the append stream the journal placed file id's entries on
// once a call appended content for it, stopping once every stream is counted.
func (r *recorder) sawStream(f *Fixture, id journal.FileID) {
	if len(r.streams) >= fixtureStreams || f.J == nil {
		return
	}
	in := f.J.Inspect()
	entries, err := in.File(id)
	if err != nil {
		return
	}
	of := make(map[journal.SegmentID]uint32)
	for _, s := range in.Segments() {
		of[s.ID] = s.Stream
	}
	for _, e := range entries {
		if e.Kind == journal.EntryMarker {
			continue
		}
		if stream, ok := of[e.Location.Segment]; ok {
			r.streams[stream] = true
		}
	}
}

// carry returns what the journal's calls and records carried.
func (r *recorder) carry() journalCarry {
	return journalCarry{files: len(r.files), streams: len(r.streams), shares: len(r.shares)}
}

// ModelTargets returns open, the function that opens a fresh fixture
// journal, with segments of ModelSegmentCap bytes and shares 0 and 1
// attached, for each sequence the model-based test runs, shrinking attempts
// included. A failure of the fixture's ends that sequence with an error
// rather than the test, and what the sequence opened is closed and removed
// when it ends. The fixtures are unwatched: the test watches itself once,
// before calling it.
//
// It also returns reached, which reports what the sequences that ended
// reached of the journal, the distinct files and shares their calls named
// included.
func ModelTargets(t testing.TB) (open func() (model.Target, func(), error), reached func() Reach) {
	return targets(t, true)
}

// DataPathTargets returns open, which opens a fresh fixture journal exactly
// as ModelTargets does — segments of ModelSegmentCap bytes, shares 0 and 1
// attached — except its views hide the journal's index, so Compare reads only
// the answers the journal's handles give today. The sequences over it drive
// no offload, so they run through model.CheckDataPath, whose fills carry
// their own steps' bytes. It also returns reached, which reports what the
// sequences that ended reached of the journal.
func DataPathTargets(t testing.TB) (open func() (model.Target, func(), error), reached func() Reach) {
	return targets(t, false)
}

// targets is what ModelTargets and DataPathTargets return: open opens, for
// each sequence the model-based test runs, a fresh journal with shares 0 and
// 1 attached, indexed telling whether its views carry the journal's index.
func targets(t testing.TB, indexed bool) (open func() (model.Target, func(), error), reached func() Reach) {
	parent := t.TempDir()
	var reach Reach
	reached = func() Reach { return reach }
	open = func() (model.Target, func(), error) {
		tb := &attemptTB{TB: t, parent: parent}
		rec := &recorder{files: map[journal.FileID]bool{}, shares: map[int]bool{}, streams: map[uint32]bool{}, reach: &reach}
		var tgt *fixtureTarget
		err := tb.guard(func() {
			f := newFixture(tb, nil, false, ModelSegmentCap, nil)
			f.Share(0)
			f.Share(1)
			tgt = &fixtureTarget{f: f, tb: tb, reach: &reach, rec: rec, indexed: indexed}
		})
		if err != nil {
			tb.finish()
			return nil, nil, err
		}
		done := func() {
			reach.journals = append(reach.journals, rec.carry())
			tgt.countSealed()
			tb.finish()
		}
		return tgt, done, nil
	}
	return open, reached
}

// attemptFailed is the panic an attemptTB raises for a failure, so that one
// sequence's fixture failing ends that sequence rather than the test. It is
// also the error guard returns: its message, wrapping every error the failure
// was reported with, so errors.Is sees the journal's error through it.
type attemptFailed struct {
	msg  string
	errs []error
}

func (e attemptFailed) Error() string   { return e.msg }
func (e attemptFailed) Unwrap() []error { return e.errs }

func failure(msg string, args []any) attemptFailed {
	f := attemptFailed{msg: msg}
	for _, a := range args {
		if err, ok := a.(error); ok {
			f.errs = append(f.errs, err)
		}
	}
	return f
}

// attemptTB is the testing.TB of one sequence's fixture. A failure the
// fixture reports panics with attemptFailed, which guard turns into an error;
// cleanups run when the sequence ends, not when the test does.
type attemptTB struct {
	testing.TB
	parent   string // where the sequence's directories are made
	cleanups []func()
}

func (a *attemptTB) Helper()          {}
func (a *attemptTB) Cleanup(f func()) { a.cleanups = append(a.cleanups, f) }

// TempDir returns a new directory that is removed when the sequence ends, so
// a test running many sequences holds the storage of one at a time.
func (a *attemptTB) TempDir() string {
	dir, err := os.MkdirTemp(a.parent, "sequence")
	if err != nil {
		a.Fatalf("fixture: temporary directory: %v", err)
	}
	a.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (a *attemptTB) FailNow()          { panic(attemptFailed{msg: "FailNow"}) }
func (a *attemptTB) Fatal(args ...any) { panic(failure(fmt.Sprint(args...), args)) }
func (a *attemptTB) Error(args ...any) { panic(failure(fmt.Sprint(args...), args)) }
func (a *attemptTB) Fatalf(format string, args ...any) {
	panic(failure(fmt.Sprintf(format, args...), args))
}
func (a *attemptTB) Errorf(format string, args ...any) {
	panic(failure(fmt.Sprintf(format, args...), args))
}

// guard runs fn and returns the failure it reported, if any.
func (a *attemptTB) guard(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			failed, ok := r.(attemptFailed)
			if !ok {
				panic(r)
			}
			err = failed
		}
	}()
	fn()
	return nil
}

// finish runs the sequence's cleanups, last first, as the testing package
// does. A failure of one is reported to the test, since what a closing
// journal reports is a check of its own.
func (a *attemptTB) finish() {
	for _, f := range slices.Backward(a.cleanups) {
		if err := a.guard(f); err != nil {
			a.TB.Errorf("%v", err)
		}
	}
	a.cleanups = nil
}

// fixtureTarget runs model-based sequences against a fixture journal.
type fixtureTarget struct {
	f     *Fixture
	tb    *attemptTB
	reach *Reach
	rec   *recorder
	// indexed is whether the target's views carry the journal's index.
	indexed bool
	// spent is the highest version an attempt the handles retried drew
	// before the spare pool refused it: see Spent.
	spent journal.Version
	// resSpent is how many versions the reservation's refused attempts spent
	// since it was last taken: see ReservationSpent.
	resSpent int
	// lossSeen is the highest sequence number of a loss event Losses has
	// counted in Reach.
	lossSeen uint64
}

func (x *fixtureTarget) Share(i int) model.Handle {
	return spareRetry{x.f.Share(i), x.f, i, x.rec, &x.spent, &x.resSpent}
}

func (x *fixtureTarget) View(i int) model.View {
	v := model.HandleView{Handle: x.f.Share(i), Journal: x.f.J}
	if !x.indexed {
		return noIndex{v}
	}
	return v
}

func (x *fixtureTarget) Reconciled(ctx context.Context) error {
	return x.f.J.Reconciled(ctx)
}

func (x *fixtureTarget) Repack(ctx context.Context) error {
	x.countSealed()
	freed, err := x.f.J.Repack(ctx, 2*ModelSegmentCap, journal.RepackScope{})
	x.reach.Freed += freed
	return err
}

// Forget closes share i's handle, forgets its tag and leaves the share
// detached, so the next Share(i) attaches it again.
func (x *fixtureTarget) Forget(ctx context.Context, i int) error {
	if err := x.f.Detach(i); err != nil {
		return err
	}
	return x.f.J.Forget(ctx, Tag(i))
}

// countSealed records how many sealed segments the journal has now.
func (x *fixtureTarget) countSealed() {
	if x.f.J == nil {
		return
	}
	n := 0
	for _, s := range x.f.J.Inspect().Segments() {
		if s.Sealed {
			n++
		}
	}
	x.reach.Sealed = max(x.reach.Sealed, n)
}

// Crash and Reopen wait for the pool's spares once the journal is open
// again: an open returns while its pool is still filling, and a call that
// needs a spare or the headroom is refused at once until one lands, an answer
// the model has no rule for.
func (x *fixtureTarget) Crash(kind model.CrashKind, arg uint64) error {
	var opts []kit.CrashOption
	switch kind {
	case model.CrashTorn:
		opts = append(opts, kit.Torn(int(arg)))
	case model.CrashReordered:
		opts = append(opts, kit.Reordered(arg))
	}
	x.reach.Crashes++
	x.countRecorded()
	x.f.DisarmFault()
	var capped error
	err := reopened(x.tb.guard(func() {
		err := x.f.TryCrash(opts...)
		if errors.Is(err, kit.ErrCrashRefused) {
			// decision: a torn or reordered crash the seam refuses for want of
			// an unsynced write to pick is the plain crash, which loses what
			// no sync covered and so loses nothing here: the sequence goes on
			// from the same state the refused crash would have left.
			err = x.f.TryCrash()
		}
		if err != nil {
			x.tb.Fatalf("fixture: crash: %v", err)
		}
		// The sequences are handed the journal as the fixture's own open
		// hands a test one, its spare pool at its target: a reopen adopts
		// the spares the disk holds and remakes the ones it does not, and a
		// sequence run before the remake lands draws on the headroom or the
		// reserve and is refused a segment the pool is still making — a
		// capacity state the model has no rule for. The wait is the
		// target's, not a rule the model owes the journal: no operation the
		// sequences drive names it.
		// A pool at capacity ends the sequence.
		capped = x.f.waitSparesOrCapacity()
	}))
	return x.capped(err, capped)
}

func (x *fixtureTarget) Reopen() error {
	x.countRecorded()
	x.f.DisarmFault()
	var capped error
	err := reopened(x.tb.guard(func() {
		x.f.Reopen()
		// As for a crash: the pool settles before the sequence runs on.
		capped = x.f.waitSparesOrCapacity()
	}))
	return x.capped(err, capped)
}

// capped returns err, the failure of a crash or a reopen, or else the
// capacity ending its wait for spares answered, counting it in Reach.
func (x *fixtureTarget) capped(err, capped error) error {
	if err == nil && capped != nil {
		x.reach.Capacity++
		return capped
	}
	return err
}

// countRecorded counts a restart the fixture opens with recorded marks.
func (x *fixtureTarget) countRecorded() {
	if len(x.f.Marks) > 0 {
		x.reach.Recorded++
	}
}

// journalFailures are the prefixes of the fixture's failures, during a crash
// or a reopen, that are the journal's: closing it or a handle, opening it
// again, and attaching its shares again.
var journalFailures = []string{"fixture: close", "fixture: open:", "fixture: attach share"}

// reopened returns err, the failure of a crash or a reopen, as a
// model.ReopenError when the journal failed to close or to open again.
//
// decision: the journal's failures are told apart by the prefix of the
// message the fixture reports them with, since it reports every failure
// through the test. Anything else, such as the seam failing to crash, stays
// the target's own error. Give the fixture a crash and a reopen that return
// their errors if a second caller needs to tell them apart.
func reopened(err error) error {
	if err != nil && slices.ContainsFunc(journalFailures, func(p string) bool { return strings.HasPrefix(err.Error(), p) }) {
		return model.ReopenError{Err: err}
	}
	return err
}

// Draw and SetVersionLimit go to the journal as they are: the limit set is
// the sequence's own, and the fixture raises its window again at every open.
func (x *fixtureTarget) Draw() (journal.Version, error) { return x.f.J.Draw() }

func (x *fixtureTarget) NextVersion() journal.Version { return x.f.J.NextVersion() }

// Spent returns the highest version an attempt the handles retried drew
// before the spare pool refused it, or the zero Version when none has: a
// version the journal issued to no file, and the counter stands above it.
func (x *fixtureTarget) Spent() journal.Version { return x.spent }

// ReservationSpent returns, and forgets, how many versions the attempts of
// the reservation's write the handles retried spent: each was drawn from the
// reservation's held versions before the spare pool refused it.
func (x *fixtureTarget) ReservationSpent() int {
	n := x.resSpent
	x.resSpent = 0
	return n
}

func (x *fixtureTarget) SetVersionLimit(mark journal.Version) error {
	return x.f.J.SetVersionLimit(mark)
}

// RecordMarks is the caller recording marks durably and telling the journal:
// the fixture hands every later open, a crash's or a reopen's, the latest it
// holds of each stream, so recovery checks the scanned tails against exactly
// what the sequence recorded. A sequence that records none opens with none.
func (x *fixtureTarget) RecordMarks(marks []journal.SyncMark) {
	x.f.Record(marks)
	x.f.J.MarksRecorded(marks)
}

// Losses are the events the journal's Stats reports; unlike the journal's
// Losses, reading them marks none served.
func (x *fixtureTarget) Losses() []journal.LossEvent {
	events := x.f.J.Stats().Losses
	for _, ev := range events {
		if ev.SeqNum > x.lossSeen && !ev.AtOpen && ev.Reason == journal.LossFailedWindow {
			x.reach.Losses++
		}
		x.lossSeen = max(x.lossSeen, ev.SeqNum)
	}
	return events
}

// ReadOnly reports, from the journal's Stats, whether it has turned
// read-only and, when it has, every held or retained index entry with whether
// its segment's stream owes its record no sync (see synced).
func (x *fixtureTarget) ReadOnly() (bool, []model.IndexPiece) {
	if x.f.J == nil || !x.f.J.Stats().ReadOnly.ReadOnly {
		return false, nil
	}
	in := x.f.J.Inspect()
	rows := map[journal.SegmentID]int64{}
	for _, s := range in.Segments() {
		rows[s.ID] = s.SyncedThrough
	}
	var pieces []model.IndexPiece
	for id, es := range in.All() {
		for _, e := range es {
			if e.Kind != journal.EntryHeld && e.Kind != journal.EntryRetained {
				continue
			}
			pieces = append(pieces, model.IndexPiece{File: id, Version: e.Version, Extent: e.Extent, Synced: synced(e.Location, rows)})
		}
	}
	return true, pieces
}

// synced reports whether the record at loc is synced, by the synced point of
// its segment in rows: a segment its stream owes nothing (-1) holds no record
// a failure can take, and otherwise a record that starts below the point is
// synced whole, since a sync reaches the end of a record.
//
// decision: a segment with no row is taken as synced, failing open, because
// rows come from the core's own registry of the journal's live segments, so
// while the journal is open every segment an index entry names has one. A
// journal that ever dropped a live segment from its rows would let a
// read-only settlement pass without the loss of a record in it; make the row
// required and refuse a missing one if that is ever built.
func synced(loc journal.RecordRef, rows map[journal.SegmentID]int64) bool {
	through, ok := rows[loc.Segment]
	return !ok || through < 0 || loc.Offset < through
}

// Footprint returns the storage the filesystem has allocated to the journal's
// directory, the most any one of its files holds, and the most the filesystem
// allocates to one segment, a segment's size rounded up to its block, or the
// error of reading them, which a platform that cannot read them answers.
func (x *fixtureTarget) Footprint() (used, largest, perSegment int64, err error) {
	if used, largest, err = allocatedLargest(x.f.Dir); err != nil {
		return 0, 0, 0, err
	}
	block, err := blockSize(x.f.Dir)
	if err != nil {
		return 0, 0, 0, err
	}

	return used, largest, (ModelSegmentCap + block - 1) / block * block, nil
}

// Dir returns the directory the fixture's journal keeps its files in.
func (x *fixtureTarget) Dir() string { return x.f.Dir }

// QuiesceBoundHits returns how many Quiesce calls on this fixture ran out
// their bound.
func (x *fixtureTarget) QuiesceBoundHits() int64 { return x.f.QuiesceBoundHits() }

// Stats returns the journal's statistics.
func (x *fixtureTarget) Stats() journal.Stats { return x.f.J.Stats() }

// FailWindow arms the fixture's window failure: the one fault a sequence
// injects, at the fsync of the segment of its newest write.
func (x *fixtureTarget) FailWindow() bool {
	_, ok := x.f.failNextWindowInSync()
	return ok
}

// FailWrite arms the fixture's write tear: the fault a torn_write step
// injects, at the next write to the segment of the newest write.
func (x *fixtureTarget) FailWrite(n int) bool {
	_, ok := x.f.armWrite(n)
	return ok
}

func (x *fixtureTarget) WriteFaulted() bool { return x.f.WriteFaulted() }

// Advance moves the fixture's clock n sync bounds and waits until the
// journal's own work is over, so a sync its timer runs is not left running
// into the next step. The journal arms its timer only once its worker has seen
// an unsynced record, so one advance can fire nothing, and the model decides
// nothing about when the timer's sync lands: see Fixture.Quiesce for what the
// wait rests on, and TestAdvanceRunsTheTimersSync for the pin that the timer
// runs.
func (x *fixtureTarget) Advance(n int) {
	x.f.Advance(time.Duration(n) * journal.SyncBound)
	x.f.Quiesce()
}

func (x *fixtureTarget) SyncMarks() []journal.SyncMark { return x.f.J.SyncMarks() }

func (x *fixtureTarget) Floor() journal.Version { return x.f.Floor() }

// noIndex is a view seen through model.View alone: embedding the interface
// hides the index HandleView also carries, so Compare skips the index's
// answers rather than reaching a journal whose inspection does not answer.
type noIndex struct{ model.View }

// This fails to compile when *journal.Handle drifts from the calls the model
// drives, since the adapter passes each one through.
var _ model.Handle = spareRetry{}

// spareRetry retries every appending call refused for want of a spare
// segment, as its caller would, so that refusal never reaches the model. It
// also counts each call it carries in rec — the file it named, through which
// share — passing the call through unchanged.
type spareRetry struct {
	*journal.Handle
	f     *Fixture
	share int
	rec   *recorder
	spent *journal.Version
	// resSpent counts the spent versions of a reservation's attempts.
	resSpent *int
}

// retry calls op through the fixture's RetrySpare, recording in h.spent the
// versions an attempt refused for want of a spare drew: those below the
// counter after the attempt, when the attempt moved it.
//
// Provenance: model-agreement, with RFC 1 §4.3 and §6 fixing one version per
// write or draw. The journal draws a call's version before the spare hold it
// needs is served, and the refused call spends that version rather than
// giving it back; the spec states the spend for a reserved write's refused
// roll (§6) but not for a plain write's spare refusal, so the model takes the
// version from the target's reading of the counter. The retry hides the
// refusal from the model, so the versions it spent are the target's to
// report. The single independent guard is the at-most-one-spend check in
// attempt, which holds every attempt, successful or refused, to one version.
//
// decision: the counter is read around one attempt, which attributes its
// moves to that attempt only while no other call draws a version meanwhile, as
// in a model run, whose steps go one at a time and whose journal draws no
// version in the background. Withdraw it if a draw can happen in the
// background during a step.
func (h spareRetry) retry(op func() error) error { return h.attempt(op, false) }

// attempt is retry, counting in h.resSpent too, when reserved, each attempt
// refused for want of a spare that drew a version: a reservation's write draws
// the version from the reservation's held ones, so the refused attempt spent
// that as well.
//
// The check that every attempt, whether it succeeded, was refused for want of
// a spare or was torn, moved NextVersion by at most one is the retry-spend
// rule's independent guard: RFC 1 §4.3 and §6 give a write or draw one version
// per call, and a reservation one version per write rather than per attempt,
// so a second version is a burn the step reports instead of the model
// absorbing, including a successful call whose extra draw would otherwise be
// booked as refused attempts.
func (h spareRetry) attempt(op func() error, reserved bool) error {
	return h.f.RetrySpare(func() error {
		before := h.f.J.NextVersion()
		err := op()
		torn := h.f.writeFaulted.Load() && errors.Is(err, syscall.EIO)
		if torn {
			h.rec.reach.Tears++
		}
		if after := h.f.J.NextVersion(); after.Counter > before.Counter {
			moved := after.Counter - before.Counter
			if moved > 1 {
				// A plain error ends the retry and reaches the model as the call's.
				return fmt.Errorf("journaltest: multi-version burn: an attempt spent %d versions, want at most the one it draws", moved)
			}
			if spareRefusal(err) || torn {
				*h.spent = journal.Version{Counter: after.Counter - 1}
				if reserved {
					*h.resSpent++
				}
			}
		}
		return err
	})
}

// saw counts the calls naming id, through the handle's share, before they
// pass through.
func (h spareRetry) saw(id ...journal.FileID) {
	for _, id := range id {
		h.rec.saw(h.share, id)
	}
}

func (h spareRetry) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (v journal.Version, err error) {
	h.saw(id)
	// The armed write fault fires only while a write of a model handle runs,
	// once the journal's own goroutines are still.
	if err := h.f.QuiesceForWrite(); err != nil {
		h.rec.reach.Capacity++
		return journal.Version{}, err
	}
	h.f.inWrite.Store(true)
	defer h.f.inWrite.Store(false)
	err = h.retry(func() error { v, err = h.Handle.WriteAt(ctx, id, off, p, mtime); return err })
	if err == nil {
		h.rec.sawStream(h.f, id)
	}
	return v, err
}

func (h spareRetry) Sync(ctx context.Context, ids ...journal.FileID) ([]journal.SyncMark, error) {
	h.saw(ids...)
	// The armed window fails only in the fsync this Sync asks, once the
	// journal's own goroutines are still.
	h.f.QuiesceForSync()
	h.f.inSync.Store(true)
	defer h.f.inSync.Store(false)
	return h.Handle.Sync(ctx, ids...)
}

func (h spareRetry) ReadAt(ctx context.Context, id journal.FileID, off int64, p []byte) (int, []journal.Extent, []journal.Held, journal.Version, error) {
	h.saw(id)
	return h.Handle.ReadAt(ctx, id, off, p)
}

func (h spareRetry) Fill(ctx context.Context, id journal.FileID, off int64, p []byte, asOf, v journal.Version) error {
	h.saw(id)
	err := h.retry(func() error { return h.Handle.Fill(ctx, id, off, p, asOf, v) })
	if err == nil {
		h.rec.sawStream(h.f, id)
	}
	return err
}

func (h spareRetry) Offload(ctx context.Context, id journal.FileID, through journal.Version, limit, widen int64, fn func(ctx context.Context, o journal.Offer, report func(offloaded []journal.Extent) error) error) error {
	h.saw(id)
	return h.Handle.Offload(ctx, id, through, limit, widen, fn)
}

func (h spareRetry) Release(ctx context.Context, id journal.FileID, extents []journal.Extent) error {
	h.saw(id)
	return h.retry(func() error { return h.Handle.Release(ctx, id, extents) })
}

func (h spareRetry) Truncate(ctx context.Context, id journal.FileID, size int64) (v journal.Version, err error) {
	h.saw(id)
	err = h.retry(func() error { v, err = h.Handle.Truncate(ctx, id, size); return err })
	return v, err
}

func (h spareRetry) Deallocate(ctx context.Context, id journal.FileID, e journal.Extent) (v journal.Version, err error) {
	h.saw(id)
	err = h.retry(func() error { v, err = h.Handle.Deallocate(ctx, id, e); return err })
	return v, err
}

func (h spareRetry) DropOlder(ctx context.Context, id journal.FileID, e journal.Extent, below journal.Version) (err error) {
	h.saw(id)
	return h.retry(func() error { return h.Handle.DropOlder(ctx, id, e, below) })
}

func (h spareRetry) Delete(ctx context.Context, id journal.FileID) (v journal.Version, err error) {
	h.saw(id)
	err = h.retry(func() error { v, err = h.Handle.Delete(ctx, id); return err })
	return v, err
}

func (h spareRetry) Settle(id journal.FileID, v journal.Version) {
	h.saw(id)
	h.Handle.Settle(id, v)
}

// Reserve retries a refusal for want of a spare, as a write does: a reserve
// holds the spares its bytes roll into, and one asked while the pool is still
// refilling is refused until they are made.
func (h spareRetry) Reserve(n int64, writes int) (model.Reservation, error) {
	var res *journal.Reservation
	err := h.retry(func() (err error) { res, err = h.Handle.Reserve(n, writes); return err })
	if err != nil {
		return nil, err
	}
	return spareRetryReservation{res, h}, nil
}

// spareRetryReservation is a reservation whose writes are retried and counted
// as the handle's are.
type spareRetryReservation struct {
	*journal.Reservation
	h spareRetry
}

func (r spareRetryReservation) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (v journal.Version, err error) {
	r.h.saw(id)
	err = r.retry(func() error { v, err = r.Reservation.WriteAt(ctx, id, off, p, mtime); return err })
	if err == nil {
		r.h.rec.sawStream(r.h.f, id)
	}
	return v, err
}

// retry retries op as the handle's calls are, counting the versions it spends
// against the reservation.
func (r spareRetryReservation) retry(op func() error) error { return r.h.attempt(op, true) }
