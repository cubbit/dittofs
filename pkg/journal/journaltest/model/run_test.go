package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// A journal that answers every call as the RFC allows, and keeps any state a
// crash allows, runs every generated sequence to the end: the runner drives
// the model only where it can follow.
func TestRunFollowsAnHonestJournal(t *testing.T) {
	for seed := range uint64(8) {
		steps := Generate(seed, DefaultSteps)
		n, err := runSteps(t.Context(), newPlayed(t), steps)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if n != len(steps) {
			t.Fatalf("seed %d: ran %d of %d steps", seed, n, len(steps))
		}
	}
}

// spy is a played journal that records what the runner asked of it and can
// answer reads and reopens wrongly.
type spy struct {
	*played
	reads    []journal.Version // the change version each read answered
	fills    []journal.Version // the asOf each fill was made with
	filled   []fillCall        // the file each fill named, and its answer
	reported []error           // what each report answered
	events   []string          // writes, reports, syncs, settles and crashes, in order
	written  []error           // what each write answered
	offering bool              // an offload's callback is running
	// readAnswer, when set, replaces the answer of every read.
	readAnswer func(id journal.FileID, tag journal.ShareTag) error
	// reopenFails makes every crash and reopen fail to open the journal.
	reopenFails bool
}

func (s *spy) Share(i int) Handle { return spyHandle{s.played.Share(i), s, tagOf(i)} }

func (s *spy) Crash(k CrashKind, arg uint64) error {
	s.events = append(s.events, "crash")
	if s.reopenFails {
		return ReopenError{errors.New("segment 7 does not verify")}
	}
	return s.played.Crash(k, arg)
}

type spyHandle struct {
	Handle
	s   *spy
	tag journal.ShareTag
}

func (h spyHandle) ReadAt(ctx context.Context, id journal.FileID, off int64, p []byte) (int, []journal.Extent, []journal.Held, journal.Version, error) {
	if h.s.readAnswer != nil {
		return len(p), nil, nil, journal.Version{}, h.s.readAnswer(id, h.tag)
	}
	n, missing, held, asOf, err := h.Handle.ReadAt(ctx, id, off, p)
	h.s.reads = append(h.s.reads, asOf)
	return n, missing, held, asOf, err
}

func (h spyHandle) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (journal.Version, error) {
	e := "write"
	if h.s.offering {
		e = "write during offer"
	}
	h.s.events = append(h.s.events, e)
	v, err := h.Handle.WriteAt(ctx, id, off, p, mtime)
	h.s.written = append(h.s.written, err)
	return v, err
}

func (h spyHandle) Sync(ctx context.Context, ids ...journal.FileID) ([]journal.SyncMark, error) {
	h.s.events = append(h.s.events, "sync")
	return h.Handle.Sync(ctx, ids...)
}

func (h spyHandle) Settle(id journal.FileID, v journal.Version) {
	h.s.events = append(h.s.events, fmt.Sprintf("settle %d", v.Counter))
	h.Handle.Settle(id, v)
}

func (h spyHandle) Fill(ctx context.Context, id journal.FileID, off int64, p []byte, asOf, v journal.Version) error {
	h.s.fills = append(h.s.fills, asOf)
	err := h.Handle.Fill(ctx, id, off, p, asOf, v)
	h.s.filled = append(h.s.filled, fillCall{id, err})
	return err
}

type fillCall struct {
	id  journal.FileID
	err error
}

func (c fillCall) String() string { return fmt.Sprintf("%x: %v", c.id.Bytes(), c.err) }

func (h spyHandle) Offload(ctx context.Context, id journal.FileID, through journal.Version, limit, widen int64, fn func(context.Context, journal.Offer, func([]journal.Extent) error) error) error {
	return h.Handle.Offload(ctx, id, through, limit, widen, func(ctx context.Context, o journal.Offer, report func([]journal.Extent) error) error {
		h.s.offering = true
		defer func() { h.s.offering = false }()
		return fn(ctx, o, func(es []journal.Extent) error {
			err := report(es)
			h.s.reported = append(h.s.reported, err)
			h.s.events = append(h.s.events, "report")
			return err
		})
	})
}

