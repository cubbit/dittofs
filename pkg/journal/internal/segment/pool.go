package segment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/lockorder"
)

// The pool's own refusals, beside the NoSpaceError the shared limits return.
var (
	// ErrBadClass is the refusal of an adoption naming a class the pool does
	// not hold: the spare classes are content, headroom and reserve, and a
	// spare found at open belongs to exactly one of them, which the caller
	// decides in the scan that found it.
	ErrBadClass = errors.New("segment: bad spare class")
	// ErrStarted is the refusal of an adoption into a pool that has started:
	// open syncs the directory once before any re-adopted spare is taken, and
	// a spare adopted after that point could be taken while its entry is one
	// a power cut could still lose.
	ErrStarted = errors.New("segment: the pool has started")
)

// Class is which third of the pool a spare stands in. The classes never lend
// to one another: a roll that finds only the other classes' spares is refused
// `spare` rather than served out of class.
type Class uint8

const (
	// Content is the class a stream's roll takes from.
	Content Class = iota + 1
	// Headroom is the class the header-only records' rolls take from.
	Headroom
	// Reserve is the class the repack copies' rolls take from.
	Reserve
	// Reconcile is the class only an open's reconcile record takes: one
	// spare, sealed early with the record the moment it is drawn, its
	// replacement made at once so one is on disk before the next open can
	// need it. No other roll reaches it, and it lends to none.
	Reconcile
)

// classNames feeds String below, indexed by Class.
var classNames = [...]string{"", "content", "headroom", "reserve", "reconcile"}

// String returns the class's name: content, headroom, reserve or reconcile.
func (c Class) String() string {
	if int(c) < len(classNames) {
		return classNames[c]
	}
	return fmt.Sprintf("Class(%d)", uint8(c))
}

// Targets is how many spares each class keeps ready, in segments. The caller
// sizes them: content from the spare target it configures, headroom and
// reserve from the capacity rules that size the headroom and the repack
// reserve. A negative target is a caller bug and panics; zero means the class
// keeps none.
//
// ponytail: the targets are static. A burst longer than one segment's fill
// time refuses `spare`. Upgrade to a target that follows the roll rate, once
// spare refusals show it.
type Targets struct {
	Content  int
	Headroom int
	Reserve  int
	// Reconcile is the reconcile spare's target: one spare, named by the
	// capacity rules rather than sized by the caller's settings. The open
	// fills it from the directory's re-adopted spares, and the pool keeps it
	// at one.
	Reconcile int
}

// AdoptClasses returns the classes of the first n adopted spares: the
// reconcile spare first, then the repack reserve, then the headroom, then
// the content class, and every spare past every target takes the content
// class. The re-adoptions the spares phase records ascend by id, so the
// caller hands the i-th class to the i-th id: the lowest id lands with the
// reconcile. A caller with other claimants on the headroom — the spares
// phase's held takes — lowers the headroom's target by them before this
// call, so the re-adoptions fill only the slots the holds leave.
//
// decision: the reconcile spare counts before the reserve and the headroom,
// per RFC 28 section 3.1's own "its replacement made as soon as it is
// taken" — the count a directory short of re-adopted spares serves first
// is the one the next open's damage draws on. The at-limit consequence:
// a restart at the journal's limit whose directory holds exactly one
// surviving spare puts it in the reconcile class, and the repack reserve
// stands empty until an open's retirements recycle a spare into it. The
// refusal arm that costs: an open at the limit with one surviving spare,
// a counted range and an ended segment to copy — its record appends into
// the reconcile spare, and its emptying then refuses at TakeReserve's
// wait, for no reserve spare stands and none can be made inside the
// maximum; the open fails having appended, the same permanent refusal
// its loss records take in the sibling shape below (the open's own
// question). It holds because the reconcile record's append runs
// before the first retirement and fails without its own spare: an open
// that gave the last spare to repack would write no record for the
// damage it counted. Overturned by the owner of RFC 1 section 6 ruling
// the record's spare must yield to the emptying's first copy — raised
// with the first field report of a limit restart that lost its copies to
// it.
//
// decision: the loss-records fallback for an open at the limit — the open's
// records rolling into the reserve's spare, counted like the re-appends'
// borrowed headroom — is not built: it collides with the same open's
// emptying, which draws that reserve spare, and it overrules Pool.Take's
// rule that a class falls back to no other, which is a question for the
// owner of RFC 1 section 6, filed as its own issue (the open's
// records falling back to the reserve spare, or deferred as RFC 28
// section 3.3 defers drops past the open reserve). Overturned by that
// ruling, or by an open seen refusing that way.
//
// decision: a spare past every target still takes the content class, neither
// held behind an age-gate nor unlinked as an extra: an extra spare is one
// the pool keeps ready as content — exactly a spare its own worker would
// have made — and dropping or ageing one out is the orphaning no spare may
// take. Withdraw only if re-adopted extras ever show up as a cost that
// outweighs keeping them ready.
func (t Targets) AdoptClasses(n int) []Class {
	classes := make([]Class, n)
	i := 0
	// The reconcile spare first: a directory short of spares gives the
	// next open the spare it needs for damage before the classes the
	// journal needs to run (RFC 28 section 3.1's "its replacement made as
	// soon as it is taken" runs on exactly this count), for every other
	// class but the headroom's fallback stands without one — and the
	// headroom the reconcile borrowed from is what the open remade below.
	for r := 0; i < n && r < t.Reconcile; i, r = i+1, r+1 {
		classes[i] = Reconcile
	}
	for v := 0; i < n && v < t.Reserve; i, v = i+1, v+1 {
		classes[i] = Reserve
	}
	for h := 0; i < n && h < t.Headroom; i, h = i+1, h+1 {
		classes[i] = Headroom
	}
	for ; i < n; i++ {
		classes[i] = Content
	}
	return classes
}

// PoolCounters is the pool's read: one lock and a copy from fields the pool
// maintains at each event that moves one, never a walk of its slices.
type PoolCounters struct {
	// Spares is the ready content spares, the ones held for open holds
	// included.
	Spares int64
	// SparesReady reports whether the pool has reached every class's target at
	// least once since it started, or stopped short for good: a full device,
	// the journal's maximum or a read-only journal. It stays true afterwards.
	SparesReady bool
	// HeadroomBytes is the ready headroom spares at the segment cap, as
	// allocated now.
	//
	// decision: no production path reads it since the journal's Stats report
	// the headroom's ledger instead; it stays as the pool's own read of its
	// ready headroom class, which the pool's tests and the durability
	// harness wait on. Withdrawn if those tests move to another read of the
	// class, or if a gauge of the allocated headroom comes back to read it.
	HeadroomBytes int64
	// RepackReserveBytes is the ready reserve spares at the segment cap, as
	// allocated now.
	RepackReserveBytes int64
	// ReconcileBytes is the ready reconcile spare at the segment cap, as
	// allocated now: the one spare only an open's reconcile record takes.
	ReconcileBytes int64
	// Held is the content spares owed to the pool's open holds.
	Held int64
	// SpareRefusals is how many rolls the pool refused naming `spare`: each
	// counted once by the roll that drew the pool's final answer.
	SpareRefusals int64
	// HeadroomSparesShort is HeadroomShort at the read.
	HeadroomSparesShort int64
	// ReadyConditioned is the ready spares of the conditioned grade, every
	// class together, in a pool that conditions; zero in one that does not.
	ReadyConditioned int64
	// TakesConditioned and TakesAllocated count the spares takes were handed,
	// by grade, every class and every take path together. They move only in
	// a pool that conditions (SetConditioner); one that does not has a single
	// grade and counts neither.
	TakesConditioned, TakesAllocated int64
}

// makeError is the error of one failed spare make, held for the startup
// condition an operator reads while the pool cannot reach its targets.
type makeError struct{ err error }

// Pool is the spare pool: the spares of the three classes the Maker made,
// ready to be taken by a roll that costs no I/O, and the worker that keeps
// each class at its target by making spares off the write path.
//
// decision: ready, held, pending, making, incoming, started, stopped,
// deviceFull and retirer sit under the capacity domain of RFC 1 §8.2 —
// store-wide counters, no I/O under p.mu, no lock acquired while it is held,
// and never held across a Maker or a Set call: those take locks of this
// same domain, and no two locks of one domain are held at once.
// spareRefusals is a store-wide counter of the same domain kept in an atomic
// without p.mu, for the roll counts it outside any lock the pool might hold.
// Withdrawn the day a recorder of the domain's order finds p.mu held across
// one of those calls.
type Pool struct {
	m   *Maker
	t   Targets
	log *slog.Logger
	// readOnly is the journal's read-only check, asked before each spare is
	// made; immutable after construction, so it names no lock domain. Nil
	// means writable.
	readOnly func() error

	mu    lockorder.Mutex
	ready [Reconcile + 1][]core.SegmentID // the ready spares per class, FIFO; guarded by mu
	// held is the spares owed to open holds. It is moved under mu, with the
	// conditions that read it beside the ready lengths, and is an atomic so
	// Counters reads it without the lock.
	held atomic.Int64
	// slack is the part of the holds' spares the capacity's admission holds
	// for a piece a room displacement may never draw and the pool's content
	// goal must not make a segment for: a slack spare borrows from the
	// ready set, and returning it leaves the pool at its target, never one
	// over. Per-hold figures under mu keep it exact (see Hold). Guarded by
	// mu, like held.
	slack int64
	// readyN mirrors len(ready) per class, stored under mu at every change, so
	// Counters reads it without the lock.
	readyN    [Reconcile + 1]atomic.Int64
	pending   int                // the largest ask of a refused Hold the refill has not yet made up, a level not a sum; guarded by mu
	making    int                // content makes in flight the maximum had room for, counted from before the maker reserves until the spare lands or fails; guarded by mu
	opening   bool               // the goal keeps the opening spare: no stream of the pool has taken its first segment yet; guarded by mu
	anyOpened bool               // a stream of the pool has taken its first segment, so no opening spare is kept again; guarded by mu
	incoming  [Reconcile + 1]int // recycles in flight, reserved per class; guarded by mu
	holdTaken atomic.Int64       // the open's held takes: segments on disk the open did not re-adopt, standing in the headroom the pool must not re-fill; written under mu, read without it by HeadroomShort
	// borrowed is the headroom spares an open's re-appends took, which the
	// refill makes again: the most HeadroomShort reports, set once before Start.
	borrowed   atomic.Int64
	started    bool // guarded by mu
	stopped    bool // guarded by mu
	deviceFull bool // guarded by mu
	// dirSyncRefused counts makes of a new spare, in a row, whose directory
	// sync the device refused — a refused segment, whose second in a row
	// enters the read-only state through enterReadOnly, so a device refusing
	// its directory syncs is named by the journal's read-only condition
	// rather than met once per kick forever. The counting's ceiling is
	// stated where it fires, in refill. A made spare brings it back to zero,
	// and so does a make failing any other step, which names a different
	// refusal. Guarded by mu.
	dirSyncRefused int
	// enterReadOnly enters the journal's read-only state, wired by the core
	// the pool serves; nil keeps the count and calls nothing. Set once
	// between construction and Start.
	enterReadOnly func(error)
	retirer       *Retirer // the source of recycled spares, nil when none; guarded by mu
	// classHook runs in refill once a pass has chosen its class and left mu,
	// before it asks anything else; set only by tests, before Start.
	classHook func()

	// parked counts the WaitSpares calls sitting on the settle condition,
	// for the test that sequences an event against a wait it must confirm is
	// parked rather than racing its arrival. Guarded by mu.
	parked int

	// settled wakes WaitSpares, broadcast by every refill pass on its way
	// out and by Stop. filling says a pass is running or a kick is queued:
	// true from the moment work is promised — Start's own first pass, the
	// kick any take or retirement enqueues — until the pass it promised ends
	// at a settle. The recycles in flight count the same way, as the sum of
	// incoming (recyclingLocked): each is a spare a retirement promised
	// before its rename ran, and a
	// waiter parks behind one as behind a pass, for a refuse while it runs
	// would answer no-space for a spare a moment's I/O away. A waiter parks
	// while filling or a recycle runs, and reads a pool that holds no
	// promised or running pass however it likes: one short of its targets
	// then is the pool's own last word, whatever pass last left it there,
	// and however long ago. Guarded by mu.
	settled *sync.Cond
	filling bool
	// settles counts the settle events, so a wait that left mu to ask the
	// retirer can tell a settle landed meanwhile. Guarded by mu.
	settles uint64

	// spareRefusals counts each roll the pool refused naming `spare`. The
	// pool never raises it itself: only the roll does, because only the
	// roll knows the final answer — a header-only record's missed content
	// take, served by the headroom, is no refusal.
	spareRefusals atomic.Int64

	// sparesReady is set once the pool has reached every target and stays set:
	// the node's readiness gate reads it without taking mu. It is written under
	// mu at the settle that sets it and read atomically.
	sparesReady atomic.Bool

	// clock is the clock the worker retries a failed make on while the
	// startup latch is unset; nil leaves retries demand-driven, as a pool
	// built with no clock is. Set once between construction and Start.
	clock core.Clock

	// lastMake is the error of the most recent failed make, nil once a make
	// succeeds. It is atomic so Stats reads it without taking mu.
	lastMake atomic.Pointer[makeError]

	// onSpare is the wake registered by OnSpare, called with no lock held
	// after every spare the pool lands while it runs. Nil until registered.
	onSpare func()

	// cond is the conditioning's state, set by SetConditioner; its fields
	// are guarded by mu as the ready lists are.
	cond conditioning

	kick chan struct{}
	done chan struct{}
	stop sync.Once
	wg   sync.WaitGroup

	// halt is cancelled by Stop, under mu as stopped is set: a conditioned
	// make the refill has in flight reads it between the pieces of its fill
	// and abandons the spare.
	halt       context.Context
	cancelHalt context.CancelFunc
}

