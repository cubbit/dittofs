package journal_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
	"github.com/cubbit/dittofs/test/fuzz"
)

// world is the real side of one input: a journal over the model fixture and
// the model's own run over it.
type world struct {
	ctx context.Context
	tgt model.Target

	// run is set by Link, which the harness calls before the first step.
	run *model.Run
	// steps counts the operations the input ran, so an input whose program
	// decoded to no steps is told apart from one that ran.
	steps int
}

func newWorld(env *fuzz.Env) (*world, error) {
	prof.Watch(env.T, prof.Options{})

	open, _ := journaltest.ModelTargets(env.T)
	tgt, done, err := open()
	if err != nil {
		return nil, err
	}
	env.Cleanup(done)

	return &world{ctx: context.Background(), tgt: tgt}, nil
}

// jResult is the outcome of one whole step: the model's error, or none.
type jResult struct {
	ok   bool
	text string
}

func (r jResult) String() string { return r.text }

// modelOk allows the one state the run already applied the step to: the run
// holds the model, so a step the model refused comes back as the error.
func modelOk(m *model.Model, _ fuzz.Args, got fuzz.Result) ([]*model.Model, error) {
	r, is := got.(jResult)
	if !is {
		return nil, fmt.Errorf("answer %v is not a step outcome", got)
	}
	if !r.ok {
		return nil, errors.New(r.text)
	}

	return []*model.Model{m}, nil
}

var (
	jShare = fuzz.Enum("share", 0, 1)
	jFile  = fuzz.Enum("file", 0, 1, 2, 3)
	// decision: the end-of-largest-file window that the generated sequences draw (where an
	// offset plus a length nears the int64 limit) is approximated by one
	// offset: MaxInt64 less the longest jLen and the 64 bytes of slack extentFor
	// leaves, so every length of jLen keeps the extent legal. The rest of the
	// offsets stay within the segment cap, like the converted corpora, so the
	// family of end-of-file windows the generated sequences draw is not reached; draw more
	// when a boundary bug shows only at another offset in it.
	jOff     = fuzz.Choice("off", 0, 1, 3, 8, 16, 24, 26, 30, 54, 66, 78, 79, 96, 140, 155, 209, 232, 256, 512, 769, 2047, 2048, 3732, 4095, 4096, 4960, 6143, 8191, 8192, 9986, 16384, 18254, 28929, 29953, 39170, 42470, 58070, 58078, 58190, 58947, 59392, 65378, math.MaxInt64-2049-64)
	jLen     = fuzz.Choice("len", 0, 1, 2, 4, 8, 9, 12, 16, 23, 32, 42, 58, 60, 63, 64, 165, 230, 250, 255, 503, 512, 519, 573, 579, 634, 687, 710, 803, 987, 1016, 1022, 1024, 2048, 2049)
	jPattern = fuzz.Pattern("pattern")
	jPick    = fuzz.Choice("pick", 0, 1, 2, 3, 7, 31, 63, 127, 128, 255)
	jBytes   = fuzz.Enum("bytes", 1, 8, 64, 1024)
	// jDst is where a clone lands: the start, and both sides of the 2048 and
	// 4096 boundaries the writes and deallocates meet.
	jDst  = fuzz.Enum("dst", 0, 2047, 2048, 4095, 4096)
	jSeed = fuzz.Enum("seed", 1, 2, 3, 7, 11, 127)
	// jAbove is how far above the highest version issued a version limit is
	// set: 0 is at it, where every draw is refused.
	jAbove = fuzz.Enum("above", 0, 1, 2, 4, 8)
	// jWhich is which marks the caller records at this step: none, the last
	// sync's, or the sync before it, which later writes have outgrown. The
	// recorded set only grows, so 0 records nothing now and leaves what an
	// earlier step recorded.
	jWhich = fuzz.Enum("which", 0, 1, 2)
	// jAsk is the record bytes a reservation asks for: 64 cover no write, since
	// a record of a payload of 64 is 176, and 1024 several small ones.
	jAsk    = fuzz.Enum("ask", 64, 256, 1024)
	jWrites = fuzz.Enum("writes", 1, 2, 4)
	// jPast is how many sync bounds an advance moves the clock.
	jPast = fuzz.Enum("past", 1, 2, 4)
)

var jParams = map[string]fuzz.Param{
	"share": jShare, "file": jFile, "off": jOff, "len": jLen, "pattern": jPattern, "pick": jPick,
	"bytes": jBytes, "seed": jSeed, "dst": jDst, "above": jAbove, "which": jWhich, "ask": jAsk, "writes": jWrites, "past": jPast,
}

// jop is one operation of the table: the model step it maps to, built from
// its arguments so that the model accepts it.
type jop struct {
	name   string
	weight int
	params string // the parameter names, in order
	covers string // the methods it drives, as "Handle.WriteAt Journal.Repack"
	build  func(a fuzz.Args) model.Step
}

// place reads the share and file every file operation names.
func place(op model.Op, a fuzz.Args) model.Step {
	return model.Step{Op: op, Share: a.Int("share"), File: a.Int("file")}
}

// ranged is place with the extent, whose length is at least one byte: a zero
// length is what a write alone may carry.
func ranged(op model.Op, a fuzz.Args) model.Step {
	s := place(op, a)
	s.Off, s.Len = int64(a.Int("off")), int64(max(a.Int("len"), 1))

	return s
}

var jops = []jop{
	{"write", 8, "share file off len pattern", "Handle.WriteAt", func(a fuzz.Args) model.Step {
		s := place(model.OpWrite, a)
		// A zero-length write is legal and the model decides it.
		s.Off, s.Len, s.Byte = int64(a.Int("off")), int64(a.Int("len")), byte(a.Int("pattern"))

		return s
	}},
	{"read", 6, "share file off len", "Handle.ReadAt", func(a fuzz.Args) model.Step {
		return ranged(model.OpRead, a)
	}},
	{"sync", 4, "share file", "Handle.Sync Journal.SyncMarks", func(a fuzz.Args) model.Step {
		return place(model.OpSync, a)
	}},
	{"fill", 3, "share file off len pick pattern", "Handle.Fill", func(a fuzz.Args) model.Step {
		return pickFill(model.OpFill, a)
	}},
	{"stale_fill", 1, "share file off len pick pattern", "Handle.Fill", func(a fuzz.Args) model.Step {
		return pickFill(model.OpStaleFill, a)
	}},
	// An offload of the file through every version issued: the callback checks
	// the offer against the model and reports by pick — everything offered,
	// nothing, part of it, or an extent never offered — and, pick's low bit
	// set, writes len bytes at off while the offer is out.
	{"offload", 2, "share file off len pattern pick", "Handle.Offload", func(a fuzz.Args) model.Step {
		s := place(model.OpOffload, a)
		s.Off, s.Len, s.Byte = int64(a.Int("off")), int64(a.Int("len")), byte(a.Int("pattern"))
		s.Pick = uint8(a.Int("pick"))

		return s
	}},
	// A release of one extent an offload reported, pick choosing which, or of
	// off and len when none did: the model decides the refusal of bytes not
	// offloaded as it does the release.
	{"release", 2, "share file off len pick", "Handle.Release", func(a fuzz.Args) model.Step {
		s := ranged(model.OpRelease, a)
		s.Pick = uint8(a.Int("pick"))

		return s
	}},
	{"truncate", 2, "share file off", "Handle.Truncate", func(a fuzz.Args) model.Step {
		s := place(model.OpTruncate, a)
		s.Off = int64(a.Int("off"))

		return s
	}},
	{"deallocate", 2, "share file off len", "Handle.Deallocate", func(a fuzz.Args) model.Step {
		return ranged(model.OpDeallocate, a)
	}},
	// The clone target's spec beyond its destination is built by the runner: the
	// journal keeps it for a restart and reads no source, so the source is
	// another file of the sequence, and the source offset and the version the
	// clone is as of are derived from the step, nonzero, so the marker Compare
	// reads shows a journal that drops either. No decoded input makes the call
	// illegal. The length is at least one byte, as a zero-length spec is a
	// refusal the deallocate op already decides.
	{"clone", 1, "share file dst len", "Handle.CloneTarget", func(a fuzz.Args) model.Step {
		s := place(model.OpClone, a)
		s.Off, s.Len = int64(a.Int("dst")), int64(max(a.Int("len"), 1))

		return s
	}},
	{"delete", 1, "share file", "Handle.Delete", func(a fuzz.Args) model.Step {
		return place(model.OpDelete, a)
	}},
	// DropOlder is the engine's metadata-reconcile cut: the below it drops
	// strictly under is a share of every version issued, Pick choosing it,
	// so every input is legal and the model decides the empty answers too.
	{"drop_older", 1, "share file off len pick", "Handle.DropOlder", func(a fuzz.Args) model.Step {
		s := ranged(model.OpDropOlder, a)
		s.Len = max(s.Len, 1) // a zero-length extent is the zero row the model already decides
		s.Pick = uint8(a.Int("pick"))
		return s
	}},
	{"reconciled", 1, "", "Journal.Reconciled", func(fuzz.Args) model.Step {
		return model.Step{Op: model.OpReconciled}
	}},
	{"settle", 2, "share file pick", "Handle.Settle", func(a fuzz.Args) model.Step {
		s := place(model.OpSettle, a)
		s.Pick = uint8(a.Int("pick"))

		return s
	}},
	{"repack", 1, "", "Journal.Repack", func(fuzz.Args) model.Step { return model.Step{Op: model.OpRepack} }},
	{"forget", 1, "share", "Journal.Forget", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpForget, Share: a.Int("share")}
	}},
	// One reservation is held at a time: a reserve closes the held one first,
	// and the run records what that close and the reserve answered. A write or
	// a close with none ever reserved does nothing, and one on a closed or
	// dropped reservation is called for real: the journal must refuse it.
	{"reserve", 1, "ask writes", "Handle.Reserve", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpReserve, Off: int64(a.Int("ask")), Len: int64(a.Int("writes"))}
	}},
	{"reservation_write", 1, "share file off len pattern", "Reservation.WriteAt", func(a fuzz.Args) model.Step {
		// The write goes through the reservation's own share, whatever share
		// the step names; the share only picks which share's file it is.
		s := place(model.OpReservationWrite, a)
		s.Off, s.Len, s.Byte = int64(a.Int("off")), int64(a.Int("len")), byte(a.Int("pattern"))

		return s
	}},
	// The epoch refusal of SetVersionLimit is not reachable from these inputs
	// (a mark is the counter plus a small number) and is held by the model's
	// own tests only.
	//
	// The mark is relative to the run, since versions grow without bound: the
	// run takes it above the highest version issued when the step runs, and
	// the model decides every refusal that follows, so no input is illegal.
	{"set_version_limit", 1, "above", "Journal.SetVersionLimit", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpSetVersionLimit, Off: int64(a.Int("above"))}
	}},
	// The caller records marks durably and hands the journal's MarksRecorded
	// the same; the crash or reopen after it opens the journal with the latest
	// mark recorded of each stream, and the recorded set only grows: which=0
	// records nothing at this step, it does not clear an earlier recording.
	//
	// decision: each recording class buys the open's acceptance under that
	// recorded set and the SyncMarks consistency check after every sync, never
	// a differing read. It holds because a crash in this alphabet touches only
	// unsynced writes, so every synced record verifies by its own checksums
	// with or without a mark, and the model judges reads by what they show.
	// The timer's sync an advance runs makes records durable that no Sync
	// returned marks for, and the open then finds them past the recorded
	// marks, still verified by their own checksums. Overturned by fault ops
	// that damage synced bytes: a torn write the table draws fails the write
	// and tears only a record no sync covered, so it is not one. A fault op
	// that tears a synced record would be: there a record the marks do not
	// prove reads torn and is cut, and the classes must differ in what a read
	// shows. A failed sync window is not one: it drops only records no Sync
	// returned for, and its failed Sync returns no marks, so no recorded mark
	// proves or cuts a record it touches.
	{"marks_recorded", 1, "which", "Journal.MarksRecorded", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpMarksRecorded, Pick: uint8(a.Int("which"))}
	}},
	// The read-back calls Compare also reads after every step, drawn as steps
	// on a chosen share and file: the answer is checked inside the step and
	// its count shows in the result. DirtyFiles' decision is at readBack.
	{"since", 1, "share file pick", "Handle.Since", func(a fuzz.Args) model.Step {
		s := place(model.OpSince, a)
		s.Pick = uint8(a.Int("pick"))
		return s
	}},
	{"extents", 1, "share file", "Handle.Extents", func(a fuzz.Args) model.Step { return place(model.OpExtents, a) }},
	{"files", 1, "share", "Handle.Files", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpFiles, Share: a.Int("share")}
	}},
	{"dirty_files", 1, "share", "Handle.DirtyFiles", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpDirtyFiles, Share: a.Int("share")}
	}},
	// A draw appends nothing; the counter it moves is what NextVersion reads,
	// which the step checks against the model's counter after every draw.
	{"draw", 1, "", "Journal.Draw Journal.NextVersion", func(fuzz.Args) model.Step { return model.Step{Op: model.OpDraw} }},
	{"reservation_close", 1, "", "Reservation.Close", func(fuzz.Args) model.Step {
		return model.Step{Op: model.OpReservationClose}
	}},
	{"reopen", 1, "", "Journal.Close Handle.Close Journal.Share", func(fuzz.Args) model.Step { return model.Step{Op: model.OpReopen} }},
	// An arm one write behind: the window of the segment of the newest write
	// fails at its next fsync a Sync asks, and with no write held it does
	// nothing, which the step answers as skipped.
	{"fail_window", 1, "", "", func(fuzz.Args) model.Step { return model.Step{Op: model.OpFailWindow} }},
	// The next write to the segment of the newest write is torn after bytes of
	// the segment file and fails with the device's error.
	{"torn_write", 1, "bytes", "", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpTornWrite, Off: int64(a.Int("bytes"))}
	}},
	// The clock moves past the sync bound, and the journal's timer syncs what
	// no Sync covered.
	{"advance", 1, "past", "", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpAdvance, Off: int64(a.Int("past"))}
	}},
	// The run syncs before a crash, and a torn or reordered one the seam
	// refuses for want of an unsynced write becomes the plain crash.
	{"crash", 1, "", "", func(fuzz.Args) model.Step { return model.CrashStep(model.CrashLost, 0) }},
	{"crash_torn", 1, "bytes", "", func(a fuzz.Args) model.Step {
		return model.CrashStep(model.CrashTorn, uint64(a.Int("bytes")))
	}},
	{"crash_reordered", 1, "seed", "", func(a fuzz.Args) model.Step {
		return model.CrashStep(model.CrashReordered, uint64(a.Int("seed")))
	}},
}

