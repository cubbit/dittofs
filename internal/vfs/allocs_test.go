package vfs

import (
	"math"
	"reflect"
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
// Two parts of the call are not counted, as neither holds the payload: what
// it leaves to another goroutine, as the store's commits, and allocsLevels,
// the store engine's copy of its level-0 table list on each read, which
// allocates only once another commit, such as the store clock's each second,
// has flushed a table there, and so depends on how long the call took. Every
// other allocation of the store's engine is counted, so a payload that
// reached the store would show. Withdraw the first if the payload is ever
// handed to another goroutine to keep; a store upgrade that renames
// allocsLevels makes the gate count it again, noisier but no weaker.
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
	small, large := make([]byte, allocsSmall), make([]byte, allocsLarge)
	write := func(svc vfs.Service, src []byte) func() {
		return func() {
			if res, err := svc.Write(ctx, alice, ref, 0, src, vfs.Unstable); err != nil || res.N != len(src) {
				t.Fatalf("Write of %d bytes: %d written, %v", len(src), res.N, err)
			}
		}
	}
	read := func(svc vfs.Service, buf []byte) func() {
		return func() {
			if rd, err := svc.Read(ctx, alice, ref, 0, buf); err != nil || rd.N != len(buf) {
				t.Fatalf("Read of %d bytes: %d read, %v", len(buf), rd.N, err)
			}
		}
	}
	// The payload path is measured through Timed, as the node hands it to
	// the adapters, and the small calls once more on the filesystem itself,
	// so an allocation Timed adds shows as well.
	timed := s.Timed()
	m := allocsOf(land, write(timed, p[:allocsSmall]), write(timed, p), read(timed, small), read(timed, large),
		write(s.Filesystem, p[:allocsSmall]), read(s.Filesystem, small))
	sw, lw, sr, lr, uw, ur := m[0], m[1], m[2], m[3], m[4], m[5]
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

// allocsOf is, for each of fs, the fewest objects and bytes allocsRuns calls
// of it allocated, the bytes as a call's average, in any of allocsRounds
// rounds, after one call to warm up, on one processor so that the call's
// pooled buffers stay on the one P that returns them. A round measures every
// one of fs in turn, so that what drifts over the test, as what the store
// holds, drifts under every size alike rather than under one size's block.
//
// It counts the call's own allocations, by loopAllocs, rather than the
// process's: the store's compactors allocate on a timer, so a round that
// takes longer counts more of theirs, and a 1 MiB round always takes longer,
// more so on a loaded host.
func allocsOf(reset func(), fs ...func()) []allocs {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	defer func(rate int) { runtime.MemProfileRate = rate }(runtime.MemProfileRate)
	runtime.MemProfileRate = 1
	c := make([]allocs, len(fs))
	for i, f := range fs {
		f()
		c[i] = allocs{math.MaxUint64, math.MaxUint64}
	}
	frames := map[uintptr]allocsFrame{}
	for range allocsRounds {
		for i, f := range fs {
			reset()
			before := loopAllocs(frames)
			allocsLoop(f)
			after := loopAllocs(frames)
			c[i].objects = min(c[i].objects, after.objects-before.objects)
			c[i].bytes = min(c[i].bytes, (after.bytes-before.bytes)/allocsRuns)
		}
	}
	return c
}

// allocsLoop calls f allocsRuns times, a frame of its own that marks in the
// heap profile what the calls allocated.
//
//go:noinline
func allocsLoop(f func()) {
	for range allocsRuns {
		f()
	}
}

// allocsLevels is the one function of the store's engine whose allocations
// the gate leaves out: a store read's copy of level 0's table list, one slice
// of table pointers a lookup that reaches level 0, which holds tables only once
// another commit, such as the store clock's each second, has flushed one there.
const allocsLevels = "github.com/dgraph-io/badger/v4.(*levelHandler).getTableForKey"

// A frame as loopAllocs sorts it.
type allocsFrame uint8

const (
	frameOther  allocsFrame = iota
	frameLoop               // allocsLoop's
	frameLevels             // allocsLevels's
)

// loopAllocs is what the heap profile holds as allocated with allocsLoop on
// the stack, as runtime.MemProfileRate 1 records every allocation, less
// allocsLevels's. A record keeps only the innermost frames of a
// deeper stack, so one whose stack is cut there is counted too: a goroutine
// of the store's starts few frames down, so the deep ones are the call's. The
// profile holds what was allocated before the last collection, so it
// collects first. frames keeps each frame's sort from one call to the next.
func loopAllocs(frames map[uintptr]allocsFrame) (a allocs) {
	runtime.GC()
	var recs []runtime.MemProfileRecord
	n, ok := runtime.MemProfile(nil, true)
	for !ok {
		recs = make([]runtime.MemProfileRecord, n+n/4)
		n, ok = runtime.MemProfile(recs, true)
	}
	loop := reflect.ValueOf(allocsLoop).Pointer()
	frame := func(pc uintptr) allocsFrame {
		k, ok := frames[pc]
		if !ok {
			switch f := runtime.FuncForPC(pc - 1); {
			case f == nil:
			case f.Entry() == loop:
				k = frameLoop
			case f.Name() == allocsLevels:
				k = frameLevels
			}
			frames[pc] = k
		}
		return k
	}
	for _, r := range recs[:n] {
		stk := r.Stack()
		in := len(stk) == len(r.Stack0)
		for _, pc := range stk {
			if k := frame(pc); k == frameLevels {
				in = false
				break
			} else if k == frameLoop {
				in = true
			}
		}
		if in {
			a.objects += uint64(r.AllocObjects)
			a.bytes += uint64(r.AllocBytes)
		}
	}
	return a
}
