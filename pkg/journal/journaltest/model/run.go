package model

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Handle is what a step calls on one share of the journal: the calls of
// *journal.Handle the model-based test drives.
type Handle interface {
	WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (journal.Version, error)
	Sync(ctx context.Context, ids ...journal.FileID) ([]journal.SyncMark, error)
	ReadAt(ctx context.Context, id journal.FileID, off int64, p []byte) (n int, missing []journal.Extent, held []journal.Held, asOf journal.Version, err error)
	Fill(ctx context.Context, id journal.FileID, off int64, p []byte, asOf journal.Version, v journal.Version) error
	Offload(ctx context.Context, id journal.FileID, through journal.Version, limit, widen int64, fn func(ctx context.Context, o journal.Offer, report func(offloaded []journal.Extent) error) error) error
	Release(ctx context.Context, id journal.FileID, extents []journal.Extent) error
	Truncate(ctx context.Context, id journal.FileID, size int64) (journal.Version, error)
	Deallocate(ctx context.Context, id journal.FileID, e journal.Extent) (journal.Version, error)
	Delete(ctx context.Context, id journal.FileID) (journal.Version, error)
	CloneTarget(ctx context.Context, id journal.FileID, spec journal.CloneSpec) (journal.Version, error)
	Settle(id journal.FileID, v journal.Version)
	// DropOlder is Handle.DropOlder: the engine's metadata-reconcile cut.
	DropOlder(ctx context.Context, id journal.FileID, e journal.Extent, below journal.Version) error
	// Reserve is *journal.Handle's, with the reservation it grants named by
	// what a step calls on it; a refusal returns no reservation.
	Reserve(n int64, writes int) (Reservation, error)
}

// Target is a journal the model-based test runs a sequence against, with two
// shares attached: share i under tag i+1.
type Target interface {
	// Share returns the handle of share i, the one open now: a crash or a
	// reopen attaches the shares again.
	Share(i int) Handle
	// View returns what Compare reads for share i.
	View(i int) View
	// Repack runs one repack pass over the whole journal.
	Repack(ctx context.Context) error
	// Reconciled is the journal's own Reconciled.
	Reconciled(ctx context.Context) error
	// Forget forgets the tag of share i: the handle is closed first, as the
	// journal refuses a forget while one is open, and the next Share(i)
	// attaches it again.
	Forget(ctx context.Context, i int) error
	// Crash loses the journal's storage as kind says, with arg the bytes a
	// torn write keeps or the seed of a reordering, and opens the journal
	// again on what is left. It returns a ReopenError when the journal does
	// not open, and any other error when the crash itself could not be made.
	Crash(kind CrashKind, arg uint64) error
	// Reopen closes the journal cleanly and opens it again, returning a
	// ReopenError when it does not open.
	Reopen() error
	// Draw is the journal's Draw.
	Draw() (journal.Version, error)
	// NextVersion is the journal's NextVersion.
	NextVersion() journal.Version
	// Spent returns the highest version a call the target retried drew in an
	// attempt the journal refused, the zero Version when none has: a version
	// issued to no file, which the call's caller never saw.
	Spent() journal.Version
	// ReservationSpent returns how many versions the attempts of the last
	// reservation write the target retried spent from the reservation's held
	// versions before the journal refused them, and forgets them: each is one
	// version the reservation no longer holds, which its retry then lacks.
	ReservationSpent() int
	// SetVersionLimit is the journal's SetVersionLimit.
	SetVersionLimit(mark journal.Version) error
	// RecordMarks is the caller recording marks durably and telling the
	// journal's MarksRecorded. Every crash and reopen after it opens the
	// journal with the latest mark recorded of each stream, and with none for
	// a run that recorded none.
	RecordMarks(marks []journal.SyncMark)
	// SyncMarks is the journal's SyncMarks.
	SyncMarks() []journal.SyncMark
	// Floor returns the floor the journal open now was opened with.
	Floor() journal.Version
	// Losses returns the loss events the journal holds, oldest first, as
	// Stats reports them: reading them takes none away.
	Losses() []journal.LossEvent
	// ReadOnly reports whether the journal has turned read-only and, when it
	// has, every held or retained entry of its index, each with whether its
	// record is synced: one no failure can take.
	ReadOnly() (bool, []IndexPiece)
	// FailWindow arms the segment of the newest write held to fail its next
	// fsync and serve its durable image, so the window that fsync closes
	// fails whole rather than being re-appended. It returns false, arming
	// nothing, when no write is held. The arm fails the next fsync a Sync
	// asks of that segment, once; a crash or reopen disarms it, and a new
	// arm replaces it.
	FailWindow() bool
	// FailWrite arms the segment of the newest write held against the next
	// write a share's handle makes to it, torn after n bytes of the segment
	// file, which fails with the device's error. It returns false, arming
	// nothing, when no write is held. A crash or reopen disarms it, and a new
	// arm replaces it, a window's included.
	FailWrite(n int) bool
	// WriteFaulted returns, and forgets, whether the armed write fault fired
	// on a write since it was last asked.
	WriteFaulted() bool
	// Advance moves the journal's clock n sync bounds forward and returns
	// once the journal's goroutines have stopped moving.
	Advance(n int)
}

// ReopenError is a journal that did not open again after a crash or a clean
// close: recovery refused a state the model allows, so the runner reports it as a
// divergence, never as the target's own failure.
type ReopenError struct{ Err error }

