package segment

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// Reason is what the caller says a retirement is for, and the executor holds
// it to the segment's state: wrong pairs are refused ErrWrongReason before
// anything is touched.
type Reason uint8

const (
	// NotHeld is a sealed segment the caller found not held: its leaving
	// records are durable, the caller's word (R44). Sealed only.
	NotHeld Reason = iota + 1
	// ReasonEnded is a segment a failed append or sync ended, or a failed
	// Make's leftover, whose window the caller resolved and whose synced
	// records repack carried forward. Ended only. It is spelled ReasonEnded
	// because the ledger's own Ended names the segment's state and the two
	// share this package.
	ReasonEnded
)

// ErrWrongReason is the refusal of a retirement whose reason does not match
// the segment's state the ledger answered: a NotHeld of a segment that is not
// Sealed, a ReasonEnded of a segment that is not Ended. The claim the
// executor took is released before the refusal returns, so the right reason
// finds the segment free.
var ErrWrongReason = errors.New("segment: retirement reason does not match the segment's state")

// Retirement is what one retirement did.
type Retirement struct {
	// ID is the segment retired.
	ID core.SegmentID
	// Recycled is true when the segment became a spare under Fresh rather
	// than leaving the journal by an unlink.
	Recycled bool
	// Fresh is the spare's id when Recycled, zero otherwise.
	Fresh core.SegmentID
	// Freed is the bytes the retirement added to freed_bytes: the segment's
	// accounted size after an unlink has happened, the cap after a recycle
	// has completed — a recycle returns the cap to the spare pool.
	Freed int64
	// Durable reports whether the directory sync after the unlink or the
	// rename returned nil. False means the removal may not have reached the
	// directory: no later sync makes it durable in this process (RFC 1
	// §5.1), the retirement is still done, and the next open's scan settles
	// the file.
	Durable bool
}

// RetireCounters is the executor's counters, read without a walk and
// maintained at each event that moves one.
type RetireCounters struct {
	// FreedBytes is the storage actually returned by retiring segments: to
	// the filesystem by an unlink, or to the spare pool by a recycle.
	FreedBytes uint64
	// UnlinkFailures is the failed attempts to remove a retiring segment's
	// names, one per retirement pass that fails with anything but absence:
	// each leaves the segment in the set, its bytes still counted, for the
	// next pass to retry.
	UnlinkFailures uint64
}

// RetirerConfig gathers the constructor's dependencies. Pool, ReadOnly and
// Retired may be nil — no pool means every retirement unlinks, no check means
// the directory is writable, no hook means nothing is told — the rest are a
// caller bug NewRetirer panics on.
type RetirerConfig struct {
	// Set is the ledger the retirement claims through and unlinks in.
	Set *Set
	// Cache is the descriptor cache whose Close drains the readers.
	Cache *Descriptors
	// Pool takes a recycled spare into the class its reservation chose.
	// Nil: never recycle, every retirement unlinks.
	Pool *Pool
	// Maker is the id allocator the recycle draws its fresh id from, over
	// the same FS.
	Maker *Maker
	// FS is the journal's directory.
	FS storage.FS
	// ReadOnly is the read-only check: called before anything is touched,
	// a non-nil error refuses the retirement wrapped, whole. Nil means
	// writable.
	ReadOnly func() error
	// Retired is the retired-segment hook: called once per completed
	// retirement, with the retired segment's id (the old id for a recycle,
	// never the fresh one), after the segment has left the set — for an
	// unlink, whether or not its directory sync then succeeds; a recycle's
	// own sync comes earlier and has already returned by then. Nil does
	// nothing. It is called holding no lock of the executor's, from the
	// caller of Retire or from the worker goroutine, so for different
	// segments at the same time (only ClaimRetirement serialises, and only per
	// segment): it must be safe for concurrent calls.
	Retired func(id core.SegmentID)
	// Durable is the durable-retirement signal: called once per retirement
	// whose directory sync returned nil. Nil means no signal. Like Retired it
	// can run from a Retire caller and from the worker at once, for different
	// segments, so it must be safe for concurrent calls.
	Durable func(Retirement)
	// Undurable is called once per unlink whose directory sync failed, the
	// retirements the durable signal never names, so a caller waiting on a
	// retirement another path runs learns it ended without one. Nil means no
	// call; the same concurrency rule as Durable's holds.
	Undurable func(Retirement)
	// QueuedGate is consulted by every queued retirement attempt while it
	// holds the segment's claim, after the reason check and before any
	// storage moves: a nil answer proceeds, ErrHeld refuses the attempt as a
	// segment held again (the queue drops it back to the worker), and any
	// other error refuses it for a later retry. Nil skips the check.
	QueuedGate func(id core.SegmentID) error
	// OwnedGate is consulted by every owned direct retirement attempt while
	// it holds the segment's claim, after the reason check and before any
	// storage moves: it re-walks the segment's current identity classes and
	// Held under the claim, answering ErrClassInFlight or ErrHeld to refuse
	// the attempt. Nil skips the check.
	OwnedGate func(id core.SegmentID) error
	// Failed is called once per queued retirement attempt, and per owned
	// direct attempt that lost storage, that took its claim and then
	// answered an error without completing, before its claim is released,
	// with whether any storage was removed or renamed before the failure:
	// the tracker marks the segment failed so its class marks stay for a
	// retry, and a caller waiting on the segment learns an attempt that lost
	// storage failed. Nil means no call; the same concurrency rule as
	// Durable's holds.
	Failed func(id core.SegmentID, moved bool)
	// Log is the executor's logger; nil keeps it silent.
	Log *slog.Logger
}

