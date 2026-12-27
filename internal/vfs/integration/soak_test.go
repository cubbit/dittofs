//go:build engine_soak

package integration

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
	"gopkg.in/yaml.v3"
)

// decision: a seed fixes the sequence of client calls and the crash variants,
// not when each fault fires. The engine's goroutines consult the schedules
// concurrently, so each rule's stream is drawn in whatever order they enter
// it, and one seed can fire its faults in a different call on each run. A
// known entry keyed by a seed may therefore change its message.
var soakSeed = flag.Uint64(
	"soak.seed",
	0,
	"run only this seed of the soak instead of the fixed list (its calls repeat, its faults may not)",
)

// soakSeedCount, when set, replaces the fixed list with seeds 1 to its value:
// the nightly run's long list.
var soakSeedCount = flag.Int(
	"soak.seeds",
	0,
	"run seeds 1 to this count instead of the fixed list (the nightly run's long list)",
)

// soakList returns the seeds a run replays: the one seed names, else seeds 1 to
// count, else the fixed list. A negative count is an error, not the fixed list.
func soakList(seed uint64, count int) ([]uint64, error) {
	switch {
	case seed != 0:
		return []uint64{seed}, nil
	case count < 0:
		return nil, fmt.Errorf("-soak.seeds is %d, want 0 or more", count)
	case count > 0:
		seeds := make([]uint64, count)
		for i := range seeds {
			seeds[i] = uint64(i + 1)
		}

		return seeds, nil
	}

	return soakSeeds, nil
}

// soakSeeds are the seeds every run of the soak replays. Seeds 1, 2, 10 and
// 17 gate a run. Seed 15 is quarantined (test/harness/quarantine.yaml,
// soakQuarantined): it ends in the engine's refusal to serve a share that owes
// a metadata reconcile, which a later start-time reconcile is to settle. The
// faults a run must fire are counted over the gate seeds together, not per
// seed: a seed's schedule may fire none of a kind, and the list still must.
// Seed 17 is the one whose failed sync window drops a write a Commit then
// finds, so it holds the list's floor of one resend.
//
// ponytail: a fixed list finds only what these seeds reach. Upgrade to a
// time-boxed run of fresh seeds, each one logged, when the nightly budget
// allows it or the list has found nothing for a month. A seed takes 0.2 to 0.5 s
// without -race; until then the nightly run replays seeds 1 to its
// -soak.seeds.
var soakSeeds = []uint64{1, 2, 10, 15, 17}

// soakQuarantined are the seeds that do not gate: they run, but feed no count
// of the list's floor, which they could not reach. A seed that fails by
// reading wrong bytes is not listed: that is a defect to report, not a flake.
var soakQuarantined = map[uint64]bool{15: true}

// The growth tolerated from the end of a seed's first round, the warm-up, to
// the end of its last. Measured over seeds 1 to 40 without -race on a laptop
// (the seeds that reach their last round, which goroutine order decides, for
// example 10, 15, 17, 22 and 32): goroutines
// grew by 0, descriptors by 3 to 6, all journal segments still open, and the
// live heap by 113 to 170 KB. A leak of one goroutine a restart, one
// descriptor a call or 64 KB a call goes past these.
const (
	soakGoroutineGrowth  = 2
	soakDescriptorGrowth = 10
	soakHeapGrowth       = 1 << 20
)

// soakUsage is what the process holds at the end of a round.
type soakUsage struct {
	goroutines  int
	descriptors int
	heap        uint64
}

// usage measures what the process holds now.
//
// decision: descriptors that prof cannot list here count as zero, so their
// bound never fails where it cannot measure. The bound still holds wherever
// prof lists descriptors; give it a count of its own if the soak ever runs
// only where prof cannot list them.
func usage() soakUsage {
	fds, _ := prof.Descriptors()

	return soakUsage{
		goroutines:  runtime.NumGoroutine(),
		descriptors: fds,
		heap:        prof.LiveHeap(),
	}
}

// grown reports the resources last grew past their bound from u. The live
// heap is checked only when heap is set.
func (u soakUsage) grown(last soakUsage, heap bool) error {
	var errs []error
	if d := last.goroutines - u.goroutines; d > soakGoroutineGrowth {
		errs = append(
			errs,
			fmt.Errorf("the soak's goroutines grew by %d, over %d", d, soakGoroutineGrowth),
		)
	}

	if d := last.descriptors - u.descriptors; d > soakDescriptorGrowth {
		errs = append(
			errs,
			fmt.Errorf("the soak's descriptors grew by %d, over %d", d, soakDescriptorGrowth),
		)
	}

	if heap && last.heap > u.heap && last.heap-u.heap > soakHeapGrowth {
		errs = append(
			errs,
			fmt.Errorf(
				"the soak's live heap grew by %d bytes, over %d",
				last.heap-u.heap,
				soakHeapGrowth,
			),
		)
	}

	return errors.Join(errs...)
}

// soakSegmentCap is the segment cap of the soak's journal. The test seam of
// the journal (pkg/journal/journaltest/kit/file.go, its ponytail) reads and
// rewrites a segment's whole image at every sync, up to the format's 256 MiB
// cap, so a seed's calls would wait on the seam, not on the engine. 16 MiB is
// far above what a seed writes. WithSegmentCap also sets the idle sealer's
// threshold to a sixteenth of the cap.
const soakSegmentCap = 16 << 20

const (
	soakFiles     = 3                // files each seed writes
	soakRounds    = 4                // restarts each seed runs, each after soakCalls calls
	soakCalls     = 16               // client calls between two restarts
	soakSpan      = 64 << 10         // the offsets the calls reach in a file
	soakMaxWrite  = 4 << 10          // the largest write
	soakCallBound = 10 * time.Second // a real-time backstop on one call, so a wedge fails instead of hanging
	// soakTick is how long, in real time, a call may wait before the loop
	// moves the test clock under it: the soak's one wait on real time.
	soakTick = 20 * time.Millisecond
)

var errInjected = errors.New("soak: an injected fault")

// The schedules' rules. A write may be lost or silently torn, a sync may
// fail, dropping what it held (staleOnFailure), and a store transaction may
// fail. None delays: a delay waits on the
// test clock, which only the writer moves, between calls. The sync and store
// rules fire on the first call that matches each, so every seed that reaches
// both fires both sides.
var (
	// decision: the gated seeds carry the write faults too, so a seed that
	// loses a record ends at the designed fail-stop and checks fewer rounds;
	// the fail-stop has its own test and the seed sweep covers the rest.
	// Overturned by a gate that must run every round of every seed.
	soakJournalRules = []sim.Rule{
		{Op: kit.OpWrite, Key: "*.seg", Prob: 0.03, Action: sim.FaultAction{TearAfter: sim.Lose}},
		{Op: kit.OpWrite, Key: "*.seg", Prob: 0.02, Action: sim.FaultAction{TearAfter: 16}},
		{Op: kit.OpSync, Key: "*.seg", From: 1, Count: 1, Action: sim.FaultAction{Err: errInjected}},
	}
	soakStoreRules = []sim.Rule{
		{Op: kvtest.OpUpdate, Key: "*", From: 1, Count: 1, Action: sim.FaultAction{Err: errInjected}},
	}
)

