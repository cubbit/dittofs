package journal_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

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
}

func newWorld(env *fuzz.Env) (*world, error) {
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
	jShare   = fuzz.Enum("share", 0, 1)
	jFile    = fuzz.Enum("file", 0, 1, 2, 3)
	jOff     = fuzz.Choice("off", 0, 1, 2047, 2048, 4095, 4096, 6143, 8191, 8192, 16384)
	jLen     = fuzz.Choice("len", 0, 1, 2, 512, 1024, 2048, 2049)
	jPattern = fuzz.Pattern("pattern")
	jPick    = fuzz.Choice("pick", 0, 1, 2, 3, 7, 31, 63, 127, 128, 255)
	jBytes   = fuzz.Enum("bytes", 1, 8, 64, 1024)
	jSeed    = fuzz.Enum("seed", 1, 2, 3, 7, 11, 127)
)

var jParams = map[string]fuzz.Param{
	"share": jShare, "file": jFile, "off": jOff, "len": jLen, "pattern": jPattern, "pick": jPick,
	"bytes": jBytes, "seed": jSeed,
}

// jop is one operation of the table: the model step it maps to, built from
// its arguments so that the model accepts it.
type jop struct {
	name   string
	weight int
	params string // the parameter names, in order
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
	{"write", 8, "share file off len pattern", func(a fuzz.Args) model.Step {
		s := place(model.OpWrite, a)
		// A zero-length write is legal and the model decides it.
		s.Off, s.Len, s.Byte = int64(a.Int("off")), int64(a.Int("len")), byte(a.Int("pattern"))

		return s
	}},
	{"read", 6, "share file off len", func(a fuzz.Args) model.Step {
		return ranged(model.OpRead, a)
	}},
	{"sync", 4, "share file", func(a fuzz.Args) model.Step {
		return place(model.OpSync, a)
	}},
	{"fill", 3, "share file off len pick", func(a fuzz.Args) model.Step {
		return pickFill(model.OpFill, a)
	}},
	{"stale_fill", 1, "share file off len pick", func(a fuzz.Args) model.Step {
		return pickFill(model.OpStaleFill, a)
	}},
	{"truncate", 2, "share file off", func(a fuzz.Args) model.Step {
		s := place(model.OpTruncate, a)
		s.Off = int64(a.Int("off"))

		return s
	}},
	{"deallocate", 2, "share file off len", func(a fuzz.Args) model.Step {
		return ranged(model.OpDeallocate, a)
	}},
	{"delete", 1, "share file", func(a fuzz.Args) model.Step {
		return place(model.OpDelete, a)
	}},
	{"settle", 2, "share file pick", func(a fuzz.Args) model.Step {
		s := place(model.OpSettle, a)
		s.Pick = uint8(a.Int("pick"))

		return s
	}},
	{"repack", 1, "", func(fuzz.Args) model.Step { return model.Step{Op: model.OpRepack} }},
	{"forget", 1, "share", func(a fuzz.Args) model.Step {
		return model.Step{Op: model.OpForget, Share: a.Int("share")}
	}},
	{"reopen", 1, "", func(fuzz.Args) model.Step { return model.Step{Op: model.OpReopen} }},
	// The run syncs before a crash, and a torn or reordered one the seam
	// refuses for want of an unsynced write becomes the plain crash.
	{"crash", 1, "", func(fuzz.Args) model.Step { return model.CrashStep(model.CrashLost, 0) }},
	{"crash_torn", 1, "bytes", func(a fuzz.Args) model.Step {
		return model.CrashStep(model.CrashTorn, uint64(a.Int("bytes")))
	}},
	{"crash_reordered", 1, "seed", func(a fuzz.Args) model.Step {
		return model.CrashStep(model.CrashReordered, uint64(a.Int("seed")))
	}},
}

// pickFill is a self-fed fill: its bytes come from the pick, and the run
// chooses the version it is offered at from the same pick.
func pickFill(op model.Op, a fuzz.Args) model.Step {
	s := ranged(op, a)
	s.Pick = uint8(a.Int("pick"))
	s.Byte = s.Pick

	return s
}

func paramsOf(o jop) []fuzz.Param {
	var ps []fuzz.Param
	for _, n := range strings.Fields(o.params) {
		ps = append(ps, jParams[n])
	}

	return ps
}

// decision: no op advances the injected clock, so SyncBound never fires and
// the journal makes data durable only through an explicit sync op; a program
// that never syncs shows a crash nothing to keep.
func journalTarget() fuzz.Target[*world, *model.Model] {
	ops := make([]fuzz.Op[*world, *model.Model], len(jops))
	for i, o := range jops {
		ops[i] = fuzz.Op[*world, *model.Model]{
			Name:   o.name,
			Weight: o.weight,
			Params: paramsOf(o),
			Real: func(_ *fuzz.Env, w *world, a fuzz.Args) fuzz.Result {
				if err := w.run.Step(o.build(a)); err != nil {
					return jResult{false, err.Error()}
				}

				return jResult{true, "ok"}
			},
			Model: modelOk,
		}
	}

	return fuzz.Target[*world, *model.Model]{
		Name:     "journal",
		Ops:      ops,
		NewReal:  newWorld,
		NewModel: func() *model.Model { return model.New() },
		Link: func(_ *fuzz.Env, w *world, m *model.Model) {
			w.run = model.StartRun(w.ctx, w.tgt, m, true)
		},
		Compare: func(_ fuzz.Step, _ fuzz.Result, w *world, _ *model.Model) error {
			return w.run.Compare()
		},
		Key:      func(m *model.Model) string { return fmt.Sprint(m) },
		MaxSteps: 64,
	}
}