// NewPool returns a pool that makes its spares with m and keeps each class of
// t ready, asking readOnly before each spare it makes: a non-nil error from it
// is a journal that is read-only, which makes none. A nil Maker is a caller bug
// and panics; a negative target names storage no class can hold and panics the
// same way; a nil readOnly means writable; a nil logger keeps the pool silent.
func NewPool(m *Maker, t Targets, readOnly func() error, log *slog.Logger) *Pool {
	if m == nil {
		panic("segment: a pool needs its Maker")
	}
	if t.Content < 0 || t.Headroom < 0 || t.Reserve < 0 || t.Reconcile < 0 {
		panic(fmt.Sprintf("segment: the spare targets %+v are not sizes classes can hold", t))
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	p := &Pool{
		m:        m,
		t:        t,
		readOnly: readOnly,
		log:      log,
		kick:     make(chan struct{}, 1),
		done:     make(chan struct{}),
		cond:     conditioning{graded: map[core.SegmentID]bool{}},
	}
	p.halt, p.cancelHalt = context.WithCancel(context.Background())
	// The settle condition on the pool's own mutex, so a settle broadcast
	// takes no second lock of the capacity domain.
	p.settled = sync.NewCond(&p.mu)
	return p
}

// OnSpare registers the wake to run after every spare the pool lands while it
// runs — one the refill made, one a recycle landed — and after a hold's
// Close frees its spares, which become takeable with no landing of their
// own — so a caller that parked on the spare shortage, holding a demand the
// pool itself will serve, retries when the spare it waited for is there
// rather than on its own tick alone. The tick a caller of its own arms
// stays its backstop, so the wake is what keeps the retry prompt, but it is
// a scheduling hint, not a promise: a wake may find no spare the caller can
// take — the spare landed in another class — and the caller refuses again
// and waits for the next landing or its own tick. The wake runs with no
// pool lock held and must not block; it is registered once, whenever the
// pool runs, and a second registration panics.
func (p *Pool) OnSpare(f func()) {
	p.mu.Lock()
	if p.onSpare != nil {
		p.mu.Unlock()
		panic("segment: a pool takes one spare wake, not a second")
	}
	p.onSpare = f
	p.mu.Unlock()
}

// wakeSpare runs the registered spare wake, if any. The caller holds no lock.
func (p *Pool) wakeSpare() {
	p.mu.Lock()
	f := p.onSpare
	p.mu.Unlock()
	if f != nil {
		f()
	}
}

// SetRecorder installs the lock-order recorder the pool's mutex reports to,
// with its capacity rank; the settle condition hangs off the same mutex and
// keeps working over the ranked one, for the ranked type satisfies
// sync.Locker. It runs before the pool is shared — before Start launches
// the worker the mutex is used concurrently by — and a nil recorder leaves
// the mutex a plain one.
func (p *Pool) SetRecorder(rec *lockorder.Recorder) {
	p.mu.Init(lockorder.Capacity, rec)
}

// SetReadOnlyEnter wires the journal's read-only entry, which the pool calls
// on the second make of a new spare in a row whose directory sync the device
// refused, with the refusal that met it, so the journal's read-only condition
// names the device instead of the pool meeting the refusal once per kick
// forever. It is a setter rather
// than a construction parameter to leave NewPool's signature alone for the
// tests that build a pool with no journal to enter; it runs between
// construction and Start, and nil or never set keeps the count without
// calling anything.
func (p *Pool) SetReadOnlyEnter(enter func(error)) {
	p.enterReadOnly = enter
}

// SetClock sets the clock the worker retries a failed make on while the
// startup latch is unset, with a backoff, so a device that recovers a moment
// later is found without a take to kick the pool. It runs between
// construction and Start. Nil, or never set, leaves the retry demand-driven,
// as a pool built with no clock is. The conditioner's clock is separate
// (SetConditioner); a caller may hand both the same one.
func (p *Pool) SetClock(clock core.Clock) {
	p.clock = clock
}

// HoldTaken sets the count of the open's held takes: segments on disk this
// open did not re-adopt, whose predecessors' ends were not yet proven, which
// stand in the headroom until the open that reads their proof releases them.
// The count rides every shortage decision the pool makes over the headroom —
// the refill's and a recycle's — so the pool makes and reserves no spare for
// a slot a held take occupies; the ready spares and reservations in flight
// are counted beside it, so a hold never re-fills a slot a spare already
// holds. Recovery hands nothing over yet: its wiring is the later change
// that reads the open's Spares.Held, and the count above stands until an
// open replaces it. A kick follows, for a count that freed headroom the pool
// can now fill.
func (p *Pool) HoldTaken(n int) {
	p.mu.Lock()
	p.holdTaken.Store(int64(n))
	p.mu.Unlock()

	p.Kick()
}

// Adopt accounts a spare found at open into class c, of grade g — kept only
// by a pool SetConditioner made condition, which it is before any Adopt: the
// pool calls the ledger, which accounts the file the directory already holds at its cap,
// and then holds the spare ready in its class, counted toward the headroom,
// the repack reserve or a stream's next segment. It is refused once Start has
// run, because open syncs the directory once before any re-adopted spare is
// taken, and the caller of Start runs that sync before it: a spare adopted
// after could be taken while its entry is one a power cut could still lose.
//
// The id must already be below the Maker's seed; the pool does not check that,
// for the seed that hands an id above the directory's names out has already
// broken what keeps a live segment and a fresh spare from meeting under one
// name, and no check here could hold it back together.
func (p *Pool) Adopt(id core.SegmentID, c Class, g Grade) error {
	if c != Content && c != Headroom && c != Reserve && c != Reconcile {
		return ErrBadClass
	}

	p.mu.Lock()
	started := p.started
	p.mu.Unlock()
	if started {
		return ErrStarted
	}
	if err := p.m.set.AdoptSpare(id); err != nil {
		return fmt.Errorf("segment: the pool did not adopt spare %d: %w", uint64(id), err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// A Start that raced between the check and the ledger call has reached
	// its takes without the directory sync the rule above stands on, so this
	// spare is refused its class: it stays accounted and on disk, and the
	// next open re-adopts it. Discarding it instead would strand a cap the
	// ledger already owns, and returning it through DropSpare would unaccount
	// a file that exists.
	if p.started {
		return ErrStarted
	}
	p.ready[c] = append(p.ready[c], id)
	p.mirrorReady(c)
	if g == Conditioned {
		p.gradeLocked(id)
	}
	return nil
}

// Start marks the pool started and launches the refill worker, kicking it
// once so an empty pool fills. It is idempotent, and a no-op after Stop.
//
// Start is called only once open's directory sync has returned: until it has,
// re-adopted spares may not be taken, and the pool refuses every Take and
// Hold until Start runs.
func (p *Pool) Start() {
	p.mu.Lock()
	if p.started || p.stopped {
		p.mu.Unlock()
		return
	}
	// The first pass is the pool's own: a waiter arriving between this kick
	// and the worker's relaying of it parks for the first settle rather than
	// reading a pool that has not tried once as short.
	p.filling = true
	// the worker is registered under mu, so a Stop racing Start cannot set
	// stopped, close done and return from its Wait before the worker it must
	// join exists. The goroutine starts under mu too: no lock of the domain
	// is held across anything but this bookkeeping.
	p.started = true
	p.wg.Add(1)
	go p.worker()
	if p.cond.clock != nil {
		p.wg.Add(1)
		go p.conditioner()
	}
	p.mu.Unlock()

	p.Kick()
}

// Take returns the oldest ready spare of class c into the set, as the segment
// a stream appends to. Making a segment happens off the write path, so a
// roll costs only the take: a Take that finds its class empty makes no seam
// call, waits on nothing and returns at once the NoSpaceError the spare pool
// owes — Limit LimitSpare, one segment missing, the segments unit. Spares
// held for an open hold are not available to an unreserved take, so an open
// reservation is never left short of its spares.
//
// A class never serves another's roll: a content roll and a Reserve never
// take one, and one that finds only those is refused `spare`.
func (p *Pool) Take(c Class) (core.SegmentID, error) {
	defer p.Kick()

	if c != Content && c != Headroom && c != Reserve && c != Reconcile {
		return 0, ErrBadClass
	}
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return 0, core.ErrClosed
	}
	if !p.started {
		p.mu.Unlock()
		return 0, &core.NoSpaceError{Limit: core.LimitSpare, Missing: 1, Unit: core.UnitSegments}
	}

	// decision: a take of a class falls back to no other, because the
	// headroom and the reserve are what keep a full journal able to free
	// space, and a class that borrowed one would leave the reserve that
	// draws on it short.
	var id core.SegmentID
	var claimed <-chan struct{}
	switch c {
	case Content:
		// The unreserved take leaves the holds their spares: taking one an
		// open hold owes would let a reserved write meet the no-spare
		// refusal the hold exists to keep it from.
		if int64(len(p.ready[Content])) > p.held.Load() {
			id, claimed = p.popLocked(Content)
		}
	default:
		// Headroom and Reserve serve the same ready test: neither is
		// diminished by a hold, and neither lends to another class.
		if len(p.ready[c]) > 0 {
			id, claimed = p.popLocked(c)
		}
	}
	p.mu.Unlock()
	awaitRelease(claimed)

	if id == 0 {
		return 0, &core.NoSpaceError{Limit: core.LimitSpare, Missing: 1, Unit: core.UnitSegments}
	}
	if err := p.m.set.Take(id); err != nil {
		// The take popped the spare off the ready list above, its class saw
		// it go, and the ledger that cannot find it answers for the rest:
		// the pool and the ledger both hold no spare the other lost.
		return 0, fmt.Errorf("segment: the pool took spare %d: %w", uint64(id), err)
	}
	return id, nil
}

// TakeReserveAbove returns a spare of the repack reserve whose id is above
// floor, into the set as the segment a copy writes: the oldest ready one that
// clears it, the ready ones below it left in place, else — when the class
// holds only spares below the floor — the oldest of those under a fresh id,
// above every id the directory held. A class with no ready spare answers the
// spare refusal Take gives, the caller's to wait on; a floor of zero is Take
// of the reserve.
//
// decision: a low spare is renamed, never made anew: the rename to the
// Maker's next id, the ledger's re-key so the ledger follows the file's
// name, then the directory sync that makes the rename durable — the
// recycle's own rename and sync — so the take
// needs no byte past the footprint and a journal at its maximum still
// draws. A spare's header and trailer slots are already zero, so nothing is
// rewritten. A crash before the sync leaves the file under either name,
// whole and record-less, which the next open re-adopts as a spare. A failed
// step leaves the spare accounted under the name the ledger holds and out
// of every ready list, which the next open re-adopts too: nothing is lost,
// nor handed out twice. Overturned by a rebuild that verifies payloads,
// which would let a copy below its twin win and the floor go.
func (p *Pool) TakeReserveAbove(floor core.SegmentID) (core.SegmentID, error) {
	return p.takeClassAbove(Reserve, floor)
}

// TakeHeadroomAbove draws one spare of the headroom class under Take's own
// no-other-class rule's one exception: the headroom is the reserve's
// fallback, the fallback the capacity rules give the open's copies beside
// every record of theirs, so this take answers a reserve-exhausted copy and
// nothing else. The floor and the rename rule it shares with the reserve's
// take above.
func (p *Pool) TakeHeadroomAbove(floor core.SegmentID) (core.SegmentID, error) {
	return p.takeClassAbove(Headroom, floor)
}

// takeClassAbove draws, for the reserve or the headroom class the open's
// copies draw from, one spare whose id is above floor: TakeReserveAbove and
// TakeHeadroomAbove share its shape.
func (p *Pool) takeClassAbove(c Class, floor core.SegmentID) (core.SegmentID, error) {
	defer p.Kick()

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return 0, core.ErrClosed
	}
	if !p.started || len(p.ready[c]) == 0 {
		p.mu.Unlock()
		return 0, &core.NoSpaceError{Limit: core.LimitSpare, Missing: 1, Unit: core.UnitSegments}
	}
	var id core.SegmentID
	var claimed <-chan struct{}
	if i := slices.IndexFunc(p.ready[c], func(r core.SegmentID) bool { return r > floor }); i >= 0 {
		id, claimed = p.takeAtLocked(c, i)
	}
	low := core.SegmentID(0)
	if id == 0 {
		low, claimed = p.popLocked(c)
	}
	p.mu.Unlock()
	awaitRelease(claimed)

	if low != 0 {
		fresh := p.m.drawID()
		if err := p.m.fs.Rename(format.SegmentName(low), format.SegmentName(fresh)); err != nil {
			return 0, fmt.Errorf("segment: renaming spare %d to %d: %w", uint64(low), uint64(fresh), err)
		}
		if err := p.m.set.RenameSpare(low, fresh); err != nil {
			return 0, fmt.Errorf("segment: renaming spare %d to %d: ledger: %w", uint64(low), uint64(fresh), err)
		}
		if err := p.m.fs.SyncDir(); err != nil {
			return 0, fmt.Errorf("segment: renaming spare %d to %d: sync_dir: %w", uint64(low), uint64(fresh), err)
		}
		id = fresh
	}
	if err := p.m.set.Take(id); err != nil {
		return 0, fmt.Errorf("segment: the pool took spare %d: %w", uint64(id), err)
	}
	return id, nil
}

// TakeReconcile draws the reconcile spare — the one spare an open's
// reconcile record takes — falling back to the headroom's when the class
// holds none, as the capacity rules give the record its fallback: the
// headroom borrow is counted in HeadroomShort until the pool has made the
// spare again, and the record itself is never refused for want of one. A
// pool that holds neither and cannot make one answers the spare refusal
// Take does, the caller's to wait on. The take enters the set, the segment
// the record's early seal then makes of it.
//
// decision: the reconcile record draws on no other reserve, taking neither a
// content spare nor the repack reserve's: a content roll would be left short
// by damage it did not cause, and the reserve is the emptying's own draw, the
// same open's copies below — the headroom alone is the fallback the capacity
// rules name, whose remaking the retirement paths it gates never owe.
//
// borrowed answers whether the spare came from the headroom's fallback: the
// open then waits for the headroom's remake before it serves, so no share
// meets the journal a spare short — and the wait is a wait for the headroom
// class alone, never for the pool's whole goal, for a full device this
// fallback exists for must still open, and the whole goal's refusal is a
// full-device answer the class may yet make up from retirement.
func (p *Pool) TakeReconcile() (id core.SegmentID, borrowed bool, err error) {
	defer p.Kick()

	id, err = p.Take(Reconcile)
	if err == nil {
		return id, false, nil
	}
	// Only the class's own no-spare refusal borrows: any other answer is the
	// pool and the ledger disagreeing, or a stopped pool, and a borrowed
	// spare would hide it.
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != core.LimitSpare {
		return 0, false, err
	}
	id, herr := p.Take(Headroom)
	if herr == nil {
		// The headroom borrow: counted like the re-appends' until the
		// refill makes the headroom spare again.
		p.borrowed.Add(1)
		return id, true, nil
	}
	return 0, false, herr
}

// WaitHeadroomSpares blocks until the pool again holds its target of ready
// headroom spares — the remake a borrowed reconcile spare owes — answering
// as the pool's waits do: the spare refusal once the pool stands idle
// short (a device whose space no refill can turn into the spare), ErrClosed
// once it stopped, the context's error once it is done. The predicate
// reads ready spares and the open's held takes, the same term every other
// headroom shortage reads — the refill's own gate and HeadroomShort — so a
// hold standing in a slot fills it exactly as the refill counts: with
// holds out, recycles in flight are promised work, not a spare the remake
// is done at.
func (p *Pool) WaitHeadroomSpares(ctx context.Context) error {
	return p.wait(ctx, func() bool {
		return p.readyN[Headroom].Load()+p.holdTaken.Load() < int64(p.t.Headroom)
	}, func() int64 {
		return 1
	})
}

// WaitReconcileDraw blocks until the pool holds a spare the reconcile
// record's draw could take — one of the reconcile class, ready, or one of
// the headroom's, its fallback — so an open that found neither at its first
// take waits on the classes its own record draws from alone, never on the
// whole goal, whose refusal is a full device's answer this record must not
// take while its own spare can still be made.
func (p *Pool) WaitReconcileDraw(ctx context.Context) error {
	return p.wait(ctx, func() bool {
		return len(p.ready[Reconcile]) == 0 && len(p.ready[Headroom]) == 0
	}, func() int64 { return 1 })
}

// Hold reserves n content spares for a reservation — "the spare segments its
// own bytes roll into, one per cap they can cross plus one, taken from the
// pool for the reservation" — holding them ahead of need: the spares it holds
// are not available to unreserved takes, so a reserved write never meets the
// no-spare refusal while the pool can be refilled. n must be positive.
//
// slack of them are the borrow an admission holds for a piece its write's
// room being spent may draw and may not: the pool's content goal excludes
// them (see contentGoalLocked), so the refill builds no segment for one —
// it is served and returned from the ready set the target readies, and its
// return leaves the pool at its goal. slack above n or below zero is a
// caller bug and panics, like n itself.
func (p *Pool) Hold(n int, slack int) (*Hold, error) {
	h := new(Hold)
	if err := p.HoldInto(h, n, slack); err != nil {
		return nil, err
	}
	return h, nil
}

// HoldInto is Hold storing the hold in caller-owned h.
func (p *Pool) HoldInto(h *Hold, n int, slack int) error {
	*h = Hold{}
	if n <= 0 {
		panic(fmt.Sprintf("segment: a hold of %d spares reserves nothing a roll could take", n))
	}
	if slack < 0 || slack > n {
		panic(fmt.Sprintf("segment: a hold of %d spares cannot count %d of them slack", n, slack))
	}
	defer p.Kick()

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return core.ErrClosed
	}
	if !p.started {
		p.mu.Unlock()
		return &core.NoSpaceError{Limit: core.LimitSpare, Missing: int64(n), Unit: core.UnitSegments}
	}
	// The spare refusal is the one that clears on its own: a Hold that falls
	// short records its ask as the demand the refill makes up, so the
	// retry finds it served. Held spares ride above the content target
	// rather than inside it — the target exists so every stream can roll
	// once without waiting for a spare — so the refill is what keeps an open
	// reservation from consuming the spares the unreserved rolls need.
	//
	// decision: the slack part of a hold does not ride above the target —
	// the goal subtracts it from the target's own term — so beside an open
	// slack hold of K, unreserved takes find Content−K free spares and the
	// refill does not make them back: the borrow is the slack's whole job,
	// the take that insures a write against its room being spent takes the
	// free spare another write would have rolled onto. The admission asks
	// for slack only while the pool can serve the hold whole, so the figure
	// an unreserved take fails on names its own shortfall, and the last
	// free spare stands until the insuring write goes home.
	//
	// The demand is a level, the largest ask a refused Hold made, never a
	// running sum: the same hold refused ten times before a make lands is
	// one ask, and summing the refusals would make spares that then sit
	// above the target for good. A second, smaller ask rides inside a larger
	// outstanding one, so the level is the max. The level records the ask,
	// not the shortfall: the ask is what a retry needs free beside the open
	// holds, whatever lands or is taken meanwhile, so the refill's goal reads
	// it against the live ready and held counts and each landed spare closes
	// the gap by exactly one. A served Hold clears the level: the ask that
	// made it found its spares, and whatever demand another hold still holds
	// is re-recorded by its own next refused retry, which is the loop the
	// level exists to serve.
	ready := int64(len(p.ready[Content]))
	if ready-p.held.Load() < int64(n) {
		missing := int64(n) - (ready - p.held.Load())
		if missing > int64(n) {
			// A replace can leave held above ready, and the refusal never
			// blames a shortage past the hold it refuses: capped at n.
			missing = int64(n)
		}
		// The ask records the whole n, a slack portion included: through the
		// admission a refused hold carries no slack — its wave-off drops the
		// slack before it asks a pool short of the whole hold — so this
		// makes nothing beyond a direct caller's ask, and that transient
		// extra a make built goes to the next take that finds it.
		if n > p.pending {
			p.pending = n
		}
		p.mu.Unlock()
		if err := p.fullDeviceAnswer(); err != nil {
			return err
		}
		return &core.NoSpaceError{Limit: core.LimitSpare, Missing: missing, Unit: core.UnitSegments}
	}
	p.pending = 0
	p.held.Add(int64(n))
	p.slack += int64(slack)
	p.mu.Unlock()
	*h = Hold{p: p, left: n, slack: slack}
	return nil
}