// staleOnFailure makes a segment serve its durable image from the moment its
// sync fails, as a page cache that dropped the unsynced pages does, so the
// journal cannot re-append the failed window and drops what it held. A client
// then sees the loss; a window re-appended shows it nothing.
type staleOnFailure struct {
	inner sim.Fault
	seam  *kit.Seam

	mu     sync.Mutex
	failed []string
}

func (s *staleOnFailure) At(op string, key []byte) (time.Duration, int, error) {
	d, n, err := s.inner.At(op, key)
	if err != nil && op == kit.OpSync {
		s.seam.StaleReads(string(key))
		s.mu.Lock()
		s.failed = append(s.failed, string(key))
		s.mu.Unlock()
	}

	return d, n, err
}

// fresh gives every failed segment its page cache back.
func (s *staleOnFailure) fresh() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, name := range s.failed {
		s.seam.FreshReads(name)
	}

	s.failed = nil
}

// TestSoak composes the filesystem service over the engine, the real journal
// and the real store, and for each seed issues a seeded mix of writes, stable
// writes, Commits, truncates and deallocates under seeded journal and store
// faults, crashing or restarting the process between rounds; after each
// restart it reads every file back against the oracle.
func TestSoak(t *testing.T) {
	seeds, err := soakList(*soakSeed, *soakSeedCount)
	if err != nil {
		t.Fatal(err)
	}

	var list listCounts

	// decision: the live heap bound does not run under the race detector,
	// which changes how much heap the runtime keeps; the goroutine and
	// descriptor bounds still run there. The pull request soak runs without
	// it, so the heap bound runs on every pull request. Check the heap under
	// the detector too if its overhead is ever measured as stable.
	heap := false //nolint:staticcheck // QF1007: the registry finds a race gate only in an if
	if !prof.RaceEnabled {
		heap = true
	}

	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runSoak(t, seed, &list, heap)
		})
	}

	t.Logf(
		"the seeds %v fired %d journal and %d store faults, failed %d sync windows and resent %d times",
		seeds,
		list.journal,
		list.store,
		list.windows,
		list.resends,
	)

	// A fixed seed run on its own, with -soak.seed, may fire none of a kind.
	// The floor is a subtest of its own: a failure in TestSoak's own body is
	// excused with its failed subtests when those are quarantined
	// (failedThroughSubtests, test/harness/known/grade.go).
	if *soakSeed == 0 {
		t.Run("list floor", func(t *testing.T) {
			if err := list.floor(); err != nil {
				t.Error(err)
			}
		})
	}
}

// add counts what a seed did, unless the seed is quarantined: its run feeds
// no count of the floor.
func (l *listCounts) add(seed uint64, c listCounts) {
	if soakQuarantined[seed] {
		return
	}

	l.journal += c.journal
	l.store += c.store
	l.windows += c.windows
	l.resends += c.resends
	l.measured += c.measured
}

// floor is the check over the gate seeds: the list tested a fault on each
// side, failed a sync window, resent what a window dropped, and measured at
// least one seed's growth. A schedule or a log that lost every fault, a window
// the journal re-appends and no client sees, or a growth bound that never ran,
// would pass unseen without it.
func (l listCounts) floor() error {
	if l.journal > 0 && l.store > 0 && l.windows > 0 && l.resends > 0 && l.measured > 0 {
		return nil
	}

	return fmt.Errorf(
		"the gate seeds fired %d journal faults and %d store faults, failed %d sync windows, resent %d times "+
			"and ran the growth bound on %d seeds; the list must do each at least once",
		l.journal,
		l.store,
		l.windows,
		l.resends,
		l.measured,
	)
}

// soakRun is one seed's run.
type soakRun struct {
	t     *testing.T
	seed  uint64
	c     *composition
	rng   *rand.Rand
	log   *faultLog
	m     *soakModel
	files []vfs.Handle
	ids   []journal.FileID // the same files, as the journal's losses name them

	// stale drops what each failed sync window held.
	stale *staleOnFailure
	// lossSeq is the last loss event of the running journal already recorded.
	lossSeq uint64

	proc  int           // the process running now, from 1
	smb   vfs.Call      // the SMB client of the process running now
	refs  []vfs.OpenRef // its open of each file
	opens []*smbOpen    // the same opens, as the oracle judges their flushes
	calls int
	seen  int // the faults already attributed

	// clock is the test clock the run moves, and clockSteps the seed's stream
	// of the steps it moves it by while a call waits, apart from the calls'
	// own stream so a call's wait never changes the calls that follow.
	clock      *sim.TestClock
	clockSteps *rand.Rand

	resends int // the resends a Commit acknowledged

	// slowest is the longest a call took in real time, and slowestDesc its
	// description (see slow).
	slowest     time.Duration
	slowestDesc string

	// untorn counts the Torn crashes the seed drew that the seam could not
	// tear (no write was unsynced, or the write was shorter than the bytes
	// asked), so a plain crash ran in their place.
	untorn int

	// refused is set when the engine refused every share because a silently
	// lost or torn record left the journal owing a metadata reconcile, the
	// fail-stop the seed's schedule asked for.
	refused bool

	// measured is set when the seed reached its last round and the growth
	// bound ran.
	measured int
}

// listCounts is what the gate seeds of a list did, counted across them: the
// faults the two schedules fired, the sync windows the journal schedule failed
// (each one's unsynced writes dropped), the resends a Commit acknowledged, and
// the seeds that reached their last round, where the growth bound ran.
type listCounts struct {
	journal, store, windows, resends, measured int
}

// runSoak runs one seed and adds to list what the seed did, even if it fails.
// heap says whether its growth bound checks the live heap.
func runSoak(t *testing.T, seed uint64, list *listCounts, heap bool) {
	r := &soakRun{
		t:    t,
		seed: seed,
		c:    compose(t, enginetest.WithSegmentCap(soakSegmentCap)),
		rng:  rand.New(rand.NewPCG(seed, 0)),
		// The clock's own stream: how far the clock moves while a call waits
		// depends on how long it waits, so it draws apart from the calls.
		clockSteps: rand.New(rand.NewPCG(seed, 1)),
		log:        &faultLog{},
		m:          newSoakModel(),
	}

	r.clock = r.c.Clock

	t.Cleanup(func() {
		r.t.Logf("seed %d slowest call: %s took %v", seed, r.slowestDesc, r.slowest)

		journal, store, _ := r.sides()
		list.add(seed, listCounts{journal, store, r.windowsFired(), r.resends, r.measured})
	})

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf(
				"seed %d failed; rerun it with -soak.seed=%d, which repeats its calls but not always when its faults fire. Faults that fired, in order:\n%s",
				seed,
				seed,
				r.log,
			)
		}
	})

	// The files exist before any fault, so their creation is no call of the
	// run's.
	for i := range soakFiles {
		name := fmt.Sprintf("f%d", i)
		h, id := r.c.File(name)
		ctx, cancel := r.bounded()
		attr, err := r.c.fs.GetAttr(ctx, r.c.admin, h)
		cancel()
		if err != nil {
			t.Fatalf("seed %d: GetAttr of the new %s: %v", seed, name, err)
		}

		r.files = append(r.files, h)
		r.ids = append(r.ids, journal.NewFileID(id))
		r.m.file(name, attr.Modify)
	}

	jsched, err := sim.NewSchedule(seed, r.c.Clock, soakJournalRules...)
	if err != nil {
		t.Fatal(err)
	}

	store, err := sim.NewSchedule(seed, r.c.Clock, soakStoreRules...)
	if err != nil {
		t.Fatal(err)
	}

	r.stale = &staleOnFailure{inner: jsched, seam: r.c.Seam}
	r.c.Seam.SetFault(loggedFault{log: r.log, side: "journal", inner: r.stale})
	t.Cleanup(func() {
		r.c.Seam.SetFault(nil)
	})

	r.c.FaultStore(loggedFault{log: r.log, side: "store", inner: store})

	r.startProcess()
	if r.refused {
		r.firedBoth()
		return
	}

	var first soakUsage

	for round := range soakRounds {
		for range soakCalls {
			r.step()
		}

		r.restart()
		if r.refused {
			r.t.Logf(
				"seed %d: the growth bound did not run: the seed stopped in round %d of %d",
				seed,
				round+1,
				soakRounds,
			)
			r.firedBoth()
			return
		}
		r.check()

		switch round {
		case 0:
			first = usage()
		case soakRounds - 1:
			last := usage()
			t.Logf("seed %d: from the first round to the last: %+v to %+v", seed, first, last)

			r.measured = 1

			if err := first.grown(last, heap); err != nil {
				t.Errorf("seed %d: %v", seed, err)
			}
		}
	}

	r.logCounts()
}