func (e ReopenError) Error() string { return "the journal did not open again: " + e.Err.Error() }
func (e ReopenError) Unwrap() error { return e.Err }

// ErrStoppedAtCapacity is a target's word that its journal's spare pool is
// idle and short, so the step it answers cannot make progress: the sequence
// ends there, cleanly, rather than diverging or failing the run. The model
// keeps no byte ledger, so only the target can tell this from a pool that
// starves while room remains, and it answers this only for the pool's
// idle-and-short refusal.
var ErrStoppedAtCapacity = errors.New("model: stopped at capacity")

// tagOf returns the tag share i of a Target is attached under.
func tagOf(i int) journal.ShareTag { return journal.ShareTag(i + 1) }

// fileOf returns the ID of file i of a sequence.
func fileOf(i int) journal.FileID {
	var id [16]byte
	copy(id[:], fmt.Sprintf("model-file-%05d", i))
	return journal.NewFileID(id)
}

// crashSearchable is how many records of one file a crash step leaves
// uncertain at most.
//
// ponytail: a file with more is synced before the crash, so the search for
// what the crash left, which doubles with each record the bytes cannot
// decide, stays fast; a crash therefore never finds more than eight of one
// file's records in doubt. Raise it toward the model's own limit if a
// failure needs a crash over a longer unsynced run of one file.
const crashSearchable = 8

// remoteExtent is content an offload reported: what the remote tier holds,
// and what a fill brings back.
type remoteExtent struct {
	ext  journal.Extent
	ver  journal.Version
	data []byte
}

// Run runs one sequence against a target, applying every answer to the
// model and comparing the two after every step.
type Run struct {
	ctx context.Context
	tgt Target
	m   *Model
	s   stubs

	// dataPath fills from the step's own bytes instead of content an offload
	// reported: the sequences of the data path drive no offload.
	dataPath bool

	// asOf is, per file, the change versions of its last two reads, the last
	// first: what a fill and a stale fill are made as of.
	asOf [numFiles][2]journal.Version
	// idle counts the steps that did nothing.
	idle idle
	// skipped is whether the last Step did nothing.
	skipped bool

	// maxRestarts is the most restarts the run makes; zero is no limit.
	// restarts counts the crash and reopen steps that restarted the journal.
	// capHits counts the steps skipped because restarts reached maxRestarts.
	maxRestarts, restarts, capHits int

	// remote is, per file, what offloads of it reported.
	remote [numFiles][]remoteExtent

	// res is the one reservation the run holds, the last reserved, closed or
	// not: a call of it after its Close or its handle's, which a restart or a
	// forget of its share closes, is what the journal must refuse.
	res *heldReservation

	// synced are the marks of the last two syncs that returned any since the
	// last restart, the last first: what a marks_recorded step records.
	synced [2][]journal.SyncMark

	// armed is whether a fail_window step armed a window no loss has shown
	// the failure of yet, so the target's losses are read after each step. Only
	// a restart clears it: later steps read the losses of a window that has
	// failed already, and find none new.
	armed bool
	// torn is whether a torn_write step armed a write fault no write has
	// fired yet: a write then asks the target whether it did.
	torn bool
	// faulted is whether a fail_window or torn_write step armed a fault since
	// the last restart: only two failures in a row turn the journal
	// read-only, so the run asks the target about it only then.
	faulted bool
	// readOnlyBound caps how long a step waits for a read-only journal to
	// report every record it fails; zero is readOnlyWait.
	readOnlyBound time.Duration
	// lost is the highest sequence number of a loss event the run has taken
	// from the target.
	lost uint64

	// note is what the last step's read-back call answered, in counts.
	note string
}

// heldReservation is a reservation the run reserved: the model's record of
// it, the journal's and the share it was reserved through.
type heldReservation struct {
	m     *Reserved
	call  Reservation
	share int
}

// errStop ends an offload callback because the model found a divergence
// inside it, which the runner reports instead.
var errStop = errors.New("model: the step failed inside the offload callback")

// runSteps runs steps against tgt, a journal holding nothing, and compares it with
// a model after every step. It returns the number of steps that ran
// and the first error: one wrapping ErrDiverged when the journal did what the
// RFC does not allow, ErrMisuse when the sequence drove the model where it
// cannot follow, a stubError when a journal call it made is not written yet,
// or the target's own error.
//
// A sequence injects no storage fault but its crashes, the one window failure
// a fail_window step arms and the one write a torn_write step arms, so a Sync
// fails only to report that window, a loss is recorded only for it and a write
// fails only with the device's error: the model takes any other Sync error or
// write error as a divergence, and any other loss as one it has no rule for.
func runSteps(ctx context.Context, tgt Target, steps []Step) (int, error) {
	n, _, err := runCounting(ctx, tgt, steps)
	return n, err
}

// idle counts the steps of a sequence that did nothing.
type idle struct {
	// restarts are the crash and reopen steps that did nothing, because a
	// file's settled markers alone were more than a crash may leave in doubt.
	restarts int
	// fills are the fill steps that did nothing, because nothing was
	// offloaded yet, or what the fill chose was released or its removal
	// settled since.
	fills int
	// forgets are the forget steps the headroom refused.
	forgets int
	// reservations are the reservation write and close steps that found no
	// reservation ever reserved.
	reservations int
	// marks are the marks_recorded steps that found no sync to take marks
	// from.
	marks int
	// windows are the fail_window and torn_write steps that found no write to
	// arm behind.
	windows int
}

