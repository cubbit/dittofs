package journaltest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform/platformtest"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
	"github.com/cubbit/dittofs/pkg/sim"
)

// The fixture's journal settings.
const (
	// FixtureSegmentCap is the segment size the fixture's journals use, so a
	// check over many segments fits in a temporary directory.
	FixtureSegmentCap = 1 << 20

	// FixtureMaxBytes is the fixture's journal maximum: small enough that a
	// check can drive the journal to capacity, and a whole number of segments.
	FixtureMaxBytes = 64 * FixtureSegmentCap

	// fixtureStreams is the fixture's append streams: two, the fewest on which
	// two files can be written concurrently through different streams.
	fixtureStreams = 2

	// fixtureHeadroomRecords is the fixture's headroom for records without
	// bytes, set so the share of FixtureMaxBytes it takes is small and fixed
	// rather than the default's.
	fixtureHeadroomRecords = 1024

	// FixtureIdleSealBytes is how full an idle segment must be for the
	// fixture's journals to seal it: the default's sixteenth of a segment, at
	// the fixture's cap, so idle sealing can happen at all. A journal with
	// another cap, such as ModelTargets opens, takes the sixteenth of its own.
	FixtureIdleSealBytes = FixtureSegmentCap / 16

	// IdleSealAge is how long a segment takes no append before the journal
	// seals it, if it is more than FixtureIdleSealBytes full.
	IdleSealAge = core.IdleSealAge

	// OfferPins is the most segments one offer pins. JournalPins is the count
	// of segments all running offers pin together past which an offer takes
	// no extent from an unpinned segment but its first.
	OfferPins   = core.OfferPins
	JournalPins = core.JournalPins

	// versionWindow is how far each open raises the version limit past the
	// floor: more versions than any one test draws.
	versionWindow = 1 << 32
)

// fixtureStart is when the fixture's clock starts.
var fixtureStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// FixtureInstall is the installation ID the fixture's journals are created
// under.
var FixtureInstall = journal.InstallationID{'d', 'i', 't', 't', 'o', 'f', 's'}

// Fixture is one journal on a temporary directory of the real filesystem,
// reached through a crash-simulating seam, on a test clock, under the
// profiler. Every failure of its own is reported with the prefix "fixture:",
// so a test failing in it is never mistaken for one failing its own check.
//
// A Fixture is used from the test's goroutine only.
type Fixture struct {
	// J is the journal open now. Crash and Reopen replace it.
	J *journal.Journal

	// Seam is the storage the journal reaches its directory through: for
	// faults, holds, call counts and durable images.
	Seam *kit.Seam

	// Faults is the call-level fault layer every open wraps the seam's view
	// with, for faults a rule cannot key on a file or an op alone.
	Faults *kit.Faults

	// Dir is the journal's directory.
	Dir string

	// Marks is what every open hands Open as the sync marks the caller
	// recorded durably; nil records none. The fixture's Sync records into
	// it; a test may also set it to hand Open marks of its own.
	Marks []journal.SyncMark

	tb      testing.TB
	clock   *sim.TestClock
	id      journal.JournalID
	floor   journal.Version // the floor the journal open now was opened with
	limit   journal.Version // the version limit set at the last open
	opts    []journal.Option
	handles map[int]*journal.Handle

	// stale are the segments that went stale on a failed fsync, until
	// DisarmFault; the journal's own goroutines add to it.
	staleMu sync.Mutex
	stale   []string

	// inSync is whether a Sync call is running through the fixture's model
	// handles: the armed window fails only in one. The journal's own
	// goroutines read it.
	inSync atomic.Bool

	// inWrite is whether a WriteAt is running through the fixture's model
	// handles: the armed write fault fires only in one. writeFaulted is
	// whether it has fired. The journal's own goroutines read and set them.
	inWrite      atomic.Bool
	writeFaulted atomic.Bool
	// writeArmed is whether an armed write fault has not fired yet, and
	// windowArmed whether an armed window failure is set for the Sync.
	writeArmed  atomic.Bool
	windowArmed atomic.Bool

	// settleExhausted is whether a Quiesce has run out its bound: the later
	// ones do not wait again. quiesceBound, when set, replaces the package
	// bound, and settledProbe replaces the index check: both are set by a
	// test of the wait itself, and read only by Quiesce. quiesceBounds counts
	// the waits that ran out their bound, which the test can read.
	settleExhausted atomic.Bool
	quiesceBounds   atomic.Int64
	quiesceBound    time.Duration
	settledProbe    func() bool

	// unsuitable makes the fixture's mount probe answer a mount the platform
	// check refuses. The journal's own goroutines read it, the read-only
	// probe's among them.
	unsuitable atomic.Bool

	// spares is the spare-pool wait the opened journal handed over, the
	// settle event the fixture blocks on before it hands its caller a
	// journal whose pool is still filling in the background. Open's own
	// callback sets it; nil until the first open.
	spares core.SparesWait

	// idle is the idle-sealer pass wait the opened journal handed over;
	// nil until the first open.
	idle core.IdlePass

	// seals is the roll-seal wait the opened journal handed over; nil until
	// the first open.
	seals core.SealsWait

	// dur is the durability layer's idle wait and waiter-sync query the
	// opened journal handed over; nil until the first open. durMu guards it
	// because a seam fault callback reads it from a worker goroutine.
	durMu sync.RWMutex
	dur   core.DurabilityWait

	// armedFault is the schedule the last FailNext or FailNextFrom armed,
	// which FaultFired answers over after the seam's fault is gone too.
	armedFault *sim.Schedule
}

// New initialises a journal in a new temporary directory and opens it, with
// two append streams, a FixtureMaxBytes maximum and segments of
// FixtureSegmentCap bytes, under the first active journal format version;
// a check of another version passes journal.WithFormatVersion through
// NewWithOptions. The journal and every handle are closed, and the profiler's
// checks run, when the test ends.
func New(tb testing.TB) *Fixture {
	tb.Helper()
	return newFixture(tb, nil, true, FixtureSegmentCap, nil)
}

// NewWith is New with set applied to the journal's settings before Init, for
// a check that needs a bound the fixture's defaults put out of reach.
func NewWith(tb testing.TB, set func(*journal.Settings)) *Fixture {
	tb.Helper()
	return newFixture(tb, nil, true, FixtureSegmentCap, set)
}

// NewWithSegmentCap is New with segments of segmentCap bytes, for a check
// whose record must fit whole in one segment beside others: a write larger
// than what its segment has left is split into records. The journal's
// maximum starts at FixtureMaxBytes and whatever set changes it to: set is
// applied to the settings after the cap, so a check can settle the bounds
// the cap alone does not reach; nil sets no setting.
func NewWithSegmentCap(tb testing.TB, segmentCap int64, set func(*journal.Settings)) *Fixture {
	tb.Helper()
	return newFixture(tb, nil, true, segmentCap, set)
}

// NewWithOptions is NewWith with opts added to the options the journal is
// initialised and opened with, for a check that needs one the fixture does
// not set, such as a descriptor budget of its own. The fixture's clock, its
// settings and its storage are set after opts, so opts cannot replace them.
func NewWithOptions(tb testing.TB, set func(*journal.Settings), opts ...journal.Option) *Fixture {
	tb.Helper()
	return newFixture(tb, nil, true, FixtureSegmentCap, set, opts...)
}