// pickFill is a self-fed fill: its bytes come from the pattern, and the run
// chooses the version it is offered at from the pick.
func pickFill(op model.Op, a fuzz.Args) model.Step {
	s := ranged(op, a)
	s.Pick = uint8(a.Int("pick"))
	s.Byte = byte(a.Int("pattern"))

	return s
}

// coversOf names the methods an op drives as the surfaces do.
func coversOf(o jop) []string {
	var names []string
	for _, m := range strings.Fields(o.covers) {
		names = append(names, "journal."+m)
	}

	return names
}

func paramsOf(o jop) []fuzz.Param {
	var ps []fuzz.Param
	for _, n := range strings.Fields(o.params) {
		ps = append(ps, jParams[n])
	}

	return ps
}

// maxRestartsPerInput is the most crash and reopen steps of one input that
// restart the journal. A restart costs more as the journal holds more
// segments: about 34 ms on a seven-step prelude and about 160 ms on a
// twenty-seven-step state, so eight of them are about 1.3 s plain and about
// 4 s under coverage instrumentation, against the worker's limit of 10 s.
// The margin is nearer 2.5x than 8x: do not raise the cap on a smaller figure.
const maxRestartsPerInput = 8

// journalTarget is the journal's fuzz target. Its oracle provenance is:
// compare and model agreement for the step apparatus (journaltest/model),
// RFC-derived for boundedStorage and lossesOnce (see each), and model
// agreement for the model target's retry-spend rule.
func journalTarget() fuzz.Target[*world, *model.Model] {
	target, _ := journalTargetWithStats()
	return target
}

// journalTargetWithStats returns the journal target and the process's
// statistics its operations and inputs record.
func journalTargetWithStats() (fuzz.Target[*world, *model.Model], *journalFuzzStats) {
	stats := newJournalFuzzStats()
	ops := make([]fuzz.Op[*world, *model.Model], len(jops))
	for i, o := range jops {
		ops[i] = fuzz.Op[*world, *model.Model]{
			Name:   o.name,
			Weight: o.weight,
			Covers: coversOf(o),
			Params: paramsOf(o),
			Real: func(_ *fuzz.Env, w *world, a fuzz.Args) fuzz.Result {
				stats.ops[i].Add(1)
				w.steps++
				if err := w.run.Step(o.build(a)); err != nil {
					return jResult{false, err.Error()}
				}

				if w.run.Skipped() {
					return jResult{true, "skipped"}
				}

				if n := w.run.Note(); n != "" {
					return jResult{true, "ok " + n}
				}

				return jResult{true, "ok"}
			},
			Model: modelOk,
		}
	}

	target := fuzz.Target[*world, *model.Model]{
		Name: "journal",
		Ops:  ops,
		NewReal: func(env *fuzz.Env) (*world, error) {
			w, err := newWorld(env)
			if err != nil {
				return nil, err
			}
			stats.executedInputs.Add(1)
			// prof.Cleanup drops the closure once run, so the model state it
			// reads does not stay reachable at the watch's heap check.
			prof.Cleanup(env.T, func() {
				if w.steps == 0 {
					stats.decodeDeaths.Add(1)
				}
				if w.run != nil {
					stats.restartCapHits.Add(int64(w.run.RestartCapHits()))
				}
				if q, ok := w.tgt.(interface{ QuiesceBoundHits() int64 }); ok {
					stats.quiesceBoundHits.Add(q.QuiesceBoundHits())
				}
			})
			return w, nil
		},
		NewModel: func() *model.Model { return model.New() },
		Link: func(_ *fuzz.Env, w *world, m *model.Model) {
			w.run = model.StartRun(w.ctx, w.tgt, m, true)
			// decision: an input restarts the journal at most
			// maxRestartsPerInput times; every later crash or reopen step is
			// skipped. Go's fuzz worker kills an input that runs past 10
			// seconds, each restart reopens every segment (as much work as
			// eighteen plain steps), and the fuzzer mutates runs of dozens of
			// crash steps; a skipped step costs nothing and leaves every input
			// valid. Withdraw it if the toolchain lifts the per-input limit, or
			// if opening a journal gets cheap enough that 64 restarts fit well
			// inside it.
			w.run.LimitRestarts(maxRestartsPerInput)
		},
		Compare: func(_ fuzz.Step, _ fuzz.Result, w *world, _ *model.Model) error {
			return w.run.Compare()
		},
		Key:    func(m *model.Model) string { return fmt.Sprint(m) },
		Covers: []fuzz.Surface{fuzz.Interface[*journal.Handle](), fuzz.Interface[*journal.Journal](), fuzz.Interface[*journal.Reservation]()},
		Uncovered: []fuzz.Omission{
			{Name: "journal.Handle.Hold", Why: "implemented, but the model alphabet has no hold step: what a mark keeps shows only in an offer's Superseded and the retained set, which the model's offer check does not decide"},
			{Name: "journal.Handle.Unhold", Why: "implemented, but the model alphabet has no hold step, so there is no mark for an unhold to release"},
			{Name: "journal.Handle.Held", Why: "implemented, but it reads the share's retained figure, which no state the model owns decides"},
			{Name: "journal.Handle.Stamp", Why: "implemented, but a stamp shows only in an offer's Cut and Stamped, which the model's offer check does not decide"},
			{Name: "journal.Handle.OffloadMany", Why: "implemented, and Offload is built on it: the offload step drives it through Offload's one-file call, so a many-file offer adds no state the model decides"},
			{Name: "journal.Handle.MarkOffloaded", Why: "implemented, but the model alphabet has no mark step: the offload step's report sets the same bits through the offer"},
			{Name: "journal.Handle.Unmark", Why: "implemented, but the model alphabet has no mark step, so there is no bit set outside an offer for an unmark to clear"},
			{Name: "journal.Handle.Unsynced", Why: "a read of the first record of a file " +
				"a Sync would wait for, " +
				"which a timer sync shrinks: the model's advance step claims no durability, " +
				"so it cannot decide the answer after one; " +
				"the journal package's own test holds it to Sync"},
			{Name: "journal.Handle.DropSuperseded", Why: "the model holds no acknowledged drop: no rule for the kept part's copy, the loss of the dropped part or a file left pending, so its answers have no oracle here; the drop's rows run in the journal package's own tests"},

			{Name: "journal.Journal.Strand", Why: "implemented — a stranded tag's offers, releases and offloaded marks are refused with ErrStranded — but the model alphabet has no strand step, and a strand turns its tag's offload and release steps into refusals until the next reopen"},
			{Name: "journal.Journal.Inspect", Why: "read by Compare after every step; Compare is its only reader and no operation drives it"},
			{Name: "journal.Journal.Stats", Why: "read by the invariants only: boundedStorage the segment count, lossesOnce the loss events; the other figures have no state the model owns"},
			{Name: "journal.Journal.LossGeneration", Why: "a pure read of the generation Stats reports: the model owns no generation state, and the journal package's own test holds the accessor to Stats' figure"},
			{Name: "journal.Journal.SparesReady", Why: "read by the node's readiness gate, not by a journal operation: the model has no startup gate, and the pool's settle is exercised by the journal's own tests"},
			{Name: "journal.Journal.Acknowledge", Why: "the alphabet fails no read, so no record is ever unread and every range it could name acknowledges nothing; the acknowledgement's rows plant their unread records through a fault in the journal package's own tests"},
			{Name: "journal.Journal.Losses", Why: "not driven: a read marks the events served, which changes what a reopen publishes and so what the journal answers, and the model has no such state; lossesOnce reads the same events through Stats, which marks none"},
			{Name: "journal.Journal.WriteCharge", Why: "a pure figure over its inputs, with no journal state to decide it: the model's own recordBytes restates the same layout, and the reservation steps judge the bytes a write draws"},
		},
		Invariants: []fuzz.Invariant[*world]{boundedStorage, lossesOnce},
		MaxSteps:   64,
	}
	return target, stats
}