func runText(t *testing.T, tgt Target, text string) error {
	t.Helper()
	steps, err := parseCorpus([]byte(text))
	ok(t, err)
	_, err = runSteps(t.Context(), tgt, steps)
	return err
}

// A fill is made as of the last read of the file, and a stale fill as of the
// read before it.
func TestFillsAreMadeAsOfTheReadsBeforeThem(t *testing.T) {
	s := &spy{played: newPlayed(t)}
	ok(t, runText(t, s, `
write len=8
offload
release
read len=8
write off=2 len=2 b=9
read len=8
fill
stalefill
`))
	if len(s.reads) != 2 || len(s.fills) != 2 {
		t.Fatalf("%d reads and %d fills, want 2 and 2", len(s.reads), len(s.fills))
	}
	if s.reads[0] == s.reads[1] {
		t.Fatalf("both reads answered %v; the write between them changed nothing", s.reads[0])
	}
	if s.fills[0] != s.reads[1] || s.fills[1] != s.reads[0] {
		t.Fatalf("fills made as of %v, want %v then %v", s.fills, s.reads[1], s.reads[0])
	}
}

// An offload whose pick reports an extent it was not offered has that report
// refused.
func TestAnOffloadCanReportWhatItWasNotOffered(t *testing.T) {
	s := &spy{played: newPlayed(t)}
	ok(t, runText(t, s, "write off=4 len=8\noffload pick=6\n"))
	if len(s.reported) != 1 || !errors.Is(s.reported[0], journal.ErrNotOffered) {
		t.Fatalf("reports answered %v, want one ErrNotOffered", s.reported)
	}
}

// A read is never refused through the share holding the file, and is refused
// through another share while that share holds it.
func TestReadsAreChecked(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer func(id journal.FileID, tag journal.ShareTag) error
	}{
		{"an error through the share holding the file", func(journal.FileID, journal.ShareTag) error {
			return errors.New("EIO")
		}},
		{"served through another share", func(journal.FileID, journal.ShareTag) error { return nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &spy{played: newPlayed(t), readAnswer: c.answer}
			err := runText(t, s, "write len=4\nread s=1 len=4\nread len=4\n")
			if !errors.Is(err, ErrDiverged) {
				t.Fatalf("want a divergence, got %v", err)
			}
		})
	}
}

// A journal that does not open again after a crash has diverged: recovery
// refused what a crash may leave.
func TestAJournalThatDoesNotReopenHasDiverged(t *testing.T) {
	s := &spy{played: newPlayed(t), reopenFails: true}
	err := runText(t, s, "write len=4\ncrash\n")
	if !errors.Is(err, ErrDiverged) || !strings.Contains(err.Error(), "segment 7 does not verify") {
		t.Fatalf("want a divergence naming the open's error, got %v", err)
	}
}

// An offload whose pick asks for it writes to the file while the callback
// runs, before it reports.
func TestAnOffloadCanWriteDuringTheOffer(t *testing.T) {
	s := &spy{played: newPlayed(t)}
	ok(t, runText(t, s, "write len=32\noffload off=8 len=8 pick=1\n"))
	if want := []string{"write", "write during offer", "report"}; !slices.Equal(s.events, want) {
		t.Fatalf("events %v, want %v", s.events, want)
	}
}

// A file with more unsynced records than the crash search takes is synced
// before the crash, so the crash leaves the search a size it can take.
func TestAFileIsSyncedBeforeACrashTooLargeToSearch(t *testing.T) {
	s := &spy{played: newPlayed(t)}
	text := ""
	for i := range crashSearchable + 1 {
		text += fmt.Sprintf("write off=%d len=1\n", 2*i)
	}
	ok(t, runText(t, s, text+"crash\n"))
	if n := len(s.events); n < 2 || s.events[n-2] != "sync" || s.events[n-1] != "crash" {
		t.Fatalf("events end %v, want a sync then the crash", s.events)
	}
}