// NewWithSegmentCapOptions is NewWithSegmentCap with opts added to the
// options the journal is initialised and opened with, as NewWithOptions adds
// them for NewWith.
func NewWithSegmentCapOptions(tb testing.TB, segmentCap int64, set func(*journal.Settings), opts ...journal.Option) *Fixture {
	tb.Helper()
	return newFixture(tb, nil, true, segmentCap, set, opts...)
}

// NewUnwatched is New without the profiler, for a second journal in a test
// that already has one: two watches active at once both fail. Called after
// New, as it must be, this journal is closed before the first fixture's
// watch runs its checks, which then cover it too.
func NewUnwatched(tb testing.TB) *Fixture {
	tb.Helper()
	return newFixture(tb, nil, false, FixtureSegmentCap, nil)
}

// NewBare initialises a journal in a new temporary directory and opens
// nothing: no spare is made and the directory holds only the format file
// Init wrote, the state a crash between Init and the caller's recording of
// the identity leaves — an interrupted Init, in which nothing was ever
// acknowledged. What the fixture opens later — Reopen, TryReopen,
// TryReopenAs — opens it again as usual, each open making its own spares,
// which a write may have to wait for through the spare refusal it retries.
func NewBare(tb testing.TB) *Fixture {
	tb.Helper()

	// Registered first, so its checks run after every other cleanup has
	// closed what it opened.
	prof.Watch(tb, prof.Options{})

	f := bareFixture(tb, nil, FixtureSegmentCap, nil)
	var err error
	f.id, err = journal.Init(tb.Context(), f.Dir, FixtureInstall, f.options()...)
	if err != nil {
		tb.Fatalf("fixture: init: %v", err)
	}
	return f
}

// NewUnwatchedWith is NewUnwatched with set applied to the journal's settings
// before Init.
func NewUnwatchedWith(tb testing.TB, set func(*journal.Settings)) *Fixture {
	tb.Helper()
	return newFixture(tb, nil, false, FixtureSegmentCap, set)
}

// newFixture is New with fault set on the seam before the journal is
// initialised, the profiler only when watch is set, segments of segCap
// bytes, set, when not nil, applied to the settings, and opts added before
// the fixture's own options.
func newFixture(tb testing.TB, fault sim.Fault, watch bool, segCap int64, set func(*journal.Settings), opts ...journal.Option) *Fixture {
	tb.Helper()

	// Registered first, so its checks run after every other cleanup has
	// closed what it opened.
	if watch {
		prof.Watch(tb, prof.Options{})
	}

	f := bareFixture(tb, fault, segCap, set, opts...)
	var err error
	f.id, err = journal.Init(tb.Context(), f.Dir, FixtureInstall, f.options()...)
	if err != nil {
		tb.Fatalf("fixture: init: %v", err)
	}

	f.open(true)
	f.WaitSpares()
	return f
}

// bareFixture is a fixture on a new, empty directory with no journal in it:
// the seam, the clock and the options are set and nothing is initialised or
// opened, with segments of segCap bytes, set, when not nil, applied to the
// settings, and opts added before the fixture's own options. What it opens
// later is closed when the test ends.
func bareFixture(tb testing.TB, fault sim.Fault, segCap int64, set func(*journal.Settings), opts ...journal.Option) *Fixture {
	tb.Helper()

	dir := tb.TempDir()
	seam, err := kit.NewSeam(dir)
	if err != nil {
		tb.Fatalf("fixture: seam: %v", err)
	}
	seam.SetFault(fault)

	settings := journal.Settings{
		MaxBytes:        FixtureMaxBytes,
		Streams:         fixtureStreams,
		HeadroomRecords: fixtureHeadroomRecords,
		IdleSealBytes:   segCap / 16,
	}
	core.SetSegmentCap(&settings, segCap)
	if set != nil {
		set(&settings)
	}

	clock := sim.NewTestClock(fixtureStart)
	f := &Fixture{
		Seam:    seam,
		Faults:  kit.NewFaults(),
		Dir:     dir,
		tb:      tb,
		clock:   clock,
		handles: map[int]*journal.Handle{},
	}
	// The suitable mount comes first, so a caller's own probe option, passed
	// through NewWithOptions, replaces it; the fixture's clock, settings and
	// storage stay the last word on theirs.
	f.opts = append([]journal.Option{
		journal.WithMountProbe(f.mountProbe),
	}, append(opts[:len(opts):len(opts)],
		journal.WithClock(clock), journal.WithSettings(settings),
		journal.WithSparesReady(f.takeSparesWait),
		journal.WithIdlePassReady(f.takeIdlePass),
		journal.NewOption(func(cfg *core.Config) {
			cfg.SealsWaitReady = f.takeSealsWait
			cfg.DurabilityReady = f.takeDurabilityWait
			cfg.ObserveCallerSync = true
		}))...)
	tb.Cleanup(f.close)
	return f
}

// mountProbe is the fixture's mount probe: SuitableMount's suitable mount,
// or, while SetMountUnsuitable holds, the same mount with its cache flushes
// off, which the real platform check refuses as unsuitable storage.
func (f *Fixture) mountProbe(dir string) (storage.Probe, error) {
	if f.unsuitable.Load() {
		return platformtest.NoBarrierMount("/"), nil
	}
	return platformtest.SuitableGather("/")(dir)
}

// SetMountUnsuitable makes every later platform check of the fixture's
// journals, the open's and the read-only probe's, refuse the directory as a
// mount without cache flushes while on holds, as a device remounted that way
// would; false makes the mount suitable again. It is safe from any goroutine.
// It acts on the fixture's own mount probe only: a fixture given its own
// WithMountProbe option checks that probe instead, and this then changes
// nothing.
func (f *Fixture) SetMountUnsuitable(on bool) { f.unsuitable.Store(on) }

// takeSparesWait is the callback Open hands the spare-pool wait of the journal
// it built. The fixture keeps the last one, so its wait is the pool of the
// journal it opened last — always its own, whose targets its own settings
// sized, with no second copy of the sizing anywhere.
func (f *Fixture) takeSparesWait(w core.SparesWait) { f.spares = w }

// takeIdlePass is the callback Open hands the idle-sealer pass wait of the
// journal it built. The fixture keeps the last one, as it keeps the spares
// wait.
func (f *Fixture) takeIdlePass(w core.IdlePass) { f.idle = w }

// takeSealsWait is the callback Open hands the roll-seal wait of the journal
// it built. The fixture keeps the last one, so WaitSeals waits on the journal
// it opened last.
func (f *Fixture) takeSealsWait(w core.SealsWait) { f.seals = w }

// takeDurabilityWait is the callback Open hands the durability wait of the
// journal it built. The fixture keeps the last one, so Quiesce and the
// synchronous window fault observe the journal it opened last.
func (f *Fixture) takeDurabilityWait(w core.DurabilityWait) {
	f.durMu.Lock()
	f.dur = w
	f.durMu.Unlock()
}

// durabilityWait returns the durability wait of the journal open now.
func (f *Fixture) durabilityWait() core.DurabilityWait {
	f.durMu.RLock()
	defer f.durMu.RUnlock()
	return f.dur
}