// journalSeeds are the programs every plain go test runs.
var journalSeeds = []string{
	// An offload that reports everything offered, the release of the extent
	// it reported, and a crash: the extent reads missing before and after,
	// its offloaded and release records surviving the restart.
	`write(share=0, file=0, off=0, len=2048, pattern=0x01)
sync(share=0, file=0)
offload(share=0, file=0, off=0, len=0, pattern=0x02, pick=0)
release(share=0, file=0, off=0, len=2048, pick=0)
read(share=0, file=0, off=0, len=2048)
crash()
read(share=0, file=0, off=0, len=2048)`,

	// An offload whose callback writes over the offered bytes (pick's low
	// bit) and reports nothing: the newer write stays dirty, and a release
	// of the never-reported extent is refused.
	`write(share=1, file=1, off=0, len=1024, pattern=0x03)
offload(share=1, file=1, off=0, len=512, pattern=0x04, pick=3)
release(share=1, file=1, off=0, len=1024, pick=1)
read(share=1, file=1, off=0, len=1024)`,

	// The reconciler's cut over stable content: a synced write is dropped
	// below the version the walk names, the loss record is on disk, and the
	// settle changes nothing — this alphabet counts no range, so Reconciled
	// answers nil owing nothing.
	`write(share=0, file=0, off=0, len=2048, pattern=0x01)
sync(share=0, file=0)
drop_older(share=0, file=0, off=0, len=2048, pick=255)
reconciled()
read(share=0, file=0, off=0, len=2048)`,

	// A synced write, read back.
	`write(share=0, file=0, off=0, len=2048, pattern=0x01)
sync(share=0, file=0)
read(share=0, file=0, off=0, len=2048)`,

	// The second write supersedes the first where they overlap, and one read
	// spans both.
	`write(share=0, file=0, off=0, len=1024, pattern=0x01)
write(share=0, file=0, off=1, len=1024, pattern=0x02)
read(share=0, file=0, off=0, len=2048)`,

	// A written file is cut short, punched and removed, read between.
	`write(share=0, file=0, off=0, len=2048, pattern=0x03)
sync(share=0, file=0)
truncate(share=0, file=0, off=1)
read(share=0, file=0, off=0, len=512)
deallocate(share=0, file=0, off=0, len=1)
read(share=0, file=0, off=0, len=512)
delete(share=0, file=0)
read(share=0, file=0, off=0, len=512)`,

	// model.Generate(1, 64) with offload, release and crash steps left out,
	// each offset and length moved to the nearest of jOff and jLen below it
	// (under 128 to 0, under 256 to 1, and so on up; length under 8 to 1,
	// under 32 to 2, else 512), each pick to one of jPick, the pattern the
	// step's byte.
	`repack()
reopen()
write(share=0, file=2, off=0, len=512, pattern=0x3a)
read(share=1, file=1, off=0, len=512)
sync(share=0, file=2)
forget(share=0)
write(share=1, file=3, off=0, len=512, pattern=0xb4)
write(share=0, file=2, off=1, len=512, pattern=0x15)
sync(share=0, file=2)
write(share=1, file=3, off=0, len=2, pattern=0xf6)
stale_fill(share=0, file=2, off=1, len=2, pick=128, pattern=0x80)
sync(share=1, file=1)
write(share=0, file=1, off=1, len=512, pattern=0x92)
deallocate(share=1, file=1, off=1, len=2)
deallocate(share=1, file=1, off=1, len=512)
stale_fill(share=1, file=0, off=0, len=2, pick=63, pattern=0x3f)
write(share=0, file=2, off=0, len=512, pattern=0xe9)
truncate(share=1, file=3, off=0)
settle(share=0, file=2, pick=255)
stale_fill(share=0, file=2, off=0, len=512, pick=63, pattern=0x3f)
write(share=1, file=1, off=1, len=512, pattern=0x93)
fill(share=0, file=2, off=0, len=512, pick=128, pattern=0x80)
read(share=0, file=0, off=1, len=2)
read(share=0, file=2, off=1, len=2)
read(share=0, file=0, off=1, len=2)
write(share=1, file=1, off=0, len=512, pattern=0x5d)
read(share=0, file=0, off=2047, len=512)
write(share=1, file=1, off=1, len=2, pattern=0x79)
read(share=0, file=0, off=0, len=2)
stale_fill(share=0, file=0, off=1, len=2, pick=255, pattern=0xff)
write(share=1, file=1, off=1, len=512, pattern=0x77)
settle(share=0, file=0, pick=128)
write(share=0, file=2, off=1, len=2, pattern=0x5d)
write(share=0, file=2, off=1, len=512, pattern=0xe2)
stale_fill(share=1, file=3, off=0, len=512, pick=31, pattern=0x1f)
read(share=1, file=1, off=0, len=2)
fill(share=1, file=3, off=0, len=512, pick=128, pattern=0x80)
truncate(share=0, file=0, off=1)
write(share=0, file=0, off=1, len=512, pattern=0x33)
write(share=1, file=3, off=0, len=2, pattern=0x34)
write(share=0, file=2, off=0, len=512, pattern=0xfb)
read(share=0, file=0, off=0, len=512)
sync(share=0, file=2)
read(share=0, file=2, off=0, len=2)
sync(share=0, file=2)
sync(share=1, file=3)
write(share=0, file=2, off=0, len=2, pattern=0xc0)
forget(share=0)
sync(share=0, file=0)
write(share=1, file=3, off=0, len=2, pattern=0xed)
fill(share=0, file=0, off=1, len=2, pick=1, pattern=0x01)
fill(share=0, file=3, off=0, len=512, pick=127, pattern=0x7f)
sync(share=1, file=3)`,

	// An unsynced write meets a plain crash: the model allows keep or loss and
	// narrows by what the read sees.
	`write(share=0, file=0, off=0, len=2048, pattern=0x01)
crash()
read(share=0, file=0, off=0, len=2048)`,

	// The synced bytes survive a torn unsynced tail.
	`write(share=0, file=0, off=0, len=2048, pattern=0x01)
sync(share=0, file=0)
write(share=0, file=0, off=2048, len=2048, pattern=0x02)
crash_torn(bytes=64)
read(share=0, file=0, off=0, len=2049)
read(share=0, file=0, off=2048, len=2049)`,

	// Three unsynced writes, a seeded subset of them kept.
	`write(share=0, file=0, off=0, len=512, pattern=0x01)
write(share=0, file=0, off=2048, len=512, pattern=0x02)
write(share=0, file=0, off=4096, len=512, pattern=0x03)
crash_reordered(seed=2)
read(share=0, file=0, off=0, len=2048)
read(share=0, file=0, off=2048, len=2048)
read(share=0, file=0, off=4096, len=2048)`,

	// A torn crash with nothing unsynced to tear is refused by the seam and
	// runs as the plain crash.
	`crash_torn(bytes=8)
write(share=0, file=0, off=0, len=512, pattern=0x04)
read(share=0, file=0, off=0, len=512)`,

	// Converted from conformance/testdata/model-datapath/settle-delete.txt; picks moved to
	// the nearest of jPick, a far-window offset to 16384 (before the far offset was drawn).
	`write(share=1, file=1, off=0, len=32, pattern=0x61)
truncate(share=1, file=1, off=8)
write(share=1, file=1, off=8, len=8, pattern=0x78)
deallocate(share=1, file=1, off=16, len=4)
read(share=1, file=1, off=0, len=64)
settle(share=1, file=1, pick=128)
fill(share=1, file=1, off=24, len=8, pick=0, pattern=0xc8)
read(share=1, file=1, off=0, len=64)
delete(share=1, file=1)
settle(share=1, file=1, pick=255)
read(share=1, file=1, off=0, len=64)`,

	// Converted from conformance/testdata/model-datapath/superseded-split-left-remainder.txt; picks moved to
	// the nearest of jPick, a far-window offset to 16384 (before the far offset was drawn).
	`write(share=0, file=2, off=66, len=60, pattern=0xe9)
write(share=0, file=2, off=78, len=1, pattern=0x6a)`,

	// Converted from conformance/testdata/model-datapath/truncate-to-zero.txt; picks moved to
	// the nearest of jPick, a far-window offset to 16384 (before the far offset was drawn).
	`write(share=0, file=0, off=0, len=32, pattern=0x41)
truncate(share=0, file=0, off=0)
write(share=0, file=0, off=0, len=8, pattern=0x61)
read(share=0, file=0, off=0, len=32)`,

	// The case of the retired FuzzModelRepack crasher 2917a8dbe11d208f, decoded over the
	// repack operations, crashes on the losing kind; its binary seed is gone, as
	// the op table moved under it, and this text keeps the case; a far-window offset moved to 16384 (before the far offset was drawn).
	`truncate(share=0, file=0, off=4960)
settle(share=0, file=2, pick=7)
reopen()
crash()
fill(share=1, file=0, off=140, len=1, pick=63, pattern=0x3c)
delete(share=0, file=2)
sync(share=1, file=3)
read(share=0, file=0, off=16384, len=23)
write(share=0, file=2, off=232, len=9, pattern=0x06)
write(share=1, file=3, off=209, len=12, pattern=0x5e)
deallocate(share=1, file=1, off=30, len=42)
read(share=1, file=3, off=155, len=9)
write(share=1, file=2, off=26, len=63, pattern=0x7c)
write(share=1, file=1, off=79, len=16, pattern=0x93)
sync(share=1, file=1)
crash()`,

	// The case of the retired FuzzModelRepack crasher 429fa7441c08b060, decoded over the
	// repack operations, crashes on the losing kind; its binary seed is gone, as
	// the op table moved under it, and this text keeps the case; a far-window offset moved to 16384 (before the far offset was drawn).
	`truncate(share=0, file=0, off=96)
settle(share=0, file=2, pick=7)
reopen()
crash()
fill(share=1, file=0, off=140, len=1, pick=63, pattern=0x3c)
delete(share=0, file=2)
sync(share=1, file=3)
read(share=0, file=0, off=16384, len=23)
write(share=0, file=2, off=232, len=9, pattern=0x06)
write(share=1, file=3, off=209, len=12, pattern=0x5e)
deallocate(share=1, file=1, off=30, len=42)
read(share=1, file=3, off=155, len=9)
write(share=1, file=2, off=26, len=63, pattern=0x7c)
write(share=1, file=1, off=79, len=16, pattern=0x93)
sync(share=1, file=1)
write(share=0, file=2, off=16384, len=0, pattern=0x4a)`,

	// The case of the retired FuzzModelRepack crasher 53ee2bc383a68d81, decoded over the
	// repack operations, crashes on the losing kind; its binary seed is gone, as
	// the op table moved under it, and this text keeps the case.
	`truncate(share=1, file=3, off=28929)
write(share=1, file=0, off=39170, len=579, pattern=0x01)
write(share=1, file=2, off=9986, len=710, pattern=0x00)
reopen()
fill(share=1, file=0, off=769, len=634, pick=0, pattern=0x00)
repack()
reopen()
crash()
truncate(share=0, file=0, off=0)
truncate(share=0, file=2, off=29953)
read(share=1, file=0, off=3, len=58)
read(share=1, file=2, off=1, len=687)
stale_fill(share=0, file=1, off=0, len=230, pick=0, pattern=0x03)
stale_fill(share=0, file=0, off=512, len=573, pick=0, pattern=0x00)
sync(share=0, file=0)
deallocate(share=0, file=1, off=256, len=803)`,

	// The case of the retired FuzzModelRepack crasher 93513f540bf210de, decoded over the
	// repack operations, crashes on the losing kind; its binary seed is gone, as
	// the op table moved under it, and this text keeps the case.
	`truncate(share=1, file=3, off=26)
fill(share=1, file=2, off=54, len=519, pick=128, pattern=0x50)
write(share=0, file=2, off=58190, len=1016, pattern=0xd9)
write(share=0, file=0, off=65378, len=255, pattern=0x05)
write(share=0, file=1, off=42470, len=1022, pattern=0xb3)
write(share=1, file=0, off=18254, len=255, pattern=0x00)
write(share=0, file=1, off=58070, len=250, pattern=0x57)
write(share=0, file=2, off=0, len=0, pattern=0xd6)
repack()
delete(share=1, file=3)
reopen()
repack()
stale_fill(share=0, file=0, off=0, len=512, pick=0, pattern=0x14)
delete(share=0, file=1)
repack()`,

	// The case of the retired FuzzModelRepack crasher fddc9ce72bca8392, decoded over the
	// repack operations, crashes on the losing kind; its binary seed is gone, as
	// the op table moved under it, and this text keeps the case.
	`truncate(share=1, file=3, off=26)
fill(share=0, file=2, off=54, len=519, pick=128, pattern=0x50)
write(share=0, file=0, off=58190, len=1016, pattern=0xd9)
write(share=0, file=0, off=65378, len=255, pattern=0x05)
write(share=0, file=1, off=42470, len=1022, pattern=0xb3)
write(share=1, file=0, off=18254, len=255, pattern=0x00)
write(share=0, file=1, off=58078, len=0, pattern=0x57)
settle(share=0, file=0, pick=0)
deallocate(share=0, file=0, off=58947, len=165)
write(share=0, file=3, off=3732, len=503, pattern=0x5f)
write(share=0, file=3, off=59392, len=987, pattern=0x00)
write(share=0, file=0, off=0, len=512, pattern=0x14)
delete(share=0, file=1)
repack()`,
}