// Retirer is the retirement executor: unlink or recycle, decided at the
// retirement itself, plus the queue a background worker drains. Retire runs
// one retirement now; Enqueue hands the worker one; Stop joins it.
//
// decision: the executor's own state — the queue with its reasons, the set of
// queued ids, the subset of them a recycle would take, the freed counter and
// the extra names a failed recycle left — sits under a leaf mutex, outside
// the six lock domains, as D13 asks of every piece of mutable state this epic
// adds: no I/O under the mutex, no lock acquired while it is held, and never
// held across a Set, Pool, Descriptors or storage call. Withdrawn the day a
// recorder of the domains' order finds the mutex held across one of those.
type Retirer struct {
	cfg RetirerConfig
	log *slog.Logger

	// decision: mu is a leaf mutex outside the six lock domains; the type's
	// decision gives why nothing is held across it.
	mu      sync.Mutex
	freedB  atomic.Uint64 // freed_bytes; an atomic, moved and read without mu
	unlinkF atomic.Uint64 // unlink_failures; an atomic, moved and read without mu
	queue   []core.SegmentID
	reasons []Reason
	queued  map[core.SegmentID]struct{}
	// full is the queued ids whose retirement is a recycle candidate: not
	// held and sealed full, with a pool to take the spare. Its length is the
	// count the pool's refill asks, kept at each enqueue and drop so no
	// question walks the queue; guarded by mu.
	full map[core.SegmentID]struct{}
	// claimBlocked is the ids of full whose last retirement was refused
	// because another path holds the segment's claim, a repack's among them:
	// such a retirement waits for that holder, so a spare wait that parked
	// behind it would wait on a holder that may itself be waiting on the
	// spare. A subset of full, cleared when the retirement is tried again or
	// the id leaves the queue; guarded by mu.
	claimBlocked map[core.SegmentID]struct{}
	started      bool
	// extra holds the names a recycle's failed rename may have put the file
	// under beside the segment's own, keyed by the segment id: the retry's
	// unlink removes them together with the segment name.
	extra map[core.SegmentID][]string

	kick       chan struct{}
	done       chan struct{}
	stop       sync.Once
	wg         sync.WaitGroup
	retryEvery time.Duration // the ticker of the retry pass; a test shortens it
	// passHook is the instance's test hook, run by the worker at the end of
	// every pass; nil in production.
	passHook func()
	// retireHook runs inside Retire after the read-only check, immediately
	// before the ledger's claim: where a test takes the claim a racing
	// retirement would. Nil in production.
	retireHook func(core.SegmentID, Reason)
	// beforeAnswer runs once a retirement has taken the segment out of the
	// set and before it reports the directory sync to Durable or Undurable.
	// Nil in production.
	beforeAnswer atomic.Pointer[func(core.SegmentID)]
}