// sides counts the faults the schedules fired on each side, and the records
// the journal's faults lost.
func (r *soakRun) sides() (journal, store, lost int) {
	for _, f := range r.log.since(0) {
		switch f.side {
		case "journal":
			journal++
		case "store":
			store++
		}

		if f.lostRecord() {
			lost++
		}
	}

	return journal, store, lost
}

// logCounts logs what the seed's schedules fired. It fails nothing: what a
// run must fire is the list's floor (TestSoak), not each seed's.
func (r *soakRun) logCounts() {
	journal, store, lost := r.sides()

	r.t.Logf(
		"seed %d: %d calls, %d processes, %d store faults, "+
			"%d journal faults (%d lost records, %d failed sync windows), %d resends, %d torn crashes the seam could not tear",
		r.seed,
		r.calls,
		r.proc,
		store,
		journal,
		lost,
		r.windowsFired(),
		r.resends,
		r.untorn,
	)
}

// windowsFired counts the sync windows the journal schedule failed.
func (r *soakRun) windowsFired() int {
	n := 0

	for _, f := range r.log.since(0) {
		if f.side == "journal" && f.op == kit.OpSync && f.err != nil {
			n++
		}
	}

	return n
}

// startProcess counts a new process and opens every file through a new SMB
// client of it, with the faults paused.
func (r *soakRun) startProcess() {
	r.log.set(0, "", true)
	defer r.log.set(0, "", false)

	r.proc++
	r.smb = r.c.smb(r.t, fmt.Sprintf("soak-%d", r.proc), r.c.FS.Admin.Principal)
	r.refs, r.opens = r.refs[:0], r.opens[:0]

	for i := range r.files {
		name := r.m.files[i].name
		var res vfs.OpenResult
		err := vfs.ErrGrace
		// A start puts the shard in grace, which a new open waits out on the
		// test clock.
		for try := 0; errors.Is(err, vfs.ErrGrace) && try < 3; try++ {
			if try > 0 {
				r.mustMove(2 * time.Minute)
			}

			ctx, cancel := r.bounded()
			res, err = r.c.fs.Open(ctx, r.smb, vfs.OpenRequest{
				Dir: r.c.FS.Root, Name: []byte(name), Disposition: vfs.OpenExisting,
				Access: entity.ReadData | entity.WriteData, Timeout: time.Minute,
			})
			cancel()
		}

		if err != nil {
			if r.reconcileRefusal(err) {
				r.refused = true
				r.t.Logf("seed %d: process %d: the journal's fail-stop is expected: %v", r.seed, r.proc, err)
				return
			}
			r.fail("process %d: the SMB open of %s: %v", r.proc, name, err)
		}

		r.refs = append(r.refs, res.Ref)
		r.opens = append(r.opens, r.m.open(r.m.files[i], r.proc))
	}
}

// reconcileRefusal reports whether the engine refused every share because a
// silently lost or torn record left the journal owing a metadata reconcile,
// and the seed's schedule fired such a fault. A refused share's open answers
// a frozen delay, and a refusal no injected fault explains is a bug the seed
// must fail on.
func (r *soakRun) reconcileRefusal(err error) bool {
	if !errors.Is(err, &vfs.Delay{Cause: vfs.DelayFrozen}) {
		return false
	}
	st := r.c.E.Stats()
	owed := false
	unaccounted := false
	segments := map[uint64]bool{}
	for _, js := range st.Journals {
		cond := false
		for _, c := range js.Conditions {
			if c.Name == "journal_unreconciled" {
				cond = true
			}
		}
		if cond && js.Stats != nil && js.Stats.Recovery.Owed && js.Stats.Recovery.UnnamedDebt {
			owed = true
			unaccounted = unaccounted || js.Stats.Recovery.Unaccounted
			for _, rg := range js.Stats.Recovery.Ranges {
				segments[uint64(rg.Segment)] = true
			}
		}
	}
	if !owed || len(st.Shares) == 0 {
		return false
	}
	for _, sh := range st.Shares {
		if sh.Refused == nil {
			return false
		}
	}
	return r.log.explainsReconcileRefusal(unaccounted, segments)
}

// firedBoth fails a seed that ends at the fail-stop without a fault on each
// side: such a seed tested neither side, and a log or a schedule that lost
// every fault would pass unseen.
func (r *soakRun) firedBoth() {
	sides := map[string]int{}
	lost, windows := 0, 0
	for _, f := range r.log.since(0) {
		sides[f.side]++

		switch {
		case f.lostRecord():
			lost++
		case f.side == "journal" && f.op == kit.OpSync && f.err != nil:
			windows++
		}
	}

	r.t.Logf(
		"seed %d: %d calls, %d processes, %d store faults, "+
			"%d journal faults (%d lost records, %d failed sync windows), %d torn crashes fell back to a plain crash",
		r.seed,
		r.calls,
		r.proc,
		sides["store"],
		sides["journal"],
		lost,
		windows,
		r.untorn,
	)

	if sides["journal"] == 0 || sides["store"] == 0 {
		r.fail(
			"the schedules fired %d journal and %d store faults; a seed must fire at least one of each",
			sides["journal"],
			sides["store"],
		)
	}
}

// pending is the journal version of the newest operation of h whose existence
// the engine has not committed, zero when it holds none.
func (r *soakRun) pending(h entity.Handle) entity.JournalVersion {
	ctx, cancel := r.bounded()
	defer cancel()

	o, pending, err := r.c.E.Overlay(ctx, r.c.Share.ID, r.c.Committed(h).ID)
	if err != nil {
		r.fail("process %d: the pending operations of a file: %v", r.proc, err)
	}

	if !pending {
		return entity.JournalVersion{}
	}

	return o.Version
}