// cloneSeeds join journalSeeds below.
var cloneSeeds = []string{
	// A clone over a written range: the destination stops being held, the
	// bytes around it stay, and a read spans both.
	`write(share=0, file=0, off=0, len=2048, pattern=0x71)
clone(share=0, file=0, dst=0, len=1024)
read(share=0, file=0, off=0, len=2048)`,

	// The marker is durable on return: a crash keeps the clone's effect, and
	// the marker comes back with its spec.
	`write(share=0, file=0, off=0, len=2048, pattern=0x72)
sync(share=0, file=0)
clone(share=0, file=0, dst=2047, len=512)
crash()
read(share=0, file=0, off=0, len=2048)`,

	// The same without a sync before the clone: the unsynced write is the one
	// a crash may lose, and the clone's marker is not.
	`write(share=0, file=0, off=0, len=1024, pattern=0x73)
clone(share=0, file=0, dst=0, len=64)
crash_torn(bytes=64)
read(share=0, file=0, off=0, len=1024)`,

	// Settling the marker, then a crash: it may or may not come back, and the
	// cleared range stays cleared.
	`write(share=0, file=0, off=0, len=2048, pattern=0x74)
sync(share=0, file=0)
clone(share=0, file=0, dst=0, len=2048)
settle(share=0, file=0, pick=255)
read(share=0, file=0, off=0, len=2048)
crash()
read(share=0, file=0, off=0, len=2048)`,

	// A clone whose destination straddles written content and a later write
	// over part of it: the deallocate half decides what is still held.
	`write(share=0, file=0, off=0, len=1024, pattern=0x75)
write(share=0, file=0, off=2048, len=1024, pattern=0x76)
clone(share=0, file=0, dst=2047, len=512)
write(share=0, file=0, off=2048, len=8, pattern=0x77)
read(share=0, file=0, off=0, len=2048)
read(share=0, file=0, off=2048, len=2048)
clone(share=0, file=0, dst=0, len=2049)
read(share=0, file=0, off=0, len=2048)
read(share=0, file=0, off=2048, len=2048)`,

	// Another share's file is refused before the spec is looked at.
	`write(share=0, file=0, off=0, len=8, pattern=0x78)
clone(share=1, file=0, dst=0, len=8)
read(share=0, file=0, off=0, len=8)`,
}

// versionSeeds join journalSeeds below.
var versionSeeds = []string{
	// A draw moves the counter: the write after it is above the drawn version,
	// and the read reports the file's change at the write's.
	`draw()
write(share=0, file=0, off=0, len=64, pattern=0x81)
read(share=0, file=0, off=0, len=64)`,

	// A limit one above the counter leaves one version: the first write takes
	// it, the next is refused and changes nothing, and a draw is refused too.
	`write(share=0, file=0, off=0, len=64, pattern=0x82)
set_version_limit(above=1)
write(share=0, file=0, off=66, len=64, pattern=0x83)
write(share=0, file=0, off=140, len=64, pattern=0x84)
draw()
truncate(share=0, file=0, off=1)
read(share=0, file=0, off=0, len=512)`,

	// The limit is the run's alone: a restart drops it, and the writes and
	// draws after it are not refused.
	`write(share=0, file=0, off=0, len=64, pattern=0x85)
sync(share=0, file=0)
set_version_limit(above=2)
crash()
write(share=0, file=0, off=66, len=64, pattern=0x86)
draw()
draw()
draw()
read(share=0, file=0, off=0, len=512)`,

	// A limit at the counter refuses every draw and every write, and a higher
	// one lifts the refusal.
	`write(share=0, file=0, off=0, len=64, pattern=0x87)
set_version_limit(above=0)
draw()
write(share=0, file=0, off=66, len=64, pattern=0x88)
set_version_limit(above=8)
draw()
write(share=0, file=0, off=66, len=64, pattern=0x88)
read(share=0, file=0, off=0, len=512)`,

	// Several draws stack: each exceeds the one before, and a limit just above
	// them refuses the next.
	`draw()
draw()
draw()
set_version_limit(above=1)
write(share=0, file=0, off=0, len=64, pattern=0x89)
write(share=0, file=0, off=0, len=64, pattern=0x8a)
sync(share=0, file=0)
read(share=0, file=0, off=0, len=64)`,

	// A reservation holds its versions against the limit: a plain write is
	// refused while the reservation's own writes land.
	`set_version_limit(above=4)
reserve(ask=1024, writes=2)
write(share=0, file=0, off=0, len=64, pattern=0x8b)
write(share=0, file=0, off=140, len=64, pattern=0x8b)
reservation_write(share=0, file=0, off=0, len=64, pattern=0x8c)
reservation_write(share=0, file=0, off=66, len=64, pattern=0x8d)
read(share=0, file=0, off=0, len=512)`,
}