// HandleInto seats a covered write's empty handle in the caller's own
// storage, so a grant carries it without an allocation of its own.
func (p *Pool) HandleInto(h *Hold) { *h = Hold{p: p, empty: true} }

// TransferSlack moves one borrowed spare from one open hold to another:
// the spare stays held and slack, only its owner changes, so the pool's
// figures do not move. It answers false when either hold is closed or the
// giver has no slack to give.
func (p *Pool) TransferSlack(from, to *Hold) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if from.p != p || to.p != p || from.closed || to.closed || from.left < 1 || from.slack < 1 {
		return false
	}
	from.left--
	from.slack--
	to.left++
	to.slack++
	to.filled = true
	return true
}

// LendSpare lends one spare to to's hold against from's reservation: from
// keeps every spare its reservation counted, while the pool owes one more
// spare for the loan, as Replace does, and the refill makes it because the
// loan is not slack. It answers false when either hold is closed. The loan
// funds protection for a covered claim from a reservation's open hold when
// the pool's free content spares cannot serve it: the recipient's rolled
// piece consumes the borrowed spare, and the replacement rides the pool's
// refill. The replacement is a debt, not a segment already made, so a roll
// that finds no ready content spare while the pool cannot refill still meets
// the spare refusal.
func (p *Pool) LendSpare(from, to *Hold) bool {
	if from == nil || to == nil {
		return false
	}
	p.mu.Lock()
	if from.p != p || to.p != p || from.closed || to.closed {
		p.mu.Unlock()
		return false
	}
	to.left++
	to.filled = true
	p.held.Add(1)
	p.mu.Unlock()
	p.Kick()
	return true
}