// options returns the journal's options with a view of the seam the next
// journal opened is the only one to use, under the fixture's fault layer.
func (f *Fixture) options() []journal.Option {
	return append(f.opts[:len(f.opts):len(f.opts)], journal.WithStorage(f.Faults.Wrap(f.Seam.FS())))
}

// open opens the fixture's journal, raises its version limit when limit is
// set, and attaches every share attached before.
func (f *Fixture) open(limit bool) {
	f.tb.Helper()

	if err := f.tryOpen(f.id, limit); err != nil {
		f.tb.Fatalf("fixture: open: %v", err)
	}
}

// tryOpen is open with expect as the identity the open expects, returning
// Open's error instead of failing: on an error nothing is open and J is nil.
//
// The floor of each open is the limit the last one set, as a caller that
// records its limit durably before raising it would pass: no version issued
// before a crash, whose record the crash lost, is then issued again.
func (f *Fixture) tryOpen(expect journal.JournalID, limit bool) error {
	f.tb.Helper()

	f.floor = f.limit
	j, err := journal.Open(f.tb.Context(), f.Dir, f.floor, expect, f.Marks, f.options()...)
	if err != nil {
		return err
	}
	f.J = j

	// The journal issues no version until its first limit. A limit or a
	// share refused shuts the journal again, so an error leaves nothing
	// open; the caller, on the test's goroutine, is what fails the test.
	if limit {
		f.limit = journal.Version{Counter: f.floor.Counter + versionWindow}
		if err := f.J.SetVersionLimit(f.limit); err != nil {
			f.dropOpen()
			return fmt.Errorf("set version limit %v: %w", f.limit, err)
		}
	}

	for i := range f.handles {
		h, err := f.attach(i)
		if err != nil {
			f.dropOpen()
			return fmt.Errorf("attach share %d: %w", i, err)
		}
		f.handles[i] = h
	}

	return nil
}

// dropOpen closes a journal an open could not finish setting up, and
// forgets it, so a failed open leaves J nil as its contract says.
func (f *Fixture) dropOpen() {
	if err := f.J.Close(); err != nil && !errors.Is(err, journal.ErrClosed) {
		f.tb.Logf("fixture: closing a journal whose open failed: %v", err)
	}

	f.J = nil
}

// close closes every handle, then the journal, when the test ends. A handle
// or journal already closed, as one left by an open that failed, returns
// ErrClosed, which is not reported.
func (f *Fixture) close() {
	if f.J == nil {
		return
	}

	var errs []error
	for _, h := range f.handles {
		errs = append(errs, h.Close())
	}
	errs = append(errs, f.J.Close())
	f.J = nil
	// The watch's heap check runs after this cleanup, so every reference the
	// fixture keeps to the closed core — the handles, the spare and seal waits —
	// holds that core's index and sink copies live at the check, which is for
	// what a test retains, not what the fixture does.
	clear(f.handles)
	f.spares = nil
	f.idle = nil
	f.seals = nil
	f.durMu.Lock()
	f.dur = nil
	f.durMu.Unlock()

	for _, err := range errs {
		if err != nil && !errors.Is(err, journal.ErrClosed) {
			f.tb.Errorf("fixture: close: %v", err)
		}
	}
}

// Abandon leaves the journal open now, and its handles, unclosed when the test
// ends, for a test that found a call blocked in it: closing would wait for
// that call, and the test would hang rather than fail. The journal's
// goroutines and descriptors are then leaked, and the profiler reports them.
func (f *Fixture) Abandon() {
	f.J = nil
	clear(f.handles)
}

// Share returns the handle of share i, attaching it on first use with tag
// i+1, no limit below the journal's, and the floor the journal was opened
// with. Crash and Reopen attach it again, so a test asks for it again after
// either. It is not called while the journal is shut.
func (f *Fixture) Share(i int) *journal.Handle {
	f.tb.Helper()

	if h, ok := f.handles[i]; ok {
		return h
	}

	h, err := f.attach(i)
	if err != nil {
		f.tb.Fatalf("fixture: attach share %d: %v", i, err)
	}
	f.handles[i] = h
	return h
}

// Detach closes share i's handle and drops it, so the next Share(i) attaches
// the share again.
func (f *Fixture) Detach(i int) error {
	h, ok := f.handles[i]
	if !ok {
		return nil
	}
	delete(f.handles, i)
	return h.Close()
}

// attach attaches share i to the open journal and returns its handle, or
// the journal's refusal; it fails nothing itself, since an open may run it
// off the test's goroutine.
func (f *Fixture) attach(i int) (*journal.Handle, error) {
	return f.J.Share(Tag(i), 0, f.floor)
}

// Sync syncs files ids through share i's handle and records the marks it
// returns in Marks, as a caller records them durably: per stream, the one
// with the highest sequence number replaces any older one. Crash, Kill and
// Reopen hand the recorded marks to Open, which checks the scanned tails
// against them. A failed sync returns no marks, so it records none.
func (f *Fixture) Sync(i int, ids ...journal.FileID) ([]journal.SyncMark, error) {
	marks, err := f.Share(i).Sync(f.tb.Context(), ids...)
	f.Record(marks)
	return marks, err
}

// Record records marks in Marks as a caller records them durably: per stream,
// the one with the highest sequence number replaces any older one, and a
// stale mark changes nothing. It does not tell the journal; MarksRecorded
// does.
func (f *Fixture) Record(marks []journal.SyncMark) {
	for _, m := range marks {
		at := slices.IndexFunc(f.Marks, func(r journal.SyncMark) bool { return r.Stream == m.Stream })
		switch {
		case at < 0:
			f.Marks = append(f.Marks, m)
		case m.Sequence > f.Marks[at].Sequence:
			f.Marks[at] = m
		}
	}
}

// Floor returns the floor the journal open now was opened with: every
// version it issues exceeds it.
func (f *Fixture) Floor() journal.Version { return f.floor }

// ID returns the identity the fixture's journal was initialised with, the one
// every open of it expects.
func (f *Fixture) ID() journal.JournalID { return f.id }

// Tag returns the tag of the fixture's share i.
func Tag(i int) journal.ShareTag {
	return journal.ShareTag(i + 1)
}

// File returns the ID of the fixture's file i: the same for the same i in
// every fixture.
func File(i int) journal.FileID {
	var id [16]byte
	copy(id[:], fmt.Sprintf("file-%011d", i))
	return journal.NewFileID(id)
}

// FilesOnStream returns n distinct file IDs placed by the journal's own
// hash so that all of them land on the one named stream of a journal of
// streams append streams: n writers that share a stream, and so a segment,
// wherever the hash puts File(i).
func FilesOnStream(n, streams, stream int) []journal.FileID {
	out := make([]journal.FileID, 0, n)
	for i := 0; len(out) < n; i++ {
		id := File(i)
		if segment.StreamIndex(id, streams) != stream {
			continue
		}
		out = append(out, id)
	}
	return out
}