// A settle reaches a share of every version issued that its pick chooses:
// none at pick 0, all at pick 255.
func TestASettleReachesTheShareItsPickChooses(t *testing.T) {
	s := &spy{played: newPlayed(t)}
	ok(t, runText(t, s, "write len=1\nwrite len=1\nwrite len=1\nwrite len=1\nsettle pick=0\nsettle pick=128\nsettle pick=255\n"))
	settles := slices.DeleteFunc(slices.Clone(s.events), func(e string) bool { return e == "write" })
	if want := []string{"settle 0", "settle 2", "settle 4"}; !slices.Equal(settles, want) {
		t.Fatalf("settled %v, want %v", settles, want)
	}
}

// A crash that would leave one file's settled markers more than the search
// takes does nothing, and is counted, so a sequence that lost its crashes
// this way shows it.
func TestACrashTooLargeToSearchIsCounted(t *testing.T) {
	text := ""
	for i := range crashSearchable + 1 {
		text += fmt.Sprintf("deallocate off=%d len=1\n", 2*i)
	}
	steps, err := parseCorpus([]byte(text + "settle pick=255\ncrash\n"))
	ok(t, err)
	ran, n, err := runCounting(t.Context(), newPlayed(t), steps)
	ok(t, err)
	if ran != len(steps) || n.restarts != 1 {
		t.Fatalf("ran %d of %d steps, skipped %d crashes, want all and 1", ran, len(steps), n.restarts)
	}
}

// A fill drawn before anything was offloaded does nothing, and is counted. One
// of a file nothing was offloaded from fills another file, through the share
// that has that file when the step names the share that has its own, so the
// fill is not refused for the share alone.
func TestAFillTakesWhatAnyFileOffloaded(t *testing.T) {
	steps, err := parseCorpus([]byte("fill f=1 s=1\nwrite len=4\noffload\nread\nfill f=1 s=1\n"))
	ok(t, err)
	s := &spy{played: newPlayed(t)}
	ran, n, err := runCounting(t.Context(), s, steps)
	ok(t, err)
	if ran != len(steps) || n.fills != 1 {
		t.Fatalf("ran %d of %d steps, %d fills did nothing; want all, 1", ran, len(steps), n.fills)
	}
	if len(s.filled) != 1 || s.filled[0].id != fileOf(0) || s.filled[0].err != nil {
		t.Fatalf("fills %v, want one of file 0, accepted", s.filled)
	}
}

// unlimited is a journal that offers everything dirty whatever the limit.
type unlimited struct{ *played }

func (u unlimited) Share(i int) Handle { return unlimitedHandle{u.played.Share(i)} }

type unlimitedHandle struct{ Handle }

func (h unlimitedHandle) Offload(ctx context.Context, id journal.FileID, through journal.Version, _, widen int64, fn func(context.Context, journal.Offer, func([]journal.Extent) error) error) error {
	return h.Handle.Offload(ctx, id, through, 0, widen, fn)
}

// An offload step gives the journal the limit its pick chooses, and the model
// holds the offer to it: a journal offering past the limit diverges.
func TestAnOffloadPastItsLimitDiverges(t *testing.T) {
	text := "write len=32\noffload pick=24\n" // limit 16
	ok(t, runText(t, newPlayed(t), text))
	if err := runText(t, unlimited{newPlayed(t)}, text); !errors.Is(err, ErrDiverged) {
		t.Fatalf("a journal ignoring the limit ran with %v, want a divergence", err)
	}
}

// The played journal keeps a file's tag while its records are on disk, as a
// journal must: a file whose content was released is still refused through
// another share until a repack has run, and is claimed by it after.
func TestThePlayedJournalKeepsATagUntilRepack(t *testing.T) {
	s := &spy{played: newPlayed(t)}
	ok(t, runText(t, s, "write len=4\noffload\nrelease\nwrite s=1 len=4\nrepack\nwrite s=1 len=4\n"))
	if len(s.written) != 3 || s.written[0] != nil || !errors.Is(s.written[1], journal.ErrOtherShare) || s.written[2] != nil {
		t.Fatalf("writes answered %v, want nil, ErrOtherShare, nil", s.written)
	}
}