// runCounting is runSteps that also counts the steps that did nothing.
func runCounting(ctx context.Context, tgt Target, steps []Step) (ran int, n idle, err error) {
	return runMode(ctx, tgt, steps, false)
}

// runDataPath is runCounting in the data-path mode: each fill carries what
// its own step drew rather than what an offload reported, so a sequence with
// no offload in it still fills. Its target's views carry no index, or the
// comparison asks their journal for answers it does not give.
func runDataPath(ctx context.Context, tgt Target, steps []Step) (ran int, n idle, err error) {
	return runMode(ctx, tgt, steps, true)
}

// RunDataPath runs steps against tgt, as CheckDataPath does, and returns the
// run's error: nothing is shrunk, reported or written. A sweep asking only
// whether some bounded set of sequences holds one that diverges costs one run
// each, the divergence included, where the check would also shrink and re-run
// every sequence that fails; the caller that finds one runs CheckDataPath on
// it when it wants the shrunk sequence.
func RunDataPath(ctx context.Context, tgt Target, steps []Step) error {
	_, _, err := runDataPath(ctx, tgt, steps)
	return err
}

// LimitRestarts caps the crash and reopen steps that restart the journal at
// n: once n have, a further one restarts nothing, as an idle restart does, so
// the model and the journal stay in step and Skipped reports it. Zero, the
// default, is no limit.
func (r *Run) LimitRestarts(n int) { r.maxRestarts = n }

// RestartCapHits returns how many crash and reopen steps LimitRestarts
// skipped because the run had reached its restart cap.
func (r *Run) RestartCapHits() int { return r.capHits }

// StartRun starts a run of tgt against m. Step applies one step and Compare
// checks the model against the target's views; the caller validates steps.
func StartRun(ctx context.Context, tgt Target, m *Model, dataPath bool) *Run {
	return &Run{ctx: ctx, tgt: tgt, m: m, dataPath: dataPath}
}

func runMode(ctx context.Context, tgt Target, steps []Step, dataPath bool) (ran int, n idle, err error) {
	r := StartRun(ctx, tgt, New(), dataPath)
	defer func() { n = r.idle }()
	for i, s := range steps {
		if why := s.valid(); why != "" {
			return i, idle{}, fmt.Errorf("model: step %d %+v: %s: %w", i, s, why, ErrMisuse)
		}
		r.s = stubs{}
		err := r.Step(s)
		if errors.Is(err, ErrStoppedAtCapacity) {
			return i, idle{}, nil
		}
		if err == nil {
			err = r.Compare()
		}
		if err != nil && r.s.call != "" {
			err = stubError{r.s.call}
		}
		if err != nil {
			return i, idle{}, fmt.Errorf("step %d, %s: %w", i, fmtStep(s), err)
		}
	}
	return len(steps), idle{}, nil
}

// sync syncs file id through share i and applies the answer to the model.
// The marks it returns are ordered by stream, and the journal's SyncMarks
// names each stream marked, in the same segment synced through at least as
// far: it follows the marks Sync returns. A sync that returns marks is kept
// for a marks_recorded step until the next restart.
//
// ponytail: a mark in another segment than the figure's entry is accepted
// as the journal's own decision, so a sync whose figure lags across a
// segment roll goes unseen. Compare the two as the journal's markNewer does
// when a lagging figure is seen in the field.
func (r *Run) sync(i int, id journal.FileID) error {
	marks, err := r.share(i).Sync(r.ctx, id)
	// The window this sync failed is known from its losses, before its answer
	// is judged: the sync that reaches the armed fsync is the one that reports
	// the failure, and a file the window held but the call did not name is
	// reported by a later one.
	if mis := r.drain(); mis != nil {
		return mis
	}
	if err := r.m.Sync(tagOf(i), []journal.FileID{id}, err); err != nil {
		return err
	}
	if err != nil {
		r.note = "sync failed"
		// A failed sync returns no marks, since a mark would prove records the
		// sync lost, and moves nothing the run keeps of them.
		if len(marks) > 0 {
			return r.m.mismatch("sync", id, "failed with %v and returned marks %+v: a failure returns none, since a mark would prove records the sync lost", err, marks)
		}
		return nil
	}
	if len(marks) == 0 {
		return nil
	}
	for k := 1; k < len(marks); k++ {
		if marks[k].Stream <= marks[k-1].Stream {
			return r.m.mismatch("sync", id, "returned marks %+v, not in order of stream, one per stream", marks)
		}
	}
	held := r.tgt.SyncMarks()
	for _, mk := range marks {
		at := slices.IndexFunc(held, func(h journal.SyncMark) bool { return h.Stream == mk.Stream })
		if at < 0 || held[at].Segment == mk.Segment && held[at].Through < mk.Through {
			return r.m.mismatch("sync marks", id, "after a sync that returned %+v, SyncMarks is %+v: want an entry for the stream, synced through at least as far in the same segment", mk, held)
		}
	}
	r.synced = [2][]journal.SyncMark{marks, r.synced[0]}
	return nil
}

