package model

import (
	"math"
	"math/rand/v2"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// weights is how often Generate draws each operation, out of their sum.
// Writes dominate, as they do a journal's load; reads are frequent because a
// fill is made as of the change version the last read reported.
var weights = [...]int{
	OpWrite: 30, OpSync: 8, OpRead: 10, OpFill: 6, OpStaleFill: 3, OpOffload: 8, OpRelease: 6,
	OpTruncate: 3, OpDeallocate: 3, OpClone: 1, OpDelete: 1, OpSettle: 3, OpRepack: 2, OpCrash: 3, OpReopen: 1, OpForget: 2,
	OpReserve: 1, OpReservationWrite: 1, OpReservationClose: 1,
	OpDraw: 1, OpSetVersionLimit: 1, OpMarksRecorded: 1,
	OpSince: 1, OpExtents: 1, OpFiles: 1, OpDirtyFiles: 1,
	OpFailWindow: 2, OpTornWrite: 2, OpAdvance: 2,
	OpDropOlder: 2, OpReconciled: 1,
}

// recordHeader is the size of a record's header on disk. A torn crash cuts
// the last unsynced write anywhere in its header, its write's 8-byte mtime or
// the first of its usually short payload, so the tear lands in each.
const recordHeader = format.RecordHeaderSize

// DefaultSeed and DefaultSteps are the sequence the model-based test draws
// when no seed is given.
//
// ponytail: one sequence of 200 steps per run, comparing every file after
// every step, which keeps the run within a few seconds. Many seeds and longer
// sequences belong in the tiers that run for longer; raise DefaultSteps only
// if a failure needs a longer sequence to show and no corpus file holds it.
const (
	DefaultSeed  = 1
	DefaultSteps = 200
)

// DataPathOps is the operation set a data-path sequence draws from: every
// call the caller of a share's handle drives itself, and none the offload
// machinery, a repack or a restart does. Its fills carry their own bytes, so
// no offload needs to report content first.
var DataPathOps = []Op{OpWrite, OpRead, OpFill, OpStaleFill, OpTruncate, OpDeallocate, OpDelete, OpSettle}

// RepackOps is the operation set a repack sequence draws from: the data
// path's calls, a repack pass among them, and the restarts around both — no
// offload and no release, whose machinery the caller drives and these
// sequences do not model. A crash sits among the draws beside the pass so
// the comparison also checks what a reopen rebuilds from a pass's copies.
var RepackOps = []Op{OpWrite, OpSync, OpRead, OpFill, OpStaleFill, OpTruncate, OpDeallocate, OpDelete, OpSettle, OpRepack, OpCrash, OpReopen}

// ForgetOps is RepackOps with a forget of a share's tag among the draws, so a
// sequence also checks that a repack and a reopen never bring back what a
// forget dropped.
var ForgetOps = append(slices.Clone(RepackOps), OpForget)

// Generate draws n steps from seed. The same seed draws the same steps.
//
// Extents are mostly small and near the start of the file, so writes overlap
// and split one another, and now and then far out, close to the largest
// offset. A write or a deallocate is now and then zero-length, and one
// truncate in four is to zero. One call in
// ten goes through the share that does not have the file.
func Generate(seed uint64, n int) []Step { return generate(seed, n, &weights) }

// GenerateWithin draws n steps from seed, from the operations ops names only:
// the weights of Generate restricted to them and renormalised over their
// sum. The same seed and the same ops draw the same steps. A seed does not
// draw over ops what Generate draws with it: the two draw from different
// totals. ops must name only operations the weights table weighs, and at
// least one.
func GenerateWithin(seed uint64, n int, ops []Op) []Step {
	var ws [opEnd]int
	for _, op := range ops {
		ws[op] = weights[op]
	}
	return generate(seed, n, &ws)
}

// generate is the drawing loop Generate and GenerateWithin share: ws is the
// weight per operation, zero for the ones no sequence draws.
func generate(seed uint64, n int, ws *[opEnd]int) []Step {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	total := 0
	for _, w := range ws {
		total += w
	}
	steps := make([]Step, n)
	for i := range steps {
		s := Step{File: r.IntN(numFiles), Byte: byte(r.Uint32()), Pick: byte(r.Uint32())}
		s.Share = s.File % numShares
		if r.IntN(10) == 0 {
			s.Share = 1 - s.Share
		}
		for w := r.IntN(total); ; s.Op++ {
			if w < ws[s.Op] {
				break
			}
			w -= ws[s.Op]
		}
		s.Off, s.Len = extentFor(r)
		if (s.Op == OpWrite || s.Op == OpDeallocate || s.Op == OpClone || s.Op == OpReservationWrite) && r.IntN(50) == 0 {
			s.Len = 0 // a zero-length call, which the journal may refuse
		}
		if s.Op == OpReserve {
			// The asks and write counts the fuzz target draws too: 64 bytes
			// cover no write, 1 KiB several.
			s.Off, s.Len = [...]int64{64, 256, 1024}[r.IntN(3)], [...]int64{1, 2, 4}[r.IntN(3)]
		}
		if s.Op == OpTruncate && r.IntN(4) == 0 {
			s.Off = 0 // a truncate to zero, after which the file is written again
		}
		if s.Op == OpCrash {
			k, _ := s.crash()
			arg := uint64(r.Int64N(recordHeader + 8 + 64)) // the bytes a torn write keeps
			if k == CrashReordered {
				arg = uint64(r.Int64N(math.MaxInt64)) // the seed of the reordering
			}
			c := CrashStep(k, arg)
			s.Pick, s.Off, s.Len = c.Pick, c.Off, 0
		}
		if s.Op == OpTornWrite {
			// The bytes a torn write keeps: from its first to the first of its
			// usually short payload, as a torn crash draws them.
			s.Off, s.Len = 1+r.Int64N(recordHeader+8+64), 0
		}
		if s.Op == OpAdvance {
			s.Off, s.Len = [...]int64{1, 2, 4}[r.IntN(3)], 0 // the sync bounds the clock moves
		}
		steps[i] = s
	}
	return steps
}

// extentFor draws an extent: mostly within the first 256 bytes and up to 64
// long, sometimes up to 1 KiB long, rarely at the end of the largest file.
func extentFor(r *rand.Rand) (off, n int64) {
	switch x := r.IntN(100); {
	case x < 2:
		n = 1 + r.Int64N(64)
		return math.MaxInt64 - 64 - n, n
	case x < 10:
		return r.Int64N(4096), 1 + r.Int64N(1024)
	default:
		return r.Int64N(256), 1 + r.Int64N(64)
	}
}