// NewRetirer returns the executor over c's dependencies. A nil Set, Cache,
// Maker or FS is a caller bug and panics, as NewPool panics on its own; a nil
// Pool, ReadOnly or Retired is a configuration the comment on RetirerConfig
// names.
func NewRetirer(c RetirerConfig) *Retirer {
	if c.Set == nil {
		panic("segment: a retirer needs its ledger")
	}
	if c.Cache == nil {
		panic("segment: a retirer needs its descriptor cache")
	}
	if c.Maker == nil {
		panic("segment: a retirer needs its Maker")
	}
	if c.FS == nil {
		panic("segment: a retirer needs its storage")
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	r := &Retirer{
		cfg:          c,
		log:          c.Log,
		queued:       make(map[core.SegmentID]struct{}),
		full:         make(map[core.SegmentID]struct{}),
		claimBlocked: make(map[core.SegmentID]struct{}),
		extra:        make(map[core.SegmentID][]string),
		kick:         make(chan struct{}, 1),
		done:         make(chan struct{}),
		retryEvery:   time.Second,
	}
	if c.Pool != nil {
		c.Pool.attachRetirer(r)
	}
	return r
}

// Retire runs one retirement now: the unlink or the recycle of the segment id
// stands for, under the reason named. The refusals are the ledger's own
// (ErrNotInSet, ErrWrongState, ErrClaimed, ErrWrongReason), the wrapped
// read-only refusal, or the wrapped error of a storage step that failed with
// the segment still unretired — a failed step leaves the segment in the set,
// accounted, its claim released, for a retry through the queue. A recycle
// that fails at a step and falls back to an unlink that succeeds is a
// completed retirement, not an error: it returns nil with Recycled false and
// names the failed step at Warn.
//
// The order of the steps is RFC 28 §2.2's and RFC 1 §8.5's: the read-only
// check first, nothing touched before it passes; the ledger's claim, which
// serialises two retirements of one segment; Close(id), which drains the
// readers and closes the descriptors before any storage moves; the one
// filesystem call — the unlink or the rename — then the rest. An unlink's
// directory sync runs next, so the ledger's retire, the freed count and the
// retired-segment hook with the segment's id land only once the removal is
// durable — or once its sync has failed for good — and the storage in use
// falls at the moment the returned Retirement reports, never earlier (RFC 1
// §7.2). A recycle keeps its own earlier sync, the one before its zeroing,
// and its freed is the cap the spare pool took, with the footprint
// unchanged; only a successful unlink lowers the storage in use.
func (r *Retirer) Retire(id core.SegmentID, reason Reason) (Retirement, error) {
	return r.retire(id, reason, r.cfg.Set.ClaimRetirement, nil, false, false)
}

// RetireOwned is Retire for a caller that holds marks in flight for the
// segment: onFailed is run on every failure with whether any storage was
// removed or renamed before it, before the claim is released, to give the
// caller's hand-over token back; the failed hook has already marked the
// segment when storage moved, so the marks stay for a retry.
func (r *Retirer) RetireOwned(id core.SegmentID, reason Reason, onFailed func(moved bool)) (Retirement, error) {
	return r.retire(id, reason, r.cfg.Set.ClaimRetirement, onFailed, false, true)
}

// RetireIfPresentOwned is Retire for a caller that knows another path may
// retire the segment first and holds marks in flight for it: an id out of the
// set answers ErrNotInSet uncounted and unlogged, and onFailed runs on every
// failure with whether any storage was removed or renamed before it, before
// the claim is released.
func (r *Retirer) RetireIfPresentOwned(id core.SegmentID, reason Reason, onFailed func(moved bool)) (Retirement, error) {
	return r.retire(id, reason, r.cfg.Set.ClaimRetirementIfPresent, onFailed, false, true)
}

// retireQueued is the executor's own queued retirement, whose failure
// reports to the failed hook as a queued hand-over's.
func (r *Retirer) retireQueued(id core.SegmentID, reason Reason) (Retirement, error) {
	return r.retire(id, reason, r.cfg.Set.ClaimRetirement, nil, true, false)
}

func (r *Retirer) retire(id core.SegmentID, reason Reason, claim func(core.SegmentID) (State, bool, error), onFailed func(moved bool), queued, owned bool) (ret Retirement, err error) {
	moved := false
	claimed := false
	defer func() {
		if err == nil {
			return
		}
		if claimed {
			if r.cfg.Failed != nil && (queued || (onFailed != nil && moved)) {
				r.cfg.Failed(id, moved)
			}
		}
		if onFailed != nil {
			onFailed(moved)
		}
		if claimed {
			// The claim is released rather than kept: the segment was not
			// retired, so R57 does not reach it, and the right reason's
			// retirement may claim again.
			r.cfg.Set.ReleaseAbandoned(id)
		}
	}()
	// decision: retirement unlinks and recycles nothing while read-only,
	// because a read-only journal writes nothing it need not. RFC 1 §5.4's
	// own rule is "takes no spare"; not unlinking goes beyond it, a choice
	// of this design: a journal that cannot write need not remove files
	// either. The check runs before anything is touched, so a read-only
	// journal makes no ledger call and no seam call. Withdrawn if the
	// journal ever needs a retirement to free space while read-only.
	if r.cfg.ReadOnly != nil {
		if err := r.cfg.ReadOnly(); err != nil {
			return Retirement{}, fmt.Errorf("segment: retirement refused: %w", err)
		}
	}

	if r.retireHook != nil {
		r.retireHook(id, reason)
	}

	st, full, err := claim(id)
	if err != nil {
		return Retirement{}, err
	}
	claimed = true
	// The reason must name the state the ledger answered.
	if st != reasonState(reason) {
		return Retirement{}, ErrWrongReason
	}
	if queued && r.cfg.QueuedGate != nil {
		if gateErr := r.cfg.QueuedGate(id); gateErr != nil {
			return Retirement{}, gateErr
		}
	}
	if owned && r.cfg.OwnedGate != nil {
		if gateErr := r.cfg.OwnedGate(id); gateErr != nil {
			return Retirement{}, gateErr
		}
	}

	// decision: the choice between the unlink and the recycle is made here,
	// at the retirement itself, and never at the seal, because "whether a
	// full-size segment is recycled is decided when repack or reclamation
	// retires it, never at seal" (RFC 28 §2.2, R42): a full seal is
	// recycled while the pool is below its target now, and everything else
	// is unlinked — a segment sealed early, including one whose truncation
	// failed and whose size still stands at the cap, and every ended
	// segment, whatever the pool holds.
	recycle := st == Sealed && full && r.cfg.Pool != nil

	// RFC 1 §8.5, by way of the cache's own drain: this segment's readers are
	// waited for and its descriptors closed before any storage moves,
	// holding no lock and no reference of our own while Close waits.
	if err := r.cfg.Cache.Close(id); err != nil {
		r.log.Warn("segment: the retirement closed a descriptor with an error",
			"segment", uint64(id), "err", err)
	}

	// The reservation is taken only once the drain is done: for the length of
	// the drain the slot would read as filled and refill would make no spare
	// for it, so taking it after Close returns keeps refill's window honest.
	// class is the class wantRecycle reserved; its zero on a refusal names an
	// unlink, and recycle is already false for that pool-less case, so one
	// condition covers both.
	var class Class
	if recycle {
		class, recycle = r.cfg.Pool.wantRecycle()
	}

	if recycle {
		ret, moved, err = r.recycle(id, class)
	} else {
		ret, moved, err = r.unlink(id, st)
	}
	// A retirement that completed leaves the queue whoever ran it: an id a
	// repack retired directly while the worker held it queued would read as
	// a recycle still to come, stalling the pool's refill for a spare that
	// never lands.
	if err == nil {
		r.dropQueued(id)
	}
	return ret, err
}

// SetRetireHook installs the test seam that runs inside Retire after the
// read-only check and before the ledger's claim, so a test can take the
// claim a racing retirement takes in production. It is per-instance and nil
// by default, and it must be installed before any Retire can reach the
// retirer concurrently — in a running core, before anything is queued for
// retirement — because the fire site reads the field without a lock.
//
// decision: no production wiring ever installs the hook; the reclaim pass
// tests are what hold its signature, and their contract is the install
// before a concurrent Retire could read it. Overturned if production ever
// needs to observe retirements: then the field becomes an atomic and the
// setter gains a production caller.
func (r *Retirer) SetRetireHook(f func(core.SegmentID, Reason)) { r.retireHook = f }

// SetBeforeAnswer installs the test seam that runs inside a retirement after
// the set gave the segment up and before the directory sync is reported, so a
// test can hold a caller between the segment leaving the set and its answer.
// It is per instance and may be installed on a running retirer.
//
// decision: no production caller; acknowledgement tests in another package
// hold its signature, so it is exported rather than set from export_test.go.
// Drop it with those tests, or give it a production caller.
func (r *Retirer) SetBeforeAnswer(f func(core.SegmentID)) { r.beforeAnswer.Store(&f) }

// reasonState is the state the reason names. The pairs are exactly two, and
// nothing between them is served: NotHeld is the seal's reason, ReasonEnded
// the ended window's.
func reasonState(reason Reason) State {
	switch reason {
	case NotHeld:
		return Sealed
	case ReasonEnded:
		return Ended
	}
	return 0
}

// recycle turns a claimed full-sealed segment into a spare under a fresh id:
// rename to the fresh `.seg`, sync the directory, zero the header slot and
// the trailer slot — the cap's last 32 bytes — through a fresh descriptor,
// sync it, in that order and never zero first (R40), then hand the spare to
// the pool in the class its reservation chose. Any failed step is an unlink
// under whichever of its two names the journal finds (R41), reported as one.
func (r *Retirer) recycle(id core.SegmentID, class Class) (Retirement, bool, error) {
	fresh := r.cfg.Maker.drawID()
	oldName := format.SegmentName(id)
	freshName := format.SegmentName(fresh)

	// The rename, then the directory sync that makes it durable: a crash
	// between the two leaves the old name, the same shape as an unlink's
	// own crash before its sync.
	if err := r.cfg.FS.Rename(oldName, freshName); err != nil {
		return r.recycleFailed(id, class, fresh, "rename", false, err)
	}
	if err := r.cfg.FS.SyncDir(); err != nil {
		return r.recycleFailed(id, class, fresh, "sync_dir", true, err)
	}

	// ponytail: the zeroing runs through a fresh descriptor, outside the
	// cache and its per-process DescriptorLimit, like Make's own Create. The
	// bound the limit holds counts writers a sync has not covered yet, and
	// this one holds its slot for two small writes; folding it into the cache
	// would charge the limit a spare nobody reads. Withdraw when the writer
	// bound of record counts a recycle's zeroing descriptor too.
	f, err := r.cfg.FS.Open(freshName)
	if err != nil {
		return r.recycleFailed(id, class, fresh, "open", true, err)
	}
	zeros := make([]byte, format.SegmentHeaderSize)
	if n, werr := f.WriteAt(zeros[:format.SegmentHeaderSize], 0); werr != nil || n != format.SegmentHeaderSize {
		_ = f.Close()
		return r.recycleFailed(id, class, fresh, "zero", true, shortWrite(werr, n, format.SegmentHeaderSize))
	}
	if n, werr := f.WriteAt(zeros[:format.TrailerSize], r.cfg.Set.cap-format.TrailerSize); werr != nil || n != format.TrailerSize {
		_ = f.Close()
		return r.recycleFailed(id, class, fresh, "zero", true, shortWrite(werr, n, format.TrailerSize))
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return r.recycleFailed(id, class, fresh, "sync", true, err)
	}
	if err := f.Close(); err != nil {
		return r.recycleFailed(id, class, fresh, "close", true, err)
	}

	// The ledger moves the segment without changing the footprint (R78) and
	// takes the spare under its fresh id; the pool holds it ready in the
	// class its reservation chose.
	if err := r.cfg.Set.Recycle(id, fresh); err != nil {
		return r.recycleFailed(id, class, fresh, "ledger", true, err)
	}
	r.cfg.Pool.recycled(fresh, class)
	r.cfg.Cache.Forget(id)
	// The retry's names are spent with the segment: a recycle that landed
	// owes no unlink any more, and the map holds only what a retry still
	// owes.
	r.mu.Lock()
	delete(r.extra, id)
	r.mu.Unlock()

	// decision: freed_bytes rises by the cap on a recycle, against the epic
	// plan's own R79 ("unchanged after a recycle"), because RFC 1 §3.9
	// counts "storage actually returned by retiring segments: to the
	// filesystem by an unlink, or to the spare pool by a recycle" — the
	// same words the public Stats.Counters.FreedBytes comment carries, and
	// where the plan and the RFC disagree the RFC rules. Withdrawn if the
	// RFC's author rules the gauge counts only bytes back to the filesystem.
	r.freedB.Add(uint64(r.cfg.Set.cap))

	ret := Retirement{ID: id, Recycled: true, Fresh: fresh, Freed: r.cfg.Set.cap, Durable: true}
	// The retired-segment hook runs before the durable signal: a recycle's
	// retirement is complete once the segment has left the set, and the
	// hook's consumer — the one that drops the copy table's entries a retired
	// segment names — owes nothing to the retire's durability.
	r.retired(id)
	if f := r.beforeAnswer.Load(); f != nil {
		(*f)(id)
	}
	r.signal(ret)
	return ret, true, nil
}

// recycleFailed is what a failed recycle step becomes: not a spare, never
// taken, an unlink under both of the segment's names — "since a failed
// rename may or may not have happened" (RFC 28 §2.2, R41). The pool's
// reservation is given back and the fallback unlink proceeds exactly as
// unlink's own. An unlink that succeeds completes the retirement at nil
// with Recycled false, and the failed recycle step is named at Warn for the
// operator; the error of a failed step only returns when the fallback itself
// failed and the segment is still in the set — the one shape a retry exists
// for.
func (r *Retirer) recycleFailed(id core.SegmentID, class Class, fresh core.SegmentID, step string, renamed bool, err error) (Retirement, bool, error) {
	r.cfg.Pool.recycleFailed(class)
	// The fresh name is remembered beside the segment's own, so the unlink
	// here — and the retry, should the unlink itself fail — removes both.
	r.extraNames(id, format.SegmentName(fresh))
	ret, moved, uerr := r.unlink(id, Sealed)
	moved = moved || renamed
	if uerr != nil {
		return ret, moved, fmt.Errorf("segment: retiring %d: recycle %s: %w", uint64(id), step, errors.Join(err, uerr))
	}
	// The fallback unlink retired the segment: the recycle's step is a
	// happened event, not a debt — the operator's Warn names it, and no
	// caller is handed a retirement its err calls failed.
	r.log.Warn("segment: a recycle's failed step fell back to an unlink",
		"segment", uint64(id), "step", step, "err", err)
	return ret, moved, nil
}

// unlink unlinks a claimed segment in the state st the retirement already
// claimed under: the removals first — under the segment's own name, under
// the spare's temporary name for an ended segment, and under every extra name
// a failed recycle recorded — then the ledger's retire and the bytes' freed
// count, and last the directory sync that makes the removal durable, whose
// result the returned Retirement reports.
func (r *Retirer) unlink(id core.SegmentID, st State) (Retirement, bool, error) {
	ret := Retirement{ID: id}
	moved := false

	names := []string{format.SegmentName(id)}
	// decision: an Ended segment's unlink removes the spare's temporary name
	// too, because the ledger keeps no name and the one file a failed make
	// left may sit under either (R83): a remove that finds one absent counts
	// it gone, so the extra remove costs nothing when the file sits under
	// the first. A Sealed segment was never a spare, so it pays no second
	// remove — and the state the claim fixed is the fact the decision runs
	// on, so the ledger is not re-asked for what it already answered.
	if st == Ended {
		names = append(names, format.SpareName(id))
	}
	r.mu.Lock()
	if extra := r.extra[id]; len(extra) > 0 {
		names = append(names, extra...)
	}
	r.mu.Unlock()

	for _, name := range names {
		err := r.cfg.FS.Remove(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			// The segment stays in the set, accounted, and the claim goes
			// back so a retry can take it again: it was not retired. A
			// failure whose name is already gone, or that follows one
			// removed or renamed, moved storage and keeps the marks in flight.
			if moved || r.nameAbsent(name) {
				moved = true
			}
			r.unlinkF.Add(1)
			return ret, moved, fmt.Errorf("segment: retiring %d: unlink %s: %w", uint64(id), name, err)
		}
		moved = true
	}

	// The unlink's own durability comes before the ledger gives the segment
	// up: the storage in use and freed_bytes fall at the same moment, when
	// the removal is durable, never earlier (RFC 1 §7.2) — a Wait held on the
	// directory sync still sees the old figures.
	//
	// decision: a failed directory sync stays failed — the removal it
	// failed to cover is never reported durable, and no later pass
	// re-syncs it into a signal — because RFC 1 §5.1 rules that "a sync
	// that failed MUST NOT satisfy, by a later success, a Sync for
	// writes made before the failure", and §5.3 reaches a directory sync
	// that lost a removal the same way: the retry would tell the segment
	// index the removal record is safe where the crash answer says the
	// file may still sit on disk. No new error is returned either: the
	// unlink itself succeeded, so a retry would only count a double
	// retire. The retirement below is completed whatever the sync said —
	// its ledger retire, its freed count and its hook run the same — so
	// the removal a failed sync left is the next open's scan's to settle.
	// Overturned only when the seam's failure model changes to make a
	// re-synced removal genuinely durable.
	if err := r.cfg.FS.SyncDir(); err != nil {
		r.log.Warn("segment: a retirement's directory sync failed; the removal is not durable",
			"segment", uint64(id), "err", err)
	} else {
		ret.Durable = true
	}

	freed, err := r.cfg.Set.Retire(id)
	if err != nil {
		// The unlink — and maybe its sync — are done, while the segment
		// stays in the set, accounted, for a retry whose unlink finds the
		// name absent, which a remove that does counts gone.
		return ret, moved, fmt.Errorf("segment: retiring %d: %w", uint64(id), err)
	}
	ret.Freed = freed
	r.cfg.Cache.Forget(id)
	if r.cfg.Pool != nil {
		r.cfg.Pool.Kick()
	}

	// The extra names left with the segment, and freed_bytes rises only now,
	// once the removal is durable or its sync has failed for good: a Wait
	// held on the directory sync still sees the old figure.
	r.mu.Lock()
	delete(r.extra, id)
	r.freedB.Add(uint64(freed))
	r.mu.Unlock()

	// The hook runs after the ledger gave the segment up, holding no executor
	// lock: the retirement is done — the storage moved and the segment left
	// the set — whatever the sync did, so a not-durable unlink calls it too.
	r.retired(id)

	if f := r.beforeAnswer.Load(); f != nil {
		(*f)(id)
	}
	if ret.Durable {
		r.signal(ret)
	} else if r.cfg.Undurable != nil {
		r.cfg.Undurable(ret)
	}
	return ret, moved, nil
}

// nameAbsent reports whether name is gone or cannot be confirmed present:
// any open failure keeps the class marks in flight, erring on the side that
// retains a record rather than unlinking its last copy.
func (r *Retirer) nameAbsent(name string) bool {
	f, err := r.cfg.FS.Open(name)
	if err != nil {
		return true
	}
	_ = f.Close()
	return false
}

// shortWrite joins a short write's error with its shortness, so the failed
// step names what happened to it: a write that lands fewer bytes than asked
// is a failed step of the recycle, whatever the error says.
func shortWrite(err error, n, want int) error {
	if err == nil {
		return fmt.Errorf("%d bytes of %d", n, want)
	}
	return fmt.Errorf("%d bytes of %d: %w", n, want, err)
}

// extraNames records names the unlink must remove beside the segment's own,
// under r.mu.
func (r *Retirer) extraNames(id core.SegmentID, names ...string) {
	r.mu.Lock()
	r.extra[id] = append(r.extra[id], names...)
	r.mu.Unlock()
}

// signal calls the durable-retirement signal, when it is configured.
func (r *Retirer) signal(ret Retirement) {
	if r.cfg.Durable == nil {
		return
	}
	r.cfg.Durable(ret)
}

// retired calls the retired-segment hook, when one is configured. The caller
// has finished the retirement — the segment has left the set — and holds no
// lock of the executor's.
func (r *Retirer) retired(id core.SegmentID) {
	if r.cfg.Retired == nil {
		return
	}
	r.cfg.Retired(id)
}

// Enqueue hands a segment to the worker. The queue holds one entry per id —
// a second hand-over of the same segment changes nothing — and the kick
// wakes the worker, coalesced. After Stop it is a drop.
func (r *Retirer) Enqueue(id core.SegmentID, reason Reason) {
	// Whether the segment is a recycle candidate is the ledger's to say, and
	// no ledger call runs under r.mu.
	isFull := reason == NotHeld && r.cfg.Pool != nil && r.cfg.Set.SealedFull(id)

	r.mu.Lock()
	if r.stoppedLocked() {
		r.mu.Unlock()
		return
	}
	if _, ok := r.queued[id]; !ok {
		r.queue = append(r.queue, id)
		r.reasons = append(r.reasons, reason)
		r.queued[id] = struct{}{}
		if isFull {
			r.full[id] = struct{}{}
		}
	}
	r.mu.Unlock()

	r.kickWorker()
}

// stoppedLocked reports whether Stop has closed done; the caller holds r.mu.
// The closed channel is the flag, so a Stop that races Enqueue cannot leave
// a queue the mutex still accepted behind a worker that already exited.
func (r *Retirer) stoppedLocked() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// Stopped reports whether Stop has closed done: the worker's loop has ended,
// or ends before its next turn. It reads the closed channel alone, so it is
// safe from any goroutine; a Stop running concurrently may flip it after the
// read, which is the probe's own race to tolerate. Unlike stoppedLocked it
// takes no mutex, because done closes under r.mu inside Stop's once — a
// caller holding r.mu would block Stop's close path and invert what it
// observes.
//
// decision: Stopped has no production caller; the close-order test in the
// data path needs to see the retirer still running between the reclaim
// worker's stop and its own, and the retire tests sequence a Stop that must
// land mid-flight — the worker's state is otherwise unobservable (Enqueue
// drops silently, Counters answers both ways). Hold the signature with a
// conformance test of the retirer's own if one ever lands, or drop the
// method with the tests when the close reports its steps to the seam.
func (r *Retirer) Stopped() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// kickWorker wakes the worker, coalescing.
func (r *Retirer) kickWorker() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Start launches the worker, idempotent; after Stop it is a no-op. Until
// Start runs, Enqueue still collects: the worker's first pass drains what
// collected before it.
func (r *Retirer) Start() {
	r.mu.Lock()
	if r.started || r.stoppedLocked() {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.wg.Add(1)
	go r.worker()
	r.mu.Unlock()

	r.kickWorker()
}

// Stop stops the worker and joins it. An in-flight retirement completes
// first; the queue is dropped rather than drained, and a pass Stop interrupts
// drops the ids it was still to run.
//
// decision: the queue is dropped at Stop, because the next open re-hands
// every not-held segment — a segment left queued is found again by
// the open's scan, so draining it can only spend storage time at close.
// Withdrawn if the journal's close ever needs the queue drained before the set
// shuts.
func (r *Retirer) Stop() {
	// done closes under the mutex, which orders this Stop against Start:
	// Start checks done and registers the worker under the same mutex, so a
	// Stop that ran beside a Start would otherwise close done and return
	// from Wait before the worker it must join exists, and the worker's
	// select could still pick the pending kick and run a pass after Stop
	// returned. The closed channel is itself the stop flag everything
	// reads — stoppedLocked only selects on it.
	var wake bool
	r.stop.Do(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		close(r.done)
		// The queue is no recycle to wait for once nobody drains it: the
		// pool that held its refill for it is woken after the unlock.
		wake = len(r.full) > 0
		clear(r.full)
		clear(r.claimBlocked)
	})
	if wake && r.cfg.Pool != nil {
		r.cfg.Pool.Kick()
	}
	r.wg.Wait()
}

// Counters returns the executor's counters, read without a walk.
func (r *Retirer) Counters() RetireCounters {
	return RetireCounters{FreedBytes: r.freedB.Load(), UnlinkFailures: r.unlinkF.Load()}
}

// worker drains the queue: one goroutine, woken by a coalesced kick or by
// its retry ticker, running one pass per wake.
//
// ponytail: the retry pass runs every retryEvery, one retry per second on a
// failing device, plain and unbacked-off. Ceiling: a segment whose unlink
// keeps failing retries once a second forever, which a watched device reads
// as a steady one-line error. Upgrade to a backoff once a stuck unlink shows
// in logs; the field is the interval to shorten with it.
func (r *Retirer) worker() {
	defer r.wg.Done()

	t := time.NewTicker(r.retryEvery)
	defer t.Stop()
	for {
		select {
		case <-r.done:
			return
		case <-r.kick:
			r.pass()
		case <-t.C:
			r.pass()
		}
	}
}

// pass runs one drain: every queued id once. A read-only journal changes
// nothing and leaves the queue as it is, so a queue lives a read-only
// interval and drains once the journal is writable again — R89's gate is the
// one at the start of Retire; the pass's own read-only check is only the
// shortcut that spares such a journal the queue's lock round trips. A Stop
// that lands mid-pass leaves the in-flight retirement to finish and drops
// the rest — the queue as a whole is dropped at Stop, and the part the pass
// still owed is no different.
func (r *Retirer) pass() {
	if r.passHook != nil {
		defer r.passHook()
	}
	// This check is a shortcut, not the gate: R89's gate itself is the one at
	// the start of Retire, which every queued id below passes through, and
	// whose refusal leaves the id right where the pass put it back. Skipping
	// the queue's lock round trips under a read-only journal is all this
	// early return buys.
	if r.cfg.ReadOnly != nil {
		if err := r.cfg.ReadOnly(); err != nil {
			// A spare wait parked behind a queued recycle before the switch
			// is woken here, to read the pool again and see no recycle to
			// wait for: the switch itself wakes none.
			r.mu.Lock()
			queued := len(r.full) > 0
			r.mu.Unlock()
			if queued && r.cfg.Pool != nil {
				r.cfg.Pool.Kick()
			}
			return
		}
	}

	// The queue: one id at a time, each hand-over's own retirement. Between
	// them the pass asks whether the retirer was stopped, so a Stop during a
	// slow retirement leaves one in flight rather than a whole queue's worth.
	r.mu.Lock()
	if r.stoppedLocked() {
		r.mu.Unlock()
		return
	}
	queue := r.queue
	reasons := r.reasons
	r.queue = nil
	r.reasons = nil
	// requeued collects the ids this pass must put back, in its own order:
	// prepending them one at a time under the lock would reverse whichever
	// stretch fails together.
	requeued := make([]core.SegmentID, 0, len(queue))
	requeuedReasons := make([]Reason, 0, len(queue))
	r.mu.Unlock()

	for i, id := range queue {
		r.mu.Lock()
		stopped := r.stoppedLocked()
		delete(r.claimBlocked, id)
		_, listed := r.queued[id]
		r.mu.Unlock()
		if stopped {
			// The rest of the queue is dropped with the retirer: the next
			// open re-hands every not-held segment.
			break
		}
		// decision: the skip is best-effort. A direct Retire that completes
		// between the listed read above and the ClaimRetirement below still
		// leaves this pass one ErrNotInSet, counted as a double retire; only
		// one side retires and the storage moves once, so the count is the
		// whole cost. Closing the window would mean holding mu across a ledger
		// call, which the leaf-mutex decision forbids. Overturned if
		// DoubleRetires is ever alerted on.
		if !listed {
			// A direct Retire already completed this one and dropped it; a
			// second run would only count a double retire.
			continue
		}
		_, err := r.retireQueued(id, reasons[i])
		switch {
		case err == nil:
			// Retire dropped the id itself.
		case errors.Is(err, ErrHeld):
			// Held again while queued: drop it back to the worker, whose
			// scan offers it again once nothing holds it.
			r.dropQueued(id)
		case errors.Is(err, ErrNotInSet), errors.Is(err, ErrWrongState), errors.Is(err, ErrWrongReason):
			// ErrNotInSet is the ledger's own double retire, which it
			// already counted and logged at Warn; the other two are a bug
			// in what the caller handed over, and the queue carries
			// neither forward. The drop is what stops the queue from
			// retrying a segment it can never retire.
			if !errors.Is(err, ErrNotInSet) {
				r.log.Warn("segment: the retire queue dropped a segment",
					"segment", uint64(id), "err", err)
			}
			r.dropQueued(id)
		default:
			// A failed step, the read-only refusal included, or another path
			// holding the claim (ErrClaimed): the id stays for the next
			// pass, which is the retry.
			requeued = append(requeued, id)
			requeuedReasons = append(requeuedReasons, reasons[i])
			if errors.Is(err, ErrClaimed) || errors.Is(err, ErrClassInFlight) {
				r.markClaimBlocked(id)
			}
		}
	}

	if len(requeued) > 0 {
		r.requeue(requeued, requeuedReasons)
	}
}

// markClaimBlocked records that the queued full-size id's retirement was
// refused for another path's claim, and kicks the pool so a spare wait
// parked behind the queue reads it again, without the id counted as handed.
func (r *Retirer) markClaimBlocked(id core.SegmentID) {
	r.mu.Lock()
	_, full := r.full[id]
	if full {
		r.claimBlocked[id] = struct{}{}
	}
	r.mu.Unlock()
	if full && r.cfg.Pool != nil {
		r.cfg.Pool.Kick()
	}
}

// dropQueued forgets a queued id: its retirement is done, or the queue is
// wrong to carry it further.
//
// The pool is kicked, after the unlock, when this drop left no full-size id a
// spare wait would park behind: with the set empty, a pool that held its
// refill for the recycle makes the slot the recycle did not fill; with every
// id left refused for another path's claim, a wait parked behind the dropped
// one reads the pool again and answers.
func (r *Retirer) dropQueued(id core.SegmentID) {
	r.mu.Lock()
	delete(r.queued, id)
	_, wasFull := r.full[id]
	delete(r.full, id)
	delete(r.claimBlocked, id)
	emptied := wasFull && len(r.full) == len(r.claimBlocked)
	r.mu.Unlock()

	if emptied && r.cfg.Pool != nil {
		r.cfg.Pool.Kick()
	}
}

// requeue puts an id back at the head of the queue with its reason, for the
// next pass. It keeps the ids it is handed in their own order, so a stretch
// that fails together is retried in the order it failed in.
func (r *Retirer) requeue(ids []core.SegmentID, reasons []Reason) {
	r.mu.Lock()
	r.queue = append(slices.Clone(ids), r.queue...)
	r.reasons = append(slices.Clone(reasons), r.reasons...)
	r.mu.Unlock()
}