// write writes p at off of file id through h and applies the answer to the
// model: a write the armed fault tore is the tear's to decide.
func (r *Run) write(h Handle, tag journal.ShareTag, id journal.FileID, off int64, p []byte, mtime int64) error {
	before := r.m.Issued().Counter
	v, err := h.WriteAt(r.ctx, id, off, p, mtime)
	if errors.Is(err, ErrStoppedAtCapacity) {
		return err
	}
	if mis := r.spent(); mis != nil {
		return mis
	}
	if r.torn && r.tgt.WriteFaulted() {
		r.torn = false
		// A tear keeping the whole call's bytes leaves the write whole and
		// reported done, which the write's own rules decide.
		if err != nil {
			r.note = "torn"
			// The torn attempt drew the highest version issued, which
			// WriteTorn records; each the call drew below it belongs to an
			// attempt refused before the tear.
			r.refused(tag, id, off, p, mtime, before, r.m.Issued().Counter)
			return r.m.WriteTorn(tag, id, off, p, mtime, err)
		}
	}
	// Each version the call drew below its own, or below the counter a refused
	// call left, belongs to an attempt the target retried; the target's
	// at-most-one-spend check has rejected any single attempt that drew more.
	spentTo := r.m.Issued().Counter + 1
	if err == nil {
		spentTo = v.Counter
	}
	r.refused(tag, id, off, p, mtime, before, spentTo)
	return r.m.WriteAt(tag, id, off, p, mtime, v, err)
}

// refused applies to the model, as refused attempts of the write, each version
// above before and below to: the call draws one version per attempt and
// nothing draws between its steps, so each such version is an attempt the
// target retried.
func (r *Run) refused(tag journal.ShareTag, id journal.FileID, off int64, p []byte, mtime int64, before, to uint64) {
	for c := before + 1; c < to; c++ {
		r.m.WriteRefused(tag, id, off, p, mtime, version{Counter: c})
	}
}

// spent hands the model the versions the target's retried attempts spent, so
// a call's answer is judged against the counter where the journal holds it.
// A step takes them before it runs, for the calls of earlier steps, and each
// call the target retries that draws a version takes them again before the
// model judges its answer.
func (r *Run) spent() error { return r.m.Spent(r.tgt.Spent()) }

// share returns the handle of share i, reporting its stubs to the step.
func (r *Run) share(i int) Handle { return stubHandle{r.tgt.Share(i), &r.s} }

// fmtStep prints a step as its corpus line.
func fmtStep(s Step) string {
	return strings.TrimSuffix(string(formatCorpus([]Step{s})), "\n")
}

// Compare checks the model against each share's view.
func (r *Run) Compare() error {
	for i := range numShares {
		if err := r.m.Compare(r.ctx, tagOf(i), wrapView(r.tgt.View(i), &r.s)); err != nil {
			return err
		}
	}
	return nil
}

// payload returns the bytes a write step writes.
func payload(s Step) []byte {
	p := make([]byte, s.Len)
	for i := range p {
		p[i] = s.Byte + byte(i)
	}
	return p
}

// Issued returns the highest version the journal's counter stands at, as the
// model has it: what a mark relative to the run is taken above.
func (r *Run) Issued() journal.Version { return r.m.Issued() }

// Note returns what the last Step's read-back call answered, as counts such as
// "changes=3", "torn" for a write the armed fault tore and "sync failed" for a
// Sync that returned an error, or "" for a step that reads nothing back.
func (r *Run) Note() string { return r.note }

// Skipped reports whether the last Step did nothing: a fill below a release,
// a crash or reopen a file's settled markers made too large to search, or a
// forget the headroom refused. A trace that shows such a step as done would
// describe a crash that never happened.
func (r *Run) Skipped() bool { return r.skipped }

// Step applies one step to the target and the model.
func (r *Run) Step(s Step) error {
	before := r.idle
	r.note = ""
	if err := r.spent(); err != nil {
		return err
	}
	err := r.step(s)
	if err == nil {
		err = r.settleReadOnly()
	}
	if err == nil {
		err = r.drain()
	}
	r.skipped = r.idle != before
	return err
}

// readOnlyWait is how long a step waits, by default, for a read-only journal
// to report every record it fails: far above the microseconds the passes take,
// so only a record whose loss never comes reaches it.
const readOnlyWait = 5 * time.Second

// settleReadOnly waits, once the journal is read-only, until it has failed
// and reported every record its streams had not synced, applying each loss
// as it comes. A read-only journal fails each stream's unsynced records on
// that stream's worker, after the call that met the failure returned, and
// drops each from the index before it publishes the loss (RFC 1 sections 3.8
// and 5.4), so a read in between shows bytes gone that no loss explains yet.
// The wait ends when no index entry lies past its segment's synced point and
// every byte the model holds of an unsynced record is still in the index; a
// record whose loss never comes fails the step, named.
//
// The bound is the assertion: no event says the last loss is published, so
// the condition is polled, and its expiry is the failure.
func (r *Run) settleReadOnly() error {
	if !r.faulted {
		return nil
	}
	ro, pieces := r.tgt.ReadOnly()
	if !ro {
		return nil
	}
	// A read-only journal reports losses for every stream from now on, and
	// its offload reports mark in memory alone.
	r.armed = true
	r.m.readOnly = true
	r.m.marksUnrecorded = true
	bound := cmp.Or(r.readOnlyBound, readOnlyWait)
	deadline := time.Now().Add(bound)
	for {
		if mis := r.drain(); mis != nil {
			return mis
		}
		owed := r.m.readOnlyOwed(pieces)
		if owed == "" {
			return nil
		}
		if !time.Now().Before(deadline) {
			return r.m.mismatch("read-only", journal.FileID{}, "%s, %v after the journal turned read-only: a read-only journal fails every record no sync covered and reports each lost", owed, bound)
		}
		time.Sleep(time.Millisecond)
		_, pieces = r.tgt.ReadOnly()
	}
}