// Hold is a reservation's share of the pool's content spares. Its Take is a
// reserved roll: it takes a held spare ahead of every unreserved write.
// Replace returns one to the reservation once its write stopped short of an
// interleaved roll, and Close returns what is left. A closed hold is spent:
// its Take returns core.ErrClosed, its Replace a no-op. The hold's fields
// are guarded by its pool's mu, the capacity domain its type names.
type Hold struct {
	p    *Pool
	left int
	// empty marks a covered write's handle: it holds nothing until a
	// transfer fills it, so a roll under it is classified as unreserved.
	empty bool
	// filled marks a handle a transfer has filled: from then on it is a
	// real hold, spent or not. Guarded by the pool's mu.
	filled bool
	// slack is the part of left the admission borrowed for a piece its
	// write may never draw: consumed last by the hold's takes — the slack
	// portion is the hold's trail — so what Close returns of it is the
	// pool's borrowed-target figure back.
	slack  int
	closed bool
}

// Take takes one of the hold's spares: a reserved roll, which goes ahead of
// every unreserved write. A hold whose left has run out behaves as an
// unreserved content take, and a hold whose pool has gone short after a
// Replace — no content spare ready — is refused `spare` like one.
//
// decision: a reserved write's next roll in the same write can be refused
// `spare` part-way. Its roll takes a replacement (Replace) the moment its hold
// falls behind what the remaining bytes need, which raises held above ready
// while the maker refills asynchronously; the very next roll of the same write
// then finds left > 0 and no content spare ready and is refused. The refusal is
// kept rather than turned into a wait: a wait here would sit inside the pool's
// lock, a new blocking path the pool has none of, and RFC 1 §6 says a refusal
// never waits. So RFC 1 §6's sentence that a reserved write "never meets the
// no-spare refusal while the pool can be refilled" is stronger than a no-wait
// pool can keep — an open RFC point, not a defect here. Overturned by
// `spare_refusals` showing reserved writes among them under a load the maker
// cannot keep up with, which is RFC 1 §6's own ponytail's evidence for sizing
// the spare target from the device's rate.
func (h *Hold) Take() (core.SegmentID, error) {
	defer h.p.Kick()

	// One critical section decides the whole take: the sections are never
	// released between the guards and the pop, so neither a Stop nor a
	// concurrent Close of this hold can land inside the take and change what
	// the first guard read. All the guards that matter to the answer run
	// under the one hold of the lock.
	h.p.mu.Lock()
	if h.closed || h.p.stopped {
		h.p.mu.Unlock()
		return 0, core.ErrClosed
	}
	if h.left > 0 && len(h.p.ready[Content]) > 0 {
		// A replace can leave the pool owing more spares than it holds, so
		// this take tests only that one is ready — not the len > held an
		// unreserved take is refused under — because the spare it takes is
		// this hold's own demand, the exact one the replace stands for, taken
		// ahead of every unreserved write.
		h.left--
		h.p.held.Add(-1)
		if h.slack > 0 && h.left < h.slack {
			// This take draws the trail of the hold — the slack portion is
			// its last spares — so the pool's slack figure goes with it
			// and the content goal keeps naming only what the write still
			// genuinely owes: a take of the split's own portion leaves the
			// slack counted, for a displaced write may still draw it.
			h.slack--
			h.p.slack--
		}
		id, claimed := h.p.popLocked(Content)
		h.p.mu.Unlock()
		awaitRelease(claimed)

		if err := h.p.m.set.Take(id); err != nil {
			return 0, fmt.Errorf("segment: the hold took spare %d: %w", uint64(id), err)
		}
		return id, nil
	}
	spent := h.left <= 0
	h.p.mu.Unlock()

	if spent {
		// The hold spent its own spares and takes as an unreserved one does:
		// one rule for every unreserved take, kept in one place — and the
		// unreserved take rechecks the stopped flag this take released the
		// lock before.
		return h.p.Take(Content)
	}
	return 0, &core.NoSpaceError{Limit: core.LimitSpare, Missing: 1, Unit: core.UnitSegments}
}

// Replace returns one spare to the hold: its reserved write was rolled short
// by the stream's other writes instead of its own, so the reservation takes
// a replacement ahead of every unreserved write. It raises the hold without
// refusing, even against a pool with no spare ready: the unreserved takes are
// then refused until the refill catches up. When a reserved roll was caused
// by interleaving is not the pool's to know — the roll, or the caller above
// it, decides and calls Replace.
func (h *Hold) Replace() {
	h.p.mu.Lock()
	if h.closed {
		h.p.mu.Unlock()
		return
	}
	h.left++
	h.p.held.Add(1)
	h.p.mu.Unlock()

	h.p.Kick()
}

// Left returns the spares the hold still owes the reservation: what a roll of
// its own may take from it, and the figure a replacement is measured against.
func (h *Hold) Left() int {
	h.p.mu.Lock()
	defer h.p.mu.Unlock()
	return h.left
}

// IsEmpty reports whether the hold is a covered write's handle no transfer
// has filled: a roll under it is classified as unreserved. A handle a
// transfer filled is a real hold from then on, spent or not.
func (h *Hold) IsEmpty() bool {
	h.p.mu.Lock()
	defer h.p.mu.Unlock()
	return h.empty && !h.filled
}

// Close returns the hold's left spares to unreserved takes. It is idempotent,
// and safe after the pool's Stop, which leaves them accounted and on disk
// for the next open to re-adopt.
//
// A return that frees a spare fires the spare wake: the spares it frees
// need no landing to become takeable — the unreserved take reads them
// past held — and a caller parked on the shortage, a worker whose
// re-append a hold's spares refused, retries at once rather than at its
// own tick, which a clock-driven test never advances. An empty handle
// returns nothing and wakes nobody.
func (h *Hold) Close() {
	h.p.mu.Lock()
	if h.closed {
		h.p.mu.Unlock()
		return
	}
	returned := h.left
	h.closed = true
	h.p.held.Add(-int64(h.left))
	h.p.slack -= int64(h.slack)
	h.slack = 0
	h.left = 0
	h.p.mu.Unlock()

	if returned > 0 {
		h.p.wakeSpare()
	}
}

// wantRecycle reserves a slot for a recycled spare in the first class short of
// its target — reserve, then headroom, then content, whose target the holds
// and the refused asks ride above — counting
// the ready spares and the reservations in flight together. It answers false
// when no class is short or the pool is stopped, and the reservation it takes
// when it answers true is what recycled spends and recycleFailed gives back.
//
// It is allowed before Start: open's emptying retires segments before the
// pool starts, and a recycle syncs its own rename's directory entry, so the
// spare a recycle lands is durable whatever the pool's own start sync was
// for — the re-adopted spare's case Adopt stands on. The reservation it
// takes also holds the pool's waits open for the recycle's steps: see
// recyclingLocked.
//
// ponytail: a make in flight is invisible to the reservation. refill picks
// its class, sets the slot aside and runs Make outside the mutex, and over
// that window wantRecycle still counts the class short, so a recycle can
// reserve a slot a make is already filling and land the pool one spare over
// its target. Ceiling: one spare per overlap, held ready and re-adopted at
// the next open rather than spent. Upgrade to a making-class field counted
// beside incoming, once a trace shows an overlapped recycle costing storage
// that mattered.
//
// decision: any class short of its target wants the recycle, not the content
// class alone. "The pool is below its target" is one rule for the three
// classes a spare serves, and the bootstrap's `spare_target` names only the
// content target without saying which class it sizes; a recycle that could not fill a short
// headroom or reserve would leave the journal one spare less able to free
// space, for a whole segment's worth of no new allocation. Withdrawn if the
// RFC's author restricts recycling to the content class, which these two
// methods then answer for Content alone.
func (p *Pool) wantRecycle() (Class, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped {
		return 0, false
	}
	switch {
	case len(p.ready[Reserve])+p.incoming[Reserve] < p.t.Reserve:
		// The reserve first, unlike the refill's makes: a recycle is a
		// retirement's segment, and a retirement gives the repack reserve
		// back what its copies spent (RFC 1 sections 6 and 7.2), so the next
		// pass at the limit, where nothing else makes a spare, has one.
		p.incoming[Reserve]++
		return Reserve, true
	case len(p.ready[Reconcile])+p.incoming[Reconcile] < p.t.Reconcile:
		// The reconcile spare before the content class: its replacement is
		// made as soon as it is taken, so one is on disk before the next
		// open can need it, and a retirement's segment is the cheapest
		// spare there is.
		p.incoming[Reconcile]++
		return Reconcile, true
	case len(p.ready[Headroom])+p.incoming[Headroom]+int(p.holdTaken.Load()) < p.t.Headroom:
		// The open's held takes count here as the refill counts them: a
		// reserved slot a held take occupies is a slot the recycle would
		// double-fill.
		p.incoming[Headroom]++
		return Headroom, true
	case len(p.ready[Content])+p.incoming[Content] < p.contentGoalLocked():
		// Content counts what holds demand and what a refused Hold asked,
		// exactly as the refill does: a recycle filling a slot is worth what
		// a made spare in it is.
		p.incoming[Content]++
		return Content, true
	}
	return 0, false
}

