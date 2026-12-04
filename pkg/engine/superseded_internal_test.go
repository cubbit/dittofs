package engine

import (
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// supersededByDefinition is ops[i]'s superseded runs as their definition
// gives them: ops[i].over united with its overlap with every earlier write
// still pending, merged.
func supersededByDefinition(ops []pendingOp, i int) []entity.Extent {
	x := entity.Extent{Offset: ops[i].extent.Off, Length: ops[i].extent.Len}
	runs := slices.Clone(ops[i].over)
	for _, op := range ops[:i] {
		if op.kind != opWrite || op.dropped {
			continue
		}
		runs = append(runs, x.Intersect(entity.Extent{Offset: op.extent.Off, Length: op.extent.Len}))
	}
	return entity.MergeExtents(runs)
}

// A walk of an entry gives each operation the runs its definition does: for
// writes that overlap, touch, nest and miss each other, dropped writes, a
// grow and a truncate among them, and a replay's own runs.
func TestEachOperationSupersedesWhatItsDefinitionSays(t *testing.T) {
	const (
		trials  = 200
		maxOps  = 40
		maxOff  = 64 // small offsets and lengths, so writes overlap and touch often
		maxLen  = 16
		oneIn   = 8 // how rarely an operation is dropped, a truncate, or carries a replay's runs
		seedLow = 7380
	)
	rng := rand.New(rand.NewPCG(seedLow, 0))
	for trial := range trials {
		ops := make([]pendingOp, 1+rng.IntN(maxOps))
		for i := range ops {
			op := pendingOp{kind: opWrite, extent: journal.Extent{Off: rng.Int64N(maxOff), Len: rng.Int64N(maxLen)}}
			switch rng.IntN(oneIn) {
			case 0:
				op.dropped = true
			case 1:
				op.kind, op.grow, op.extent.Len = opTruncate, rng.IntN(2) == 0, 0
			case 2:
				op.over = []entity.Extent{{Offset: op.extent.Off, Length: max(1, op.extent.Len/2)}}
			}
			ops[i] = op
		}
		var w earlier
		for i, op := range ops {
			got, want := w.over(op), supersededByDefinition(ops, i)
			if !slices.Equal(got, want) {
				t.Fatalf("trial %d, op %d of %+v: superseded runs %v, want %v", trial, i, ops, got, want)
			}
		}
	}
}

// overwriteBytesPerOp is the bytes a group commit's read of an entry holding
// n claimed overwrites of one page allocates, per operation.
func overwriteBytesPerOp(n int) float64 {
	const page = 4 << 10
	fe := &fileEntry{ops: make([]pendingOp, n)}
	for i := range fe.ops {
		fe.ops[i] = pendingOp{kind: opWrite, extent: journal.Extent{Len: page}, claimed: true}
	}
	e := &Engine{files: newFiles(nil)}
	c := captured{b: &binding{}, f: entity.NewFileID(), fe: fe}
	// One goroutine, as testing.AllocsPerRun counts, so the figure is the
	// read's own.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_ = e.pending(c)
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / float64(n)
}

// A group commit's read of a file's pending overwrites allocates as much per
// operation for a long run of them as for a short one: each write's
// superseded runs come from the union of the writes before it, not from a
// pass over each of them, so an entry that gathered many overwrites of one
// page between batches commits in time and memory linear in them.
func TestPendingOverwritesAllocateAlikePerOperationAtAnyCount(t *testing.T) {
	if testing.Short() {
		t.Skip("reads an entry of tens of thousands of operations")
	}
	const (
		short = 2_000
		long  = 10 * short
		// allowance is how many more bytes per operation the long run may
		// allocate: each operation's own allocations, its superseded run and
		// its share of the batch's slice, are the same at both counts, so
		// this is the union's occasional growth and the runtime's noise.
		allowance = 64
	)
	s, l := overwriteBytesPerOp(short), overwriteBytesPerOp(long)
	if l > s+allowance {
		t.Errorf("a read of %d pending overwrites allocates %.0f bytes per operation, %d of them %.0f: want within %d",
			long, l, short, s, allowance)
	}
}
