package offload_test

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/assembler"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// planning records every plan c's pass would take to Intent.
func planning(c *carving) *[]carver.BlockPlan {
	var plans []carver.BlockPlan
	offload.OnPlanned(&c.p, func(pl carver.BlockPlan) error {
		plans = append(plans, pl)
		return nil
	})
	return &plans
}

// refs is every ref of plans, in plan order.
func refs(plans []carver.BlockPlan) []carver.ChunkInfo {
	var out []carver.ChunkInfo
	for _, pl := range plans {
		out = append(out, pl.Refs...)
	}
	return out
}

// RFC 8 §6.5's V1, E7: every chunk a pass cuts rides in exactly one plan, an
// all-zero chunk as a zero ref that no plan carries, every other carried by
// the plan that references it. A plan dropped, a zero chunk carried or a
// ref its plan does not carry fails a check.
func TestAssembleCarriesEveryChunkButZeros(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	// Zeros hold no boundary, so Cut cuts the middle stretch at Max: chunks
	// of zeros between chunks of random bytes.
	const head, zeros, tail = 1<<20 + 5, 3 * maxChunk, 1<<20 + 7
	content := random(11, head+zeros+tail)
	clear(content[head : head+zeros])
	write(t, f, id, 0, content)

	c := newCarving(t, f, 0, id)
	plans := planning(c)
	f.Clock.Advance(maxAge)
	c.run(t)

	if !slices.ContainsFunc(c.chunks, func(ch carver.ChunkInfo) bool { return ch.Zero }) {
		t.Fatalf("no all-zero chunk among %v: the row needs one", extents(c.chunks))
	}
	if got := refs(*plans); !slices.Equal(got, c.chunks) {
		t.Fatalf("the plans' refs %v, want every chunk cut once, in order, %v", extents(got), extents(c.chunks))
	}
	for i, pl := range *plans {
		for _, ch := range pl.Carried {
			if ch.Zero {
				t.Errorf("plan %d carries all-zero chunk [%d, +%d), want it a zero ref alone", i, ch.Offset, ch.Length)
			}
		}
		for _, r := range pl.Refs {
			carried := slices.ContainsFunc(pl.Carried, func(ch carver.ChunkInfo) bool { return ch.Hash == r.Hash })
			if !r.Zero && !carried {
				t.Errorf("plan %d references chunk [%d, +%d) it does not carry", i, r.Offset, r.Length)
			}
		}
	}
}

// RFC 2 §5.3: one fold serves the pass, so two small files share a block,
// and each file's chunks stay contiguous in every plan. A fold per file
// would put no two files in one plan; chunks handed on out of file order
// would split a file's run.
func TestAssembleKeepsEachFilesChunksContiguous(t *testing.T) {
	f := enginetest.New(t)
	var ids []entity.FileID
	for i, name := range []string{"a", "b", "c"} {
		_, id := f.File(name)
		write(t, f, id, 0, random(uint64(20+i), 600<<10))
		ids = append(ids, id)
	}
	c := newCarving(t, f, 0, ids...)
	plans := planning(c)
	f.Clock.Advance(maxAge)
	c.run(t)

	shared := false
	for i, pl := range *plans {
		var seen []entity.FileID
		for k, r := range pl.Refs {
			if k > 0 && pl.Refs[k-1].File == r.File {
				continue
			}
			if slices.Contains(seen, r.File) {
				t.Errorf("plan %d returns to file %s after another: its chunks %v are not contiguous", i, r.File, extents(pl.Refs))
			}
			seen = append(seen, r.File)
		}
		shared = shared || len(seen) > 1
	}
	if !shared {
		t.Errorf("no plan of %d holds two files, want small files sharing a block under one fold", len(*plans))
	}
	if got := refs(*plans); !slices.Equal(got, c.chunks) {
		t.Errorf("the plans' refs %v, want every chunk cut, %v", extents(got), extents(c.chunks))
	}
}