// marksSeeds join journalSeeds below. A crash keeps every synced byte, so
// the marks a run recorded decide nothing a read shows: each seed asserts
// that the journal serves the synced tail after the crash or reopen, whatever
// the run recorded. That the open was handed the marks is held by the
// conformance test over the real journal, not by these seeds.
var marksSeeds = []string{
	// The caller recorded the sync's marks: the synced tail is proven, and
	// the unsynced write after it is lost.
	`write(share=0, file=0, off=0, len=64, pattern=0x91)
sync(share=0, file=0)
marks_recorded(which=1)
write(share=0, file=0, off=66, len=64, pattern=0x92)
crash()
read(share=0, file=0, off=0, len=512)`,

	// The caller recorded none: the synced tail is still served, since its own
	// bytes verify.
	`write(share=0, file=0, off=0, len=64, pattern=0x93)
sync(share=0, file=0)
crash()
read(share=0, file=0, off=0, len=512)`,

	// The recorded marks are the older sync's: the writes synced after it are
	// outside them and still served after the crash and a reopen.
	`write(share=0, file=0, off=0, len=64, pattern=0x94)
sync(share=0, file=0)
write(share=1, file=1, off=0, len=64, pattern=0x95)
sync(share=1, file=1)
write(share=0, file=0, off=66, len=64, pattern=0x96)
sync(share=0, file=0)
marks_recorded(which=2)
write(share=0, file=0, off=140, len=64, pattern=0x97)
crash()
read(share=0, file=0, off=0, len=512)
read(share=1, file=1, off=0, len=64)
reopen()
read(share=0, file=0, off=0, len=512)`,

	// Nothing was ever synced: recording any of the three is a step that does
	// nothing or records none, and the empty journal opens.
	`marks_recorded(which=0)
marks_recorded(which=1)
marks_recorded(which=2)
crash()
read(share=0, file=0, off=0, len=64)`,

	// Marks recorded over segments that roll and are repacked away: the open
	// finds a mark whose segment is gone, a retirement, not a lost tail.
	`write(share=0, file=0, off=0, len=1024, pattern=0x98)
write(share=0, file=0, off=0, len=1024, pattern=0x99)
sync(share=0, file=0)
marks_recorded(which=1)
write(share=0, file=0, off=0, len=1024, pattern=0x9a)
sync(share=0, file=0)
delete(share=0, file=0)
repack()
crash()
read(share=0, file=0, off=0, len=512)`,
}

// readSeeds join journalSeeds below: the read-back calls driven as steps.
var readSeeds = []string{
	// Since over a file nothing was written to: no change, no refusal.
	`since(share=0, file=0, pick=0)
extents(share=0, file=0)
files(share=0)
dirty_files(share=0)`,

	// Two writes, then every read from the start.
	`write(share=0, file=0, off=0, len=64, pattern=0xa1)
write(share=0, file=0, off=66, len=64, pattern=0xa2)
extents(share=0, file=0)
since(share=0, file=0, pick=0)
files(share=0)
dirty_files(share=0)`,

	// A deallocation shows as a marker, and the hole in the extents.
	`write(share=0, file=0, off=0, len=512, pattern=0xa3)
deallocate(share=0, file=0, off=16, len=32)
since(share=0, file=0, pick=0)
extents(share=0, file=0)`,

	// A crash narrows the model; the reads follow it.
	`write(share=0, file=0, off=0, len=64, pattern=0xa4)
sync(share=0, file=0)
write(share=0, file=0, off=66, len=64, pattern=0xa5)
crash()
since(share=0, file=0, pick=0)
extents(share=0, file=0)
files(share=0)`,

	// A clone marker, read through the explicit call, and the same file through
	// the share that does not hold it.
	`write(share=0, file=1, off=0, len=64, pattern=0xa6)
clone(share=0, file=0, dst=0, len=64)
since(share=0, file=0, pick=0)
since(share=1, file=0, pick=0)
extents(share=1, file=1)`,
}

// restartCapSeeds join journalSeeds below: runs of restart steps longer than
// maxRestartsPerInput, which the run skips past the cap. The second is the
// input that once ran the worker out of time, as its trace printed it. The
// text seed is the durable form: the committed binary seed 0aa1cb113f76bb62 is
// re-encoded whenever the op table moves.
var restartCapSeeds = []string{
	`write(share=0, file=0, off=0, len=2048, pattern=0x41)
write(share=1, file=1, off=0, len=2048, pattern=0x42)
sync(share=0, file=0)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)`,

	`reservation_close()
write(share=1, file=0, off=0, len=0, pattern=0x00)
write(share=0, file=2, off=58947, len=230, pattern=0x01)
write(share=1, file=0, off=6143, len=0, pattern=0x02)
write(share=0, file=0, off=0, len=2048, pattern=0xec)
reopen()
write(share=0, file=2, off=1, len=4, pattern=0x15)
write(share=1, file=3, off=2048, len=2048, pattern=0xec)
write(share=0, file=2, off=4095, len=2048, pattern=0x42)
read(share=0, file=2, off=18254, len=2048)
write(share=0, file=0, off=6143, len=1, pattern=0x01)
write(share=0, file=0, off=0, len=1, pattern=0x01)
clone(share=0, file=1, dst=2047, len=1)
set_version_limit(above=1)
write(share=0, file=0, off=3, len=12, pattern=0x00)
write(share=0, file=3, off=512, len=12, pattern=0x01)
write(share=0, file=0, off=1, len=0, pattern=0x02)
write(share=0, file=0, off=0, len=2, pattern=0x00)
write(share=0, file=1, off=0, len=2, pattern=0x00)
write(share=0, file=1, off=2048, len=58, pattern=0x90)
write(share=0, file=3, off=54, len=1022, pattern=0x00)
write(share=0, file=2, off=3, len=2, pattern=0x00)
write(share=0, file=0, off=0, len=0, pattern=0x01)
write(share=0, file=1, off=1, len=0, pattern=0x03)
read(share=0, file=0, off=3, len=4)
write(share=1, file=1, off=3, len=503, pattern=0x40)
write(share=0, file=2, off=0, len=2048, pattern=0x00)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)
crash_reordered(seed=3)`,
}

// farSeeds join journalSeeds below: the far offset, written, read across and
// read near 0.
var farSeeds = []string{
	`write(share=0, file=0, off=9223372036854773694, len=2049, pattern=0xb1)
read(share=0, file=0, off=9223372036854773694, len=2049)
read(share=0, file=0, off=0, len=512)`,

	// The reconciler's cut at the far end of the file: DropOlder takes
	// every extent Deallocate takes, up to an end of MaxInt64.
	`write(share=0, file=0, off=9223372036854773694, len=2049, pattern=0xb1)
sync(share=0, file=0)
drop_older(share=0, file=0, off=9223372036854773694, len=2049, pick=255)
reconciled()
read(share=0, file=0, off=9223372036854773694, len=2049)`,
}

// reservationSeeds join journalSeeds below.
var reservationSeeds = []string{
	// A reservation of 64 record bytes cannot cover a write of 64 payload bytes
	// (a record of 176): the model decides the refusal. The reservation is
	// closed, and a plain write supersedes the range.
	`reserve(ask=64, writes=1)
reservation_write(share=0, file=0, off=0, len=64, pattern=0x11)
read(share=0, file=0, off=0, len=64)
reservation_close()
write(share=0, file=0, off=0, len=64, pattern=0x22)
read(share=0, file=0, off=0, len=64)`,

	// A reserved write lands, and after the close the journal refuses the next.
	`reserve(ask=1024, writes=2)
reservation_write(share=0, file=0, off=0, len=64, pattern=0x11)
read(share=0, file=0, off=0, len=64)
reservation_close()
reservation_write(share=0, file=0, off=66, len=64, pattern=0x12)
reservation_close()`,

	// The reservation is memory only: a crash drops it, and its calls answer
	// closed.
	`reserve(ask=1024, writes=2)
reservation_write(share=0, file=0, off=0, len=8, pattern=0x31)
crash()
reservation_write(share=0, file=0, off=8, len=8, pattern=0x32)
reservation_close()
read(share=0, file=0, off=0, len=16)`,

	// Four writes spend the reservation, a fifth is refused, and one read spans
	// what landed.
	`reserve(ask=1024, writes=4)
reservation_write(share=0, file=0, off=0, len=63, pattern=0x41)
reservation_write(share=0, file=0, off=66, len=63, pattern=0x42)
reservation_write(share=0, file=0, off=140, len=63, pattern=0x43)
reservation_write(share=0, file=0, off=209, len=63, pattern=0x44)
reservation_write(share=0, file=0, off=256, len=63, pattern=0x45)
reservation_close()
read(share=0, file=0, off=0, len=512)`,

	// A reserve closes the one held; a reopen and a forget of its share drop
	// the held one too.
	`reserve(ask=256, writes=1)
reserve(ask=1024, writes=2)
reopen()
reservation_write(share=0, file=1, off=0, len=8, pattern=0x51)
reserve(ask=1024, writes=2)
forget(share=0)
reservation_close()
reservation_write(share=0, file=1, off=0, len=8, pattern=0x52)`,

	// Another share's file is refused before the reservation is consulted, and
	// none open does nothing.
	`reservation_write(share=0, file=0, off=0, len=8, pattern=0x61)
reservation_close()
write(share=1, file=1, off=0, len=8, pattern=0x62)
reserve(ask=1024, writes=1)
reservation_write(share=0, file=1, off=0, len=8, pattern=0x63)
reservation_write(share=0, file=0, off=0, len=0, pattern=0x64)`,
}