// drain takes the losses the target reported since the last step and applies
// them to the model, from the sync that reached its segment's fsync: the fsync
// that seals the segment when a write rolls it passes, so no write fails a
// window. It reads them only while a window is armed, since no other step
// loses a record the model has not decided already: a DropOlder's superseded
// losses are the drop its own step applied, published once their records
// sync — at a later step's sync, a window's among them — so the drain passes
// over them.
func (r *Run) drain() error {
	if !r.armed {
		return nil
	}
	events := r.tgt.Losses()
	slices.SortFunc(events, func(a, b journal.LossEvent) int { return cmp.Compare(a.SeqNum, b.SeqNum) })
	for _, ev := range events {
		if ev.SeqNum <= r.lost {
			continue
		}
		r.lost = ev.SeqNum
		if ev.AtOpen || ev.Reason == journal.LossSuperseded {
			continue
		}
		if err := r.m.Lose(ev); err != nil {
			return err
		}
	}
	return nil
}

func (r *Run) step(s Step) error {
	ctx, m := r.ctx, r.m
	h, tag, id := r.share(s.Share), tagOf(s.Share), fileOf(s.File)

	switch s.Op {
	case OpWrite:
		return r.write(h, tag, id, s.Off, payload(s), int64(s.Byte))

	case OpTornWrite:
		// decision: arming with no write held does nothing, as a window's
		// arm does: there is no segment to name.
		if !r.tgt.FailWrite(int(s.Off)) {
			r.idle.windows++
			return nil
		}
		r.torn, r.faulted = true, true
		return nil

	case OpAdvance:
		// decision: the advance claims no durability. The timer's sync may
		// make records durable that no Sync covered, and the model already
		// allows each unsynced record to survive a crash or to be lost, which
		// the comparison after the crash narrows by what the journal serves,
		// so the model decides nothing here. The sync's marks reach the
		// caller only through SyncMarks, which the run reads against the marks
		// of its own Syncs as held at least as far, and the run records only
		// the marks a Sync answered. Require the timer's records durable once
		// the marks of SyncMarks are mapped to the records they cover.
		r.tgt.Advance(int(s.Off))
		return nil

	case OpSync:
		return r.sync(s.Share, id)

	case OpFailWindow:
		// decision: arming with no write held does nothing, whatever the
		// journal would do, so a sequence the fuzzer or the shrinker builds
		// can never ask for an arm that has no segment to name. Overturned
		// by a journal that can fail a window no write opened.
		if !r.tgt.FailWindow() {
			r.idle.windows++
			return nil
		}
		r.armed, r.faulted = true, true
		return nil

	case OpMarksRecorded:
		var marks []journal.SyncMark
		switch s.Pick % 3 {
		case 1:
			marks = r.synced[0]
		case 2:
			marks = r.synced[1]
		}
		if s.Pick%3 != 0 && len(marks) == 0 {
			r.idle.marks++
			return nil
		}
		r.tgt.RecordMarks(marks)
		return nil

	case OpRead:
		_, _, _, asOf, err := h.ReadAt(ctx, id, s.Off, make([]byte, max(s.Len, 1)))
		if err := r.readRefusal("read", tag, id, err); err != nil {
			return err
		}
		if err == nil {
			r.asOf[s.File] = [2]journal.Version{asOf, r.asOf[s.File][0]}
		}
		// What the read returned is checked by the comparison after the step.
		return nil

	case OpFill, OpStaleFill:
		if r.dataPath {
			return r.dataPathFill(s)
		}
		file, ok := r.fillFile(s)
		if !ok {
			r.idle.fills++
			return nil
		}
		if file != s.File {
			other := s.Share != s.File%numShares
			s.File, s.Share = file, file%numShares
			if other {
				s.Share = 1 - s.Share
			}
			h, tag, id = r.share(s.Share), tagOf(s.Share), fileOf(s.File)
		}
		rs := r.remote[s.File]
		x := rs[int(s.Pick)%len(rs)]
		if droppableAbove(m.files[id], x.ext, x.ver) != nil {
			// A caller never fills content older than a release, a DropOlder cut
			// or a settled removal, so the model does not decide it.
			r.idle.fills++
			return nil
		}
		asOf := r.asOf[s.File][0]
		if s.Op == OpStaleFill {
			asOf = r.asOf[s.File][1]
		}
		err := h.Fill(ctx, id, x.ext.Off, x.data, asOf, x.ver)
		return m.Fill(tag, id, x.ext.Off, x.data, asOf, x.ver, err)

	case OpOffload:
		return r.offload(s, h)

	case OpRelease:
		e := journal.Extent{Off: s.Off, Len: max(s.Len, 1)}
		if rs := r.remote[s.File]; len(rs) > 0 {
			e = rs[int(s.Pick)%len(rs)].ext
		}
		return m.Release(tag, id, []journal.Extent{e}, h.Release(ctx, id, []journal.Extent{e}))

	case OpTruncate:
		v, err := h.Truncate(ctx, id, s.Off)
		if mis := r.spent(); mis != nil {
			return mis
		}
		return m.Truncate(tag, id, s.Off, v, err)

	case OpDeallocate:
		e := journal.Extent{Off: s.Off, Len: s.Len}
		v, err := h.Deallocate(ctx, id, e)
		if mis := r.spent(); mis != nil {
			return mis
		}
		return m.Deallocate(tag, id, e, v, err)

	case OpClone:
		// The step names the destination range. The journal keeps the rest of
		// the spec for a restart and reads no source, so the source is another
		// file of the sequence, and the source offset and the version the
		// clone is as of are derived from the step: nonzero and varying, so a
		// journal that drops or zeroes either shows in the marker Compare
		// reads. Both are legal for every step: the shape rules refuse only a
		// negative or overflowing SrcOff and an AsOf with an epoch.
		spec := journal.CloneSpec{
			Src: fileOf((s.File + 1) % numFiles), SrcOff: s.Len, DstOff: s.Off, Len: s.Len,
			AsOf: journal.Version{Counter: uint64(s.Off) + 1},
		}
		v, err := h.CloneTarget(ctx, id, spec)
		return m.CloneTarget(tag, id, spec, v, err)

	case OpDelete:
		v, err := h.Delete(ctx, id)
		if mis := r.spent(); mis != nil {
			return mis
		}
		return m.Delete(tag, id, v, err)

	case OpSettle:
		v := scaled(m.maxSeen, s.Pick)
		h.Settle(id, v)
		return m.Settle(tag, id, v)

	case OpSince, OpExtents, OpFiles, OpDirtyFiles:
		return r.readBack(s)

	case OpDropOlder:
		e := journal.Extent{Off: s.Off, Len: max(s.Len, 1)}
		below := scaled(m.maxSeen, s.Pick)
		err := h.DropOlder(ctx, id, e, below)
		return m.DropOlder(tag, id, e, below, err)

	case OpReconciled:
		err := r.tgt.Reconciled(ctx)
		r.s.seen("Reconciled", err)
		return m.Reconciled(err)

	case OpRepack:
		err := r.tgt.Repack(ctx)
		r.s.seen("Repack", err)
		// A pass that re-appends a record is refused once the journal is
		// read-only. Which records a pass moves is the journal's to see, not
		// the caller's, so the model requires no refusal.
		if m.refusedReadOnly(err) {
			return nil
		}
		// decision: a pass may also answer with the stream's stop itself, as
		// reclaim's abandoned unit wraps it, when the sync of its own copies is
		// the failure that stops a stream and so turns the journal read-only:
		// the pass loses its progress and itself changes nothing a reader sees. The
		// stop is the entry, so the journal is read-only from then on, as on a
		// refusal — except a stop whose cause chains fs.ErrClosed, the
		// journal's own closing, which enters no read-only state and so enters
		// none here. Overturned if a pass can answer the stop of a journal
		// that is not read-only, which is that closing cause alone.
		if errors.Is(err, segment.ErrStreamStopped) && !errors.Is(err, fs.ErrClosed) {
			m.readOnly = true
			m.marksUnrecorded = true
			return nil
		}
		if err != nil {
			return m.mismatch("repack", journal.FileID{}, "returned %v", err)
		}
		return nil

	case OpCrash, OpReopen:
		return r.restart(s)

	case OpReserve:
		return r.reserve(s, h, tag)

	case OpReservationWrite:
		if r.res == nil {
			r.idle.reservations++
			return nil
		}
		p := payload(s)
		v, err := r.res.call.WriteAt(ctx, id, s.Off, p, int64(s.Byte))
		if mis := r.spent(); mis != nil {
			return mis
		}
		r.m.ReservationSpent(r.res.m, r.tgt.ReservationSpent())
		return m.ReservationWrite(r.res.m, id, s.Off, p, int64(s.Byte), v, err)

	case OpReservationClose:
		if r.res == nil {
			r.idle.reservations++
			return nil
		}
		err := r.res.call.Close()
		return m.ReservationClose(r.res.m, err)

	case OpDraw:
		v, err := r.tgt.Draw()
		r.s.seen("Draw", err)
		if err := m.Draw(v, err); err != nil {
			return err
		}
		// The counter the model follows is the one NextVersion reads: the
		// version a draw would issue next, whether or not the limit allows it.
		if got, want := r.tgt.NextVersion(), (journal.Version{Counter: m.Issued().Counter + 1}); got != want {
			return m.mismatch("next version", journal.FileID{}, "returned %v after a draw, want %v: one above the highest version issued", got, want)
		}
		return nil

	case OpSetVersionLimit:
		mark := journal.Version{Counter: r.Issued().Counter + uint64(s.Off)}
		err := r.tgt.SetVersionLimit(mark)
		r.s.seen("SetVersionLimit", err)
		return m.SetVersionLimit(mark, err)

	case OpForget:
		err := r.tgt.Forget(ctx, s.Share)
		r.s.seen("Forget", err)
		// The handle closes first, and with it the reservation through it,
		// whether or not the forget goes on.
		if r.res != nil && r.res.share == s.Share {
			r.res.m.Lose()
		}
		var ns *journal.NoSpaceError
		if errors.As(err, &ns) {
			// The headroom is spent: the tag stays whole, as the journal says.
			r.idle.forgets++
			return nil
		}
		// A forget appends its record, so the journal refuses it as
		// read-only, and the tag stays whole. A tag with no file, no record
		// byte in any segment and no deferred loss appends none and is
		// answered nil; whether a segment still carries the tag's records is
		// the journal's to see, not the caller's, so the model requires no
		// refusal.
		if m.refusedReadOnly(err) {
			return nil
		}
		if err != nil {
			return m.mismatch("forget", journal.FileID{}, "returned %v", err)
		}
		for _, f := range m.Forget(tag) {
			for i := range numFiles {
				if fileOf(i) == f {
					r.remote[i], r.asOf[i] = nil, [2]journal.Version{}
				}
			}
		}
		return nil
	}
	return fmt.Errorf("model: no operation %v: %w", s.Op, ErrMisuse)
}