// RFC 2 §5.1, §5.4: a short last plan whose oldest chunk is younger than the
// maximum age is held, so nothing of it reaches Intent and nothing is
// reported; once its oldest chunk reaches the age, the same content is
// planned. A held plan taken on, or one never let go, fails a check.
func TestAssembleHoldsAShortYoungBlock(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	// Two stretches under the block target: the hole makes the first's end
	// real, so the young pass cuts it whole; the second's tail waits.
	const size, gap, more = 700 << 10, 100 << 10, 4 << 10
	content := random(30, size+gap+more)
	write(t, f, id, 0, content[:size])
	write(t, f, id, size+gap, content[size+gap:])

	c := newCarving(t, f, 0, id)
	plans := planning(c)
	c.run(t)
	if len(c.chunks) == 0 {
		t.Fatalf("the young pass cut nothing: the row needs a short plan to hold")
	}
	if len(*plans) != 0 {
		t.Errorf("a young short block reached Intent as %d plans, want it held", len(*plans))
	}
	// Nothing reports before Commit; this holds the row once a pass does.
	if got := f.Offloaded(id); len(got) != 0 {
		t.Errorf("offloaded %v after a held block, want every extent still dirty", got)
	}

	c = newCarving(t, f, 0, id)
	plans = planning(c)
	f.Clock.Advance(maxAge)
	c.run(t)
	if len(*plans) != 1 {
		t.Fatalf("%d plans once the block aged, want the short block planned", len(*plans))
	}
	pl := (*plans)[0]
	tile(t, in(pl.Carried, 0, size), c.p.Settings, content, 0, size)
	tile(t, in(pl.Carried, size+gap, size+gap+more), c.p.Settings, content, size+gap, size+gap+more)
}

// pastK multiplies the fold's key budget far past K at its floor, so the
// fold plans whole blocks whatever their keys.
const pastK = 1000

// faultyFold is the real carver over a fold that plans past the key budget
// it is given, as a fold or a carve with a bug would.
type faultyFold struct{ cutter }

func (f faultyFold) NewFold(c carver.AssemblerConfig) (offload.Fold, error) {
	c.KeyBudget *= pastK
	return f.cutter.NewFold(c)
}

// RFC 6 §5.2, RFC 8 E40: a plan whose recomputed keys pass K is refused
// before Intent, with its count, so no put is built for it, and its file is
// Retry with the refusal. At K's floor a block of several chunks cannot fit
// one commit; a fold that plans one anyway is caught here.
func TestAssembleRefusesAPlanOverK(t *testing.T) {
	f := enginetest.NewWithSmallBatches(t, enginetest.FloorEntries)
	_, id := f.File("a")
	write(t, f, id, 0, random(40, carver.MinBlockTarget+9))

	c := newCarving(t, f, 0, id)
	c.d.Carver = faultyFold{}
	plans := planning(c)
	f.Clock.Advance(maxAge)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || rs[0].Err == nil || !strings.Contains(rs[0].Err.Error(), "keys, over K") {
		t.Fatalf("results %v, want the file Retry with the over-K refusal naming its key count", rs)
	}
	// A plan of one chunk fits K at its floor and may be handed on; none
	// over K may. The recount holds for this row's one file of no zeros:
	// its keys once, and the block's.
	b := c.d.Store.Budget()
	for i, pl := range *plans {
		n := b.File + b.Block
		for _, r := range pl.Refs {
			n += r.Keys
		}
		if n > b.K {
			t.Errorf("plan %d of %d refs commits %d keys, over K %d, and reached Intent", i, len(pl.Refs), n, b.K)
		}
	}
}

// A fold the carver refuses to build ends the pass before any chunk is cut,
// each file Retry with the refusal.
func TestAssembleEndsThePassOnARefusedFold(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	write(t, f, id, 0, random(50, 4096))

	c := newCarving(t, f, 0, id)
	c.p.BlockTarget = carver.MinBlockTarget - 1
	rs := offload.Run(t.Context(), c.d, c.p)
	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, carver.ErrInvalidSettings) {
		t.Fatalf("results %v, want the file Retry with the fold's refusal", rs)
	}
	if len(c.chunks) != 0 {
		t.Errorf("cut %d chunks under a refused fold, want none", len(c.chunks))
	}
}

// slowCutter is the real carver whose every Cut first takes cutTime on the
// test clock.
type slowCutter struct {
	cutter
	clock *sim.TestClock
}

// cutTime is how long each Cut of a slowCutter takes.
const cutTime = time.Millisecond

func (s slowCutter) Cut(r io.Reader, base int64, set carver.Settings, buf []byte, realEnd bool, emit func(carver.Chunk, []byte) error) (int64, error) {
	s.clock.Advance(cutTime)
	return s.cutter.Cut(r, base, set, buf, realEnd, emit)
}