// recycled puts a recycled spare — already in the ledger as a spare under its
// fresh id — into class c, spending the reservation wantRecycle took, worth
// what a made spare in the class is: a content spare that makes up the
// demand level clears it, as a made one does, so a refusal the recycle
// served is not served a second time. After Stop it is still
// appended, accounted and on disk, as refill's own made spare is: the next
// open re-adopts it. The landing wakes the waiters and moves the settle
// generation, so a waiter parked behind the recycle reads the spare it waited
// for, but it is not a pass's end: filling is left as it stands, for a refill
// pass may be running beside the recycle, and a landing that cleared it would
// let a waiter read that pass as finished and refuse for the spare it is still
// making.
func (p *Pool) recycled(id core.SegmentID, c Class) {
	p.mu.Lock()
	p.incoming[c]--
	p.ready[c] = append(p.ready[c], id)
	p.mirrorReady(c)
	// decision: a recycled segment lands conditioned. A segment sealed full
	// had its blocks written by its records up to its last one and by its
	// trailer at the cap, so at most the gap the last record did not fill is
	// unwritten — a few extents' conversion, never a cap's — and rewriting
	// the whole cap with zeros would pay the fill that recycling exists to
	// save (RFC 28 §2.2: "it needs no zero-fill"). Overturned by a recycled
	// segment seen costing a Sync its metadata commit beyond its first few.
	p.gradeLocked(id)
	p.wakeConditionerLocked()
	if c == Content {
		p.settleDemandLocked()
	}
	p.settles++
	p.settled.Broadcast()
	p.mu.Unlock()
	// A recycled spare serves a parked caller as a made one does.
	p.wakeSpare()
}

// recycleFailed gives a recycle's reservation back: the class the recycle
// could not fill is short again, and the kick lets the worker make a spare
// for it instead.
func (p *Pool) recycleFailed(c Class) {
	p.mu.Lock()
	p.incoming[c]--
	p.mu.Unlock()

	p.Kick()
}

// Kick wakes the refill worker, coalescing: one kick that arrives while a
// pass runs holds the next. The worker checks done between its makes, so a
// kick after Stop is a drop. The enqueue runs under mu and marks the pass it
// promises, so a waiter arriving between a kick and the pass it asked for
// parks for that pass's settle rather than reading the pool as idle and
// short; a kick dropped on a stopped pool promises nothing.
func (p *Pool) Kick() {
	p.mu.Lock()
	if !p.stopped {
		p.filling = true
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
	p.mu.Unlock()
}

// ReadyContent returns the content spares an unreserved take can still reach:
// the ready ones less the spares owed to open holds, zero when the difference
// is empty. It takes the pool's lock briefly and makes no I/O, so it costs
// only the read — the same domain Take and Hold decide in, whose outcome a
// snapshot of this value approaches but cannot stand in for.
func (p *Pool) ReadyContent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(len(p.ready[Content])-int(p.held.Load()), 0)
}

// MakingContent returns the content spares being made, counted from before
// the maker reserves their cap against the maximum until the spare lands or
// fails: a snapshot can see a make whose cap is not reserved yet. It takes
// the pool's lock briefly and makes no I/O.
func (p *Pool) MakingContent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.making
}

// BorrowHeadroom records that an open's re-appends took n headroom spares,
// which the refill, or a retirement's recycle, makes again: HeadroomShort
// reports at most this many, and the count only falls as the headroom
// refills. It is called once, before Start.
func (p *Pool) BorrowHeadroom(n int) { p.borrowed.Store(int64(n)) }

// BorrowHeadroomSpares adds n to the headroom spares an open took through
// the reserve's fallback after its open began: the figure HeadroomShort
// caps itself at, so a later drawing open rides the same count the
// continuation wired without overwriting one another.
func (p *Pool) BorrowHeadroomSpares(n int) { p.borrowed.Add(int64(n)) }

// HeadroomShort is how many of the spares an open borrowed from the headroom
// are still to make again: the headroom's shortfall against its target, read
// from the maintained counts without a lock, capped at what the open took. It
// reads zero for a pool whose open borrowed none, however short the headroom
// runs afterwards, and for one the refill has restored.
func (p *Pool) HeadroomShort() int {
	short := p.t.Headroom - int(p.readyN[Headroom].Load()) - int(p.holdTaken.Load())
	return int(max(min(int64(short), p.borrowed.Load()), 0))
}

// fullDeviceAnswer is the answer a refused spare take owes a full device: the
// platform's own ENOSPC, wrapped so errors.Is holds for syscall.ENOSPC and not
// for core.ErrNoSpace, or nil when the device has room or a full-size retired
// segment is to hand, whose recycle is the spare. It takes p.mu and the
// retirer's lock, so the caller holds neither.
//
// decision: the flag stays set after space is freed outside the journal, until
// a kicked make succeeds, and Hold kicks the refill only in its defer after
// answering, so the first write after the space returns may get ENOSPC where
// one retry-later would have served it. Overturned by ENOSPC answers observed
// while the device has free space.
func (p *Pool) fullDeviceAnswer() error {
	if p.DeviceFull() && !p.retiredToHand() {
		return fmt.Errorf("%w: making one failed for lack of device space: %w", ErrNoSegmentForTheRoll, syscall.ENOSPC)
	}
	return nil
}

// DeviceFull reports whether a make has failed with ENOSPC and no spare has
// been made since — "making a spare failed with ENOSPC" being the state a
// roll that finds no full-size retired segment to hand answers ENOSPC with,
// until a spare is made again. A failure of another kind after the ENOSPC
// does not clear it: no full-size spare has appeared. The other half of that
// state — whether a retirement has since handed one — is the retirement
// executor's, not the pool's.
func (p *Pool) DeviceFull() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deviceFull
}

// journalRefuses answers the NoSpaceError the journal's own maximum owes a
// spare the maker has not yet drawn, or nil when making one is affordable:
// the maker's reservation read in its own critical section, so the roll that
// finds no spare ready names the limit that cannot be refilled rather than
// the pool's own `spare`, which clears on the pool's own.
//
// decision: the answer is given only while the content class holds nothing
// the pool can still serve or refill on its own — a spare owed to an open
// hold is one the hold's release, its rolls or a Replace can hand back, and
// an outstanding ask a refused Hold recorded is one the refill owes, and a
// content make in flight already holds the reservation that leaves the
// maximum refusing the next, and a content recycle in flight lands a spare
// with no make at all, so a shortage that owes spares to itself is
// named `spare` however tight the journal. Overturned by a hold or an ask
// whose spares can never be served back, which would strand its holders
// retried on the journal's name.
//
// decision: the answer is read at one instant and trades liveness for data
// the way the caller's fail-whole does. A retirement already queued that
// would free the bytes the maximum lacks, a short sealed segment the worker
// is about to unlink rather than a full-size one it would recycle, counts for
// nothing here, because the caller's recycle test sees only full-size
// retirees: a window can fail whole at the maximum a moment before that
// unlink would have let its roll through. A content make that fails between
// the ledger's read and the pool's is the same: its reservation counted at
// the first read and is gone by the second, so the roll is answered with the
// maximum the failure has just made room under. Overturned if windows failed
// at the maximum show up while the retirer's queue holds such a segment, or
// right after a failed make, which would ask the check to wait on the
// queue's unlinks, or to read the ledger again, instead.
func (p *Pool) journalRefuses() *core.NoSpaceError {
	// The ledger is read before the pool: a content make is counted in
	// flight before it reserves its cap, and a recycle before it touches the
	// set, so the reservation that makes the
	// ledger refuse is one the pool still counts, or one whose spare has
	// landed by the time the pool is read (a failed one is the decision
	// above). Read the other way round, a make reserving between the two
	// reads would be answered as the limit.
	ns, refused := p.m.set.RefusesSpare(p.m.max)
	if !refused {
		return nil
	}
	p.mu.Lock()
	callable := len(p.ready[Content]) > 0 || int(p.held.Load()) > 0 || p.pending > 0 || p.making > 0 || p.incoming[Content] > 0
	p.mu.Unlock()
	if callable {
		return nil
	}
	return ns
}

// countSpareRefusal raises the spare-refusal counter. The pool never calls
// it: only a roll that drew its final answer `spare` does, for a missed
// content take that a fallback served is no refusal.
func (p *Pool) countSpareRefusal() {
	p.spareRefusals.Add(1)
}

// Check compares the ready counts Counters reads with the ready lists they
// mirror, for every class, under mu, and reports the first that differs naming
// the class. It is the pool's verification of last resort, as Set.Check is the
// set's: a path that changes a list and forgets to store its count leaves
// Counters wrong for good and no other figure shows it.
func (p *Pool) Check() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := Content; c <= Reserve; c++ {
		if got, want := p.readyN[c].Load(), int64(len(p.ready[c])); got != want {
			return fmt.Errorf("pool: the %s class counts %d ready spares and holds %d", c, got, want)
		}
	}
	return nil
}

// mirrorReady stores class c's ready count where Counters reads it; the
// caller holds mu.
func (p *Pool) mirrorReady(c Class) {
	p.readyN[c].Store(int64(len(p.ready[c])))
	if c == Headroom {
		// The borrowed cap only falls: once the headroom stands at its
		// target the borrow is made again, and a later take of a headroom
		// spare is the ordinary running of the pool, never the open's debt.
		short := p.t.Headroom - len(p.ready[Headroom]) - int(p.holdTaken.Load())
		p.borrowed.Store(min(p.borrowed.Load(), int64(max(short, 0))))
	}
}

// Counters returns the pool's maintained counters: atomic loads, taking no
// lock, the counts read as maintained state, no walk of any class. The fields
// are read one after another, so a move between two shows in one and not the
// other.
func (p *Pool) Counters() PoolCounters {
	return PoolCounters{
		Spares:              p.readyN[Content].Load(),
		SparesReady:         p.sparesReady.Load(),
		HeadroomBytes:       p.readyN[Headroom].Load() * p.m.set.cap,
		RepackReserveBytes:  p.readyN[Reserve].Load() * p.m.set.cap,
		ReconcileBytes:      p.readyN[Reconcile].Load() * p.m.set.cap,
		Held:                p.held.Load(),
		SpareRefusals:       p.spareRefusals.Load(),
		HeadroomSparesShort: int64(p.HeadroomShort()),
		ReadyConditioned:    p.cond.readyN.Load(),
		TakesConditioned:    p.cond.takesConditioned.Load(),
		TakesAllocated:      p.cond.takesAllocated.Load(),
	}
}

// Targets returns the spare targets the pool keeps each class at.
func (p *Pool) Targets() Targets { return p.t }

// SparesReady reports whether the pool has reached every target at least once
// since it started, or stopped short of them for good: a make a full device or
// the journal's maximum refused, or a journal that is read-only, which makes
// no more spares until it is reopened. It is an atomic read, so a caller may
// poll it without taking the pool's lock. It stays true once set; a caller
// that needs the pool at its goal now waits on WaitSpares.
func (p *Pool) SparesReady() bool { return p.sparesReady.Load() }

// LastMakeError returns the error of the most recent failed spare make, or
// nil once a make has succeeded. It is an atomic read, so a caller may poll
// it without taking the pool's lock. A caller reads it beside SparesReady:
// while that is false, this names why the pool cannot reach its targets.
func (p *Pool) LastMakeError() error {
	if e := p.lastMake.Load(); e != nil {
		return e.err
	}
	return nil
}