// FilesOver returns n distinct file IDs placed by the journal's own hash so
// that, on a journal of streams streams, the i-th lands on stream i%streams:
// n writers spread evenly over every stream, where File(0) to File(n-1) land
// wherever the hash puts them.
func FilesOver(n, streams int) []journal.FileID {
	out := make([]journal.FileID, n)
	// next[s] is the next writer stream s is still owed a file for: s, then
	// s+streams, and so on.
	next := make([]int, streams)
	for s := range next {
		next[s] = s
	}
	for i, left := 0, n; left > 0; i++ {
		id := File(i)
		if s := segment.StreamIndex(id, streams); next[s] < n {
			out[next[s]] = id
			next[s] += streams
			left--
		}
	}
	return out
}

// CheckTwoOfEach fails f's test when the journal open now carries fewer than
// two files on two append streams or fewer than two shares, the environment
// floor RFC 1 §9.3 sets for a check's journals. Files are those with non-marker
// index entries, shares are the owner tags those entries name, and streams are
// those the entries' records sit on, read through the inspection read-out.
func (f *Fixture) CheckTwoOfEach() {
	f.tb.Helper()
	if f.J == nil {
		f.tb.Errorf("journal: no open journal to check")
		return
	}
	files, streams, shares := carried(f.J)
	checkTwoOfEach(f.tb, "journal", files, streams, shares)
}

// carried counts what j carries: the files with non-marker index entries, the
// append streams those entries' records sit on, and the owner tags those
// entries name.
func carried(j *journal.Journal) (files, streams, shares int) {
	in := j.Inspect()
	segStream := make(map[journal.SegmentID]uint32)
	for _, s := range in.Segments() {
		segStream[s.ID] = s.Stream
	}
	filesOn := make(map[journal.FileID]bool)
	used := make(map[uint32]bool)
	tags := make(map[journal.ShareTag]bool)
	for id, entries := range in.All() {
		for _, e := range entries {
			// A marker names no record and holds no bytes, so a file with only
			// markers counts as no file.
			if e.Kind == journal.EntryMarker {
				continue
			}
			stream, ok := segStream[e.Location.Segment]
			if !ok {
				continue
			}
			filesOn[id] = true
			used[stream] = true
			// Tag 0 is no share: Journal.Share refuses it, and fixture tags
			// start at 1.
			if e.Tag != 0 {
				tags[e.Tag] = true
			}
		}
	}
	return len(filesOn), len(used), len(tags)
}

// twoOfEach is the least files, append streams and shares RFC 1 §9.3 asks a
// check's journal to carry: two files across two append streams and two shares.
const twoOfEach = 2

// checkTwoOfEach reports each count below twoOfEach as a failure of what is
// named.
func checkTwoOfEach(tb testing.TB, what string, files, streams, shares int) {
	tb.Helper()
	if files < twoOfEach {
		tb.Errorf("%s: %d file(s), want at least %d", what, files, twoOfEach)
	}
	if streams < twoOfEach {
		tb.Errorf("%s: records sit on %d append stream(s), want at least %d", what, streams, twoOfEach)
	}
	if shares < twoOfEach {
		tb.Errorf("%s: %d share(s), want at least %d", what, shares, twoOfEach)
	}
}

// checkFilesAndShares reports each count below twoOfEach as a failure of what
// is named, for a sweep that checks the stream floor beside the journals.
func checkFilesAndShares(tb testing.TB, what string, files, shares int) {
	tb.Helper()
	if files < twoOfEach {
		tb.Errorf("%s: %d file(s), want at least %d", what, files, twoOfEach)
	}
	if shares < twoOfEach {
		tb.Errorf("%s: %d share(s), want at least %d", what, shares, twoOfEach)
	}
}

// Crash simulates a power loss under the journal and opens it again on what
// the loss left. The journal from before the crash is closed, but through a
// view of the seam the crash ended, so nothing it does while closing reaches
// the directory. opts are the seam's crash variants.
//
// A crash does not release a hold, and closing the old journal waits for its
// calls in flight, so a test releases every call it holds before it crashes.
func (f *Fixture) Crash(opts ...kit.CrashOption) {
	f.tb.Helper()

	if err := f.TryCrash(opts...); err != nil {
		f.tb.Fatalf("fixture: crash: %v", err)
	}
}

// Kill ends the process holding the journal without a storage loss, as a
// kill does: the seam stops serving the journal's view and closes its files,
// every byte written stays readable as the operating system's cache keeps a
// dead process's writes, and what no sync covered is still lost by a later
// Crash. Then the journal is opened again on what the process left, through
// the path Reopen and Crash take.
func (f *Fixture) Kill() {
	f.tb.Helper()

	if err := f.TryKill(); err != nil {
		f.tb.Fatalf("fixture: kill: %v", err)
	}
}

// Reopen closes the journal cleanly and opens it again.
func (f *Fixture) Reopen() {
	f.tb.Helper()
	f.reopen(true)
}

// ReopenWithoutLimit is Reopen without setting a version limit, so the
// journal it opens has none until the test sets one. Its floor is the same as
// Reopen's. A limit the test sets through f.J is not recorded: a later Reopen
// or Crash takes its floor from the last limit the fixture set, not that one.
func (f *Fixture) ReopenWithoutLimit() {
	f.tb.Helper()
	f.reopen(false)
}

// reopen closes every handle and the journal, failing the test if one does
// not close cleanly, and opens the journal again, setting a version limit
// when limit is set.
func (f *Fixture) reopen(limit bool) {
	f.tb.Helper()

	f.Shutdown()
	f.open(limit)
}

// Shutdown closes every handle and the journal cleanly and leaves nothing
// open, so a test can edit the directory with the journal shut; Reopen,
// TryReopen and Crash open it again. A journal already shut is left as it is.
func (f *Fixture) Shutdown() {
	f.tb.Helper()

	if f.J == nil {
		return
	}
	for _, h := range f.handles {
		if err := h.Close(); err != nil {
			f.tb.Fatalf("fixture: close a handle: %v", err)
		}
	}
	if err := f.J.Close(); err != nil {
		f.tb.Fatalf("fixture: close: %v", err)
	}
	f.J = nil
}

// FailedWindows returns the segments the process's registry names as failed
// windows of this fixture's journal: what the next open in this process will
// spare, and what a crash with ForgettingRegistry drops.
func (f *Fixture) FailedWindows() ([]journal.SegmentID, error) {
	f.tb.Helper()
	return durability.FailedWindowsFor(f.Dir, f.id)
}

// TryCrash is Crash returning the seam's refusal, or Open's error, instead
// of failing the test: after an error the journal is shut, J is nil, until a
// later open succeeds. It is for a check that holds a call of the open after
// a crash and crashes again there, so the open fails as a dead process's
// would.
func (f *Fixture) TryCrash(opts ...kit.CrashOption) error {
	f.tb.Helper()

	if err := f.Seam.Crash(opts...); err != nil {
		return err
	}
	f.dropDead()
	// The old journal is closed and joined, so nothing of it can write the
	// registry after the drop: the reopen starts as a new process would.
	if kit.ForgetsRegistry(opts) {
		if err := durability.ForgetProcess(f.Dir, f.id); err != nil {
			return err
		}
	}
	return f.tryOpen(f.id, true)
}