// RFC 2 §2.3: carver_duration_seconds times Cut, not the fold and what
// follows it inside emit. Each Cut takes cutTime and each plan handed on a
// second, so the sum is cutTime a stretch; timing emit with Cut counts the
// seconds, and timing nothing counts zero.
func TestAssembleTimeIsNotCarveTime(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	write(t, f, id, 0, random(60, 3<<20))

	c := newCarving(t, f, 0, id)
	c.d.Carver = slowCutter{clock: f.Clock}
	plans := 0
	offload.OnPlanned(&c.p, func(carver.BlockPlan) error {
		plans++
		f.Clock.Advance(time.Second)
		return nil
	})
	c.p.Files[0].Oldest = f.Clock.Now().Add(-maxAge)
	c.run(t)
	if plans < 2 {
		t.Fatalf("%d plans handed on inside Cut, want at least 2", plans)
	}
	st := c.carver()
	if st.Stretches == 0 {
		t.Fatalf("no Cut counted, want the pass's stretches cut")
	}
	if want := time.Duration(st.Stretches) * cutTime; st.Duration != want {
		t.Errorf("carver_duration_seconds sum %v, want %v for %d Cuts: %d seconds were spent handing plans on", st.Duration, want, st.Stretches, plans)
	}
}

// RFC 2 P4: the pipeline folds under the block format's count cap, the most
// the assembler takes. A cap above it would refuse every fold; one below it
// would fill blocks short.
func TestAssembleFoldsUnderTheFormatsCap(t *testing.T) {
	cfg := carver.AssemblerConfig{BlockTarget: carver.MinBlockTarget, MaxChunks: offload.MaxBlockChunks, KeyBudget: 1}
	if _, err := assembler.New(cfg); err != nil {
		t.Errorf("assembler refuses the pipeline's cap %d: %v", offload.MaxBlockChunks, err)
	}
	cfg.MaxChunks++
	if _, err := assembler.New(cfg); err == nil {
		t.Errorf("assembler takes a cap of %d, want the pipeline's %d its most", cfg.MaxChunks, offload.MaxBlockChunks)
	}
}

// RFC 6 §5.2, RFC 8 §6.3 O5, O6: a refusal is its plan's files' alone, and
// the plans after it go on. The first file, listed first, passes the block
// target, so its block of several chunks closes before the second file's
// and passes K; the second is one chunk of Max bytes, which fills a block by
// itself, fits K, and is planned and put after the refusal, a block at the
// store for each plan handed on. Nothing commits yet, so the second file ends Retry with no
// error. A refusal handed to every file of the pass fails the second file's
// check; one that stops the plans after it fails the plan check; a put built
// for the refused plan fails the store's.
func TestAssembleRefusesOnlyThePlansFiles(t *testing.T) {
	f := enginetest.NewWithSmallBatches(t, enginetest.FloorEntries)
	_, fits := f.File("fits")
	_, over := f.File("over")
	write(t, f, fits, 0, slices.Repeat([]byte{1}, maxChunk))
	write(t, f, over, 0, random(41, carver.MinBlockTarget+9))

	c := newCarving(t, f, 0, over, fits)
	c.d.Carver = faultyFold{}
	plans := planning(c)
	f.Clock.Advance(maxAge)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 2 {
		t.Fatalf("%d results, want one per file, 2", len(rs))
	}
	n := len(*plans)
	if n == 0 {
		t.Fatalf("no plan handed on, want the fitting file's after the refusal")
	}
	if pl := (*plans)[n-1]; len(pl.Refs) != 1 || pl.Refs[0].File != fits {
		t.Fatalf("the last plan handed on holds refs %v, want the fitting file %v's one chunk", pl.Refs, fits)
	}
	if rs[0].Outcome != workqueue.Retry || rs[0].Err == nil || !strings.Contains(rs[0].Err.Error(), "keys, over K") {
		t.Errorf("the file whose plans pass K: %v, %v; want Retry with the over-K refusal", rs[0].Outcome, rs[0].Err)
	}
	if rs[1].Outcome != workqueue.Retry || rs[1].Err != nil {
		t.Errorf("the file whose plan fits K: %v, %v; want Retry with no refusal", rs[1].Outcome, rs[1].Err)
	}
	carrying := 0
	for _, pl := range *plans {
		carrying += int(count(len(pl.Carried) > 0))
	}
	if got := objects(t, c.puts.Remote); len(got) != carrying {
		t.Errorf("the store holds %d blocks, want one per plan handed on, %d, and none for a refused plan", len(got), carrying)
	}
}