// reserve closes the reservation the run holds, as one open at a time keeps
// the sequences small, and reserves s.Off record bytes for s.Len writes
// through h. The close is a step of its own to the model: a reservation a
// restart dropped answers it ErrClosed.
func (r *Run) reserve(s Step, h Handle, tag journal.ShareTag) error {
	if r.res != nil {
		err := r.res.call.Close()
		if err := r.m.ReservationClose(r.res.m, err); err != nil {
			return err
		}
	}
	call, err := h.Reserve(s.Off, int(s.Len))
	if mis := r.spent(); mis != nil {
		return mis
	}
	res, mis := r.m.Reserve(tag, s.Off, int(s.Len), err)
	if mis != nil || res == nil {
		return mis
	}
	r.res = &heldReservation{m: res, call: call, share: s.Share}
	return nil
}

// dataPathFill fills what its own step draws: the extent [s.Off, s.Off+s.Len)
// of its step's file, the bytes payload(s) makes, as of the change version
// the last read of the file reported — the read before it, for a stale fill
// — at a version the step's pick scales down from the highest one already
// issued, standing in for the version of the ref the bytes were fetched
// from, as the caller of the data path makes a fill from the bytes it
// fetched. No offload reports content back, so the step's own extent and
// bytes are all a fill has to go on, and it idles only when the version it
// drew falls below a release or a settled removal over the extent, which
// the model does not decide.
//
// decision: a data-path fill carries an already-issued version, standing in
// for the ref's version a real caller fetches: a fill carries the version of
// the ref it was fetched from, never a freshly-minted one, and the journal's
// version counter rightly does not advance past a fill's record — the two
// would collide, the counter issuing again a version already on disk. The
// pick scales that version down, so a fill also runs below a later write or
// removal, where equal-or-older-version precedence shows — including the
// zero version before any write, which the journal accepts. A fill below a
// release or settled removal over its bytes stays out: the model does not
// decide it. A fill above every issued version is out of the run too;
// overturn this if the journal ever refuses or counts a fabricated fill
// version.
func (r *Run) dataPathFill(s Step) error {
	ctx, m := r.ctx, r.m
	h, tag, id := r.share(s.Share), tagOf(s.Share), fileOf(s.File)
	asOf := r.asOf[s.File][0]
	if s.Op == OpStaleFill {
		asOf = r.asOf[s.File][1]
	}
	v := scaled(m.maxSeen, s.Pick)
	p := payload(s)
	if droppableAbove(m.files[id], extent{Off: s.Off, Len: int64(len(p))}, v) != nil {
		// A caller never fills content older than a release, a DropOlder cut
		// or a settled removal, so the model does not decide it.
		r.idle.fills++
		return nil
	}
	err := h.Fill(ctx, id, s.Off, p, asOf, v)
	return m.Fill(tag, id, s.Off, p, asOf, v, err)
}