// TryKill is Kill returning Open's error instead of failing the test: after
// an error the journal is shut, J is nil, until a later open succeeds.
//
// decision: the killed journal is not closed. A dead process closes, seals
// and syncs nothing, and a close through the dead view would still count its
// calls on the files the seam closed. So a goroutine of the old journal
// parked on the fixture's clock or on a channel makes no seam call, never
// fails on the dead view and can outlive it, and the profiler would report
// it as a leak on a correct journal: the checks that kill run on NewUnwatched
// fixtures. Close the old journal outside the seam's counts, and watch them
// again, once the seam can tell such a close from the journal's own calls.
func (f *Fixture) TryKill() error {
	f.tb.Helper()

	f.Seam.Abandon()
	f.J = nil // not closed: a dead process closes nothing
	return f.tryOpen(f.id, true)
}

// CrashInFlight simulates a power loss at an instant the journal has calls
// in flight — a call parked at a hold, one inside a storage operation — and
// opens the journal again on what the loss left. As Crash does, it loses
// every unsynced write and puts the directory back as its last SyncDir left
// it; unlike Crash, the old journal is abandoned rather than closed, so the
// crash returns while the calls in flight are still parked or running,
// instead of joining them first. A call the loss found in flight never
// completes: released after the crash it fails with fs.ErrClosed on the dead
// view, and its operation reached the directory through nothing. A test
// releases every hold it holds once the crash has returned, so the parked
// goroutines end.
//
// decision: the crashed journal closes nothing, as the killed one does not.
// Crash's own close joins the calls in flight, so a crash holding a seam
// call at a hold never returns — the parked variant this answers; closing
// the ended view would add nothing the loss left open. The abandoned
// journal's goroutines outlive the dead view as the killed one's do, so the
// checks that crash this way run on NewUnwatched fixtures, the kill rows'
// own rule.
func (f *Fixture) CrashInFlight(opts ...kit.CrashOption) {
	f.tb.Helper()

	if err := f.TryCrashInFlight(opts...); err != nil {
		f.tb.Fatalf("fixture: crash in flight: %v", err)
	}
}

// TryCrashInFlight is CrashInFlight returning the seam's refusal, or
// Open's error, instead of failing the test: after an error the journal is
// shut, J is nil, until a later open succeeds.
func (f *Fixture) TryCrashInFlight(opts ...kit.CrashOption) error {
	f.tb.Helper()

	if err := f.Seam.Crash(opts...); err != nil {
		return err
	}
	// The old journal is abandoned, not closed: a process the power cut
	// ends mid-operation, and its calls in flight complete nowhere.
	f.J = nil
	return f.tryOpen(f.id, true)
}

// dropDead closes the handles and the journal the seam's crash left dead,
// through its dead view, so nothing reaches the directory, and forgets it.
func (f *Fixture) dropDead() {
	if f.J == nil {
		return
	}

	for _, h := range f.handles {
		_ = h.Close() // a crashed process's handles return nothing anyone reads
	}

	if err := f.J.Close(); err != nil && !errors.Is(err, fs.ErrClosed) && !errors.Is(err, journal.ErrClosed) {
		f.tb.Logf("fixture: closing the crashed journal: %v", err)
	}

	f.J = nil
}

// TryReopen is Reopen returning Open's error instead of failing the test:
// after an error the journal is shut, J is nil, until a later open succeeds.
func (f *Fixture) TryReopen() error {
	f.tb.Helper()
	return f.TryReopenAs(f.id)
}

// TryReopenAs is TryReopen with expect as the identity the open expects, the
// zero identity included. The fixture's own identity is unchanged, so a
// later Reopen expects it again.
func (f *Fixture) TryReopenAs(expect journal.JournalID) error {
	f.tb.Helper()

	f.Shutdown()
	return f.tryOpen(expect, true)
}

// TryInit runs Init on the fixture's directory with its options and returns
// what Init returns. On success the identity becomes the fixture's, the one a
// later open expects; the journal open now, if any, is not replaced.
func (f *Fixture) TryInit() (journal.JournalID, error) {
	f.tb.Helper()

	id, err := journal.Init(f.tb.Context(), f.Dir, FixtureInstall, f.options()...)
	if err == nil {
		f.id = id
	}
	return id, err
}

// TryRestamp shuts the journal down and runs Restamp on its directory with
// the fixture's identity, install and options, and returns what Restamp
// returns. The journal stays shut; Reopen or Crash opens it again.
func (f *Fixture) TryRestamp(install journal.InstallationID) error {
	f.tb.Helper()

	f.Shutdown()
	return journal.Restamp(f.tb.Context(), f.Dir, f.id, install, f.options()...)
}

// AcknowledgeUnreadable shuts the journal down and runs the acknowledgement
// of ranges over its directory with the fixture's identity, marks and
// options. The journal stays shut; Reopen or Crash opens it again.
func (f *Fixture) AcknowledgeUnreadable(ctx context.Context, ranges []journal.SegmentRange) (journal.AckResult, error) {
	f.tb.Helper()

	f.Shutdown()
	return journal.AcknowledgeUnreadable(ctx, f.Dir, f.id, f.Marks, ranges, f.options()...)
}

// RebuildFormat shuts the journal down and rebuilds its format file from the
// segments, with the fixture's identity and options. The journal stays shut;
// Reopen or TryReopen opens it again.
func (f *Fixture) RebuildFormat(ctx context.Context, install journal.InstallationID, gen uint64, acked []journal.SegmentRange) error {
	f.tb.Helper()

	f.Shutdown()
	return journal.RebuildFormat(ctx, f.Dir, f.id, install, gen, acked, f.options()...)
}

// FailNext makes the next n calls of op on a file matching key fail with
// EIO, replacing any fault set before; every other call passes. key is a
// pattern as sim.Match takes it.
func (f *Fixture) FailNext(op, key string, n int) {
	f.tb.Helper()

	fault, err := sim.NewSchedule(1, f.clock, sim.Rule{
		Op: op, Key: key, Count: n,
		Action: sim.FaultAction{Err: syscall.EIO},
	})
	if err != nil {
		f.tb.Fatalf("fixture: fail %s on %s: %v", op, key, err)
	}
	f.armedFault = fault
	f.Seam.SetFault(fault)
}

// FailNextFrom is FailNext over the calls of one caller: the next n calls of
// op on a file matching key fail with EIO, and every call of another caller
// passes without counting, whatever its op and key. caller is a pattern
// over the journal-side function names the seam saw the call come through,
// as sim.Match takes it — "*segment.(*Retirer).unlink*" names the
// retirement's own directory sync.
func (f *Fixture) FailNextFrom(caller, op, key string, n int) {
	f.tb.Helper()

	fault, err := sim.NewSchedule(1, f.clock, sim.Rule{
		Op: op, Key: key, Caller: caller, Count: n,
		Action: sim.FaultAction{Err: syscall.EIO},
	})
	if err != nil {
		f.tb.Fatalf("fixture: fail %s on %s from %s: %v", op, key, caller, err)
	}
	f.armedFault = fault
	f.Seam.SetFault(fault)
}

// FaultFired reports whether the last armed FailNext or FailNextFrom fault
// has acted on a call, and false when none is armed. The ceiling: it answers
// over the fixture's own reference to the arm's schedule, so a fault the row
// replaced with a direct Seam.SetFault — or cleared, as a row does before a
// pass that must not meet the arm — is no longer asked; the reference still
// answers for what the armed fault did while the seam carried it.
func (f *Fixture) FaultFired() bool {
	return f.armedFault != nil && f.armedFault.Fired()
}