// restart crashes the process, with a crash variant the seed draws, or stops
// it cleanly, and starts the next.
func (r *soakRun) restart() {
	r.log.set(0, "", true)
	how := r.rng.IntN(4)
	if how != 0 {
		// A commit that lands between this read and the crash is taken as
		// not made, which only accepts more of a write a fault lost.
		for i, h := range r.files {
			r.m.files[i].crashed(r.proc, r.c.Committed(h).Applied, r.c.Clock.Now())
		}
	}
	switch how {
	case 0:
		r.c.Restart()
	case 1:
		r.c.Crash()
	case 2:
		r.c.Crash(kit.Reordered(r.rng.Uint64()))
	default:
		n := 1 + r.rng.IntN(16)
		// The check is only a cheap first look: the engine's own goroutines
		// can sync the last write between it and the crash, so the crash may
		// still refuse, and then a plain one runs in its place.
		switch {
		case r.c.Seam.Unsynced() == 0:
			r.untorn++
			r.c.Crash()
		case r.c.CrashOrPlain(kit.Torn(n)) != nil:
			r.untorn++
		}
	}

	// The new process's page cache reads what each file holds again.
	r.stale.fresh()
	r.lossSeq = 0
	r.attribute()
	r.startProcess()
}

// step issues one client call the seed draws, records it in the oracle,
// attributes the faults that fired, and moves the clock by a step the seed
// draws, so the group commit comes due at drawn points.
func (r *soakRun) step() {
	i := r.rng.IntN(soakFiles)
	f, h := r.m.files[i], r.files[i]
	r.calls++

	ctx, cancel := r.bounded()
	defer cancel()

	var (
		op     *soakOp
		desc   string
		err    error
		commit bool
		// lostOpen is set when the SMB open flushed may answer ErrLost.
		lostOpen bool
		// flushOpen is the SMB open flushed, and spare that its file held a
		// loss a restart found before the call.
		flushOpen *smbOpen
		spare     bool
		// anonymous is set for a Commit without an open, and answered to the
		// verifier it answered with success.
		anonymous bool
		answered  vfs.Verifier
		// record puts a Commit's answer in the oracle. It runs after the
		// call's faults are attributed: a record lost inside the Commit must
		// credit the writes it has not yet acknowledged, as check does.
		record func()
	)
	start := time.Now()
	switch k := r.rng.IntN(100); {
	case k < 50:
		stable := k >= 35
		// A stable write is a Write and a Commit over its extent, so it is the
		// file's next stability point, where a failed window's debt is paid.
		commit = stable
		off := r.rng.Int64N(soakSpan)
		data := make([]byte, 1+r.rng.IntN(soakMaxWrite))
		for j := range data {
			data[j] = byte(1 + r.rng.IntN(255))
		}

		how := vfs.Unstable
		if stable {
			how = vfs.FileSync
		}

		desc = fmt.Sprintf("write %s [%d, %d) stable=%v", f.name, off, off+int64(len(data)), stable)
		r.log.set(r.calls, desc, false)

		var res vfs.WriteResult

		r.waiting(func() {
			res, err = r.c.fs.Write(ctx, r.c.admin, vfs.Anonymous(h), off, data, how)
		})

		op = &soakOp{
			kind:     opWrite,
			off:      off,
			data:     data,
			proc:     r.proc,
			done:     err == nil,
			verifier: res.Verifier,
		}
		f.add(op, stable)

		if err == nil {
			r.observe(res.Verifier)
		}
	case k < 62:
		commit = true
		desc = fmt.Sprintf("commit %s", f.name)
		r.log.set(r.calls, desc, false)

		anonymous = true

		var v vfs.Verifier

		r.waiting(func() {
			v, err = r.c.fs.Commit(ctx, r.c.admin, vfs.Anonymous(h), 0, 0)
		})
		record = func() {
			if ferr := f.nfsCommit(r.proc, v, err); ferr != nil {
				r.fail("call %d, %s: %v", r.calls, desc, ferr)
			}

			f.commit(r.proc, 0, 0, v, err)

			if err == nil {
				r.observe(v)
				answered = v
			}
		}
	case k < 74:
		commit = true
		desc = fmt.Sprintf("commit %s through an SMB open", f.name)
		spare, flushOpen = f.owes, r.opens[i]
		r.log.set(r.calls, desc, false)

		var v vfs.Verifier

		r.waiting(func() {
			v, err = r.c.fs.Commit(ctx, r.smb, r.refs[i], 0, 0)
		})
		record = func() {
			if ferr := r.m.flush(r.opens[i], v, err, spare); ferr != nil {
				r.fail("call %d, %s: %v", r.calls, desc, ferr)
			}

			if err == nil {
				r.observe(v)
			}
		}
	case k < 87:
		size := r.rng.Int64N(soakSpan)
		desc = fmt.Sprintf("truncate %s to %d", f.name, size)
		r.log.set(r.calls, desc, false)
		// The engine calls a truncate a grow when it reaches the size the
		// file has now, what its replayed operations leave after any crash,
		// which is the size the service reports; the soak's calls are
		// sequential, so nothing moves it between this read and the call.
		gctx, gcancel := r.bounded()
		before, gerr := r.c.fs.GetAttr(gctx, r.c.admin, h)

		gcancel()

		if gerr != nil {
			r.fail("GetAttr of %s before call %d: %v", f.name, r.calls, gerr)
		}

		grow := truncateGrows(size, before)

		r.waiting(func() {
			_, err = r.c.fs.SetAttr(
				ctx,
				r.c.admin,
				vfs.Target{H: h},
				vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(size)},
			)
		})
		op = f.add(
			&soakOp{kind: opTruncate, off: size, proc: r.proc, done: err == nil, grow: grow},
			false,
		)
	default:
		off, n := r.rng.Int64N(soakSpan), 1+r.rng.Int64N(soakMaxWrite)
		desc = fmt.Sprintf("deallocate %s [%d, %d)", f.name, off, off+n)
		r.log.set(r.calls, desc, false)
		r.waiting(func() {
			_, err = r.c.fs.Deallocate(ctx, r.c.admin, vfs.Anonymous(h), off, n)
		})
		op = f.add(
			&soakOp{kind: opDeallocate, off: off, n: n, proc: r.proc, done: err == nil},
			false,
		)
	}

	r.log.set(0, "", false)
	r.slow(desc, start)

	faulted := r.attribute(op)
	r.windowsLost()

	if flushOpen != nil {
		// An open across a loss found in this process answers ErrLost on
		// exactly one flush, whatever Commit of the file came between, a
		// window this flush's own Sync failed included; a loss a restart
		// found may also reach the open's loss sequence.
		lostOpen = r.m.owesLost(flushOpen) || spare
	}

	if record != nil {
		record()
	}

	// A lost record, or a loss a restart found, may fail the file's next
	// Commit once, through an SMB open as ErrLost; the one after owes
	// nothing. A failed sync window fails no Commit: it changes the verifier.
	owed := commit && f.owed()

	if !r.commitExcused(err, faulted || owed, lostOpen) {
		r.fail("call %d, %s: %v", r.calls, desc, err)
	}

	if anonymous && err == nil {
		r.resend(ctx, i, answered)
	}

	if op != nil {
		gctx, gcancel := r.bounded()
		attr, aerr := r.c.fs.GetAttr(gctx, r.c.admin, h)
		gcancel()
		if aerr != nil {
			r.fail("GetAttr of %s after call %d: %v", f.name, r.calls, aerr)
		}

		op.mtime, op.version = attr.Modify, r.pending(h)
	}

	r.mustMove(time.Duration(r.rng.Int64N(int64(2 * enginetest.Settings.ExistenceAge))))
}