// fillFile returns the file a fill step fills: its own, or, when nothing
// was offloaded from it, the first file after it that something was
// offloaded from. A fill drawn before its file's first offload therefore
// still fills.
func (r *Run) fillFile(s Step) (int, bool) {
	for i := range numFiles {
		if f := (s.File + i) % numFiles; len(r.remote[f]) > 0 {
			return f, true
		}
	}
	return 0, false
}

// readRefusal checks a read's error: a read through the share holding the
// file, or of a file no share holds, is never refused, and one through
// another share is refused with ErrOtherShare while that share holds the
// file, as every call naming it is, and may be once it holds nothing.
func (r *Run) readRefusal(op string, tag journal.ShareTag, id journal.FileID, err error) error {
	f := r.m.files[id]
	other := f != nil && f.tag != tag
	switch {
	case cancelled(err):
		return nil
	case other && errors.Is(err, journal.ErrOtherShare):
		return nil
	case err != nil:
		return r.m.mismatch(op, id, "returned %v", err)
	case other && f.holdsAnything():
		return r.m.mismatch(op, id, "%s through share %d a file share %d holds", op, tag, f.tag)
	}
	return nil
}

// offload offloads the file through every version seen, with the limit and
// widen the step chooses. Inside the callback
// it checks the offer, writes to the file when the step asks for a write
// during the offer, and reports what the step's pick chooses; what was
// reported goes to the remote tier.
func (r *Run) offload(s Step, h Handle) error {
	ctx, m := r.ctx, r.m
	tag, id := tagOf(s.Share), fileOf(s.File)
	through := m.maxSeen
	limit, widen := s.offer()

	var stepErr error
	fail := func(err error) error {
		stepErr = err
		return errStop
	}
	callback := func(ctx context.Context, o journal.Offer, report func([]journal.Extent) error) error {
		if err := m.Offer(tag, id, through, limit, widen, o); err != nil {
			return fail(err)
		}
		if s.Pick&1 != 0 && s.Len > 0 {
			if err := r.write(h, tag, id, s.Off, payload(s), int64(s.Byte)); err != nil {
				return fail(err)
			}
		}

		var reported []journal.Extent
		switch (s.Pick >> 1) % 4 {
		case 0: // everything offered
			for _, d := range o.Dirty {
				reported = append(reported, d.Extent)
			}
		case 1: // nothing: the callback never reports
			return nil
		case 2: // every other extent, and the first half of the first
			for i, d := range o.Dirty {
				switch {
				case i == 0 && d.Extent.Len > 1:
					reported = append(reported, journal.Extent{Off: d.Extent.Off, Len: d.Extent.Len / 2})
				case i%2 == 0:
					reported = append(reported, d.Extent)
				}
			}
		case 3: // an extent that was not offered
			reported = []journal.Extent{notOffered(o)}
		}
		if err := m.Report(tag, id, reported, report(reported)); err != nil {
			return fail(err)
		}
		for _, d := range o.Dirty {
			for _, e := range reported {
				x, ok := intersect(d.Extent, e)
				if !ok {
					continue
				}
				data := make([]byte, x.Len)
				if _, err := o.Offered.ReadAt(data, x.Off); err != nil {
					return fail(m.mismatch("offer", id, "reading offered %v: %v", x, err))
				}
				r.remote[s.File] = append(r.remote[s.File], remoteExtent{ext: x, ver: d.Version, data: data})
			}
		}
		return nil
	}

	err := h.Offload(ctx, id, through, limit, widen, callback)
	if stepErr != nil {
		return stepErr
	}
	return m.EndOffer(tag, id, through, nil, err)
}