// FailNextWindow makes the segment that holds the journal's newest held write
// fail its next fsync, and serve its durable image to every read from then on,
// so the sync window that fsync closes cannot be re-appended and fails whole;
// it reports the segment it armed. Reads before the fsync are untouched: the
// segment serves its unsynced writes as it did, and only a failure makes its
// page cache no evidence. The newest write is the held content of the
// highest version in the index, a record the journal still holds, so a write
// since overwritten whole, released or removed is not the one it names.
// It arms nothing when the index holds no content, keeping the fault set
// before, and reports false: an arm with no write behind it is an arm that
// idles, so a caller drawing it blindly never builds a state it cannot reach.
// The failing fsync is the segment's next one, whoever asks: a Sync naming a
// file with unsynced records in it, or the sync that seals it.
func (f *Fixture) FailNextWindow() (journal.SegmentID, bool) {
	f.tb.Helper()
	return f.armWindow(nil)
}

// failNextWindowInSync is FailNextWindow for the fsync a Sync through a model
// handle asks for: the segment's other fsyncs pass, among them the one that
// seals it when a write rolls it and the sync bound's timer when a Sync of
// another stream is in flight.
//
// decision: the fsync that seals the segment when a write rolls it passes. A
// failure there fails the write that rolled it, with the ended segment's
// error and no sync window to report, and the model has no rule for that
// answer. Overturned when the model decides a write refused because the
// segment it ended could not be made durable.
func (f *Fixture) failNextWindowInSync() (journal.SegmentID, bool) {
	f.tb.Helper()
	return f.armWindow(func(seg journal.SegmentID) bool {
		w := f.durabilityWait()
		return f.inSync.Load() && w != nil && w.WaiterSync(core.SegmentID(seg))
	})
}

// newestSegment returns the segment of the newest held write: the held
// content of the highest version in the index, and false when it holds none.
func (f *Fixture) newestSegment() (journal.SegmentID, bool) {
	var newest journal.IndexEntry
	var found bool
	for _, entries := range f.J.Inspect().All() {
		for _, e := range entries {
			if e.Kind == journal.EntryHeld && (!found || e.Version.Compare(newest.Version) > 0) {
				newest, found = e, true
			}
		}
	}
	return newest.Location.Segment, found
}

// armWindow arms the segment of the newest held write, failing its fsync only
// while match reports the segment's fsync in scope when match is non-nil.
func (f *Fixture) armWindow(match func(journal.SegmentID) bool) (journal.SegmentID, bool) {
	f.tb.Helper()

	seg, found := f.newestSegment()
	if !found {
		return 0, false
	}

	name := format.SegmentName(seg)
	fault, err := sim.NewSchedule(1, f.clock, sim.Rule{
		Op: kit.OpSync, Key: name, Count: 1,
		Action: sim.FaultAction{Err: syscall.EIO},
	})
	if err != nil {
		f.tb.Fatalf("fixture: fail the sync of %s: %v", name, err)
	}
	f.windowArmed.Store(match != nil)
	f.Seam.SetFault(staleOnFailure{fault, f.Seam, f, seg, name, match})
	return seg, true
}

// armWrite arms the segment of the newest held write against the next write a
// model handle makes to it: torn after n bytes, failing with EIO. It
// reports false, arming nothing, when the index holds no content. The fault
// fires once, only on a write through the handle's own Core.WriteAt while a
// model handle's write is running, never on a write the journal makes in the
// background to the same segment, and the fixture notes that it did: see
// WriteFaulted.
func (f *Fixture) armWrite(n int) (journal.SegmentID, bool) {
	f.tb.Helper()

	seg, found := f.newestSegment()
	if !found {
		return 0, false
	}

	name := format.SegmentName(seg)
	rule := kit.Tearing(kit.OpWrite, name, 1, n, syscall.EIO)
	rule.Caller = "*datapath.(*Core).WriteAt*"
	fault, err := sim.NewSchedule(1, f.clock, rule)
	if err != nil {
		f.tb.Fatalf("fixture: fault the write to %s: %v", name, err)
	}
	f.writeFaulted.Store(false)
	f.writeArmed.Store(true)
	f.Seam.SetFault(gatedFault{fault, &f.inWrite, &f.writeFaulted})
	return seg, true
}

// WriteFaulted reports, and forgets, whether the fault armWrite set has
// fired since it was last asked. A fault that fired is spent: its rule counts
// one call, and a restart clears it.
func (f *Fixture) WriteFaulted() bool {
	if !f.writeFaulted.Swap(false) {
		return false
	}
	f.writeArmed.Store(false)
	return true
}

// QuiesceForWrite waits until the journal's own work has settled, when a write
// fault is armed: see Quiesce. A write the journal re-appends in the
// background after a segment ended would take the fault otherwise, and fail a
// window the model decides nothing about. It does nothing while none is armed.
func (f *Fixture) QuiesceForWrite() error {
	if f.writeArmed.Load() {
		if err := f.waitSparesOrCapacity(); err != nil {
			return err
		}
		f.Quiesce()
	}
	return nil
}

// QuiesceForSync waits as QuiesceForWrite does, for the fsync an armed window
// fails: a timer's fsync or a window's re-append still running would meet the
// armed window instead of the Sync the model asked.
func (f *Fixture) QuiesceForSync() {
	if f.windowArmed.Load() {
		f.Quiesce()
	}
}

// quiesceBound caps how long Quiesce waits for the journal. A stream that
// cannot re-append a record never settles, and the call that follows is made
// as it would be unwaited.
const quiesceBound = 2 * time.Second

// quiesceYields is how many yields in a row must find the seam still, once
// the journal's index has settled, for Quiesce to take its goroutines as idle.
const quiesceYields = 1 << 10

// Quiesce returns once the journal's own work is over: no held record a sync
// mark does not cover sits in a segment that failed, so every failed window
// has been re-appended and its records repointed, the durability workers have
// parked with no ready wake or fired sync-bound timer, and the seam has been
// still for quiesceYields yields in a row: no call in flight, none started or
// ended. The wait is bounded by quiesceBound.
//
// ponytail: the index shows a failed window's re-append and the durability
// hook shows its workers idle, while quiet yields stand for the remaining
// background work, a roll seal or a spare make among it, which shows in no
// state a handle reads. A goroutine not scheduled within them lets its call
// land in the next step. Wait on the seals and the pool too when every
// background writer exposes a wait on the fixture.
func (f *Fixture) Quiesce() {
	bound := cmp.Or(f.quiesceBound, quiesceBound)
	if f.settleExhausted.Load() {
		// A stream that did not settle within the bound once will not settle
		// in the next call: the wait is not paid again, so an input's cost
		// stays one bound however many steps follow.
		bound = 0
	}
	deadline := time.Now().Add(bound)
	for {
		if f.settledNow() {
			if w := f.durabilityWait(); w != nil && bound > 0 && time.Now().Before(deadline) {
				ctx, cancel := context.WithDeadline(f.tb.Context(), deadline)
				err := w.WaitIdle(ctx)
				cancel()
				if err != nil && !errors.Is(err, core.ErrClosed) {
					if bound > 0 {
						f.quiesceBounds.Add(1)
					}
					f.settleExhausted.Store(true)
					return
				}
			}
			last, _ := f.Seam.Activity()
			quiet := true
			for range quiesceYields {
				runtime.Gosched()
				if moves, acting := f.Seam.Activity(); moves != last || acting {
					quiet = false
					break
				}
			}
			if quiet && f.settledNow() {
				return
			}
		} else if bound > 0 {
			time.Sleep(50 * time.Microsecond)
		}
		if !time.Now().Before(deadline) {
			if bound > 0 {
				f.quiesceBounds.Add(1)
			}
			f.settleExhausted.Store(true)
			return
		}
	}
}