// A data-path fill fills the bytes its own step draws, at its own extent, as
// of the change version the last read of the file reported — the read before
// it, for a stale fill — with no offload ever reporting content back. A fill
// announced for a change version older than the file's is stale, which the
// journal must refuse.
func TestDataPathFillWithoutOffload(t *testing.T) {
	steps, err := parseCorpus([]byte(`
write len=8
read len=8
fill off=8 len=4
fill off=16 len=4 b=7
write off=2 len=2 b=9
read len=8
stalefill off=8 len=4
fill off=24 len=4
truncate off=4
read len=8
fill off=32 len=4 pick=255
`))
	ok(t, err)
	s := &spy{played: newPlayed(t)}
	ran, n, rerr := runDataPath(t.Context(), s, steps)
	ok(t, rerr)
	if ran != len(steps) || n.fills != 0 {
		t.Fatalf("ran %d of %d steps, %d fills did nothing; want all ran and 0 idled", ran, len(steps), n.fills)
	}
	// The last fill's own bytes are held by the journal it filled: bytes no
	// write ever wrote reach it only through the fill's drawn payload. Its
	// pick keeps the version it draws the newest issued, above the truncate's
	// marker, so the bytes it carries win and are held.
	st := s.j.current(fileOf(0))
	p := payload(steps[10])
	for i := range p {
		c, held := st.cells()[steps[10].Off+int64(i)]
		if !held || c.b != p[i] || c.rec.kind != kindFill {
			t.Fatalf("byte %d of the last fill: held %v, want byte %d from a fill record", steps[10].Off+int64(i), held, p[i])
		}
	}
	stale := 0
	for _, f := range s.filled {
		if errors.Is(f.err, journal.ErrStaleFill) {
			stale++
		}
	}
	if stale != 1 {
		t.Fatalf("%d of %d fills answered ErrStaleFill, want exactly the one announced as of the read before the last write", stale, len(s.filled))
	}
}

// The sequence the model-based test runs by default runs every one of its
// crashes and reopens: none is skipped for a file holding more settled
// markers than a crash may leave in doubt. And its fills fill: a fill finds
// something offloaded, from its own file or another, in at least ten of the
// default seed's own. The default sweep is the default seed and the six after
// it: seven seeds, held to a total of at least seventy fills across the seven
// (ten per seed on average), since one seed's count turns on where its
// crashes fall among its offloads.
func TestTheDefaultSequenceRunsItsCrashesAndFills(t *testing.T) {
	sum := 0
	for seed := uint64(DefaultSeed); seed < DefaultSeed+7; seed++ {
		steps := Generate(seed, DefaultSteps)
		restarts, fills := 0, 0
		for _, s := range steps {
			if s.Op == OpCrash || s.Op == OpReopen {
				restarts++
			}
			if s.Op == OpFill || s.Op == OpStaleFill {
				fills++
			}
		}
		_, n, err := runCounting(t.Context(), newPlayed(t), steps)
		ok(t, err)
		filled := fills - n.fills
		if seed == DefaultSeed {
			if restarts == 0 || n.restarts != 0 {
				t.Fatalf("%d crash and reopen steps, %d skipped; want some, none skipped", restarts, n.restarts)
			}
			if filled < 10 {
				t.Fatalf("default seed: %d of %d fill steps filled, want at least 10", filled, fills)
			}
		}
		sum += filled
	}
	if sum < 70 {
		t.Fatalf("%d fill steps filled over the first seven seeds, want at least 70", sum)
	}
}

// StartRun drives the same step dispatch the classic runner does: an honest
// journal follows write, sync, crash and read with a clean comparison after
// each, and a journal returning a wrong byte fails the comparison.
func TestStartRun(t *testing.T) {
	steps := []Step{{Op: OpWrite, File: 1, Share: 1, Len: 4}, {Op: OpSync, File: 1, Share: 1}, {Op: OpCrash}, {Op: OpRead, File: 1, Share: 1, Len: 4}}
	drive := func(tgt Target) (int, error) {
		r := StartRun(t.Context(), tgt, New(), false)
		for i, s := range steps {
			if err := r.Step(s); err != nil {
				return i, err
			}
			if err := r.Compare(); err != nil {
				return i, err
			}
		}
		return len(steps), nil
	}
	if n, err := drive(newPlayed(t)); err != nil {
		t.Fatalf("honest journal: step %d: %v, want a clean run", n, err)
	}
	if _, err := drive(flipTarget{newPlayed(t)}); !errors.Is(err, ErrDiverged) {
		t.Fatalf("flipping journal: got %v, want ErrDiverged", err)
	}
}