// notOffered returns a one-byte extent that no extent of o covers.
func notOffered(o journal.Offer) journal.Extent {
	at := int64(0)
	for _, d := range o.Dirty {
		if d.Extent.Off > at {
			break
		}
		at = max(at, end(d.Extent))
	}
	return journal.Extent{Off: at, Len: 1}
}

// restart crashes the journal or reopens it cleanly. A clean close promises
// nothing about durability, so both leave every unsynced record of the model
// uncertain, and the comparison after the step finds what the journal kept.
// Every file with more uncertain records than the search takes is synced
// first.
//
// decision: when syncing is not enough, because a file's settled markers
// alone are too many, the step does nothing rather than fail, so the sequence
// stays valid for shrinking. Only a crash resolves settled markers, so from
// then on every crash and reopen of the sequence is skipped. Each skip is
// counted, and Check logs the count, so a sequence that lost its crashes this
// way shows it; draw fewer removals per file if that count is often above
// zero.
func (r *Run) restart(s Step) error {
	m := r.m
	for _, id := range sortedIDs(m) {
		f := m.files[id]
		if uncertainAt(f) <= crashSearchable {
			continue
		}
		i := int(f.tag) - 1
		if err := r.sync(i, id); err != nil {
			return err
		}
		if uncertainAt(f) > crashSearchable {
			r.idle.restarts++
			return nil
		}
	}

	if r.maxRestarts > 0 && r.restarts >= r.maxRestarts {
		r.idle.restarts++
		r.capHits++
		return nil
	}
	r.restarts++

	kind, arg := CrashLost, uint64(0)
	if s.Op == OpCrash {
		kind, arg = s.crash()
	}
	if err := m.CrashOf(kind); err != nil {
		return err
	}
	var err error
	if s.Op == OpCrash {
		err = r.tgt.Crash(kind, arg)
	} else {
		err = r.tgt.Reopen()
	}
	var reopen ReopenError
	switch {
	case errors.As(err, &reopen):
		r.s.seen("Open", reopen.Err)
		return m.mismatch(s.Op.String(), journal.FileID{}, "the journal did not open again: %v", reopen.Err)
	case err != nil:
		return fmt.Errorf("model: %s: %w", s.Op, err)
	}
	// A restart disarms the window and starts the journal's loss events over:
	// the ones it holds now were found at open, and are none of the run's.
	// It also clears the marks a Sync returned before it: a pre-restart mark
	// may name a segment that was retired and whose id a fresh segment has
	// since taken.
	//
	// decision: a mark returned before a restart is not recordable after it:
	// its proof is in-process (RFC 1 §3.1), and the segment ids a new open
	// issues exceed only the marks handed to Open and those on disk (RFC 28
	// §3.3), so its segment's id can be reissued. Withdraw if a mark carries
	// proof the reopened journal can still check.
	r.armed, r.torn, r.faulted, r.lost = false, false, false, 0
	r.synced = [2][]journal.SyncMark{}
	for _, ev := range r.tgt.Losses() {
		r.lost = max(r.lost, ev.SeqNum)
	}
	return m.Reopen(r.tgt.Floor())
}

// sortedIDs returns the files of m in ID order, so what is done to each never
// depends on the order of a map.
func sortedIDs(m *Model) []journal.FileID {
	return slices.SortedFunc(maps.Keys(m.files), func(a, b journal.FileID) int {
		x, y := a.Bytes(), b.Bytes()
		return slices.Compare(x[:], y[:])
	})
}

// uncertainAt counts what a crash now would leave uncertain in f.
func uncertainAt(f *file) int {
	n := 0
	for _, r := range f.recs {
		// A dropped record and an unrecorded cut never become durable, and a
		// crash deletes them, so they leave nothing uncertain.
		if !r.dropped && !r.unrecorded && (!r.durable || crashMayDropMarker(r)) {
			n++
		}
	}
	return n
}