// QuiesceBoundHits returns how many Quiesce calls on this fixture ran out
// their bound: zero when the journal settled within it every time.
func (f *Fixture) QuiesceBoundHits() int64 { return f.quiesceBounds.Load() }

// settledNow is settled, or the per-fixture probe a test sets in its place.
func (f *Fixture) settledNow() bool {
	if f.settledProbe != nil {
		return f.settledProbe()
	}
	return f.settled()
}

// settled is whether no seam call is in flight and no held entry of the
// index is still owed a re-append: one in a failed segment that no sync mark
// of its stream covers. A synced record stays where it is, and an owed one is
// repointed to the stream's current segment once the worker has appended it.
func (f *Fixture) settled() bool {
	if _, acting := f.Seam.Activity(); acting {
		return false
	}
	if f.J == nil {
		return true
	}
	in := f.J.Inspect()
	failed := map[journal.SegmentID]uint32{}
	for _, s := range in.Segments() {
		if s.Failed {
			failed[s.ID] = s.Stream
		}
	}
	if len(failed) == 0 {
		return true
	}
	marks := map[uint32]journal.SyncMark{}
	for _, m := range f.J.SyncMarks() {
		marks[m.Stream] = m
	}
	for _, entries := range in.All() {
		for _, e := range entries {
			stream, in := failed[e.Location.Segment]
			if e.Kind != journal.EntryHeld || !in {
				continue
			}
			m, synced := marks[stream]
			covered := synced && (uint64(m.Segment) > uint64(e.Location.Segment) ||
				uint64(m.Segment) == uint64(e.Location.Segment) && e.Location.Offset < m.Offset)
			if !covered {
				return false
			}
		}
	}
	return true
}

// gatedFault consults its fault only while gate is set, and sets fired when
// the fault acts.
type gatedFault struct {
	sim.Fault
	gate  *atomic.Bool
	fired *atomic.Bool
}

func (g gatedFault) At(op string, key []byte) (time.Duration, int, error) {
	if !g.gate.Load() {
		return 0, 0, nil
	}
	d, n, err := g.Fault.At(op, key)
	if n != 0 || err != nil {
		g.fired.Store(true)
	}
	return d, n, err
}

// AtSite is At over the call's site, so a write outside the armed handle's
// path neither fires nor spends the rule.
func (g gatedFault) AtSite(op string, key []byte, site sim.Site) (time.Duration, int, error) {
	if !g.gate.Load() {
		return 0, 0, nil
	}
	var d time.Duration
	var n int
	var err error
	if f, ok := g.Fault.(sim.SiteFault); ok {
		d, n, err = f.AtSite(op, key, site)
	} else {
		d, n, err = g.Fault.At(op, key)
	}
	if n != 0 || err != nil {
		g.fired.Store(true)
	}
	return d, n, err
}

// staleOnFailure is the fault FailNextWindow sets, making a segment serve its
// durable image from the moment its fsync is failed: the failure is what makes
// the page cache of the segment no evidence of what was written. With match it
// consults its rule only while match reports the segment's fsync in scope.
type staleOnFailure struct {
	sim.Fault
	seam  *kit.Seam
	f     *Fixture
	seg   journal.SegmentID
	name  string
	match func(journal.SegmentID) bool
}

func (s staleOnFailure) At(op string, key []byte) (time.Duration, int, error) {
	target := op == kit.OpSync && string(key) == s.name
	if !target || (s.match != nil && !s.match(s.seg)) {
		return 0, 0, nil
	}
	d, n, err := s.Fault.At(op, key)
	if err != nil {
		s.seam.StaleReads(s.name)
		s.f.noteStale(s.name)
	}
	return d, n, err
}

// DisarmFault clears the fault FailNext or FailNextWindow set, if it has not
// fired: a journal closing or restarting would meet it in the syncs it makes.
// It also gives every segment whose fsync an armed window failed its page
// cache back: a segment that served its durable image after the failure
// serves what it holds again, so a journal that appends to one once restarted,
// as it does a failed segment it takes for a spare, reads its own writes.
func (f *Fixture) DisarmFault() {
	f.Seam.SetFault(nil)
	f.writeFaulted.Store(false)
	f.writeArmed.Store(false)
	f.windowArmed.Store(false)
	f.staleMu.Lock()
	defer f.staleMu.Unlock()
	for _, name := range f.stale {
		f.Seam.FreshReads(name)
	}
	f.stale = nil
}

// noteStale records a segment that went stale on a failed fsync.
func (f *Fixture) noteStale(name string) {
	f.staleMu.Lock()
	defer f.staleMu.Unlock()
	f.stale = append(f.stale, name)
}

// FailFrom makes the calls of op on a file matching key fail with ENOSPC
// from the from-th call onward, count of them in n, zero failing every one
// past it; the calls before from pass. more adds further [from, count]
// pairs of the same shape — one rule each, ascending by from — so a leg
// can fail one window of a call's ordinal sequence and let the calls
// between and after it pass. The fault replaces any set before. key is a
// pattern as sim.Match takes it. ENOSPC, not EIO, for the legs that model
// a device out of room rather than failing.
func (f *Fixture) FailFrom(op, key string, from, n int, more ...[2]int) {
	f.tb.Helper()

	rules := []sim.Rule{{
		Op: op, Key: key, From: from, Count: n,
		Action: sim.FaultAction{Err: syscall.ENOSPC},
	}}
	for _, m := range more {
		rules = append(rules, sim.Rule{
			Op: op, Key: key, From: m[0], Count: m[1],
			Action: sim.FaultAction{Err: syscall.ENOSPC},
		})
	}
	fault, err := sim.NewSchedule(1, f.clock, rules...)
	if err != nil {
		f.tb.Fatalf("fixture: fail %s on %s from %d: %v", op, key, from, err)
	}
	f.Seam.SetFault(fault)
}

// Drop makes every call of op on a file matching key report success and make
// nothing durable, replacing any fault set before. op is one the seam can
// drop: write, sync or sync_dir.
func (f *Fixture) Drop(op, key string) {
	f.tb.Helper()

	fault, err := sim.NewSchedule(1, f.clock, sim.Rule{Op: op, Key: key, Action: sim.FaultAction{TearAfter: sim.Lose}})
	if err != nil {
		f.tb.Fatalf("fixture: drop %s on %s: %v", op, key, err)
	}
	f.Seam.SetFault(fault)
}

// Advance moves the journal's clock by d, firing every timer it reaches.
func (f *Fixture) Advance(d time.Duration) { f.clock.Advance(d) }

// Armed returns a channel closed once the journal next arms a wait of exactly
// d on its clock, so a test advances only past a timer it knows is set.
func (f *Fixture) Armed(d time.Duration) <-chan struct{} { return f.clock.Armed(d) }