// Skipped says what the last Step did: a fill drawn before anything was
// offloaded does nothing, a write does something, and a step after a skipped
// one reports for itself.
func TestSkippedReportsTheLastStep(t *testing.T) {
	r := StartRun(t.Context(), newPlayed(t), New(), false)
	for i, c := range []struct {
		s    Step
		want bool
	}{
		{Step{Op: OpFill, Len: 4}, true},
		{Step{Op: OpWrite, Len: 4}, false},
		{Step{Op: OpFill, Len: 4}, true},
		{Step{Op: OpRead, Len: 4}, false},
	} {
		ok(t, r.Step(c.s))
		if got := r.Skipped(); got != c.want {
			t.Fatalf("step %d (%s): Skipped() = %v, want %v", i, fmtStep(c.s), got, c.want)
		}
	}
}

// restartsOf drives six crash steps through a run limited to limit restarts
// and returns how many reached the journal, how many answered skipped and how
// many of those were skipped at the restart cap.
func restartsOf(t *testing.T, limit int) (crashed, skipped, capHits int) {
	t.Helper()
	s := &spy{played: newPlayed(t)}
	r := StartRun(t.Context(), s, New(), false)
	if limit > 0 {
		r.LimitRestarts(limit)
	}
	for i := range 6 {
		if err := r.Step(CrashStep(CrashLost, 0)); err != nil {
			t.Fatalf("restart %d: %v", i, err)
		}
		if r.Skipped() {
			skipped++
		}
		if err := r.Compare(); err != nil {
			t.Fatalf("restart %d: model and journal out of step: %v", i, err)
		}
	}
	return len(s.crashes()), skipped, r.RestartCapHits()
}

// A run limited to three restarts restarts the journal for the first three
// restart steps and skips the other three, each at the cap.
func TestLimitRestartsSkipsTheRestartsPastTheLimit(t *testing.T) {
	crashed, skipped, capHits := restartsOf(t, 3)
	if crashed != 3 || skipped != 3 || capHits != 3 {
		t.Fatalf("limit 3: %d restarts reached the journal, %d steps skipped, %d cap hits; want 3, 3 and 3", crashed, skipped, capHits)
	}
}

// Without a limit every restart step restarts the journal and none hits a cap.
func TestRestartsAreUnlimitedByDefault(t *testing.T) {
	crashed, skipped, capHits := restartsOf(t, 0)
	if crashed != 6 || skipped != 0 || capHits != 0 {
		t.Fatalf("no limit: %d restarts reached the journal, %d steps skipped, %d cap hits; want 6, 0 and 0", crashed, skipped, capHits)
	}
}

// crashes returns the crash events the journal was asked for.
func (s *spy) crashes() []string {
	return slices.DeleteFunc(slices.Clone(s.events), func(e string) bool { return e != "crash" })
}

// capacityCrash is a played journal whose crash is answered as the target
// answers it: an error wrapping err, in place of the restart.
type capacityCrash struct {
	*played
	err error
}

func (c capacityCrash) Crash(CrashKind, uint64) error { return fmt.Errorf("crash: %w", c.err) }

// A target that answers stopped-at-capacity ends the sequence at that step,
// cleanly: the steps before it ran, the ones after do not, and no error is
// returned. Any other error from the same call fails the run.
func TestAStepStoppedAtCapacityEndsTheSequenceWithoutAnError(t *testing.T) {
	steps, err := parseCorpus([]byte("write len=4\ncrash\nwrite len=4\n"))
	ok(t, err)

	ran, _, err := runCounting(t.Context(), capacityCrash{newPlayed(t), ErrStoppedAtCapacity}, steps)
	if err != nil || ran != 1 {
		t.Fatalf("ran %d steps and returned %v, want the crash step to end the sequence after 1 step with no error", ran, err)
	}

	other := errors.New("device error")
	if _, _, err := runCounting(t.Context(), capacityCrash{newPlayed(t), other}, steps); !errors.Is(err, other) {
		t.Fatalf("a crash answering %v returned %v, want it reported as the target's error", other, err)
	}
}