// journalSeeds are the programs every plain go test runs.
var journalSeeds = []string{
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
stale_fill(share=0, file=2, off=1, len=2, pick=128)
sync(share=1, file=1)
write(share=0, file=1, off=1, len=512, pattern=0x92)
deallocate(share=1, file=1, off=1, len=2)
deallocate(share=1, file=1, off=1, len=512)
stale_fill(share=1, file=0, off=0, len=2, pick=63)
write(share=0, file=2, off=0, len=512, pattern=0xe9)
truncate(share=1, file=3, off=0)
settle(share=0, file=2, pick=255)
stale_fill(share=0, file=2, off=0, len=512, pick=63)
write(share=1, file=1, off=1, len=512, pattern=0x93)
fill(share=0, file=2, off=0, len=512, pick=128)
read(share=0, file=0, off=1, len=2)
read(share=0, file=2, off=1, len=2)
read(share=0, file=0, off=1, len=2)
write(share=1, file=1, off=0, len=512, pattern=0x5d)
read(share=0, file=0, off=2047, len=512)
write(share=1, file=1, off=1, len=2, pattern=0x79)
read(share=0, file=0, off=0, len=2)
stale_fill(share=0, file=0, off=1, len=2, pick=255)
write(share=1, file=1, off=1, len=512, pattern=0x77)
settle(share=0, file=0, pick=128)
write(share=0, file=2, off=1, len=2, pattern=0x5d)
write(share=0, file=2, off=1, len=512, pattern=0xe2)
stale_fill(share=1, file=3, off=0, len=512, pick=31)
read(share=1, file=1, off=0, len=2)
fill(share=1, file=3, off=0, len=512, pick=128)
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
fill(share=0, file=0, off=1, len=2, pick=1)
fill(share=0, file=3, off=0, len=512, pick=127)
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
}

// FuzzJournal runs random programs of journal calls against the model. To
// fuzz locally:
//
//	TMPDIR=/dev/shm go test -run '^$' -fuzz '^FuzzJournal$' -fuzzminimizetime=0 ./pkg/journal/
//
// -fuzzminimizetime=0 turns off the fuzzer's minimization: the harness shrinks
// a failing program itself.
func FuzzJournal(f *testing.F) {
	target := journalTarget()
	for _, s := range journalSeeds {
		f.Add(fuzz.Seed(target, s))
	}

	fuzz.Fuzz(f, target)
}

// TestJournalSeedsRunTheSameTwice holds every seed to the same trace in two
// runs.
func TestJournalSeedsRunTheSameTwice(t *testing.T) {
	target := journalTarget()
	for _, s := range journalSeeds {
		fuzz.Deterministic(t, target, fuzz.Seed(target, s))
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
		"deallocate": model.OpDeallocate, "delete": model.OpDelete, "settle": model.OpSettle,
		"repack": model.OpRepack, "forget": model.OpForget, "reopen": model.OpReopen,
		"crash": model.OpCrash, "crash_torn": model.OpCrash, "crash_reordered": model.OpCrash,
	}
	domains := map[string][]int{
		"share": {0, 1}, "file": {0, 1, 2, 3},
		"off":     {0, 1, 2047, 2048, 4095, 4096, 6143, 8191, 8192, 16384},
		"len":     {0, 1, 2, 512, 1024, 2048, 2049},
		"pattern": {0, 1, 255}, "pick": {0, 1, 2, 3, 7, 31, 63, 127, 128, 255},
		"bytes": {1, 8, 64, 1024}, "seed": {1, 2, 3, 7, 11, 127},
	}
	lenOne := []string{"read", "fill", "stale_fill", "deallocate"}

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
				if names[i] == "pattern" {
					parts[i] = fmt.Sprintf("%s=0x%02x", names[i], v)
				} else {
					parts[i] = fmt.Sprintf("%s=%d", names[i], v)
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
			case s.Share < 0 || s.Share > 1 || s.File < 0 || s.File > 3:
				t.Errorf("%s: share %d file %d, want share 0 or 1, file 0 to 3", text, s.Share, s.File)
			case s.Off < 0 || s.Len < 0:
				t.Errorf("%s: off %d len %d, want neither negative", text, s.Off, s.Len)
			case slices.Contains(lenOne, o.name) && s.Len < 1:
				t.Errorf("%s: len %d, want at least 1", text, s.Len)
			}
		}
	}
}