// Pending returns how many timers the fixture's clock holds that no Advance
// has reached yet. A timer is armed only when the component that owns it gets
// there, so a count that names the timer a test is about to wait on keeps an
// advance from firing nothing.
func (f *Fixture) Pending() int { return f.clock.Pending() }

// Jump steps the journal's wall clock by d, firing no timer.
func (f *Fixture) Jump(d time.Duration) { f.clock.Jump(d) }

// Now returns the journal's wall time.
func (f *Fixture) Now() time.Time { return f.clock.Now() }

// Allocated returns the storage the filesystem has allocated to the files of
// the journal's directory, in bytes: every file but the format file, whose
// few bytes a journal's accounting does not cover.
//
// The seam's Allocate sets a file's size without reserving its blocks, so
// what this reads is the blocks the journal's writes filled, zero-filling
// included: a check against it catches accounting below what is written,
// never a filesystem's speculative allocation past the end of a growing file.
func (f *Fixture) Allocated() int64 {
	f.tb.Helper()

	n, err := allocated(f.Dir)
	if err != nil {
		f.tb.Fatalf("fixture: allocated storage: %v", err)
	}
	return n
}

// AllocatedOf returns the storage the filesystem has allocated to the one
// file name of the journal's directory, in bytes, as Allocated reads it.
func (f *Fixture) AllocatedOf(name string) int64 {
	f.tb.Helper()

	n, err := allocatedOf(f.Dir, name)
	if err != nil {
		f.tb.Fatalf("fixture: allocated storage of %s: %v", name, err)
	}
	return n
}

// WaitSpares blocks until the pool of the journal the fixture opened last has
// made every spare it is short of and settled. Open returns before the
// pool's first spares are made — a write that rolls is refused, naming the
// spare limit, until one is ready — so a check that runs soon after an open,
// or one that holds the seam's syncs and so parks a refill mid-flight, races
// a background fill unless it waits here first; a row's own earlier writes
// can also leave the pool short between waits, for writes take, and the
// wait serves at any point of the journal's life, the fixture's first open
// included. It relies on the pool's own settle events, parks on no clock,
// polls nothing, and a pool that cannot fill answers its refusal here, in
// the fixture whose settings built it, rather than in the check.
//
// decision: only a fresh open runs this unbidden — an open of a journal that
// has run is refused with ErrNotImplemented, so nothing asks a design change
// to run the wait under a fault a check armed later. The one
// construction-time fault the fixture takes fails at Init, before any open,
// so no fault is under the wait at all. Withdrawn together with the callback
// that carries it, by a Stats that reports the ready spares or a write that
// waits: either end takes the wait.
func (f *Fixture) WaitSpares() {
	f.tb.Helper()

	if err := f.waitSpares(); err != nil {
		f.tb.Fatalf("fixture: the journal's pool did not reach its spares: %v", err)
	}
}

// waitSpares is the wait WaitSpares fails the test on: nil, or the pool's
// answer. A fixture without the wait fails the test at once.
func (f *Fixture) waitSpares() error {
	f.tb.Helper()

	if f.spares == nil {
		f.tb.Fatalf("fixture: the open handed over no spare-pool wait")
	}
	return f.spares.WaitSpares(f.tb.Context())
}

// WaitPoolIdle blocks until the journal's spare pool writes nothing in the
// background: no make, recycle or conditioning in flight, which WaitSpares
// can return before they finish. The wait handle is required, so a missing
// one is an error rather than a silent pass.
func (f *Fixture) WaitPoolIdle(ctx context.Context) error {
	f.tb.Helper()

	if f.spares == nil {
		return errors.New("fixture: the open handed over no spare-pool wait")
	}
	return f.spares.WaitIdle(ctx)
}

// WaitSeals blocks until every seal a roll left running behind its stream has
// settled, the wait Repack uses at the journal's capacity. A roll seal's
// headroom draw has landed before this returns.
func (f *Fixture) WaitSeals() {
	f.tb.Helper()

	if f.seals == nil {
		f.tb.Fatalf("fixture: the open handed over no roll-seal wait")
	}
	if err := f.seals.WaitSeals(f.tb.Context()); err != nil {
		f.tb.Fatalf("fixture: waiting the roll seals: %v", err)
	}
}

// WaitIdlePass waits until the journal's idle sealer is blocked on its timer
// and returns a channel closed when the pass the next clock advance wakes
// completes. It returns nil for a fixture whose journal handed over no
// sealer wait.
func (f *Fixture) WaitIdlePass(ctx context.Context) (<-chan struct{}, error) {
	f.tb.Helper()

	if f.idle == nil {
		return nil, nil
	}
	return f.idle.WaitPass(ctx)
}

// WaitReserveSpare waits for the pool's repack reserve and returns the
// pool's own word: nil once it is ready, the spare refusal once the pool
// stands idle with none, or the context's error.
func (f *Fixture) WaitReserveSpare(ctx context.Context) error {
	f.tb.Helper()

	if f.spares == nil {
		return nil
	}
	return f.spares.WaitReserveSpare(ctx)
}

// atCapacity reports whether err is the pool's idle-and-short refusal: a
// NoSpaceError of the spare limit, the one answer the pool gives when no
// refill is running, queued or landing and the ready spares are fewer than
// its targets name.
//
// decision: this is the only answer a model sequence treats as the journal
// having no more room to give, and it is keyed on the NoSpaceError of the
// spare limit alone. That type is shared by arms of the pool that are not
// the idle-and-short refusal: the not-started arm and the roll path's
// refusals answer the same value, as does a refill a fault keeps failing.
// The keying is exact only because of where it runs: atCapacity is applied
// solely to the result of WaitSpares on an opened journal (a crash's or a
// reopen's wait, and the wait before an armed write), where a started pool
// answers this type only from its idle-and-short arm. Calling it on any
// other call's error, or on a wait before the pool starts, makes it wrong.
// Context errors, the closed answer and every other error class fail the
// test, as does a pool that settles short at an open, which WaitSpares
// still fails on. The model keeps no byte ledger by design, so it cannot
// tell a full device from a pool that starves while room remains;
// tolerance on its side would hide that starvation, and the one place that
// can read the pool's own word is here. The sweep arms no spare-create
// fault that could reach these waits. Withdraw it, and fail a sequence on
// this refusal as on any other, if the sweep ever wants a pool that is
// short to count as a divergence, or if another caller needs the check.
func atCapacity(err error) bool {
	var ns *core.NoSpaceError
	return errors.As(err, &ns) && ns.Limit == core.LimitSpare
}

// waitSparesOrCapacity waits as WaitSpares does, but answers
// model.ErrStoppedAtCapacity, wrapping the pool's refusal, when the pool's
// answer is its idle-and-short refusal: see atCapacity. Any other answer
// fails the test.
func (f *Fixture) waitSparesOrCapacity() error {
	f.tb.Helper()

	err := f.waitSpares()
	switch {
	case err == nil:
		return nil
	case atCapacity(err):
		return fmt.Errorf("%w: %w", model.ErrStoppedAtCapacity, err)
	}
	f.tb.Fatalf("fixture: the journal's pool did not reach its spares: %v", err)
	return err
}