// WaitSpares blocks until every class holds the spares its refill's goal
// names, ready to take — the content class at the goal its own passes fill
// to, every open hold's spares beside the target and any ask a refused Hold
// still owes — or the pool reports it cannot reach that goal: no pass is
// running, none is queued, and a class still holds fewer ready spares than
// it — or the pool has stopped. It returns nil once no class is
// ready-short, core.ErrClosed once the pool has stopped, the context's error
// once it is done — checked before every other answer — and the spare
// refusal naming LimitSpare when the pool stands idle and short. The pool is
// not idle while a recycle is placing a spare or a full-sized segment is
// queued with the retirer: the wait parks behind either. It counts no recycle
// reserved but not landed as a ready spare, so it reads only what a roll can
// take.
//
// decision: the content class is read at the refill's held-aware goal rather
// than the bare target, because that is where the pool's own passes settle, and
// a wait that read the target alone answered nil while a pass was still
// making toward the goal an open hold had raised — short of exactly the count
// a caller waiting beside a reservation waits for. The wait is test-facing
// only, so its reading may follow what its waiters prove.
//
// decision: the wait is event-driven, woken by a settle, a recycle's landing
// or a Stop. The mechanism is a condition under the pool's own mutex,
// broadcast by every refill pass on its way out, by every landed recycle and
// by Stop, and the fill the pool promises — a pass a kick has queued, a
// recycle that has reserved its slot, a full-sized segment queued with the
// retirer — is marked before any waiter can read the pool as idle, so a wait
// parks for the event of the work it raced and never answers promised work as
// a shortage. A wait over a pool already idle reads its state and returns
// without parking at all, and no polling measures anything.
//
// decision: a wait parks behind a queued full-sized segment until a settle, a
// landing or a stop wakes it, however long that retirement takes. A
// retirement that keeps failing a step, or held by a read-only interval,
// leaves the wait parked until its context ends or the pool stops, where an
// idle pool would have answered the refusal at once. The repack copier waits
// here when its reserve roll is refused, and a repack holds claims, so a
// retirement refused for another path's claim is not counted as handed: the
// retirer marks it, kicks the pool, and the wait reads the pool again and
// refuses, rather than park on a holder that may itself be this caller; a read-only journal's queue is not counted either, its retirements being refused. The
// retirer is asked with the pool's lock released, for the retirer's lock is
// never taken under it, and the settle generation tells the wait whether
// anything moved while it asked. The ceiling is the operation's deadline,
// which every wait on a client operation's path must end at, so a copy's
// park is bounded by the context it carries; the retirer retries a failing
// segment once a second until then. A context with no deadline, which
// the engine's own wait treats as unbounded, waits until the pool stops. Withdrawn once a trace shows a repack
// copy parked to its deadline behind a retirement that kept failing.
//
// decision: the wait guarantees one thing only — that every class holds its
// goal of ready spares, and that the pool is not mid-fill when it says so.
// It is not a promise the caller's next roll lands: a hold that claimed all
// the ready spares makes an unreserved take refuse with the pool at its
// goals, and a recycle reserved in flight can leave a class short again
// the moment its settles — the wait reads ready counts, not what a recycle
// claims, so it can answer nil while a waiter's roll is refused either way.
// Neither deadlock nor hang comes of it: a refusal is the caller's retry, and the
// next settle answers the move. Overturned only by a caller that needs the
// wait to promise the roll: then the predicate must count what holds and
// recycles claim.
//
// decision: the wait is a test-facing surface only. The journal whose writes
// are refused for want of a spare answers retry, never waits (RFC 1 §3), so
// no production write reaches this; the open's loss pass waits on
// WaitRecordSpares instead, for its streams' spares and not this goal. A
// caller that only needs to know the pool has settled reads SparesReady.
func (p *Pool) WaitSpares(ctx context.Context) error {
	return p.wait(ctx, p.readyShortLocked, p.shortAtLocked)
}

// WaitIdle blocks until the pool writes nothing in the background: no refill
// pass running or queued, no make or recycle in flight, and, in a pool that
// conditions, every ready spare conditioned. WaitSpares answers once the
// ready counts reach the goal, which a make started for a refused Hold's
// ask can outlive: the goal falls back when the hold's retry is served, and
// the spare still lands, and is conditioned, after. It returns nil once
// idle, ErrClosed once the pool stopped, and the context's error once it is
// done; idleness is read before the context, so a done context still
// answers nil from an idle pool.
//
// decision: a test-facing surface only, for a measurement that must not
// time the pool's own writes; nothing in the journal waits on it. A
// conditioning that fails leaves its spare allocated and the pool never
// idle, so the caller bounds the wait with its context.
func (p *Pool) WaitIdle(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.settled.Broadcast()
		p.mu.Unlock()
	})
	defer stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		switch {
		case p.stopped:
			return core.ErrClosed
		case !p.filling && p.making == 0 && p.recyclingLocked() == 0 &&
			(p.cond.clock == nil || (p.cond.id == 0 && p.nextToConditionLocked() == 0)):
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		}
		p.settled.Wait()
	}
}

// WaitRecordSpares blocks until the pool holds n spares a header-only
// record's roll can take — unreserved content spares and headroom ones, the
// two classes drawSpare tries — and answers as WaitSpares does otherwise: the
// spare refusal naming LimitSpare and the segments still missing, once the
// pool stands idle short of n, ErrClosed once it stopped, the context's error
// once it is done. A count above what the pool ever keeps ready waits for
// that many instead, so a plan over more streams than spares lands what the
// spares cover and the next open finds those records named.
//
// decision: the open's loss pass waits here rather than for the pool's
// whole goal, for the records it owes are few header-only ones and one
// spare per stream they append on holds them: a device near full that
// makes those spares and no more still opens, where a wait for the goal
// refused it on every retry. The wait promises the spares are ready when it
// returns, not that each roll lands — a take racing it can claim one, and
// the roll's own refusal answers then. Overturned by an open that must
// append more than a segment of records on one stream before it serves.
func (p *Pool) WaitRecordSpares(ctx context.Context, n int) error {
	n = min(n, p.t.Content+p.t.Headroom) // the most the pool ever keeps ready
	return p.wait(ctx, func() bool { return p.recordShortLocked(n) }, func() int64 {
		return int64(n - p.recordReadyLocked())
	})
}

// WaitReserveSpare blocks until the pool holds a ready spare of the repack
// reserve, and answers as WaitSpares does otherwise: the spare refusal naming
// LimitSpare and one segment missing once the pool stands idle with none,
// ErrClosed once it stopped, the context's error once it is done.
//
// decision: the open's copies wait here rather than for the pool's whole
// goal, for each draws one reserve spare and no other class: a device whose
// maximum leaves the content class short after the headroom and the reserve
// are made still opens, where a wait for the goal refused the copy over a
// reserve spare already ready. The wait promises the spare is ready when it
// returns, not that the take lands — a take racing it can claim the spare,
// and the take's own refusal answers then. Overturned by a copy that draws
// from a class other than the reserve.
func (p *Pool) WaitReserveSpare(ctx context.Context) error {
	return p.wait(ctx, func() bool { return len(p.ready[Reserve]) < 1 }, func() int64 { return 1 })
}

// recordReadyLocked is the spares a header-only roll can take: the content
// spares past those the open holds keep for their reservations, and the
// headroom spares. The caller holds mu.
func (p *Pool) recordReadyLocked() int {
	return max(len(p.ready[Content])-int(p.held.Load()), 0) + len(p.ready[Headroom])
}

// recordShortLocked reports whether the pool holds fewer than n spares a
// header-only roll can take. The caller holds mu.
func (p *Pool) recordShortLocked(n int) bool {
	return p.recordReadyLocked() < n
}

// wait is the settle-driven wait both public waits run: it parks until short
// reads false, answering the spare refusal with missing segments once the
// pool stands idle and short. The caller does not hold mu.
func (p *Pool) wait(ctx context.Context, short func() bool, missing func() int64) error {
	p.mu.Lock()
	switch {
	case p.stopped:
		p.mu.Unlock()
		return core.ErrClosed
	case !p.started:
		p.mu.Unlock()
		return &core.NoSpaceError{Limit: core.LimitSpare, Missing: 1, Unit: core.UnitSegments}
	}

	// A done context is answered by its wake: the waiter below sends one on
	// Done, and the loop's first check of it returns. The waiter runs until
	// the wait returns, so a wake it sends late — after the answer a settle
	// already carried — finds nobody parked and is gone by its return.
	answered := make(chan struct{})
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				p.mu.Lock()
				p.settled.Broadcast()
				p.mu.Unlock()
			case <-answered:
			}
		}()
	}

	for {
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			close(answered)
			return err
		}
		// decision: the context's error is answered first on every wake —
		// including a wake a cancel sent over a state the pool changed
		// since — because a caller that stopped waiting is done whatever
		// the pool did. A stopped pool answers ErrClosed before any settle
		// the stop itself sent, so a waiter woken by a stop reads the stop
		// and not the pool's last-word shortage: the wait is over, and a
		// caller that retried on a shortage would retry a pool that is gone.
		if p.stopped {
			p.mu.Unlock()
			close(answered)
			return core.ErrClosed
		}
		if !short() {
			p.mu.Unlock()
			// A pass that filled while the caller was arriving still counts:
			// the wait answer is the pool's word, not the caller's timing.
			// The ready counts, not the refill's, are what it reads: a spare a
			// roll can take is the wait's whole subject.
			close(answered)
			return nil
		}
		if !p.filling && p.recyclingLocked() == 0 {
			// No pass is running and none is queued, and no recycle is
			// placing a spare. A full-sized segment queued with the retirer
			// is a recycle still to come, which the pass left to the
			// retirement and which reserves nothing yet, so the retirer is
			// asked before the pool's word is given. It is asked with mu
			// released, for the retirer's lock is never taken under the
			// pool's; a settle that landed meanwhile, or any promise made,
			// sends the wait back to read the pool again.
			if r, gen := p.retirer, p.settles; r != nil {
				p.mu.Unlock()
				handed := r.fullToWaitOn()
				p.mu.Lock()
				if p.settles != gen || p.filling || p.recyclingLocked() != 0 || p.stopped || ctx.Err() != nil {
					continue
				}
				if handed {
					// The queued recycle's landing, its failure or the drop
					// that empties the queue each settle or kick the pool.
					p.parked++
					p.settled.Wait()
					p.parked--
					continue
				}
			}
			// The pool holds fewer ready spares than its targets name and
			// promises none: the pool's own word for where its fill stopped —
			// whether the wait arrives before the settle's wake or after it —
			// is the refusal to answer, for a caller that cannot wait for a
			// refill nothing queued will run. A recycle in flight holds the
			// question open the same way: its spare comes without a kick, so
			// to refuse behind one is to answer no-space for a spare the
			// retirement is landing. The next kick refills, and a caller that
			// wants to ride it calls again.
			refusal := &core.NoSpaceError{Limit: core.LimitSpare, Missing: max(missing(), 1), Unit: core.UnitSegments}
			p.mu.Unlock()
			close(answered)
			return refusal
		}
		p.parked++
		p.settled.Wait()
		p.parked--
	}
}

// recyclingLocked is the recycles in flight: each holds one incoming slot
// from wantRecycle until it lands or fails. The caller holds mu.
func (p *Pool) recyclingLocked() int {
	return p.incoming[Headroom] + p.incoming[Reserve] + p.incoming[Content]
}

