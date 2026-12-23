package segment

import (
	"container/list"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/lockorder"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// The cache's sentinel errors. A failed acquire names why the segment cannot
// be read, so the read's caller can answer missing, refused or gone.
var (
	// ErrSegmentGone is returned by Acquire of a segment whose Close has
	// started or whose file no longer exists. It is not retried: ids are
	// never reused, so the segment is gone for good. An acquire after the
	// cache's Shutdown returns ErrCacheClosed instead, whatever the segment's
	// own state.
	ErrSegmentGone = errors.New("segment: segment is closed for reclamation")

	// ErrCacheClosed is returned by Acquire after Shutdown. Nothing is
	// opened; the journal's operations are refused by its own close before
	// they reach here.
	ErrCacheClosed = fmt.Errorf("segment: descriptor cache is shut down: %w", core.ErrClosed)
)

// Descriptors is one journal's cache of open segment descriptors, bounded by
// the process's descriptor budget. Acquire returns a reference to the
// segment's descriptor, opening the file on a miss outside the mutex and
// counting the reopen; Release returns the reference and, when it is the last
// one, makes the descriptor evictable. Close(id) starts the segment's
// reference drain: it rejects new acquires of the segment and waits for the
// references its own readers hold, so the descriptor is closed — and the
// caller may free the segment's storage — before it returns.
//
// decision: the cache's mutex is none of RFC 1 §8.2's six domains. It is a
// leaf: never held across a storage call or a wait, and never held while
// another lock is (R69). The per-segment reference drain stands for the
// storage guard domain, which is why the storage guard's own ordering rules
// bind nothing here — nothing but the drain's wait runs while storage is
// freed.
//
// ponytail: one RWMutex around one cache-wide hit path and idle list per
// cache, with cross-cache reclaim round-robin through the budget rather than
// one process-wide idle list. Every hit still touches the lock's shared count.
// Shard the lock per segment range, or make the idle list process-wide, when
// the mixed read soak's profile shows contention on it or reopens concentrated
// in one journal.
type Descriptors struct {
	fs         storage.FS
	name       func(core.SegmentID) string
	budget     *core.DescriptorBudget
	unregister func()

	// rec is the lock-order recorder the cache's guard holds report to:
	// every Acquire reports its requested reference, granted or refused, and
	// Close's drain wait the one exclusive hold it takes. The zero value
	// records nothing; the reference and the drain work as they always did.
	rec atomic.Pointer[lockorder.Recorder]

	// decision: mu is a leaf — never held across a storage call or a wait,
	// never while another lock is; the reference drain above stands for the
	// storage guard domain. A hit holds it shared only long enough to find
	// the entry and add its reference, so readers of different segments do
	// not serialise on it; an exclusive hold is taken for opens, eviction,
	// drains, and the release that brings a descriptor's references to zero.
	mu      sync.RWMutex
	entries map[core.SegmentID]*descEntry
	idle    list.List // descriptors with an open file, in the order they became idle: newest at the front, oldest at the back

	open      atomic.Int64  // descriptors this cache holds open; moved under mu, read without it
	reopens   atomic.Uint64 // reads that reopened a closed segment; same
	totalRefs atomic.Int64  // references outstanding across the cache, for Shutdown's wait
	shut      bool
	shutDone  chan struct{} // closed by the Release that brings totalRefs to zero after Shutdown
	// shutFinished is made by the first Shutdown and closed when it returns,
	// so a concurrent or later Shutdown waits for the files to be closed.
	shutFinished chan struct{}

	// closeWaitHook is a test hook Close runs each time it parks on a
	// segment's drain, holding mu. It is set per cache through the package's
	// test exports before any goroutine uses the cache and never in
	// production; it must not call back.
	closeWaitHook func()

	// By descKind: opens made past the bound, and opens the system refused.
	overruns     [2]atomic.Uint64
	openFailures [2]atomic.Uint64
	// slotless counts the open descriptors that hold no budget slot, so a
	// miss closes one before it opens another (RFC 1 §7.4).
	slotless atomic.Int64
}

// descEntry is one segment's descriptor state: the file, nil when the
// descriptor is closed; the references outstanding on it; and the drain that
// makes Close(id) wait for them.
//
// decision: every field but refs, referenced, written and synced is guarded by
// the owning cache's leaf lock, the one the Descriptors marker names —
// including the ones a reader of the entry reaches through its Ref, which are
// first survivor-checked under that lock (refAfterOpen). refs is atomic so a
// hit pins the entry under the shared lock without serialising against other
// readers; a release takes the exclusive lock only when a descriptor's count
// reaches zero, to re-check it and run the last-reference tail. referenced is
// the reclaimer's second-chance mark, set on a hit and cleared on a scan.
// written and synced are lock-free atomics by design: a write and a sync
// through the same descriptor run on different references with no lock held,
// and their ordering carries the covered-write pin, so they are never written
// under the lock; dirty, their one read, runs in the reclaimer's scan alone,
// under it, behind the refs == 0 check — where no write through the entry can
// still be in flight to reorder against.
type descEntry struct {
	id       core.SegmentID
	file     storage.File // nil when the descriptor is closed
	refs     atomic.Int64 // references held; an in-progress open counts as one
	opening  *openCall    // non-nil while an open is in flight
	everOpen bool         // opened by this cache before, so the next miss is a reopen
	gone     bool         // Close(id) started: no new reference, never reopened
	// slot is false for an open made past the bound: its close gives no
	// budget slot back.
	slot bool

	// absent is set when an open failed not-exist: the file is proven gone,
	// so the entry drops from the map once its last reference releases — a
	// later Acquire would fail the same way, so nothing it could reach needs
	// a tombstone. A Close tombstone is the opposite: its file exists until
	// the caller unlinks it, so it stays for the Forget that ends the
	// retirement.
	absent  bool
	drained chan struct{} // set by Close(id) while references remain; closed by the last Release

	// referenced is the second-chance mark of the reclaimer's scan: a hit
	// sets it, and a scan that finds it set clears it and passes the entry
	// over once. The entry stays in the idle list while its descriptor is
	// open: an entry another reference holds or a dirty one stays linked, and
	// the reclaimer skips both — the first by its refs, the second by the
	// dirty check that is the pin's one rule.
	referenced atomic.Bool
	// tail is the token one release to zero takes to run the last-reference
	// tail. A drop that finds it held leaves the tail to that owner, which
	// re-checks refs under the exclusive lock and runs the tail once for the
	// zero state it finds.
	tail atomic.Bool
	idle *list.Element

	written atomic.Uint64 // writes issued through the descriptor, counted once each has landed
	synced  atomic.Uint64 // the highest written value a returned Sync covered, or that failed
}

// dirty reports whether a write issued through the descriptor has not been
// covered by a sync that returned or failed. The reclaimer's scan, behind
// its refs == 0 check, is its only read — under c.mu, where no write through
// the entry can still be in flight.
func (e *descEntry) dirty() bool { return e.written.Load() > e.synced.Load() }

// openCall is one in-flight open of a segment: the waiters' rendezvous and
// the outcome, written once by the opening Acquire before the channel closes.
// It is per open, not per entry, so a failed open's waiters keep its error
// even after a newer Acquire's miss has started its own.
//
// decision: err is written under the cache's mutex and published by the
// close of done, which the waiters synchronise on; a waiter reads only its
// own open's err, after <-done, never another's state. The mutex alone is
// not the publish: a waiter that had not yet parked when the open finished
// arrives at a closed done channel and still needs the err the close carries.
type openCall struct {
	done chan struct{} // closed once err is set
	err  error         // the open's outcome: nil when it yields a descriptor
}

// waiterHook is a test hook in refAfterOpen's wake-to-lock window: a null
// func outside the check that stages a failed waiter's late drop. It lives
// on the cache's package rather than in a test file only because the window
// it parks the waiter in is inside refAfterOpen, which no test file can
// reach.
var waiterHook func()

// shutWakeHook is a test hook in Shutdown's wake-to-lock window, where a
// reclaim can take a reference across the wait's signal: a check parks the
// Shutdown there to stage that order instead of leaning on the scheduler.
// nil outside the checks that use it.
var shutWakeHook func()

// Ref is a reference to a segment's open descriptor. Its methods need no
// lock of the cache's: the reference holds the descriptor open.
//
// Release returns the reference. It is called exactly once per Acquire that
// returned a Ref; a second Release on the same value corrupts the cache's
// counts.
type Ref struct {
	c *Descriptors
	e *descEntry
}

// DescriptorStats is the cache's descriptor figures: open descriptors, their
// shared bound, reopens, and the overrun and open-failure counters by kind.
type DescriptorStats struct {
	Open    int
	Limit   int
	Reopens uint64

	OverrunsRead, OverrunsWrite         uint64
	OpenFailuresRead, OpenFailuresWrite uint64
}

// NewDescriptors returns a cache over fs, naming a segment's file with name,
// holding its descriptors under budget. The cache registers itself with the
// budget as a reclaimer, so another journal's acquire can ask it to close one
// idle descriptor of its own; Shutdown unregisters it.
func NewDescriptors(fs storage.FS, name func(core.SegmentID) string, budget *core.DescriptorBudget) *Descriptors {
	c := &Descriptors{
		fs:      fs,
		name:    name,
		budget:  budget,
		entries: map[core.SegmentID]*descEntry{},
	}
	c.unregister = budget.Register(c.reclaimOne)
	return c
}

// SetRecorder installs the lock-order recorder the cache's guard holds report
// to. It runs before the cache is shared — before any acquire can race a
// release — and a nil recorder leaves the cache recording nothing.
func (c *Descriptors) SetRecorder(rec *lockorder.Recorder) {
	c.rec.Store(rec)
}

// drainAcquire records the exclusive storage guard hold Close's drain wait
// takes: the one guard form that waits for holders, so the one checked
// against every lock the goroutine holds; a reference is not one of them.
func (c *Descriptors) drainAcquire(e *descEntry) {
	c.rec.Load().Acquire(lockorder.StorageGuard, e)
}

// drainRelease ends the hold drainAcquire recorded.
func (c *Descriptors) drainRelease(e *descEntry) {
	c.rec.Load().Release(e)
}

// Acquire returns a reference to segment id's open descriptor, opening the
// file on a miss. The descriptor is opened outside the cache's mutex, and a
// concurrent Acquire of the same segment waits on the open rather than
// issuing its own.
//
// The storage guard rules are checked at the entry, before anything the call
// reaches runs: a reference must not be requested while holding the file
// index or the file map, granted or refused, and a refusal — or a wait on an
// in-flight open — can follow work that already ran under the caller's
// locks, so the request itself is what the recorder sees.
//
// It returns ErrSegmentGone when the segment's Close has started or its file
// no longer exists, and ErrCacheClosed after Shutdown. An open that finds no
// descriptor it may close under the budget opens one past the bound, counted
// as an overrun; only the system's refusal fails the call for want of a
// descriptor (RFC 1 §7.4).
func (c *Descriptors) Acquire(id core.SegmentID) (Ref, error) {
	return c.acquire(id, kindRead)
}

// AcquireWrite is Acquire for a file opened for writing; its overruns and
// system refusals carry kind="write".
func (c *Descriptors) AcquireWrite(id core.SegmentID) (Ref, error) {
	return c.acquire(id, kindWrite)
}

type descKind uint8

const (
	kindRead descKind = iota
	kindWrite
)

func (c *Descriptors) acquire(id core.SegmentID, kind descKind) (Ref, error) {
	c.rec.Load().AcquireRef(id)

	// The hit path holds the shared lock: it keeps an eviction, Close or
	// Shutdown from detaching the file between the lookup and the reference,
	// while the reference counts are atomics so readers of different
	// segments do not serialise on the exclusive lock.
	c.mu.RLock()
	if c.shut {
		c.mu.RUnlock()
		return Ref{}, ErrCacheClosed
	}
	e := c.entries[id]
	if e != nil && e.gone {
		c.mu.RUnlock()
		return Ref{}, ErrSegmentGone
	}
	// A hit: the descriptor is open. The entry stays linked in the idle
	// list — the reclaimer skips an entry with references, and a hit marks
	// it for another pass.
	if e != nil && e.file != nil {
		e.refs.Add(1)
		e.referenced.Store(true)
		c.totalRefs.Add(1)
		c.mu.RUnlock()
		return Ref{c: c, e: e}, nil
	}
	// An open is in flight: hold the reference from before the wait, then
	// wait on it outside the lock and take its result under it.
	if e != nil && e.opening != nil {
		e.refs.Add(1)
		c.totalRefs.Add(1)
		op := e.opening
		c.mu.RUnlock()
		<-op.done
		return c.refAfterOpen(e, op)
	}
	c.mu.RUnlock()
	return c.acquireSlow(id, kind)
}

// acquireSlow admits an acquire that found no open descriptor and no open in
// flight under the shared lock. It re-checks the entry under the exclusive
// lock, since another acquire may have opened the segment or started an open
// in the meantime.
func (c *Descriptors) acquireSlow(id core.SegmentID, kind descKind) (Ref, error) {
	c.mu.Lock()
	if c.shut {
		c.mu.Unlock()
		return Ref{}, ErrCacheClosed
	}
	e := c.entries[id]
	if e != nil {
		if e.gone {
			c.mu.Unlock()
			return Ref{}, ErrSegmentGone
		}
		if e.file != nil {
			e.refs.Add(1)
			e.referenced.Store(true)
			c.totalRefs.Add(1)
			c.mu.Unlock()
			return Ref{c: c, e: e}, nil
		}
		if e.opening != nil {
			e.refs.Add(1)
			c.totalRefs.Add(1)
			op := e.opening
			c.mu.Unlock()
			<-op.done
			return c.refAfterOpen(e, op)
		}
	}

	// A miss: make the entry, if it is absent, and hold the reference the
	// in-flight open runs under.
	if e == nil {
		e = &descEntry{id: id}
		c.entries[id] = e
	}
	e.refs.Add(1)
	c.totalRefs.Add(1)
	op := &openCall{done: make(chan struct{})}
	e.opening = op
	c.mu.Unlock()

	// The budget slot and the open run with no lock held: a reclaimer, the
	// budget's own count or another cache's reclaim must not wait on this
	// lock, and a fault installed for the leaf-lock check must never see it.
	//
	// RFC 1 §7.4: no descriptor under the bound to close means the open
	// goes one past it, counted by kind. An idle overrun descriptor is
	// closed first, so the open does not add to the overrun.
	if c.slotless.Load() > 0 {
		c.reclaimSlotless()
	}
	slot := c.takeSlot()
	f, err := c.fs.Open(c.name(id))
	notExist := errors.Is(err, fs.ErrNotExist)
	if notExist {
		err = ErrSegmentGone
	}

	c.mu.Lock()
	if err != nil {
		if !notExist {
			c.openFailures[kind].Add(1)
		}
		op.err = err
		if notExist {
			// The file is gone, which no retry undoes: an id is never reused,
			// so new acquires must be refused from here on — the entry is
			// marked gone — and its last reference's drop deletes it, because
			// nothing it could reach needs a tombstone.
			e.gone = true
			e.absent = true
		}
		if e.opening == op {
			e.opening = nil
		}
		c.mu.Unlock()
		close(op.done)
		if slot {
			c.budget.Give()
		}
		c.dropRef(e)
		return Ref{}, err
	}
	if !slot {
		c.overruns[kind].Add(1)
	}

	// Close(id) or Shutdown started while the open ran: the file is closed
	// after the mutex is released, and its slot, when it took one, given back.
	if e.gone || c.shut {
		gone := e.gone
		op.err = ErrCacheClosed
		if gone {
			op.err = ErrSegmentGone
		}
		if e.opening == op {
			e.opening = nil
		}
		c.mu.Unlock()
		close(op.done)
		_ = f.Close()
		if slot {
			c.budget.Give()
		}
		c.dropRef(e)
		return Ref{}, op.err
	}

	e.file = f
	e.slot = slot
	if !slot {
		c.slotless.Add(1)
	}
	c.open.Add(1)
	if e.everOpen {
		c.reopens.Add(1)
	}
	e.everOpen = true
	if e.opening == op {
		e.opening = nil
	}
	c.mu.Unlock()
	close(op.done)
	return Ref{c: c, e: e}, nil
}

// refAfterOpen builds the reference for an Acquire that waited on an
// in-flight open, which is the one it read openCall.done from: the open's
// outcome is taken under the cache's mutex, and the reference held from before
// the wait is dropped the way Release drops one when the open did not yield a
// descriptor the waiter can use. An open that raced a newer one does not
// read the newer's state: its outcome is its own.
func (c *Descriptors) refAfterOpen(e *descEntry, op *openCall) (Ref, error) {
	// waiterHook, a test hook, runs between this waiter's wake and the lock,
	// so a check can stage another acquire's open against it. nil outside
	// the one check that uses it.
	if waiterHook != nil {
		waiterHook()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if op.err != nil {
		c.dropRefLocked(e)
		return Ref{}, op.err
	}
	if e.gone || c.shut {
		c.dropRefLocked(e)
		if e.gone {
			return Ref{}, ErrSegmentGone
		}
		return Ref{}, ErrCacheClosed
	}
	// op.err is nil, so the opening Acquire set e.file before closing
	// op.done; only Close, Shutdown or a reclaim can nil it since, and each
	// is caught above — the reclaim cannot, because it takes only a
	// descriptor no reference holds, and this waiter's has been held since
	// before the wait.
	return Ref{c: c, e: e}, nil
}

// dropRef drops one reference from e. The reference counts are atomics, so a
// release whose descriptor still has another reference returns without the
// cache's lock; one that reaches zero takes the exclusive lock, re-checks the
// count against a reference another acquire may have taken meanwhile, and runs
// the last-reference tail.
func (c *Descriptors) dropRef(e *descEntry) {
	// The cache's count falls first: the release that brings e.refs to zero
	// then finds every other release of e already counted out, so the tail it
	// runs sees the zero total a waiting Shutdown is signalled on.
	c.totalRefs.Add(-1)
	remaining := e.refs.Add(-1)
	if remaining > 0 {
		return
	}
	if !e.tail.CompareAndSwap(false, true) {
		return
	}
	c.mu.Lock()
	for {
		if e.refs.Load() == 0 {
			c.lastRefLocked(e)
			e.tail.Store(false)
			c.mu.Unlock()
			return
		}
		// Release the token before unlocking, then re-check the count: a
		// release that reached zero while the token was held skipped its
		// tail, and must either be taken again here or owned by a claimant
		// that took the token after it was cleared.
		e.tail.Store(false)
		if e.refs.Load() != 0 {
			c.mu.Unlock()
			return
		}
		if !e.tail.CompareAndSwap(false, true) {
			c.mu.Unlock()
			return
		}
	}
}

// dropRefLocked is dropRef with the cache's exclusive lock held. It ends with
// the shared tail the last reference runs: what lastRefLocked does, so a
// reference dropped by a failed open's unwind leaves the entry exactly as a
// released one does.
func (c *Descriptors) dropRefLocked(e *descEntry) {
	n := e.refs.Add(-1)
	c.totalRefs.Add(-1)
	if n != 0 {
		return
	}
	if !e.tail.CompareAndSwap(false, true) {
		return
	}
	c.lastRefLocked(e)
	e.tail.Store(false)
}

// lastRefLocked runs the tail every path that takes an entry's reference
// count to zero must share: signal a drain Close is waiting on and a
// Shutdown that is waiting on the cache's count, drop an entry whose file
// was proven gone, and link the descriptor into the idle list when it is
// still cached and free of a drain that owns its close. The caller holds
// c.mu exclusively.
func (c *Descriptors) lastRefLocked(e *descEntry) {
	draining := e.drained != nil
	if draining {
		close(e.drained)
		e.drained = nil
	}
	if c.shut && c.totalRefs.Load() == 0 && c.shutDone != nil {
		close(c.shutDone)
		// Nilled at once: a reclaim can take and drop a reference across
		// this signal — the wait's channel was made for one signal — and a
		// second close here would panic on a closed channel.
		c.shutDone = nil
	}
	if e.absent {
		// The file was proven gone while it was being opened, and no
		// reference is left that parked on that open: the entry drops, so a
		// stray acquire of a retired segment leaves no trace in the map.
		delete(c.entries, e.id)
		return
	}
	if e.file != nil && !draining && !e.gone {
		// A dirty entry stays linked, as one another reference holds does:
		// the reclaimer's own scan is what skips it — a write through it may
		// have reached no sync, and closing it to make room would drop the
		// writeback error the platform reports only through the open
		// handle. Staying linked keeps the entry reachable by the scan, so
		// the release that follows a covering or failed Sync needs no path
		// of its own to make it evictable again.
		//
		// A cache whose Shutdown has begun relinks too: its wait is not a
		// reason to hold the descriptor out of the reclaimer's reach, and
		// Shutdown takes only the files still attached once the wait ends.
		c.idleLink(e)
	}
}

// takeSlot draws one descriptor slot from the budget, reclaiming across every
// cache the process holds until one yields. It returns false when the
// budget's slots are all held by references and no cache can close one,
// which Acquire answers by opening one past the bound (RFC 1 §7.4).
//
// decision: Acquire does not wait when every slot is pinned: a wait would
// turn a misconfiguration into a hang. It opens one past the bound, counted
// as an overrun, and the bound holds again once that descriptor closes
// (RFC 1 §7.4).
func (c *Descriptors) takeSlot() bool {
	for !c.budget.TryTake() {
		if !c.reclaimOne() && !c.budget.Reclaim() {
			return false
		}
	}
	return true
}

// ReadAt reads len(p) bytes at offset off through the reference's open
// descriptor. The reference holds the descriptor open, so the read needs no
// lock of the cache's.
func (r Ref) ReadAt(p []byte, off int64) (int, error) {
	return r.e.file.ReadAt(p, off)
}

// ReadAtDirect reads as ReadAt does, but bypassing the page cache: the
// device's own bytes, for a record whose origin is an unproven tail's first
// read — bytes the cache may show whole while the device holds nothing of
// them (RFC 28 section 3.3's tail rule).
func (r Ref) ReadAtDirect(p []byte, off int64) (int, error) {
	return r.e.file.ReadAtDirect(p, off)
}

// WriteAt writes len(p) bytes at offset off through the reference's open
// descriptor. The write numbers the descriptor once it has landed: a Sync
// whose fsync starts while the write is still in flight loads a count that
// does not include it, so the write stays uncovered and the descriptor stays
// pinned until a later sync covers it — the safe direction, never the
// reverse, where a sync would mark a write covered that no fsync reached.
func (r Ref) WriteAt(p []byte, off int64) (int, error) {
	n, err := r.e.file.WriteAt(p, off)
	r.e.written.Add(1)
	return n, err
}

// WritevAt writes bufs, in order, at offset off as one write, numbered as
// WriteAt numbers one: through the file's vectored write when it takes one
// (storage.VectorWriter), and otherwise through one WriteAt of their
// concatenation, joined in a pooled record buffer.
func (r Ref) WritevAt(bufs [][]byte, off int64) (int, error) {
	var (
		n   int
		err error
	)
	if vw, ok := r.e.file.(storage.VectorWriter); ok {
		n, err = vw.WritevAt(bufs, off)
	} else {
		n, err = writeJoined(r.e.file, bufs, off)
	}
	r.e.written.Add(1)
	return n, err
}

// writeJoined writes bufs to f at off as one WriteAt of their concatenation,
// joined in a buffer drawn from the record pool and handed back once the
// write returns, or allocated for a record above the pool's largest class.
//
// ponytail: a file with no vectored write copies every content record's
// payload here, as the platform file on Windows does, and a record above
// maxPooledRecord allocates. Give the Windows file a vectored write when a
// profile there shows the copy; WriteFileGather takes only page-aligned
// buffers on an unbuffered handle, so it may need a copy of its own.
func writeJoined(f storage.File, bufs [][]byte, off int64) (int, error) {
	size := 0
	for _, b := range bufs {
		size += len(b)
	}
	pooled := getRecordBuf(int64(size))
	var joined []byte
	if pooled != nil {
		joined = *pooled
	} else {
		joined = make([]byte, 0, size)
	}
	for _, b := range bufs {
		joined = append(joined, b...)
	}
	n, err := f.WriteAt(joined, off)
	if pooled != nil {
		*pooled = joined
		putRecordBuf(pooled)
	}
	return n, err
}

// ReadAhead passes a read-ahead hint over the n bytes at off to the
// reference's file when it takes one (storage.ReadAheader), and does nothing
// when it does not. It writes nothing, so it numbers no write.
func (r Ref) ReadAhead(off, n int64) error {
	if ra, ok := r.e.file.(storage.ReadAheader); ok {
		return ra.ReadAhead(off, n)
	}
	return nil
}

// StartWriteback passes a writeback hint to the reference's file when it takes
// one (storage.WritebackStarter), and does nothing when it does not. It is no
// sync: it covers no write, so a dirty descriptor stays pinned.
func (r Ref) StartWriteback() error {
	if ws, ok := r.e.file.(storage.WritebackStarter); ok {
		return ws.StartWriteback()
	}

	return nil
}

// Size returns the segment file's size through the reference's open
// descriptor. It numbers no write, so it pins nothing.
func (r Ref) Size() (int64, error) {
	return r.e.file.Size()
}

// Truncate cuts the segment file to size through the reference's descriptor.
// The cut is numbered as a write is, so the descriptor stays pinned until a
// sync covers it, as for any other write through it.
func (r Ref) Truncate(size int64) error {
	err := r.e.file.Truncate(size)
	r.e.written.Add(1)
	return err
}

// Sync makes the writes issued through the reference's descriptor durable,
// covering every write numbered before it: whether the sync returned nil or
// failed, the covered-or-failed count rises to the write number the sync
// started at, so the descriptor becomes evictable either way and a failed
// sync never pins it open forever.
//
// decision: a failed sync unpins, because its caller has seen the failure,
// and the durability layer's failed window owns the record from there — the
// bound is not to hold a descriptor for writes nobody will retry through it.
// A write in flight when the sync started is not covered, so the entry stays
// pinned; it does not name a write the fsync cannot have reached.
func (r Ref) Sync() error {
	g := r.e.written.Load()
	err := r.e.file.Sync()
	for {
		old := r.e.synced.Load()
		if old >= g || r.e.synced.CompareAndSwap(old, g) {
			break
		}
	}
	return err
}

// Release returns the reference. When it is the last one on the segment's
// descriptor, the descriptor enters the idle list — a held or dirty entry
// rides it like a clean one — and the drain Close(id) started, or the Shutdown
// of the cache, is signalled. It performs no I/O.
//
// decision: a descriptor with an unsynced write is not closed to make room
// under the bound until a sync through it has covered every such write or has
// failed, because a reopened descriptor may never see a writeback error the
// platform dropped along with the file's in-memory state. The pin is the
// reclaimer's dirty check alone; the entry itself stays linked. Withdraw the
// exemption only if a close ever reaches a segment whose writes are not yet
// covered (Close(id) and Shutdown are it: below).
func (r Ref) Release() {
	r.c.dropRef(r.e)
}

// again returns a second reference on r's segment, released on its own. The
// caller holds r unreleased, so the descriptor is open and neither count can
// be zero: it takes no lock, opens nothing and waits on nothing, which lets a
// caller that holds a lock make it.
func (r Ref) again() Ref {
	r.e.refs.Add(1)
	r.c.totalRefs.Add(1)

	return r
}

// idleLink links the entry into the idle list when it is not linked, at the
// newest end; the caller holds c.mu exclusively and the entry's descriptor is
// open.
func (c *Descriptors) idleLink(e *descEntry) {
	if e.idle != nil {
		return
	}
	e.idle = c.idle.PushFront(e)
}

// idleRemove takes the entry out of the idle list; the caller holds c.mu.
func (c *Descriptors) idleRemove(e *descEntry) {
	if e.idle == nil {
		return
	}
	c.idle.Remove(e.idle)
	e.idle = nil
}

// reclaimOne closes an idle descriptor this cache holds, scanning the oldest
// linked first and giving an entry a hit marked referenced one pass over,
// giving its budget slot back. It reports whether it closed one.
//
// It is the reclaimer the cache registered with the budget, so the budget
// calls it — and it re-enters the budget with Give — without the cache's
// mutex or the budget's held.
//
// decision: the close's error is ignored, because the descriptor and the
// budget slot are released either way — the file's handle is gone from this
// process whatever the platform reports — and the cache has no logger of its
// own. A failed close surfaces as the missing durability the next Sync of a
// reopened descriptor reports.
func (c *Descriptors) reclaimOne() bool {
	c.mu.Lock()

	// decision: a cache whose Shutdown has begun still yields its idle
	// descriptors, because a shutdown waiting on one slow reader is a
	// journal going quiet, not one the rest of the process may starve: the
	// descriptors its readers still hold are pinned by their references,
	// exactly like any journal's. Shutdown takes only the files still
	// attached after its wait, so a reclaim that detached one first is
	// skipped and never closed or given twice — this scan need not, and must
	// not, refuse for it.

	// Scan from the oldest open entry forward, giving an entry whose
	// referenced bit was set by a hit one pass over: the scan clears the bit
	// and passes it by, and only an unreferenced clean descriptor is taken.
	// A dirty descriptor is the rule here, not defence in depth — the pin is
	// this one check.
	//
	// ponytail: a reclaim walks past every dirty entry before it reaches a
	// clean one, O(dirty) per scan, for dirty entries stay in the idle list
	// beside clean ones rather than gathered in a class of their own. The
	// ceiling is the bound itself, so the walk cannot outrun the process's
	// whole descriptor budget; upgrade to a clean list and a dirty list,
	// moved between on the covering or failed Sync, when a reclaim-heavy
	// profile shows scans dominated by pinned entries.
	var victim *descEntry
	cleared := false
	for pass := 0; pass < 2 && victim == nil; pass++ {
		for el := c.idle.Back(); el != nil; el = el.Prev() {
			e := el.Value.(*descEntry)
			if e.refs.Load() != 0 || e.file == nil || e.dirty() {
				continue
			}
			if e.referenced.Swap(false) {
				cleared = true
				continue
			}
			victim = e
			break
		}
		if victim == nil && !cleared {
			break
		}
	}
	if victim == nil {
		c.mu.Unlock()
		return false
	}

	file := victim.file
	victim.file = nil
	slot := victim.slot
	victim.slot = false
	if !slot {
		c.slotless.Add(-1)
	}
	c.idleRemove(victim)
	c.open.Add(-1)
	// The close runs with no lock held, so a Close of this very segment can
	// reach the entry meanwhile and see no file. The reference taken here is
	// what makes that Close wait: the drain it starts sleeps until this close
	// and the slot's return are done, and only then may the caller free the
	// segment's storage. Shutdown's walk sees the same thing and skips the
	// file this reference still owes a close to.
	victim.refs.Add(1)
	c.totalRefs.Add(1)
	c.mu.Unlock()

	_ = file.Close()
	if slot {
		c.budget.Give()
	}
	c.dropRef(victim)
	return true
}

// reclaimSlotless closes every idle descriptor opened past the bound, so the
// open that follows does not add to the overrun. A dirty overrun is a pinned
// writer and stays until a sync covers it.
func (c *Descriptors) reclaimSlotless() {
	var files []storage.File
	var entries []*descEntry
	c.mu.Lock()
	for el := c.idle.Back(); el != nil; {
		prev := el.Prev()
		e := el.Value.(*descEntry)
		if e.refs.Load() == 0 && e.file != nil && !e.slot && !e.dirty() {
			files = append(files, e.file)
			entries = append(entries, e)
			e.file = nil
			e.referenced.Store(false)
			c.slotless.Add(-1)
			c.idleRemove(e)
			c.open.Add(-1)
			e.refs.Add(1)
			c.totalRefs.Add(1)
		}
		el = prev
	}
	c.mu.Unlock()

	// As in reclaimOne, the close's error is ignored: the descriptor is
	// gone from this process either way.
	for i, f := range files {
		_ = f.Close()
		c.dropRef(entries[i])
	}
}

// Close starts the segment's reference drain and returns once the segment's
// descriptor is closed: new acquires of the segment fail from the moment
// Close starts, and the references its own readers hold drop before it
// returns, so the caller can free the segment's storage — unlink or recycle
// it — as the last step, after no reader can hold the old location.
//
// A second Close of the same segment returns nil, and so does a Close of a
// segment whose descriptor the cache does not hold.
//
// Close must not be called while the caller itself holds a Ref on the
// segment: the drain waits for the last reference to drop, so such a caller
// waits for itself, forever. The caller releases its own references before
// it calls Close — the close path is: last use, Release, Close, then free
// the storage.
//
// decision: a per-segment reference drain that rejects new readers once it
// starts, in place of RFC 1 §8.5's shared/exclusive guard, which §8.5
// permits because freeing storage is still the last step: the caller unlinks
// or renames only after Close returns. Segment ids are never reused, so the
// rejection is permanent, and a read that finds the drain started reports
// the extent missing rather than waiting for a segment whose bytes are
// about to be freed.
//
// decision: Close still closes a dirty descriptor, exempt from the pin the
// reclaim paths hold, because by then the segment is being retired — its
// records durable by the retirement's own precondition — and the writer that
// would be robbed of a writeback error is gone. Withdraw the exemption if a
// Close ever reaches a segment whose writes are not yet covered.
func (c *Descriptors) Close(id core.SegmentID) error {
	c.mu.Lock()

	e := c.entries[id]
	if e == nil {
		// The segment was never acquired, or is already forgotten: a
		// tombstone marks it gone, so a read racing this Close cannot open
		// its descriptor and read storage about to be freed.
		e = &descEntry{id: id, gone: true}
		c.entries[id] = e
		c.drainAcquire(e)
		c.drainRelease(e)
		c.mu.Unlock()
		return nil
	}
	e.gone = true
	c.idleRemove(e)

	// References remain: this Close waits for them — without holding the
	// mutex (R69), so the readers' own acquires and releases of other
	// segments, and the drain of another segment, still run. A second Close
	// that arrives while the drain runs joins the same channel: a fresh one
	// per Close would strand the first waiter on a channel no Release will
	// close, and returning without waiting would free storage while the last
	// reader's call, or an open still in flight, holds the descriptor.
	//
	// The drain is the one exclusive storage guard hold: it is recorded
	// under this same hold of the mutex that set gone, so a reader's
	// release cannot land between the two and leave the wait unrecorded,
	// and it ends with the wait. It is recorded whether or not a reader
	// holds the segment, so a retirer that calls Close while holding a
	// ranked lock is reported on every run, not only on the runs where a
	// reader happens to be in the way.
	//
	// The wait loops: the last Release wakes every waiter, and whichever
	// locks first detaches the file and holds a reference across its close.
	// A waiter that locks after it finds that reference and waits again, so
	// no Close returns while another holder is still closing the segment's
	// file. The loop is bounded: the entry is gone, so no reader can take a
	// new reference, and the references it can still wait on are closes.
	c.drainAcquire(e)
	for e.refs.Load() > 0 {
		if e.drained == nil {
			e.drained = make(chan struct{})
		}
		drained := e.drained
		if c.closeWaitHook != nil {
			c.closeWaitHook()
		}
		c.mu.Unlock()
		<-drained
		c.mu.Lock()
	}
	c.drainRelease(e)

	// The descriptor, if the cache still holds it, is closed outside the
	// mutex, and its slot returned.
	file := e.file
	slot := false
	if file != nil {
		e.file = nil
		e.referenced.Store(false)
		slot = e.slot
		e.slot = false
		if !slot {
			c.slotless.Add(-1)
		}
		c.open.Add(-1)
		// The reference held across the close is what makes a second
		// Close of this segment — or the cache's Shutdown — wait it out:
		// without it, a caller that reaches the entry while the close runs
		// sees no file and no reference and returns nil, freeing storage
		// the close has not finished with. The drop after the close
		// settles any drain that took the wait in the meantime, and the
		// error is the close's own: the caller of the first Close is the
		// one to report it.
		e.refs.Add(1)
		c.totalRefs.Add(1)
	}
	c.mu.Unlock()

	if file == nil {
		return nil
	}
	// The slot goes back only once the file is closed, as every other close
	// path orders it: the process never holds a descriptor past its bound
	// while a close runs.
	err := file.Close()
	if slot {
		c.budget.Give()
	}
	c.dropRef(e)
	return err
}

// Forget drops the cache's entry for a segment whose Close returned, so the
// entry map stays bounded by the live segments. It is a no-op while the
// segment has a descriptor or a reference.
//
// The caller unlinks or recycles the segment's file first, so a later
// Acquire's open fails not-exist and answers ErrSegmentGone; forgetting
// before the file is gone would let a reader open the descriptor of storage
// the caller is about to free.
func (c *Descriptors) Forget(id core.SegmentID) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.entries[id]
	if ok && e.gone && e.refs.Load() == 0 && e.file == nil {
		delete(c.entries, id)
	}
}

// Shutdown closes the cache: new acquires fail, the references outstanding are
// waited for — without the mutex — and every descriptor the cache holds is
// closed and its budget slot returned. It returns the join of the close
// errors. A later or concurrent Shutdown waits for the first to finish, then
// returns nil.
//
// The descriptors stay attached and yieldable while the references drain: a
// reclaim the budget runs meanwhile — another journal asking this one that is
// shutting down — may close one of this cache's idle descriptors, and this
// Shutdown then skips the file the reclaim already took, so nothing is closed
// or given back twice. The unregister from the budget happens once the
// references have drained, so the shutdown's own close walk is the last thing
// that needs the cache registered.
//
// decision: Shutdown closes the dirty descriptors too, exempt from the pin
// the reclaim paths hold, because the process is stopping: no writer survives
// it to be robbed of a writeback error, and the caller of Shutdown owns what
// is still unsynced. Withdraw the exemption if a Shutdown ever runs while
// writes through the cache are still wanted.
func (c *Descriptors) Shutdown() error {
	c.mu.Lock()
	if c.shut {
		finished := c.shutFinished
		c.mu.Unlock()
		<-finished
		return nil
	}
	c.shut = true
	finished := make(chan struct{})
	c.shutFinished = finished
	defer close(finished)

	// decision: the idle list stays as it is while the wait runs, so a
	// reclaim the budget makes meanwhile — another journal asking this one
	// it is shutting down — still finds this journal's idle descriptors
	// yieldable. Pinning them for the length of the wait would refuse every
	// other journal of the process a slot until this one's last reader
	// returned.

	// References remain: wait for them with no mutex held, signalled by the
	// Release that brings the cache's total to zero. None is held: the wait
	// ends at once. The wait is deliberately unrecorded by the lock-order
	// recorder: it takes no reference itself and holds no lock while it
	// parks, so it is not the drain wait Close(id) records.
	//
	// The wait loops rather than answering one signal, because a signal
	// does not mean the total stays zero: a reclaim the budget makes while
	// Shutdown waits — another journal asking this one that is shutting
	// down — takes a reference for its close and drops it after, moving the
	// total across the signal. Looping re-arms the wait until zero holds
	// under the mutex, so Shutdown cannot return while a late reclaim is
	// mid-close.
	for c.totalRefs.Load() > 0 {
		done := make(chan struct{})
		c.shutDone = done
		c.mu.Unlock()
		<-done
		if shutWakeHook != nil {
			shutWakeHook()
		}
		c.mu.Lock()
		c.shutDone = nil
	}

	// The drain is done: no reader can still be inside a call. The files are
	// taken now — only those still attached, because a Close that drained
	// while Shutdown waited took its own segment's file and gave its slot
	// back, and so did a reclaim that evicted an idle one — and closed
	// outside the mutex. Whichever holder reached a file first under the
	// mutex owns it: taking only the attached ones is what keeps every file
	// closed, and every slot given, exactly once.
	// The files close with the mutex released, so a Close of any of these
	// segments can reach its entry meanwhile and see no file — the same gap
	// the reclaimer closes with a reference. Each walk entry takes its
	// segment's reference under the mutex and drops it once its close and
	// slot are settled.
	var errs []error
	var files []storage.File
	var entries []*descEntry
	var slots []bool
	for _, e := range c.entries {
		if e.file == nil {
			continue
		}
		files = append(files, e.file)
		entries = append(entries, e)
		slots = append(slots, e.slot)
		if !e.slot {
			c.slotless.Add(-1)
		}
		e.file = nil
		e.referenced.Store(false)
		e.slot = false
		c.idleRemove(e)
		c.open.Add(-1)
		e.refs.Add(1)
		c.totalRefs.Add(1)
	}
	c.mu.Unlock()

	// The budget asks this cache no more.
	if c.unregister != nil {
		c.unregister()
	}

	for i, f := range files {
		if err := f.Close(); err != nil {
			errs = append(errs, err)
		}
		if slots[i] {
			c.budget.Give()
		}
		c.dropRef(entries[i])
	}
	return errors.Join(errs...)
}

// Stats returns the cache's descriptor figures: open descriptors, their
// shared bound, reopens, and the overrun and open-failure counters by kind.
// They are maintained counters, never a walk of its entries (R60).
func (c *Descriptors) Stats() DescriptorStats {
	return DescriptorStats{
		Open:              int(c.open.Load()),
		Limit:             c.budget.Limit(),
		Reopens:           c.reopens.Load(),
		OverrunsRead:      c.overruns[kindRead].Load(),
		OverrunsWrite:     c.overruns[kindWrite].Load(),
		OpenFailuresRead:  c.openFailures[kindRead].Load(),
		OpenFailuresWrite: c.openFailures[kindWrite].Load(),
	}
}