// move advances the clock by d between two waits for the engine's group
// commit and removal loop to go idle. The self-fence times a store write
// transaction on this clock, so one in flight across a move reads as
// outstanding that long and fences the node. The wait after runs what the
// move made due, a failed commit's retry among them, before the next call
// reads the fence.
//
// decision: a call that waiting runs beside a move can still start a
// transaction between the first wait and the move, or make one itself. It
// read the fence at its entry, and the wait after drains a loop's batch, so
// only a later gate of the same call could see it. The lifecycle raises are
// not waited on either (Engine.Idle). Wait on the fence's own count if a soak
// call is seen fenced with no store fault behind it.
func (r *soakRun) move(ctx context.Context, d time.Duration) error {
	if err := r.idle(ctx); err != nil {
		return err
	}

	r.clock.Advance(d)

	return r.idle(ctx)
}

// idle returns once the engine's loops wait with nothing due. Idle cannot
// reach the loops of a share the engine does not serve now, unbound or
// quiesced, and a run with no composition has none.
func (r *soakRun) idle(ctx context.Context) error {
	if r.c == nil {
		return nil
	}

	err := r.c.E.Idle(ctx, r.c.Share.ID)
	if errors.Is(err, &vfs.Delay{Cause: vfs.DelayFrozen}) {
		return nil
	}

	return err
}

// mustMove is move on the test goroutine, under a call's bound: a loop that
// never goes idle is a wedge.
func (r *soakRun) mustMove(d time.Duration) {
	ctx, cancel := r.bounded()
	defer cancel()

	if err := r.move(ctx, d); err != nil {
		r.fail("process %d, after call %d: the engine's loops did not go idle around a clock move of %v: %v", r.proc, r.calls, d, err)
	}
}

// resend is the NFS client's answer to a Commit of file i that answered
// verifier v: it writes again, unstable, every write of this process that
// carries another verifier and no Commit acknowledged, then commits again,
// as a client resends after a changed verifier. The oracle checks after the
// next restart that every byte it stabilised reads back.
func (r *soakRun) resend(ctx context.Context, i int, v vfs.Verifier) {
	f, h := r.m.files[i], r.files[i]

	var again []*soakOp

	for _, o := range f.ops {
		if o.kind == opWrite && o.done && !o.acked && o.proc == r.proc && o.verifier != v {
			again = append(again, o)
		}
	}

	if len(again) == 0 {
		return
	}

	for _, o := range again {
		desc := fmt.Sprintf("resend %s [%d, %d)", f.name, o.off, o.off+int64(len(o.data)))
		r.log.set(r.calls, desc, false)

		start := time.Now()

		var (
			res vfs.WriteResult
			err error
		)

		r.waiting(func() {
			res, err = r.c.fs.Write(ctx, r.c.admin, vfs.Anonymous(h), o.off, o.data, vfs.Unstable)
		})
		r.log.set(0, "", false)
		r.slow(desc, start)

		op := &soakOp{kind: opWrite, off: o.off, data: o.data, proc: r.proc, done: err == nil}
		op.verifier = res.Verifier
		f.add(op, false)

		if !r.excused(err, r.attribute(op)) {
			r.fail("call %d, %s: %v", r.calls, desc, err)
		}

		if err != nil {
			return
		}

		r.observe(res.Verifier)

		gctx, gcancel := r.bounded()
		attr, aerr := r.c.fs.GetAttr(gctx, r.c.admin, h)

		gcancel()

		if aerr != nil {
			r.fail("GetAttr of %s after resending in call %d: %v", f.name, r.calls, aerr)
		}

		op.mtime, op.version = attr.Modify, r.pending(h)
	}

	desc := fmt.Sprintf("commit %s after resending", f.name)
	r.log.set(r.calls, desc, false)

	start := time.Now()

	var (
		v2  vfs.Verifier
		err error
	)

	r.waiting(func() {
		v2, err = r.c.fs.Commit(ctx, r.c.admin, vfs.Anonymous(h), 0, 0)
	})
	r.log.set(0, "", false)
	r.slow(desc, start)

	faulted := r.attribute()
	f.commit(r.proc, 0, 0, v2, err)

	if !r.excused(err, faulted) {
		r.fail("call %d, %s: %v", r.calls, desc, err)
	}

	if err != nil {
		return
	}

	r.observe(v2)
	r.resends++
}

// attribute credits the faults fired since the last call to the oracle, and
// reports whether any of them failed its operation: one fired in the call
// just made, or with no call in flight since the one before. A lost record in
// call k is call k's own when k is a write or a growing truncate; in any other
// call it is credited to every write since its file's last sync, since the
// soak cannot tell whose record it was. One with no call in flight is
// credited to no range. A failed sync makes every file with an
// unacknowledged write owe one failure. own is the op the call k issued, if
// any.
func (r *soakRun) attribute(own ...*soakOp) bool {
	failed := false
	for _, f := range r.log.since(r.seen) {
		r.seen++
		failed = failed || f.err != nil
		// The fault does not say which file the window held, so it excuses
		// one failure of every file with an unacknowledged write.
		if f.side == "journal" && f.op == kit.OpSync && f.err != nil {
			r.m.syncFailed()
		}

		switch {
		case !f.lostRecord():
		case f.call == 0:
			r.m.unattributed++
		case len(own) > 0 && own[0] != nil && f.call == r.calls &&
			(own[0].kind == opWrite || own[0].kind == opTruncate && own[0].grow):
			own[0].faulted = true
		default:
			r.m.credit(r.proc)
		}
	}

	return failed
}

// windowsLost records in the oracle each extent a failed sync window dropped
// since it last ran, as the running journal reports it. It reads the
// journal's statistics, which take no event from the engine's own drain. A
// loss found at open is not one: the restart settled what it left.
func (r *soakRun) windowsLost() {
	for _, j := range r.c.E.Stats().Journals {
		if j.Stats == nil {
			continue
		}

		for _, ev := range j.Stats.Losses {
			if ev.SeqNum <= r.lossSeq {
				continue
			}

			r.lossSeq = ev.SeqNum

			if i := slices.Index(r.ids, ev.File); i >= 0 && ev.Reason == journal.LossFailedWindow && !ev.AtOpen {
				r.m.windowLost(r.m.files[i], r.proc, ev.Extent.Off, ev.Extent.Len)
			}
		}
	}
}

// excused reports whether a call may answer err: success; ErrDelay, the
// retry a failed window, a refusal or the group commit's backoff after a
// store fault answers (RFC 8 §11.2's own answer); or any other error when a fault
// that failed an operation fired since the call before (faulted). A lost or
// torn record fails no operation, so it excuses nothing, and an answer the
// call's backstop cut off is a wedge, never excused.
func (r *soakRun) excused(err error, faulted bool) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return false
	}

	return faulted || errors.Is(err, vfs.ErrDelay)
}