// faultSeeds join journalSeeds below.
var faultSeeds = []string{
	// An armed window fails the sync of the segment of the newest write: the
	// sync reports it once, the writes it held are gone, and a later sync and a
	// crash keep what is synced.
	`write(share=0, file=0, off=0, len=64, pattern=0x91)
sync(share=0, file=0)
write(share=0, file=0, off=66, len=64, pattern=0x92)
fail_window()
sync(share=0, file=0)
read(share=0, file=0, off=0, len=512)
sync(share=0, file=0)
crash()
read(share=0, file=0, off=0, len=512)`,

	// An arm with no write behind it does nothing.
	`fail_window()
write(share=0, file=0, off=0, len=8, pattern=0x93)
read(share=0, file=0, off=0, len=8)`,

	// A torn write fails with the device's error and changes nothing: the
	// synced write before it and the write after it are read back, and a crash
	// keeps both once synced.
	`write(share=0, file=0, off=0, len=64, pattern=0x94)
sync(share=0, file=0)
torn_write(bytes=8)
write(share=0, file=0, off=66, len=64, pattern=0x95)
read(share=0, file=0, off=0, len=512)
write(share=0, file=0, off=140, len=64, pattern=0x96)
sync(share=0, file=0)
crash()
read(share=0, file=0, off=0, len=512)`,

	// The tear keeps a whole record's worth, and the unsynced writes before
	// it are still synced by the Sync after it.
	`write(share=0, file=0, off=0, len=64, pattern=0x97)
write(share=0, file=1, off=0, len=64, pattern=0x98)
torn_write(bytes=1024)
write(share=0, file=0, off=66, len=64, pattern=0x99)
sync(share=0, file=0)
sync(share=0, file=1)
crash_torn(bytes=8)
read(share=0, file=0, off=0, len=512)
read(share=0, file=1, off=0, len=512)`,

	// A tear that finds nothing held does nothing.
	`torn_write(bytes=64)
write(share=0, file=0, off=0, len=8, pattern=0x9a)
read(share=0, file=0, off=0, len=8)`,

	// An unsynced write meets the timer's sync and then a crash: the model
	// allows both outcomes, and the comparison finds the journal's.
	`write(share=0, file=0, off=0, len=512, pattern=0x9b)
advance(past=1)
crash()
read(share=0, file=0, off=0, len=512)`,

	// The timer's sync leaves the live state as it was.
	`write(share=0, file=0, off=0, len=512, pattern=0x9c)
advance(past=2)
read(share=0, file=0, off=0, len=512)
write(share=0, file=0, off=512, len=512, pattern=0x9d)
advance(past=4)
sync(share=0, file=0)
read(share=0, file=0, off=0, len=1024)`,

	// A sync recorded as marks, then the timer's sync moves the journal's marks
	// past them, and the restart opens with the ones recorded.
	`write(share=0, file=0, off=0, len=64, pattern=0x9e)
sync(share=0, file=0)
marks_recorded(which=1)
write(share=0, file=0, off=66, len=64, pattern=0x9f)
advance(past=1)
crash()
read(share=0, file=0, off=0, len=512)`,

	// A fuzzer-found program of tears, forgets and clones across both shares,
	// with the clock moved past the sync bound once: a fault meets only the
	// write a model handle makes, and no write the journal makes on its own.
	`        #00 torn_write(bytes=1)
write(share=0, file=0, off=0, len=0, pattern=0x00)
write(share=0, file=3, off=209, len=1022, pattern=0x01)
write(share=1, file=0, off=6143, len=0, pattern=0x02)
write(share=0, file=0, off=0, len=0, pattern=0x00)
write(share=0, file=1, off=8, len=0, pattern=0x03)
write(share=0, file=2, off=1, len=4, pattern=0x15)
torn_write(bytes=64)
write(share=0, file=2, off=18254, len=2048, pattern=0x00)
write(share=0, file=0, off=58070, len=1, pattern=0x02)
stale_fill(share=1, file=1, off=0, len=0, pick=0, pattern=0x00)
write(share=1, file=1, off=8, len=42, pattern=0xc0)
write(share=1, file=2, off=0, len=573, pattern=0x01)
write(share=1, file=0, off=58947, len=1, pattern=0x00)
write(share=0, file=0, off=0, len=2, pattern=0x00)
torn_write(bytes=1)
reservation_close()
write(share=0, file=0, off=8, len=12, pattern=0x00)
write(share=0, file=0, off=6143, len=1, pattern=0x01)
write(share=1, file=0, off=0, len=2, pattern=0x00)
write(share=0, file=0, off=0, len=1, pattern=0xff)
write(share=1, file=3, off=16384, len=579, pattern=0x9f)
write(share=0, file=1, off=0, len=1022, pattern=0x40)
write(share=1, file=2, off=0, len=0, pattern=0x01)
write(share=1, file=1, off=2048, len=0, pattern=0x00)
write(share=0, file=0, off=1, len=1, pattern=0x01)
truncate(share=0, file=0, off=0)
forget(share=0)
write(share=1, file=1, off=8, len=250, pattern=0xd8)
write(share=0, file=0, off=0, len=0, pattern=0x00)
write(share=0, file=1, off=0, len=0, pattern=0x02)
write(share=0, file=0, off=1, len=4, pattern=0x00)
write(share=0, file=1, off=1, len=0, pattern=0x02)
clone(share=1, file=3, dst=0, len=4)
write(share=0, file=1, off=0, len=0, pattern=0x00)
write(share=1, file=3, off=54, len=0, pattern=0x01)
write(share=0, file=0, off=0, len=250, pattern=0xf1)
clone(share=0, file=2, dst=0, len=4)
write(share=0, file=0, off=8, len=0, pattern=0x70)
write(share=0, file=0, off=0, len=1022, pattern=0x00)
write(share=0, file=0, off=6143, len=0, pattern=0x02)
write(share=0, file=0, off=1, len=4, pattern=0x00)
write(share=0, file=0, off=3, len=0, pattern=0x02)
advance(past=1)
write(share=0, file=0, off=0, len=0, pattern=0x00)
write(share=0, file=2, off=3732, len=23, pattern=0xf0)
write(share=0, file=1, off=209, len=0, pattern=0x03)
write(share=1, file=0, off=1, len=4, pattern=0x00)
write(share=0, file=0, off=0, len=0, pattern=0x00)`,

	// A tear and a failed window armed, the clock moved past the sync bound,
	// then a Sync of a file of the other stream: the armed window fails only
	// the Sync that asked for the fsync, never a timer's.
	`write(share=0, file=3, off=209, len=1022, pattern=0x01)
write(share=1, file=2, off=0, len=573, pattern=0x01)
torn_write(bytes=1)
fail_window()
read(share=1, file=0, off=58947, len=0)
reservation_close()
write(share=0, file=1, off=39170, len=634, pattern=0xea)
advance(past=2)
sync(share=0, file=3)`,

	// A tear, then a failed window in the spare the tear's stream took before
	// any sync of it succeeded: the journal turns read-only, and the other
	// stream's unsynced write is failed and reported after the Sync returns.
	`write(share=0, file=0, off=16, len=2048, pattern=0x40)
write(share=1, file=2, off=16, len=503, pattern=0x00)
forget(share=0)
reopen()
stale_fill(share=0, file=3, off=65378, len=579, pick=7, pattern=0x59)
write(share=1, file=3, off=512, len=16, pattern=0x8f)
torn_write(bytes=8)
repack()
write(share=1, file=1, off=8, len=519, pattern=0x14)
write(share=0, file=1, off=155, len=8, pattern=0x88)
fail_window()
write(share=0, file=0, off=8192, len=255, pattern=0xa8)
write(share=1, file=3, off=24, len=23, pattern=0x2d)
sync(share=1, file=3)`,

	// A fuzzer-found program that turns the journal read-only, then runs
	// repack passes over it: a pass whose own copies meet the stopped stream
	// answers with the stop.
	`write(share=0, file=0, off=0, len=8, pattern=0x01)
write(share=0, file=0, off=16, len=2048, pattern=0x40)
write(share=0, file=1, off=58070, len=230, pattern=0xe0)
settle(share=1, file=1, pick=2)
settle(share=0, file=2, pick=31)
forget(share=1)
reservation_write(share=1, file=3, off=2047, len=16, pattern=0x26)
write(share=1, file=2, off=16, len=503, pattern=0x0f)
forget(share=0)
reopen()
stale_fill(share=0, file=3, off=65378, len=579, pick=7, pattern=0x59)
sync(share=0, file=2)
sync(share=0, file=0)
settle(share=1, file=0, pick=63)
deallocate(share=0, file=1, off=9223372036854773694, len=9)
write(share=1, file=3, off=512, len=16, pattern=0x8f)
clone(share=0, file=0, dst=2048, len=1024)
delete(share=0, file=2)
torn_write(bytes=8)
write(share=1, file=2, off=6143, len=512, pattern=0xc6)
settle(share=0, file=3, pick=63)
reservation_write(share=0, file=0, off=8, len=2, pattern=0x53)
write(share=1, file=1, off=16, len=710, pattern=0xfe)
extents(share=0, file=2)
repack()
write(share=1, file=3, off=30, len=519, pattern=0x14)
truncate(share=1, file=2, off=18254)
files(share=1)
write(share=0, file=1, off=155, len=8, pattern=0x88)
write(share=0, file=2, off=29953, len=4, pattern=0xf8)
fail_window()
read(share=0, file=0, off=8192, len=255)
write(share=1, file=3, off=24, len=23, pattern=0x5a)
sync(share=1, file=2)
sync(share=1, file=3)
write(share=0, file=0, off=3732, len=503, pattern=0x27)
draw()
repack()
repack()`,

	// A failed window drops the only write of share 1's file, which then holds
	// nothing: a Sync naming it through share 0 is owed the failure's report.
	`write(share=1, file=0, off=0, len=1, pattern=0x00)
write(share=1, file=2, off=1, len=1, pattern=0x00)
fail_window()
sync(share=1, file=0)
sync(share=0, file=2)`,
}

// allJournalSeeds is every seed group, shared by the fuzz target and the
// determinism test so a new group cannot reach one and not the other.
func allJournalSeeds() []string {
	return slices.Concat(journalSeeds, reservationSeeds, cloneSeeds, versionSeeds, marksSeeds, readSeeds, farSeeds, restartCapSeeds, faultSeeds)
}