// readyShortLocked reports whether the pool holds, ready to take, fewer
// spares than a wait waits for — the headroom and reserve classes at their
// targets, the content class at the refill's held-aware goal, every open
// hold's spares beside the target and any ask a refused Hold still owes.
// The count a wait answers by is what the refill itself fills to, which its
// own shortness does not: a recycle reserved in flight fills a class
// without holding it, and its failure leaves the class short again, which
// the kick it sends turns into a pass and so a settle. A wait reads the
// spares a roll can take now, and the next settle or landing answers whatever
// moved. The caller holds mu.
func (p *Pool) readyShortLocked() bool {
	switch {
	case len(p.ready[Headroom])+int(p.holdTaken.Load()) < p.t.Headroom:
		// The held takes count exactly as the refill's own headroom gate
		// counts them: a wait answers by the accounting the pool fills to,
		// never by ready spares the holds already stand in.
		return true
	case len(p.ready[Reserve]) < p.t.Reserve:
		return true
	case len(p.ready[Reconcile]) < p.t.Reconcile:
		return true
	case len(p.ready[Content]) < p.contentGoalLocked():
		return true
	}
	return false
}

// shortAtLocked returns how many segments a settled-short pool still owes
// across its classes, counted as the refill chooses them. The caller holds mu.
func (p *Pool) shortAtLocked() int64 {
	var missing int64
	// The held takes count in the same headroom term the wait's own shortness
	// reads, so a refusal's missing number never counts a headroom the
	// holds already fill.
	if d := p.t.Headroom - len(p.ready[Headroom]) - int(p.holdTaken.Load()); d > 0 {
		missing += int64(d)
	}
	if d := p.t.Reserve - len(p.ready[Reserve]); d > 0 {
		missing += int64(d)
	}
	if d := p.t.Reconcile - len(p.ready[Reconcile]); d > 0 {
		missing += int64(d)
	}
	if d := p.contentGoalLocked() - len(p.ready[Content]); d > 0 {
		missing += int64(d)
	}
	return missing
}

// settle records a refill pass on its way out — or a Stop — as the pool's
// settle event, waking every waiter: whatever a pass left the pool at is now
// what a waiter reads. A kick the pass leaves queued still promises the pass
// it asked for, so the pool settles as filling only when its kick channel is
// empty: a waiter arriving between a settle and the pass the queued kick
// will run parks for that pass, and is not answered as a shortage the queued
// retry will lift. It takes mu, so no caller of it holds it.
func (p *Pool) settle() {
	p.mu.Lock()
	p.settleLocked()
	p.mu.Unlock()
}

// settleLocked is settle for a caller that holds mu: the broadcast reaches the
// waiters before the state the caller built is let go of.
func (p *Pool) settleLocked() {
	p.filling = len(p.kick) > 0
	p.settles++
	if p.started && !p.stopped && !p.readyShortLocked() {
		p.sparesReady.Store(true)
	}
	p.settled.Broadcast()
}

// latchSparesReadyLocked sets the startup latch for a pool that will make no
// more spares until it is reopened: a read-only journal, a full device or
// the journal's maximum. The caller holds mu.
func (p *Pool) latchSparesReadyLocked() {
	if p.started && !p.stopped {
		p.sparesReady.Store(true)
	}
}

// Stop closes the pool and joins the worker. A make in flight completes
// first, and its spare is held — accounted, on disk — for the next open to
// re-adopt, unless it is a conditioned make still writing its fill: that one
// writes no further chunk and starts no further sync, its file unlinked and
// its reservation returned, so Stop waits for at most fillPiece bytes of
// zeros to reach the device rather than a whole cap's (fillPiece says where
// that bound does not hold). A conditioned make already past its fill
// completes as any make does, its last sync covering at most one fillPiece.
// Stop removes no spare: the untaken ones stay in the ledger and on disk.
// After Stop, Take and Hold return core.ErrClosed, and Start and Kick are
// no-ops.
func (p *Pool) Stop() {
	p.stop.Do(func() {
		p.mu.Lock()
		p.stopped = true
		p.cancelHalt()
		p.settleLocked()
		p.mu.Unlock()
		close(p.done)
	})
	p.wg.Wait()
}

// spareRetryInitial is the first wait before a failed make is retried while
// the startup latch is unset; it doubles per failure up to spareRetryMax, the
// read-only probe's own interval.
const (
	spareRetryInitial = time.Second
	spareRetryMax     = core.ProbeInterval
)

// worker is the refill: on each kick it makes spares, one at a time, until
// every class is at its target or a make fails — then it waits for the next
// kick, which every take, refused or not, sends. Making a segment never
// reaches the write path; making spares here is what keeps that true.
//
// While the startup latch is unset, a failed make is also retried on the
// pool's clock with a backoff: an unready node takes no traffic, so no take
// would kick the pool, and a device that recovers a moment later would
// otherwise leave readiness at starting until a restart. Once the latch is
// set, retries are demand-driven as before: every take, refused or not,
// every replacement, the kick a retirement makes and the one the retirement
// queue's draining makes. A read-only journal stays so until it is closed
// and reopened, and the reopen builds a new pool, so a pool never sees the
// check clear and no read-only interval is retried.
func (p *Pool) worker() {
	defer p.wg.Done()

	var retry <-chan struct{}
	backoff := time.Duration(0)
	for {
		select {
		case <-p.done:
			return
		case <-p.kick:
		case <-retry:
		}
		alive, failed := p.refill()
		if !alive {
			return
		}
		if !failed || p.SparesReady() || p.clock == nil {
			backoff, retry = 0, nil
			continue
		}
		// A make failed while the startup latch is unset: retry on the
		// pool's clock with a backoff, so a device that recovers a moment
		// later is found without traffic to kick the pool. A read-only
		// journal, a full device and the journal's maximum set the latch
		// in the pass that met them, so they never reach here.
		if backoff == 0 {
			backoff = spareRetryInitial
		} else {
			backoff = min(backoff*2, spareRetryMax)
		}
		retry = p.clock.After(backoff)
	}
}