// commitExcused is excused for a Commit's answer: an SMB open across a loss
// found in its process may also answer ErrLost, whatever Commit of the file
// came between (lostOpen).
func (r *soakRun) commitExcused(err error, faulted, lostOpen bool) bool {
	return r.excused(err, faulted || lostOpen && errors.Is(err, vfs.ErrLost))
}

// bounded is a context cut off after soakCallBound, for one call of the
// soak's own; the caller cancels it when the call returns.
func (r *soakRun) bounded() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.t.Context(), soakCallBound)
}

// slow records the longest call of the seed, from start to now, for the log.
//
// decision: a slow call that answers is not failed. The test seam of the
// journal still reads, writes and syncs a file under its one mutex (kit's
// file.go), and the journal's retire workers tick on real time
// (segment/retire.go, reclaim/retire.go), so a call's wall time can measure
// the instrument, not the engine. The check for a wedge is soakCallBound,
// which excuses no answer. Restore a per-call bound once a measured run on the
// machines the soak gates on shows calls well under it.
func (r *soakRun) slow(desc string, start time.Time) {
	if d := time.Since(start); d > r.slowest {
		r.slowest, r.slowestDesc = d, desc
	}
}

// truncateGrows reports whether a truncate to size is a grow to the engine:
// a size at or past the one the service reports for the file just before
// the call, which is what the engine's replayed operations leave after any
// crash, not what every call that answered would leave.
func truncateGrows(size int64, reported vfs.File) bool {
	return size >= reported.Size
}

// waiting runs call, a client call, and moves the test clock while it waits:
// every soakTick of real time, through move, by a step the seed's clock
// stream draws, up to twice ExistenceAge as between calls. A call waiting on
// the engine's timers, such as an existence commit it retries after the store
// failed it, gets them as it would on a running clock; a call waiting on
// anything else still meets its own deadline.
func (r *soakRun) waiting(call func()) {
	// Ended when the call returns, or at the call's own backstop.
	ctx, cancel := context.WithTimeout(context.Background(), soakCallBound)
	moved := make(chan struct{})

	go func() {
		defer close(moved)

		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(soakTick):
				d := time.Duration(r.clockSteps.Int64N(int64(2 * enginetest.Settings.ExistenceAge)))
				// Ended by the call's return or backstop, or by an Idle
				// error, which mustMove below meets again and reports.
				if r.move(ctx, d) != nil {
					return
				}
			}
		}
	}()

	call()
	cancel()
	<-moved
	// A move the mover made as the call returned is drained before the next
	// call, which may follow at once (resend).
	r.mustMove(0)
}

// check reads every file back after a restart: its size and modify time
// first, then each piece of it, judged by the oracle. A read that drops a
// record as corrupt finds a loss in this process, after its SMB opens were
// taken, so the file's open must report it on its next flush. Last, the
// verifier the new process answers must differ from every earlier one's.
func (r *soakRun) check() {
	for i, h := range r.files {
		f := r.m.files[i]
		ctx, cancel := r.bounded()
		attr, err := r.c.fs.GetAttr(ctx, r.c.admin, h)
		cancel()
		if err != nil {
			r.fail("process %d: GetAttr of %s: %v", r.proc, f.name, err)
		}

		if err := f.stat(attr.Size, attr.Modify); err != nil {
			r.fail("process %d: %v", r.proc, err)
		}

		found := false
		for _, p := range f.pieces(attr.Size) {
			buf := make([]byte, p[1]-p[0])
			rctx, rcancel := r.bounded()
			rd, err := r.c.fs.Read(rctx, r.c.admin, vfs.Anonymous(h), p[0], buf)
			n := rd.N
			rcancel()
			corrupt := errors.Is(err, vfs.ErrCorrupt)
			lost := corrupt || errors.Is(err, vfs.ErrLost)
			// A loss a restart found may raise the loss sequence at the next
			// Commit's drain; a record dropped as corrupt by this read raises
			// it in this process, after the opens, when an answered write
			// was dropped.
			if lost {
				f.owes = true
			}

			if corrupt && f.answered(p[0]) {
				r.m.lose(f, r.proc)
				found = true
			}

			switch {
			case err != nil && !lost:
				r.fail("process %d: read %s [%d, %d): %v", r.proc, f.name, p[0], p[1], err)
			case err == nil && n < len(buf):
				r.fail("process %d: read %s [%d, %d) answered %d bytes inside its size %d",
					r.proc, f.name, p[0], p[1], n, attr.Size)
			}

			if err := r.m.judge(f, p[0], buf, lost); err != nil {
				r.fail("process %d: %v", r.proc, err)
			}
		}

		if found {
			cctx, ccancel := r.bounded()
			start := time.Now()

			var (
				v   vfs.Verifier
				err error
			)

			r.calls++
			r.log.set(r.calls, "check flush of "+f.name, false)
			r.waiting(func() {
				v, err = r.c.fs.Commit(cctx, r.smb, r.refs[i], 0, 0)
			})
			r.log.set(0, "", false)
			ccancel()
			r.slow("the flush of "+f.name+" after its loss", start)
			// Attribute first, so a record lost in this Commit credits the
			// writes it has not acknowledged yet.
			faulted, owed := r.attribute(), f.owed()
			if ferr := r.m.flush(r.opens[i], v, err, true); ferr != nil {
				r.fail("process %d: %v", r.proc, ferr)
			}

			if !r.excused(err, faulted || owed) {
				r.fail("process %d: the flush of %s after its loss: %v", r.proc, f.name, err)
			}
		}
	}

	vctx, vcancel := r.bounded()
	start := time.Now()

	var (
		v   vfs.Verifier
		err error
	)

	r.calls++
	r.log.set(r.calls, "check verifier Commit", false)
	r.waiting(func() {
		v, err = r.c.fs.Commit(vctx, r.c.admin, vfs.Anonymous(r.files[0]), 0, 0)
	})
	r.log.set(0, "", false)
	vcancel()
	r.slow("the verifier's Commit", start)
	faulted := r.attribute()
	owed := r.m.files[0].owed()
	if err != nil {
		if r.excused(err, faulted || owed) {
			return // a fault failed it; the next restart checks the verifier
		}

		r.fail("process %d: the verifier's Commit: %v", r.proc, err)
	}

	r.m.files[0].commit(r.proc, 0, 0, v, nil)
	r.observe(v)
}

func (r *soakRun) observe(v vfs.Verifier) {
	if err := r.m.observe(r.proc, v); err != nil {
		r.fail("%v", err)
	}
}

func (r *soakRun) fail(format string, args ...any) {
	r.t.Helper()
	r.t.Fatalf("seed %d: "+format, append([]any{r.seed}, args...)...)
}

// TestSoakExcused holds the rule for which errors a soak call may answer: a
// call cut off by its backstop is a wedge whatever fired, and an ordinary
// error needs a fault that failed an operation.
func TestSoakExcused(t *testing.T) {
	r := &soakRun{}
	cases := []struct {
		name    string
		err     error
		faulted bool
		want    bool
	}{
		{"success", nil, false, true},
		{"ErrDelay with no fault", vfs.ErrDelay, false, true},
		{"an error with no fault", errInjected, false, false},
		{"an error after a failing fault", errInjected, true, true},
		{"the backstop cut it off, with a failing fault", context.DeadlineExceeded, true, false},
		{"cancelled, with a failing fault", context.Canceled, true, false},
	}

	for _, c := range cases {
		if got := r.excused(c.err, c.faulted); got != c.want {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.want)
		}
	}
}