// FuzzJournal runs random programs of journal calls against the model. To
// fuzz locally:
//
//	TMPDIR=/dev/shm go test -run '^$' -fuzz '^FuzzJournal$' -fuzzminimizetime=0 ./pkg/journal/
//
// -fuzzminimizetime=0 turns off the fuzzer's minimization: the harness shrinks
// a failing program itself.
func FuzzJournal(f *testing.F) {
	target, stats := journalTargetWithStats()
	for _, s := range allJournalSeeds() {
		f.Add(fuzz.Seed(target, s))
	}

	fuzz.Fuzz(f, target)
	if dir := os.Getenv(fuzzStatsDirEnv); dir != "" {
		if err := stats.write(dir); err != nil {
			f.Errorf("journal fuzz stats: %v", err)
		}
	}
}

// TestJournalSeedsRunTheSameTwice holds every seed to the same trace in two
// runs.
func TestJournalSeedsRunTheSameTwice(t *testing.T) {
	target := journalTarget()
	for _, s := range allJournalSeeds() {
		fuzz.Deterministic(t, target, fuzz.Seed(target, s))
	}
}

// TestJournalCrashersReplayTheSameTwice holds every committed crasher to the
// same trace in two runs.
func TestJournalCrashersReplayTheSameTwice(t *testing.T) {
	dir := filepath.Join("testdata", "fuzz", "FuzzJournal")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	target := journalTarget()
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := readFuzzCorpusFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		if len(data) == 0 || len(fuzz.Decode(target, data)) == 0 {
			t.Fatalf("%s: decoded to no input", e.Name())
		}
		fuzz.Deterministic(t, target, data)
	}
}

// readFuzzCorpusFile reads the input bytes of a committed Go fuzz corpus
// file: the header line and then the []byte argument, Go-quoted. CRLF line
// endings from a Windows checkout are read as LF.
func readFuzzCorpusFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 2 || lines[0] != "go test fuzz v1" {
		return nil, fmt.Errorf("want a go test fuzz v1 file with one argument, got %d lines", len(lines))
	}
	lit := strings.TrimSpace(lines[1])
	lit, ok := strings.CutPrefix(lit, "[]byte(")
	if !ok || !strings.HasSuffix(lit, ")") {
		return nil, fmt.Errorf("want a []byte argument, got %q", lines[1])
	}
	unquoted, err := strconv.Unquote(strings.TrimSuffix(lit, ")"))
	if err != nil {
		return nil, err
	}
	return []byte(unquoted), nil
}

// TestReadFuzzCorpusFileReadsCRLF holds the corpus reader to a file checked
// out with Windows line endings.
func TestReadFuzzCorpusFileReadsCRLF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crasher")
	if err := os.WriteFile(path, []byte("go test fuzz v1\r\n[]byte(\"ab\\x00\")\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := readFuzzCorpusFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "ab\x00"; string(data) != want {
		t.Fatalf("read %q, want %q", data, want)
	}
}

// TestJournalOpsBuildValidSteps holds every operation, over every corner of
// its parameters, to the step the model accepts: a place the model has, an
// offset and length not negative, and the length a call needs at least one
// byte, which only a write may leave at zero.
func TestJournalOpsBuildValidSteps(t *testing.T) {
	target := journalTarget()
	opOf := map[string]model.Op{
		"write": model.OpWrite, "read": model.OpRead, "sync": model.OpSync,
		"fill": model.OpFill, "stale_fill": model.OpStaleFill, "truncate": model.OpTruncate,
		"deallocate": model.OpDeallocate, "delete": model.OpDelete, "settle": model.OpSettle, "clone": model.OpClone,
		"offload": model.OpOffload, "release": model.OpRelease,
		"repack": model.OpRepack, "forget": model.OpForget, "reopen": model.OpReopen,
		"crash": model.OpCrash, "crash_torn": model.OpCrash, "crash_reordered": model.OpCrash,
		"reserve": model.OpReserve, "reservation_write": model.OpReservationWrite,
		"reservation_close": model.OpReservationClose,
		"set_version_limit": model.OpSetVersionLimit, "draw": model.OpDraw,
		"marks_recorded": model.OpMarksRecorded, "fail_window": model.OpFailWindow,
		"torn_write": model.OpTornWrite, "advance": model.OpAdvance,
		"since": model.OpSince, "extents": model.OpExtents, "files": model.OpFiles, "dirty_files": model.OpDirtyFiles,
		"drop_older": model.OpDropOlder, "reconciled": model.OpReconciled,
	}
	type crashWant struct {
		kind model.CrashKind
		arg  func(c []int, names []string) uint64
	}
	argOf := func(param string) func([]int, []string) uint64 {
		return func(c []int, names []string) uint64 {
			for i, n := range names {
				if n == param {
					return uint64(c[i])
				}
			}
			return 0
		}
	}
	crashOf := map[string]*crashWant{
		"crash":           {model.CrashLost, argOf("")},
		"crash_torn":      {model.CrashTorn, argOf("bytes")},
		"crash_reordered": {model.CrashReordered, argOf("seed")},
	}
	domains := map[string][]int{
		"share": {0, 1}, "file": {0, 1, 2, 3},
		"dst":     {0, 2047, 2048, 4095, 4096},
		"off":     {0, 1, 66, 2047, 2048, 4095, 4096, 6143, 8191, 8192, 16384, 65378, math.MaxInt64 - 2049 - 64},
		"len":     {0, 1, 2, 512, 1024, 2048, 2049},
		"pattern": {0, 1, 255}, "pick": {0, 1, 2, 3, 7, 31, 63, 127, 128, 255},
		"bytes": {1, 8, 64, 1024}, "seed": {1, 2, 3, 7, 11, 127},
		"ask": {64, 256, 1024}, "writes": {1, 2, 4}, "past": {1, 2, 4}, "above": {0, 1, 2, 4, 8}, "which": {0, 1, 2},
	}
	lenOne := []string{"read", "fill", "stale_fill", "deallocate", "clone"}

	if len(jops) != len(opOf) {
		t.Fatalf("table has %d operations, want %d", len(jops), len(opOf))
	}
	for _, o := range jops {
		names := strings.Fields(o.params)
		// every combination of the parameters' corners
		combos := [][]int{{}}
		for _, n := range names {
			var next [][]int
			for _, c := range combos {
				for _, v := range domains[n] {
					next = append(next, append(slices.Clone(c), v))
				}
			}
			combos = next
		}
		for _, c := range combos {
			parts := make([]string, len(c))
			for i, v := range c {
				name := names[i]
				if name == "pattern" {
					parts[i] = fmt.Sprintf("%s=0x%02x", name, v)
				} else {
					parts[i] = fmt.Sprintf("%s=%d", name, v)
				}
			}
			text := o.name + "(" + strings.Join(parts, ", ") + ")"
			prog, err := fuzz.Parse(target, text)
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			s := o.build(prog[0].Args)
			switch {
			case s.Op != opOf[o.name]:
				t.Errorf("%s: op %v, want %v", text, s.Op, opOf[o.name])
			case crashOf[o.name] != nil && s != model.CrashStep(crashOf[o.name].kind, crashOf[o.name].arg(c, names)):
				t.Errorf("%s: step %+v, want the crash step of %v", text, s, crashOf[o.name].kind)
			case s.Share < 0 || s.Share > 1 || s.File < 0 || s.File > 3:
				t.Errorf("%s: share %d file %d, want share 0 or 1, file 0 to 3", text, s.Share, s.File)
			case s.Off < 0 || s.Len < 0:
				t.Errorf("%s: off %d len %d, want neither negative", text, s.Off, s.Len)
			case s.Len > math.MaxInt64-s.Off:
				t.Errorf("%s: off %d len %d, want off+len within int64", text, s.Off, s.Len)
			case slices.Contains(lenOne, o.name) && s.Len < 1:
				t.Errorf("%s: len %d, want at least 1", text, s.Len)
			case o.name == "clone" && (s.Off != int64(c[2]) || s.Len != int64(max(c[3], 1))):
				t.Errorf("%s: step %+v, want the destination %d and its length", text, s, c[2])
			case o.name == "set_version_limit" && (s.Off != int64(c[0]) || s.Share != 0 || s.File != 0):
				t.Errorf("%s: step %+v, want the offset above the counter %d and no place", text, s, c[0])
			case o.name == "marks_recorded" && (int(s.Pick) != c[0] || s.Share != 0 || s.File != 0):
				t.Errorf("%s: step %+v, want the pick %d and no place", text, s, c[0])
			case o.name == "torn_write" && (s.Off != int64(c[0]) || s.Share != 0 || s.File != 0):
				t.Errorf("%s: step %+v, want the bytes kept %d and no place", text, s, c[0])
			case o.name == "advance" && (s.Off != int64(c[0]) || s.Share != 0 || s.File != 0):
				t.Errorf("%s: step %+v, want the sync bounds %d and no place", text, s, c[0])
			case o.name == "since" && int(s.Pick) != c[2]:
				t.Errorf("%s: step %+v, want the pick %d", text, s, c[2])
			case (o.name == "files" || o.name == "dirty_files") && (s.Share != c[0] || s.File != 0):
				t.Errorf("%s: step %+v, want the share alone", text, s)
			case o.name == "reserve" && (s.Off != int64(c[0]) || s.Len != int64(c[1])):
				t.Errorf("%s: asks %d bytes for %d writes, want %d and %d", text, s.Off, s.Len, c[0], c[1])
			case o.name == "reservation_write" && (s.Share != c[0] || s.File != c[1] || s.Off != int64(c[2]) || s.Len != int64(c[3]) || int(s.Byte) != c[4]):
				t.Errorf("%s: step %+v, want the write's own share, file, offset, length and pattern, a zero length included", text, s)
			}
		}
	}
}

// TestJournalSkippedStepsSurface holds a step the run deliberately did
// nothing for to its own answer: a fill below a settled removal answers
// skipped, where the write before it answers ok.
func TestJournalSkippedStepsSurface(t *testing.T) {
	target := journalTarget()
	env := &fuzz.Env{T: t, TempDir: t.TempDir(), Cleanup: t.Cleanup}
	w, err := target.NewReal(env)
	if err != nil {
		t.Fatal(err)
	}
	target.Link(env, w, target.NewModel())

	prog, err := fuzz.Parse(target, `write(share=0, file=0, off=0, len=8, pattern=0x41)
deallocate(share=0, file=0, off=0, len=8)
settle(share=0, file=0, pick=255)
fill(share=0, file=0, off=0, len=4, pick=0, pattern=0x42)`)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"ok", "ok", "ok", "skipped"} {
		got := target.Ops[prog[i].Op].Real(env, w, prog[i].Args)
		if got.String() != want {
			t.Fatalf("step %d (%s): answered %q, want %q", i, prog[i].Name, got, want)
		}
	}
}