// refill runs one pass. It returns alive false once the pool is stopped, so
// the worker exits; otherwise alive is true and failed says whether the pass
// ended on a make's error, which the worker retries while the startup latch
// is unset.
func (p *Pool) refill() (alive, failed bool) {
	for {
		// The queue is read before the class is chosen, not after: a recycle
		// lands its spare before it leaves the queue, so a read after the
		// choice can find the queue empty and the class short by a spare
		// that has already landed, and make a second one for the slot.
		toHand := p.retiredToHand()
		p.mu.Lock()
		if p.stopped {
			p.settleLocked()
			p.mu.Unlock()
			return false, false
		}
		// The headroom before the reserve here, the other way from a
		// recycle (see wantRecycle): a recycle is a retirement's segment and
		// returns the reserve what repack spent, while this pass makes a
		// spare where the device has room.
		// decision: the headroom and the reserve fill before the content
		// class, because they are what keeps a full journal able to free
		// space — the records that return space roll into them — so a pass
		// that made a content spare while a reserve sat short would trade a
		// permanent wedge for one more served roll. Withdrawn once spare
		// refusals show content rolls refused while a reserve was filling.
		var c Class
		switch {
		case len(p.ready[Headroom])+p.incoming[Headroom]+int(p.holdTaken.Load()) < p.t.Headroom:
			// The open's held takes count toward the headroom's target:
			// they stand on disk as segments, held for their unproven
			// predecessors, and a spare made over them would double-fill
			// the slot they occupy.
			c = Headroom
		case len(p.ready[Reserve])+p.incoming[Reserve] < p.t.Reserve:
			c = Reserve
		case len(p.ready[Reconcile])+p.incoming[Reconcile] < p.t.Reconcile:
			// The reconcile spare's replacement before any content spare:
			// the capacity rules make it as soon as the open takes it, and
			// a reserve, a headroom or a reconcile spare is what keeps a
			// full journal able to recover — a content spare only serves
			// one more roll.
			c = Reconcile
		case len(p.ready[Content])+p.incoming[Content] < p.contentGoalLocked():
			// Content fills above its target by what holds demand and what a
			// refused Hold asked: held spares are beside the target, not
			// inside it. The recycles in flight count too: the worker makes
			// no spare for a slot a recycle is filling.
			c = Content
		default:
			p.cond.stocked = true
			p.settleLocked()
			p.mu.Unlock()
			return true, false
		}
		fill := p.cond.clock != nil && (!p.cond.stocked || c == Headroom)
		p.mu.Unlock()
		if p.classHook != nil {
			p.classHook()
		}

		// decision: a read-only journal makes no spare, because RFC 1 §5.4
		// says it "takes no spare" and a read-only journal writes nothing it
		// need not. The check runs per make rather than once per pass, so a
		// journal that turns read-only mid-pass stops at the next make, and
		// it is asked only once a class is short — the class has been chosen
		// above — so a pool already at its target never asks. It is asked
		// holding no lock: it is the journal's own policy, not a function of
		// the capacity domain, and no lock of the domain may be held across
		// it. The one spare a read-only journal does make, the probe's (RFC 1
		// §5.4), is made through Maker.MakeOverMax, not this refill, so this does not
		// stop it. Withdrawn if that spare ever has to come from the pool, or
		// if the journal ever needs the refill to run while read-only.
		if p.readOnly != nil {
			if err := p.readOnly(); err != nil {
				p.log.Debug("segment: the pool made no spare: the journal is read-only",
					"err", err)
				// The pass ends rather than the worker: a read-only journal
				// stays so until it is reopened, which builds a new pool, so
				// the worker idles until Stop rather than exiting early. It
				// makes no more spares until then, so the startup latch is
				// set here: a node waiting on them would wait for nothing,
				// and journal_read_only names the state.
				p.mu.Lock()
				p.latchSparesReadyLocked()
				p.settleLocked()
				p.mu.Unlock()
				return true, false
			}
		}

		// decision: the pool grows only when no full-size retired segment is
		// to hand (RFC 28 §2.2, RFC 1 §6): a queued full-sealed segment is
		// recycled into this very slot, so the pass makes nothing and the
		// retirement queue's emptying, or an unlink's own kick, starts the
		// next. Ceiling: one queued full segment stalls every make even when
		// the pool is short by more than one, and so does a queued segment
		// whose claim another path holds, for as long as that claim lasts, a
		// queued segment held by a read-only interval, and one whose
		// retirement keeps failing and is requeued. The longest stall is
		// the queue's order: it drains in order, so a full segment queued
		// behind N early-sealed ones (each an unlink with a directory sync),
		// or held by a reader through the cache's Close, stops every make
		// until the worker reaches it, and each unlink's kick finds the full
		// set non-empty and returns; after a large repack N can be hundreds.
		// Upgrade: queue the full ids ahead of the early ones.
		// Withdrawn when spare refusals show rolls refused while a queued
		// recycle stays stuck.
		if toHand {
			p.settle()
			return true, false
		}
		// Make owns the pairing: an error returns no id, so the appends
		// below never see an id of 0 named by a failure.
		// A content make is counted in flight from before its reservation,
		// so a roll that reads the reservation in the ledger finds the make
		// in the pool; one the maximum already refuses is refused here, as
		// Make's own reserve would, and never counted, so a roll racing it
		// still reads the maximum as the limit nothing the pool runs clears.
		var (
			id      core.SegmentID
			err     error
			counted bool
		)
		if c == Content {
			if ns, refused := p.m.set.RefusesSpare(p.m.max); refused {
				err = fmt.Errorf("segment: making a content spare: reserve: %w", ns)
			} else {
				counted = true
				p.mu.Lock()
				p.making++
				p.mu.Unlock()
			}
		}
		// decision: the spares made before the pool first holds every class
		// at its goal — the stock a fresh open fills to, which the streams'
		// first segments are taken from — are conditioned at their making,
		// paid before the journal is busy and as the fill was paid before
		// spares had grades; only the refill behind a serving journal's takes
		// makes them allocated, for the conditioner to upgrade while it pays.
		// A headroom spare is conditioned at every making: the records it
		// serves are the ones that return space on a full filesystem, so its
		// first write must not need the filesystem to convert an unwritten
		// extent (RFC 1 §6), and the conditioner, paused under load, would
		// leave it allocated exactly then. Overturned by an open measured
		// waiting on that fill where a serving journal would rather take
		// allocated spares at once.
		if err == nil && fill {
			id, err = p.m.makeConditioned(p.halt)
		} else if err == nil {
			id, err = p.m.Make()
		}
		p.mu.Lock()
		if counted {
			// No broadcast here: a make runs only inside this fill pass, and
			// the pass's settleLocked is what wakes WaitIdle. A make started
			// outside a pass would need its own broadcast.
			p.making--
		}
		if p.stopped {
			// A made spare stays accounted and on disk; the next open
			// re-adopts it, so it is appended to the class the pass chose even
			// now. A failed one returned its reservation in its own cleanup
			// and appended nothing — an id of 0 would name no segment a take
			// could reach.
			if err == nil {
				p.ready[c] = append(p.ready[c], id)
				p.mirrorReady(c)
			}
			p.settleLocked()
			p.mu.Unlock()
			return false, false
		}
		if err != nil {
			// The state a roll reads as a full device is set by the ENOSPC
			// of a failed make and cleared only by a make that succeeds: a
			// failure of any other kind after it leaves the state standing,
			// for no spare has been made since the device filled.
			if errors.Is(err, syscall.ENOSPC) {
				p.deviceFull = true
			}
			// The opening spare is kept only while the maker can afford it:
			// a content make the journal's maximum or a full device refuses
			// drops it, so the pool settles at its target as it did before
			// the opening spare, and a wait does not read it short.
			var limit *core.NoSpaceError
			if c == Content && p.opening && (errors.Is(err, syscall.ENOSPC) || errors.As(err, &limit) && limit.Limit == core.LimitJournal) {
				p.opening = false
			}
			// A device answering EROFS to a make enters the read-only state
			// through the storage the journal wraps, but a device refusing
			// only its directory syncs would meet each make the same way for
			// as long as takes kick them, so the second of them in a row
			// enters the state with the refusal that met it, which the
			// journal's read-only condition then names. A make failing any
			// other step breaks the row: an ENOSPC'd allocation above all is
			// the full-device state this pass already keeps, never a segment
			// the device refused.
			//
			// decision: a make's failed directory sync is a read-only
			// trigger §5.4's own list does not name — it lists EROFS, a sync
			// or an append failing in the spare a stream took before any
			// sync of it succeeded, and a refused re-append open. It is
			// counted anyway because the spare's making is the one path
			// left the refused-segment idea covers: without it the journal
			// answers each kick with another refused make and no condition
			// ever names the device. The ceiling: entering is as sticky as
			// §5.4's state, read-only until the journal is reopened, so two
			// unrelated transient directory-sync failures with no spare made
			// between them wedge the journal until it is reopened. Overturn
			// when §5.4 is amended to name the trigger — this marker goes
			// with the amendment — or when a device is seen wedging on
			// transients alone, which the rule should then not catch.
			if errors.Is(err, ErrDirSyncRefused) {
				p.dirSyncRefused++
			} else {
				p.dirSyncRefused = 0
			}
			enter := p.dirSyncRefused == 2 && p.enterReadOnly != nil
			p.mu.Unlock()
			if enter {
				p.enterReadOnly(err)
			}
			// EROFS enters the read-only state through the storage wrap
			// during the make, and the second refused directory sync in a
			// row entered it above, so the check now reports it. Either way
			// the pool makes no more spares until the journal is reopened.
			readOnly := p.readOnly != nil && p.readOnly() != nil

			// The journal maximum's own refusal is the pool working as
			// configured; anything else is a fault to name.
			var ns *core.NoSpaceError
			atMax := errors.As(err, &ns) && ns.Limit == core.LimitJournal
			if atMax {
				p.log.Debug("segment: the pool did not make a spare", "err", err)
			} else {
				p.log.Warn("segment: the pool did not make a spare", "err", err)
			}
			p.mu.Lock()
			p.lastMake.Store(&makeError{err: err})
			// decision: a pass a full device or the journal's maximum stops
			// short sets the readiness latch: the pool is as stocked as the
			// space allows until space is freed, and a node waiting on it
			// would stay starting for nothing. A write past it meets the
			// refusal it would meet on any full journal. A read-only
			// journal sets it the same way: it makes no more spares until
			// it is reopened, and journal_read_only names the state.
			// Withdrawn if readiness must mean the targets themselves
			// were reached.
			if atMax || errors.Is(err, syscall.ENOSPC) || readOnly {
				p.latchSparesReadyLocked()
			}
			p.settleLocked()
			p.mu.Unlock()
			return true, true
		}
		p.ready[c] = append(p.ready[c], id)
		p.mirrorReady(c)
		p.lastMake.Store(nil)
		if fill {
			p.gradeLocked(id)
		} else {
			p.wakeConditionerLocked() // a made spare is of the allocated grade
		}
		// The spare that brings every class to its goal ends the stock, so a
		// take that lands before the pass's next look is refilled allocated.
		p.cond.stocked = p.cond.stocked || !p.readyShortLocked()
		if c == Content {
			p.settleDemandLocked()
		}
		p.deviceFull = false
		p.dirSyncRefused = 0
		p.mu.Unlock()
		// A landed spare is what a parked caller of OnSpare waits for: the
		// wake runs outside mu, so it sees the spare it names.
		p.wakeSpare()
	}
}

// contentGoalLocked is the ready and incoming content spares the refill
// keeps: every open hold's spares beside the target, and, while a refused
// Hold's ask stands above the target, that ask in its place, so the retry
// finds the ask free beside the holds. The goal reads the live ready and held
// counts against a level that does not move as spares land, so each landed
// spare closes the gap by exactly one. The caller holds mu.
//
// Beside the target the goal also keeps one opening spare until the first of
// the pool's streams takes its first segment, so that segment does not spend a
// target spare and the stream's first roll finds the target in stock. The
// holds ride inside that allowance rather than on top of it: the first write's
// own hold is for the opening spare, and counting both would make a spare that
// sits above the goal through the whole first segment.
//
// decision: one opening spare per pool, not one per stream, so a fresh or
// reopened journal holds one segment cap more than its targets until its first
// stream rolls, and the same footprint as before from then on. It cures the
// refusal a stream's first roll otherwise meets every open where the target
// leaves it one spare: its first segment takes that spare, and its first roll
// races the make that replaces it, which a fill faster than one make loses.
// The streams that open after the first draw on the target as every roll
// does, which holds while fewer than half the target's spares open at once.
// At the journal's maximum, or on a full device, the opening spare may not
// fit: the make that is refused for it drops it, and it is not kept again for
// that pool even once space is freed. Overturned by the owner of
// RFC 1 §6 ruling that the pre-roll footprint must stay at the target, or by
// refusals at the first roll of streams opening after the first, which would
// ask for one opening spare per stream at the cost of a cap each.
func (p *Pool) contentGoalLocked() int {
	opening := 0
	if p.opening {
		opening = 1
	}
	// The slack part of the holds — the spare an admission holds for a
	// piece its write may never draw — is subtracted from the target term,
	// not from the holds': the refill makes no segment for it, so the spare
	// it borrows is one the reduced target readies and its return leaves
	// the pool at its goal, never one over. The holds' own term keeps the
	// whole of held including slack, so a refused hold's demand stays
	// serviceable: the retry waits on ready − held, and held still names
	// every spare the pool owes — subtracting slack there would have made
	// ready − held fall short of the recorded demand by exactly the slack
	// and the refill settle there, never serving the retry.
	return max(p.t.Content-int(p.slack), p.pending) + max(int(p.held.Load()), opening)
}

// addOpening keeps the opening spare in the content goal for a stream built
// over the pool, unless a stream of the pool has already taken its first
// segment, and kicks a started pool to make it.
func (p *Pool) addOpening() {
	p.mu.Lock()
	if p.anyOpened || p.opening {
		p.mu.Unlock()
		return
	}
	p.opening = true
	started := p.started
	p.mu.Unlock()
	if started {
		p.Kick()
	}
}

// opened drops the opening spare from the content goal, for a stream is about
// to take its first segment, and reports whether this call dropped it. The
// goal only falls, so nothing is kicked.
func (p *Pool) opened() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := p.opening
	p.opening = false
	return was
}

// openingRefused gives the opening spare back to the content goal after the
// roll that dropped it installed no content segment, unless another stream
// has taken its first segment meanwhile, and kicks a started pool to make it:
// the take's own kick may already have run a pass that settled at the target
// alone.
func (p *Pool) openingRefused() {
	p.mu.Lock()
	p.opening = !p.anyOpened
	kick := p.opening && p.started
	p.mu.Unlock()
	if kick {
		p.Kick()
	}
}

// firstTaken records that a stream took its first segment: the pool keeps no
// opening spare from then on.
func (p *Pool) firstTaken() {
	p.mu.Lock()
	p.opening, p.anyOpened = false, true
	p.mu.Unlock()
}

// settleDemandLocked clears the demand level once the ready content spares
// hold the refused ask free beside the open holds: the refill has made it up,
// and the retry that finds it served clears it too. The level is cleared only
// then, never paid down per spare, so the goal does not fall while the ready
// count rises. A retry that a take beat to those spares is refused again and
// records its ask anew. The caller holds mu.
func (p *Pool) settleDemandLocked() {
	if p.pending > 0 && len(p.ready[Content]) >= int(p.held.Load())+p.pending {
		p.pending = 0
	}
}

// popLocked returns the spare a take of class c is handed, removing it from
// the ready list: the oldest one, or, in a pool that conditions, the oldest
// of the best grade ready (see pickLocked). The channel it returns beside it
// is non-nil when the spare was the one being conditioned, and the caller
// waits on it once it has left mu (awaitRelease). The caller holds mu and has
// checked the list is not empty.
func (p *Pool) popLocked(c Class) (core.SegmentID, <-chan struct{}) {
	return p.takeAtLocked(c, p.pickLocked(c))
}

// removeAtLocked removes the i-th ready spare of class c and returns it; the
// caller holds mu.
func (p *Pool) removeAtLocked(c Class, i int) core.SegmentID {
	id := p.ready[c][i]
	p.ready[c] = slices.Delete(p.ready[c], i, i+1)
	p.mirrorReady(c)
	if len(p.ready[c]) == 0 {
		// Release the slice's hold on the popped id, so a long-lived pool
		// does not pin one id's storage per take.
		p.ready[c] = nil
	}
	return id
}