// TestSoakAttribute holds that only a fault that failed an operation, fired
// since the call before, excuses a call's error: a lost record fails nothing,
// and a fault an earlier call already met excuses no later call.
func TestSoakAttribute(t *testing.T) {
	r := &soakRun{log: &faultLog{}, m: newSoakModel(), proc: 1}
	fire := func(call int, f firedFault) {
		f.call = call
		r.log.fired = append(r.log.fired, f)
	}

	r.calls = 1
	fire(1, firedFault{side: "journal", op: kit.OpWrite, tear: sim.Lose})
	if r.attribute() {
		t.Error("call 1: a lost record excuses its error")
	}

	r.calls = 2
	fire(2, firedFault{side: "store", op: kvtest.OpUpdate, err: errInjected})
	if !r.attribute() {
		t.Error("call 2: a failed store update in the call does not excuse its error")
	}

	r.calls = 3
	if r.attribute() {
		t.Error("call 3: call 2's fault excuses a later call's error")
	}

	// Where each fault lands in the oracle.
	f := r.m.file("f", time.Time{})
	pending := f.add(&soakOp{kind: opWrite, data: []byte("a"), proc: 1, done: true}, false)

	r.calls = 4
	own := &soakOp{kind: opWrite, data: []byte("b"), proc: 1, done: true}
	fire(4, firedFault{side: "journal", op: kit.OpWrite, tear: sim.Lose})
	r.attribute(own)
	if !own.faulted || pending.faulted {
		t.Errorf(
			"call 4, a write losing its own record: own faulted %v, the other write faulted %v; want true, false",
			own.faulted,
			pending.faulted,
		)
	}

	r.calls = 5
	fire(5, firedFault{side: "journal", op: kit.OpWrite, tear: sim.Lose})
	r.attribute(&soakOp{kind: opTruncate, proc: 1, done: true})
	if !pending.faulted {
		t.Error(
			"call 5, a truncate meeting a lost record: the unacknowledged write is not credited",
		)
	}

	fire(0, firedFault{side: "journal", op: kit.OpWrite, tear: sim.Lose})
	r.attribute()
	if r.m.unattributed != 1 {
		t.Errorf("a lost record with no call in flight: unattributed %d, want 1", r.m.unattributed)
	}

	r.calls = 6
	fire(6, firedFault{side: "journal", op: kit.OpSync, err: errInjected})
	r.attribute()
	if !f.owed() {
		t.Error("call 6, a failed sync: the file with an unacknowledged write owes no failure")
	}

	// Which faults lose the call's own record: a silent tear does, a torn
	// write that failed does not (the call failed), and a fault on another
	// op than a write does not.
	for i, c := range []struct {
		name string
		f    firedFault
		want bool
	}{
		{"a silent tear", firedFault{side: "journal", op: kit.OpWrite, tear: 16}, true},
		{"a torn write that failed", firedFault{side: "journal", op: kit.OpWrite, tear: 16, err: errInjected}, false},
		{"a lost sync", firedFault{side: "journal", op: kit.OpSync, tear: sim.Lose}, false},
	} {
		r.calls = 7 + i
		mine := &soakOp{kind: opWrite, data: []byte("c"), proc: 1, done: true}
		fire(r.calls, c.f)
		r.attribute(mine)
		if mine.faulted != c.want {
			t.Errorf(
				"call %d, %s in the call's own write: own faulted %v, want %v",
				r.calls,
				c.name,
				mine.faulted,
				c.want,
			)
		}
	}

	r.calls = 10
	trunc := &soakOp{kind: opTruncate, proc: 1, done: true, grow: true}
	fire(10, firedFault{side: "journal", op: kit.OpWrite, tear: sim.Lose})
	r.attribute(trunc)
	if !trunc.faulted {
		t.Error("call 10, a lost record in the growing truncate's own call: faulted false, want true")
	}

	r.calls = 11
	cut := &soakOp{kind: opTruncate, proc: 1, done: true}
	fire(11, firedFault{side: "journal", op: kit.OpWrite, tear: sim.Lose})
	r.attribute(cut)
	if cut.faulted {
		t.Error("call 11, a losing shrinking truncate: faulted true, want false")
	}
}

// pieces splits [0, size) at every offset where an op of f starts or ends, so
// each piece reads as one thing: its bytes, or Lost.
func (f *fileModel) pieces(size int64) [][2]int64 {
	cuts := []int64{0, size}
	for _, o := range f.ops {
		switch o.kind {
		case opWrite:
			cuts = append(cuts, o.off, o.off+int64(len(o.data)))
		case opTruncate:
			cuts = append(cuts, o.off)
		case opDeallocate:
			cuts = append(cuts, o.off, o.off+o.n)
		}
	}

	slices.Sort(cuts)
	cuts = slices.Compact(cuts)

	var ps [][2]int64
	for i := 0; i+1 < len(cuts) && cuts[i] < size; i++ {
		ps = append(ps, [2]int64{cuts[i], min(cuts[i+1], size)})
	}

	return ps
}

// TestSoakListFloor holds that the list's floor fails when any one of the
// journal faults, the store faults, the failed sync windows, the resends or
// the measured seeds is zero, and passes when each is one.
func TestSoakListFloor(t *testing.T) {
	cases := []struct {
		name string
		list listCounts
		ok   bool
	}{
		{"one of each", listCounts{journal: 1, store: 1, windows: 1, resends: 1, measured: 1}, true},
		{"no journal fault", listCounts{store: 1, windows: 1, resends: 1, measured: 1}, false},
		{"no store fault", listCounts{journal: 1, windows: 1, resends: 1, measured: 1}, false},
		{"no failed window", listCounts{journal: 1, store: 1, resends: 1, measured: 1}, false},
		{"no resend", listCounts{journal: 1, store: 1, windows: 1, measured: 1}, false},
		{"no seed measured", listCounts{journal: 1, store: 1, windows: 1, resends: 1}, false},
	}

	for _, c := range cases {
		if err := c.list.floor(); (err == nil) != c.ok {
			t.Errorf("%s: floor %v, want ok %v", c.name, err, c.ok)
		}
	}
}

// TestSoakListCountsOnlyGateSeeds holds that a quarantined seed feeds no
// count of the list, and a gate seed feeds every one.
func TestSoakListCountsOnlyGateSeeds(t *testing.T) {
	var l listCounts

	l.add(15, listCounts{1, 1, 1, 1, 1})

	if l != (listCounts{}) {
		t.Errorf("after the quarantined seed: %+v, want no count", l)
	}

	l.add(1, listCounts{1, 1, 1, 1, 1})
	l.add(2, listCounts{1, 1, 1, 1, 1})
	l.add(10, listCounts{1, 2, 3, 4, 1})

	if want := (listCounts{3, 4, 5, 6, 3}); l != want {
		t.Errorf("after the gate seeds: %+v, want %+v", l, want)
	}
}