// TestJournalRestartsPastTheCapAreSkipped holds the restart steps past
// maxRestartsPerInput to the answer skipped, where those within it answer ok.
func TestJournalRestartsPastTheCapAreSkipped(t *testing.T) {
	target := journalTarget()
	env := &fuzz.Env{T: t, TempDir: t.TempDir(), Cleanup: t.Cleanup}
	w, err := target.NewReal(env)
	if err != nil {
		t.Fatal(err)
	}
	target.Link(env, w, target.NewModel())

	prog, err := fuzz.Parse(target, "write(share=0, file=0, off=0, len=8, pattern=0x41)\n"+strings.Repeat("crash_reordered(seed=3)\n", maxRestartsPerInput+3))
	if err != nil {
		t.Fatal(err)
	}
	for i, st := range prog {
		want := "ok"
		if i > maxRestartsPerInput {
			want = "skipped"
		}
		if got := target.Ops[st.Op].Real(env, w, st.Args); got.String() != want {
			t.Fatalf("step %d (%s): answered %q, want %q", i, st.Name, got, want)
		}
	}
}

// TestJournalFaultSeedsFireTheirFaults holds the arms of the fault seeds to
// the faults they set: the sync after an arm in a window seed fails, the write
// after a tear's arm is torn, and an arm with nothing behind it is skipped.
func TestJournalFaultSeedsFireTheirFaults(t *testing.T) {
	target := journalTarget()
	cases := []struct {
		name, seed string
		want       map[int]string // the step's answer
	}{
		{"window", faultSeeds[0], map[int]string{3: "ok", 4: "ok sync failed", 6: "ok"}},
		{"window with no write", faultSeeds[1], map[int]string{0: "skipped"}},
		{"tear", faultSeeds[2], map[int]string{2: "ok", 3: "ok torn", 5: "ok"}},
		{"tear with no write", faultSeeds[4], map[int]string{0: "skipped"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := &fuzz.Env{T: t, TempDir: t.TempDir(), Cleanup: t.Cleanup}
			w, err := target.NewReal(env)
			if err != nil {
				t.Fatal(err)
			}
			target.Link(env, w, target.NewModel())
			prog, err := fuzz.Parse(target, c.seed)
			if err != nil {
				t.Fatal(err)
			}
			for i, st := range prog {
				got := target.Ops[st.Op].Real(env, w, st.Args).String()
				if want, ok := c.want[i]; ok && !strings.HasPrefix(got, want) {
					t.Errorf("step %d (%s) answered %q, want %q", i, st.Name, got, want)
				}
			}
		})
	}
}

// footprint is what a model target that holds a journal fixture answers to
// the invariants: the journal's own figures, its directory and the storage
// under them.
type footprint interface {
	Dir() string
	Footprint() (allocated, largest, perSegment int64, err error)
	Stats() journal.Stats
}

// boundedStorage holds the journal's storage to what the journal accounts for:
//
//   - the blocks the filesystem has allocated to the directory stay within the
//     segments UsedBytes counts at the segment cap, each rounded up to a block:
//     Stats guarantees UsedBytes at least the storage the segments allocate, and
//     counts the headroom and repack-reserve spares in it with every other
//     segment, which Segments and Spares leave out;
//   - no one file holds more blocks than one segment, so a segment or repack
//     output that grew past its cap is seen;
//   - the directory holds no more segment or spare files than the Segments
//     and AllSpares the journal's accounts name, so a single leaked file is
//     seen even when the allocated bytes stay inside the total bound.
//
// The two reads are bracketed, Stats then the directory then Stats, and the
// larger UsedBytes bounds: a file the directory walk saw was made before it
// (the later Stats counts it) or retired after it (the earlier Stats counts
// it). Stats is no consistent snapshot, so one read could not bound it.
//
// Provenance: RFC-derived. RFC 1 §3.7 states that UsedBytes is at least the
// storage the segments allocate and accounts every segment and spare at its
// cap, and RFC 28 §2.2 fixes a segment at its cap. The file count is the same
// ledger conservation rule: the segment and spare files the directory holds
// are the Segments and AllSpares the journal's accounts name.
//
// decision: the journal is open at every invariant, as the harness runs them
// after a step has ended, and a crash or reopen step either reopens before it
// ends or fails the step first; a closed journal's Stats would answer zeros,
// which the bound would report as a leak, not pass.
//
// ponytail: the walk of the directory runs after every step, not a sample. The
// seeds' programs ran 1.8% longer over the aggregate, with a walk of 119 to 126
// files per step. Sample on env.Step if a profile
// of a fuzz worker shows it.
//
// decision: the bound reads the blocks the filesystem allocated, as the
// fixture's Allocated does, so a filesystem that allocates past the end of a
// growing file speculatively, as XFS does, would exceed it with the journal
// whole. Switch to the file sizes when a nightly on such a filesystem trips it.
//
// Compare stays the oracle for content.
func boundedStorage(_ *fuzz.Env, w *world) error {
	fp, ok := w.tgt.(footprint)
	if !ok {
		return nil
	}

	if err := checkJournalFiles(fp); err != nil {
		return err
	}

	before := fp.Stats()
	used, largest, perSegment, err := fp.Footprint()
	if err != nil {
		// The platform does not read allocation.
		return nil
	}
	after := fp.Stats()

	accounted := max(before.UsedBytes, after.UsedBytes)
	segments := (accounted + journaltest.ModelSegmentCap - 1) / journaltest.ModelSegmentCap
	if bound := segments * perSegment; used > bound {
		return fmt.Errorf("the journal's directory holds %d bytes of storage, more than the %d bytes of its %d accounted segments of %d bytes: a segment file is left outside the journal's accounts",
			used, bound, segments, perSegment)
	}

	if largest > perSegment {
		return fmt.Errorf("a file of the journal's directory holds %d bytes of storage, more than a segment's %d: a segment grew past its cap", largest, perSegment)
	}

	return nil
}

// checkJournalFiles holds the directory's segment and spare file count to the
// files the journal's accounts name. The accounts are an upper bound only: a
// spare is accounted before its file is created and a segment's account falls
// only after its unlink, so a valid directory can hold fewer files than the
// accounts name for a moment, while an extra file is a leak. A count above
// both bracketed reads is retried to let a transient file from a background
// make or retire pass, and a persistent one is reported.
//
// decision: three bracketed attempts rather than looping until the check
// passes, so a persistent leak fails instead of spinning the invariant. The
// retry count is a fixed bound: a transient mismatch from a spare take or
// recycle between the separate atomic loads of Segments and AllSpares in one
// Stats read clears once the move lands, and a real leaked file stays above
// the accounts through all three attempts.
//
// decision: only an excess is checked, not a shortfall. A file missing while
// its account is still held is the legal order of a make or a retirement, and
// the count exists to catch a file outside the accounts; a lasting missing
// file surfaces in the journal's open or reads.
func checkJournalFiles(fp footprint) error {
	var have, want int
	for range 3 {
		before := fp.Stats()
		var err error
		have, err = countJournalFiles(fp.Dir())
		if err != nil {
			return fmt.Errorf("reading the journal's directory: %w", err)
		}
		after := fp.Stats()
		want = max(before.Segments+before.AllSpares, after.Segments+after.AllSpares)
		if have <= want {
			return nil
		}
	}

	return fmt.Errorf("the journal's directory holds %d segment and spare files, more than the %d its accounts name: a file is left outside the journal's accounts", have, want)
}

// countJournalFiles counts the regular files in dir that are not the journal's
// identity files or their temporary copies, as the allocated storage check
// counts them.
func countJournalFiles(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}

	n := 0
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		switch e.Name() {
		case format.FormatFileName, format.FormatTmpName, format.NodeIDFileName, format.NodeIDTmpName:
			continue
		}
		n++
	}
	return n, nil
}

// Provenance: RFC-derived. RFC 1 §3.8 gives each loss event a sequence number
// and says a poller sees every new event or knows how many it missed, and
// §3.7 says a Stats read marks no event served.
//
// lossesOnce holds the loss events the journal reports to one sequence of
// numbers, each once, and a second read to carry on the first. The run applies
// an event by its number and skips any it has applied, so an event reported
// twice, or reported again after it was served, is invisible to Compare.
//
// The read is Stats', which marks none served: Journal.Losses marks them
// served, and a journal that has served its events publishes fewer at an
// in-process reopen, a change the model does not describe. The two reads are
// not atomic: the journal's goroutines can fail a window between them, so the
// second may hold events the first did not, and the ring keeps a bounded number
// of the most recent, so the oldest of the first may have left it. The events of
// the first that the second still covers must be its leading ones, in order.
func lossesOnce(_ *fuzz.Env, w *world) error {
	fp, ok := w.tgt.(footprint)
	if !ok {
		return nil
	}

	first, second := fp.Stats().Losses, fp.Stats().Losses
	for i := 1; i < len(first); i++ {
		if first[i].SeqNum <= first[i-1].SeqNum {
			return fmt.Errorf("the loss events %d and %d of the journal's report carry sequence numbers %d then %d: each event is reported once, in order",
				i-1, i, first[i-1].SeqNum, first[i].SeqNum)
		}
	}

	if len(first) > 0 && len(second) == 0 {
		return fmt.Errorf("two reads of the journal's loss events answered %d then none: a read takes none away", len(first))
	}
	if len(second) > 0 {
		kept := first
		for len(kept) > 0 && kept[0].SeqNum < second[0].SeqNum {
			kept = kept[1:]
		}
		if len(kept) > len(second) || !slices.EqualFunc(kept, second[:len(kept)], func(a, b journal.LossEvent) bool { return a.SeqNum == b.SeqNum }) {
			return fmt.Errorf("two reads of the journal's loss events answered %d then %d events, the second not carrying on the first: a read takes none away", len(first), len(second))
		}
	}

	return nil
}
