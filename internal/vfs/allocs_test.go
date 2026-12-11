package vfs

import (
	"math"
	"runtime"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The payload sizes the gate compares: one page, and the largest call an
// NFS or SMB adapter makes.
const (
	allocsSmall = 4 << 10
	allocsLarge = 1 << 20
)

// allocsRuns is how many calls each figure averages, and allocsRounds how
// many figures the fewest is taken from.
const (
	allocsRuns   = 100
	allocsRounds = 5
)

// allocsBytesAllowance is how many more bytes per call a large payload's
// Write or Read may allocate than a small one's: what the call's own
// allocations vary by, a few hundred bytes, and a quarter of the smallest
// payload, so that even a copy of one page shows.
const allocsBytesAllowance = 1 << 10

// decision: the data path allocates nothing that grows with the payload:
// Read fills the caller's buffer and Write takes the caller's, so a 1 MiB
// call allocates as many objects as a 4 KiB one, within half an object a
// call, and bytes within allocsBytesAllowance of it. The half is the noise
// of a call whose count is not a whole number on average, as one whose slices
// grow now and then; one more object every call is a whole one. Every call also admits its caller and reads
// the store, which allocate per call, so the gate compares the two sizes
// rather than asking for zero; the per-operation benchmarks report the
// absolute figures. The calls go through Timed, as the node's adapters make
// them, and a small call through it allocates as many objects as one made on
// the filesystem directly, within the same half, so recording vfs_op_seconds
// allocates nothing. It runs over contenttest.Memory, which overwrites a
// range it holds in place, so the allocations measured are the service's.
// Withdraw this reading if RFC 17 §8's data-path bound is amended otherwise.
func TestAllocsOfThePayloadPath(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates on every call")
	}
	if testing.Short() {
		t.Skip("counts allocations over hundreds of calls")
	}
	s := newAttrs(t)
	ctx := t.Context()
	alice := proven(s.alice.Principal, inLab)

	h := s.file(t, "f", s.alice.Principal, 0o600)
	ref := vfs.Anonymous(h)
	p := make([]byte, allocsLarge)
	for i := range p {
		p[i] = byte(i) | 1
	}
	// The file is written whole first, so every measured write overwrites a
	// range it holds in place; both sizes are measured on the one file, so
	// nothing but the payload differs between them.
	if _, err := s.Write(ctx, alice, ref, 0, p, vfs.Unstable); err != nil {
		t.Fatalf("Write of %d bytes: %v", allocsLarge, err)
	}
	attr, err := s.GetAttr(ctx, alice, h)
	s.must(t, err)
	// Each round starts with no write pending: Memory keeps every staged
	// write until it is committed, and what a call costs grows with them.
	land := func() { s.must(t, s.content.CommitExistence(ctx, s.fs.Share.ID, attr.ID)) }
	measure := func(svc vfs.Service, size int) (write, read allocs) {
		buf := make([]byte, size)
		write = allocsOf(t, land, func() {
			if res, err := svc.Write(ctx, alice, ref, 0, p[:size], vfs.Unstable); err != nil || res.N != size {
				t.Fatalf("Write of %d bytes: %d written, %v", size, res.N, err)
			}
		})
		read = allocsOf(t, land, func() {
			if n, _, err := svc.Read(ctx, alice, ref, 0, buf); err != nil || n != size {
				t.Fatalf("Read of %d bytes: %d read, %v", size, n, err)
			}
		})
		return write, read
	}
	timed := s.Timed()
	sw, sr := measure(timed, allocsSmall)
	lw, lr := measure(timed, allocsLarge)
	uw, ur := measure(s.Filesystem, allocsSmall)
	for _, c := range []struct {
		op             string
		timed, untimed allocs
	}{{"Write", sw, uw}, {"Read", sr, ur}} {
		if c.timed.objects > c.untimed.objects+allocsRuns/2 {
			t.Errorf("%s: %.2f objects a call through Timed, %.2f on the filesystem; want as many", c.op, c.timed.perCall(), c.untimed.perCall())
		}
	}
	for _, c := range []struct {
		op           string
		small, large allocs
	}{{"Write", sw, lw}, {"Read", sr, lr}} {
		if c.large.objects > c.small.objects+allocsRuns/2 {
			t.Errorf("%s: %.2f objects a call at %d bytes, %.2f at %d; want as many", c.op, c.large.perCall(), allocsLarge, c.small.perCall(), allocsSmall)
		}
		if c.large.bytes > c.small.bytes+allocsBytesAllowance {
			t.Errorf("%s: %d bytes allocated a call at %d bytes, %d at %d; want at most %d more", c.op, c.large.bytes, allocsLarge, c.small.bytes, allocsSmall, allocsBytesAllowance)
		}
		t.Logf("%s: %.2f objects and %d bytes a call at %d bytes, %.2f and %d at %d", c.op, c.small.perCall(), c.small.bytes, allocsSmall, c.large.perCall(), c.large.bytes, allocsLarge)
	}
}

// allocs is what a round allocated: objects over its allocsRuns calls, kept
// whole so that no rounding splits two equal averages, and bytes a call.
type allocs struct{ objects, bytes uint64 }

func (a allocs) perCall() float64 { return float64(a.objects) / allocsRuns }

// allocsOf is the fewest objects and bytes allocsRuns calls of f allocated,
// the bytes as a call's average, in any of allocsRounds rounds, after one
// call to warm up, on one processor as testing.AllocsPerRun counts them.
// What the process's other goroutines allocate during a round only adds to
// it, so the fewest is the call's own.
func allocsOf(t *testing.T, reset, f func()) (c allocs) {
	t.Helper()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	f()
	c.objects, c.bytes = math.MaxUint64, math.MaxUint64
	for range allocsRounds {
		reset()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range allocsRuns {
			f()
		}
		runtime.ReadMemStats(&after)
		c.objects = min(c.objects, after.Mallocs-before.Mallocs)
		c.bytes = min(c.bytes, (after.TotalAlloc-before.TotalAlloc)/allocsRuns)
	}
	return c
}