// TestSoakListSeeds holds that a count of 3 runs seeds 1, 2 and 3 in place of
// the fixed list, that a seed still runs its one seed, that a count of 0 runs
// the fixed list, and that a negative count is refused.
func TestSoakListSeeds(t *testing.T) {
	cases := []struct {
		name  string
		seed  uint64
		count int
		want  []uint64
		err   bool
	}{
		{"count", 0, 3, []uint64{1, 2, 3}, false},
		{"seed wins over count", 7, 3, []uint64{7}, false},
		{"no flag", 0, 0, soakSeeds, false},
		{"negative count", 0, -1, nil, true},
	}

	for _, c := range cases {
		got, err := soakList(c.seed, c.count)
		if (err != nil) != c.err || !slices.Equal(got, c.want) {
			t.Errorf("%s: soakList(%d, %d) = %v, %v, want %v, error %v", c.name, c.seed, c.count, got, err, c.want, c.err)
		}
	}
}

// TestSoakQuarantinedMatchesYAML holds that soakQuarantined names the seeds the
// quarantine list names for engine-soak, so a seed added to one is added to
// the other.
func TestSoakQuarantinedMatchesYAML(t *testing.T) {
	data, err := os.ReadFile("../../../test/harness/quarantine.yaml")
	if err != nil {
		t.Fatal(err)
	}

	var rows []struct {
		Suite string `yaml:"suite"`
		Test  string `yaml:"test"`
	}
	if err := yaml.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}

	want := map[uint64]bool{}

	for _, r := range rows {
		n, ok := strings.CutPrefix(r.Test, "TestSoak/seed=")
		if r.Suite != "engine-soak" || !ok {
			continue
		}

		seed, err := strconv.ParseUint(n, 10, 64)
		if err != nil {
			t.Fatalf("quarantine.yaml: %s: %v", r.Test, err)
		}

		want[seed] = true
	}

	if !maps.Equal(soakQuarantined, want) {
		t.Errorf("soakQuarantined is %v, test/harness/quarantine.yaml names %v for engine-soak", soakQuarantined, want)
	}
}

// TestSoakGrowthBound holds that the growth bound passes a last round within
// each bound of the first or below it, and fails, naming the resource, a last
// round one past any bound. The live heap fails only when its check is on.
func TestSoakGrowthBound(t *testing.T) {
	first := soakUsage{
		goroutines:  100,
		descriptors: 50,
		heap:        64 << 20,
	}
	at := soakUsage{
		goroutines:  first.goroutines + soakGoroutineGrowth,
		descriptors: first.descriptors + soakDescriptorGrowth,
		heap:        first.heap + soakHeapGrowth,
	}
	shrunk := soakUsage{
		goroutines:  first.goroutines - 1,
		descriptors: first.descriptors - 1,
		heap:        first.heap - 1,
	}

	for _, heap := range []bool{false, true} {
		if err := first.grown(at, heap); err != nil {
			t.Errorf("heap %v: growth at each bound: %v, want none", heap, err)
		}

		if err := first.grown(shrunk, heap); err != nil {
			t.Errorf("heap %v: each resource shrunk: %v, want none", heap, err)
		}
	}

	past := map[string]soakUsage{
		"goroutines": {
			goroutines:  at.goroutines + 1,
			descriptors: at.descriptors,
			heap:        at.heap,
		},
		"descriptors": {
			goroutines:  at.goroutines,
			descriptors: at.descriptors + 1,
			heap:        at.heap,
		},
		"live heap": {
			goroutines:  at.goroutines,
			descriptors: at.descriptors,
			heap:        at.heap + 1,
		},
	}

	for name, last := range past {
		for _, heap := range []bool{false, true} {
			err := first.grown(last, heap)
			want := heap || name != "live heap"

			got := err != nil && strings.Contains(err.Error(), "the soak's "+name+" grew")
			if got != want {
				t.Errorf("heap %v: %s one past its bound: %v, want the soak's %s grew %v",
					heap, name, err, name, want)
			}
		}
	}
}

// TestSoakSlowKeepsTheLongest holds that slow records the longest call and its
// description, and fails nothing however long a call took.
func TestSoakSlowKeepsTheLongest(t *testing.T) {
	r := &soakRun{}
	now := time.Now()

	r.slow("a long call", now.Add(-time.Hour))
	r.slow("a short call", now.Add(-time.Minute))

	if r.slowestDesc != "a long call" || r.slowest < time.Hour {
		t.Errorf(
			"slowest %q took %v, want %q over an hour",
			r.slowestDesc,
			r.slowest,
			"a long call",
		)
	}
}

// TestSoakWaitingMovesTheClock holds the loop's clock rule: a call waiting on
// the test clock gets it moved by the seed's steps.
func TestSoakWaitingMovesTheClock(t *testing.T) {
	r := &soakRun{
		clock:      sim.NewTestClock(time.Unix(1000, 0)),
		clockSteps: rand.New(rand.NewPCG(1, 1)),
		rng:        rand.New(rand.NewPCG(1, 0)),
		t:          t,
	}

	ctx, cancel := context.WithTimeout(t.Context(), soakCallBound)
	defer cancel()

	start := time.Now()

	var err error

	r.waiting(func() {
		select {
		case <-r.clock.After(10 * time.Minute):
		case <-ctx.Done():
			err = ctx.Err()
		}
	})

	if err != nil {
		t.Errorf(
			"a call waiting ten minutes on the test clock: %v after %v, "+
				"want it woken by the moved clock",
			err,
			time.Since(start),
		)
	}

	// The clock's steps come from their own stream, so a wait never changes
	// the calls the seed draws after it.
	if got, want := r.rng.Uint64(), rand.New(rand.NewPCG(1, 0)).Uint64(); got != want {
		t.Errorf(
			"the calls' stream after a wait drew %d, want %d: the wait drew from it",
			got,
			want,
		)
	}
}

// TestSoakTruncateGrows holds the grow rule: a truncate to the size the
// service reports, or past it, is a grow, and one below it a shrink, whatever
// the writes a crash dropped would have left.
func TestSoakTruncateGrows(t *testing.T) {
	for _, c := range []struct {
		size, reported int64
		want           bool
	}{
		{32, 8, true},   // a crash dropped a write to 64: the engine sees 8
		{8, 8, true},    // the same size is a grow, as the engine counts it
		{7, 8, false},   // below the reported size is a shrink
		{32, 64, false}, // the service still holds 64
	} {
		if got := truncateGrows(c.size, vfs.File{Size: c.reported}); got != c.want {
			t.Errorf("a truncate to %d with %d reported: grow %v, want %v",
				c.size, c.reported, got, c.want)
		}
	}
}

// TestSoakCommitExcused holds that an SMB open's flush may answer ErrLost
// only across a loss found in its process.
func TestSoakCommitExcused(t *testing.T) {
	r := &soakRun{}
	if !r.commitExcused(vfs.ErrLost, false, true) {
		t.Error("ErrLost through an open across a loss is not excused")
	}

	if r.commitExcused(vfs.ErrLost, false, false) {
		t.Error("ErrLost through an open with no loss after it is excused")
	}

	if r.commitExcused(errInjected, false, true) {
		t.Error("another error through an open across a loss is excused")
	}
}
