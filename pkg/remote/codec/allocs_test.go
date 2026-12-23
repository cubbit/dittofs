package codec

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
)

// idle is the codec's Recorder and CPU as a load: it keeps nothing, so a
// measurement counts only the codec's own allocations.
type idle struct{}

func (idle) Verified(int)                            {}
func (idle) MeasuringPass()                          {}
func (idle) VerifyFailed(string)                     {}
func (idle) Took(remote.Direction, time.Duration)    {}
func (idle) Acquire(context.Context) (func(), error) { return func() {}, nil }

// blob is a remote store as a load, not a double: nothing checks its
// answers. It asks for a checksum of kind, so a put under MD5 measures
// first; a put reads its body through one buffer and keeps nothing, its size
// and sum unchecked, and a get serves the range asked of the block it was
// built with, all of it for a zero range and an error for one past it, so
// a measurement counts the codec's bytes and never a store's copy of the
// block.
type blob struct {
	kind           remote.Checksum
	block, scratch []byte
}

func (b *blob) Checksum() remote.Checksum                    { return b.kind }
func (*blob) Health(context.Context, remote.Direction) error { return nil }

func (b *blob) Put(_ context.Context, _ remote.Name, body io.Reader, _ int64, _ []byte) error {
	for {
		_, err := body.Read(b.scratch)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (b *blob) Get(_ context.Context, _ remote.Name, r remote.Range) (io.ReadCloser, remote.StoredSum, error) {
	body := b.block
	if r.Len != 0 {
		if r.Off < 0 || r.Len < 0 || r.Off+r.Len > int64(len(body)) {
			return nil, remote.StoredSum{}, fmt.Errorf("blob: range %d+%d past a block of %d bytes: %w", r.Off, r.Len, len(body), remote.ErrInvalid)
		}
		body = body[r.Off : r.Off+r.Len]
	}
	return io.NopCloser(bytes.NewReader(body)), remote.StoredSum{}, nil
}

// allocRig is a codec under the empty chain over a blob asking for a
// checksum of kind and holding the block of n chunks of size bytes each, as
// the in-memory store stored it.
type allocRig struct {
	s     *Store
	pin   transform.Attempt
	cs    []remote.Chunk
	name  remote.Name
	block int // the stored block's length
	kind  remote.Checksum
}

func newAllocRig(t testing.TB, kind remote.Checksum, n, size int) *allocRig {
	t.Helper()
	g := newGetRig(t, nil, nil)
	cs := chunks(n, size)
	name, _ := g.put(t, cs)
	st := &blob{kind: kind, block: g.object(t, name), scratch: make([]byte, 32<<10)}
	s, err := New(st, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: idle{}, CPU: idle{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &allocRig{s: s, pin: g.pin, cs: cs, name: name, block: len(st.block), kind: kind}
}

// attempt is one fresh Put's Attempt of the rig's block.
func (r *allocRig) attempt(t *testing.T) func() {
	return func() {
		if err := r.s.NewPut(r.name, testNonce, r.pin, seq(r.cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
			t.Errorf("Attempt of %d chunks under checksum %d: %v", len(r.cs), r.kind, err)
		}
	}
}

// get is one whole-block Get of the rig's block, which must yield every
// chunk.
func (r *allocRig) get(t *testing.T) func() {
	return func() {
		n := 0
		for _, err := range r.s.Get(t.Context(), r.name, nil, nil, remote.Meter{}) {
			if err != nil {
				t.Errorf("Get of %d chunks: %v", len(r.cs), err)
			}
			n++
		}
		if n != len(r.cs) {
			t.Errorf("Get of %d chunks yielded %d", len(r.cs), n)
		}
	}
}

// allocRuns is how many calls each measurement averages over.
const allocRuns = 10

// cost is what one call of f allocates, averaged over allocRuns calls after
// a warming one: its allocations and its bytes. The counts are the
// process's, as testing.AllocsPerRun's are; on one P, as there, they are
// f's, since the only goroutine these paths start, the send's iter.Pull2
// coroutine, runs in lockstep with f. A goroutine that runs beside f would
// add its allocations to f's.
func cost(f func()) (allocs, bytes float64) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	f()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range allocRuns {
		f()
	}
	runtime.ReadMemStats(&after)
	return float64(after.Mallocs-before.Mallocs) / allocRuns, float64(after.TotalAlloc-before.TotalAlloc) / allocRuns
}

// kinds are the store's checksum modes: under MD5 an Attempt measures the
// block before it sends it.
var kinds = []remote.Checksum{remote.ChecksumNone, remote.ChecksumCRC32C, remote.ChecksumMD5}

// gate is one operation measured over a small rig and a large one, of n
// chunks each, and the allocations it may add for each chunk past the
// small rig's.
type gate struct {
	what         string
	small, large func()
	n            [2]int
	perChunk     float64
}

// gates are the operations measured over small and large: an Attempt, and,
// whose read the checksum mode does not change, a whole-block Get under
// ChecksumNone. An Attempt allocates nothing per chunk, so half of one is
// its ceiling; a Get allocates one per chunk, so one and a half is its.
func gates(t *testing.T, small, large *allocRig) []gate {
	n := [2]int{len(small.cs), len(large.cs)}
	out := []gate{{fmt.Sprintf("Attempt under checksum %d", small.kind), small.attempt(t), large.attempt(t), n, 0.5}}
	if small.kind == remote.ChecksumNone {
		out = append(out, gate{"Get", small.get(t), large.get(t), n, 1.5})
	}
	return out
}

// TestAllocsPerChunkDoNotGrow holds, under the empty chain, the allocations
// each chunk past the 64th adds at 1,024 chunks to an Attempt, in each
// checksum mode, and to a whole-block Get, to near today's count: under half
// of one for an Attempt, under one and a half for a Get. Catches an
// allocation added per chunk, such as a slice grown one chunk at a time in
// the put or a body buffer made per chunk in the get; a single allocation
// that grows with the block is the bytes gate's.
func TestAllocsPerChunkDoNotGrow(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/remote-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	const size = 1 << 10
	var all []gate
	for _, k := range kinds {
		all = append(all, gates(t, newAllocRig(t, k, 64, size), newAllocRig(t, k, 1024, size))...)
	}
	for _, o := range all {
		s, _ := cost(o.small)
		l, _ := cost(o.large)
		t.Logf("%s: %.0f allocations a call at %d chunks, %.0f at %d", o.what, s, o.n[0], l, o.n[1])
		if marginal := (l - s) / float64(o.n[1]-o.n[0]); marginal >= o.perChunk {
			t.Errorf("%s: %.2f allocations for each chunk past the %dth (%.0f a call at %d, %.0f at %d), want under %.1f", o.what, marginal, o.n[0], l, o.n[1], s, o.n[0], o.perChunk)
		}
	}
}

// TestAllocsBytesDoNotGrowWithTheBlock holds, under the empty chain, the
// bytes an Attempt, in each checksum mode, and a whole-block Get allocate for
// a block of 8 MiB to less than one chunk more than for one of 1 MiB, of the
// same 64 KiB chunks: the codec holds the header and one chunk, never the
// block. A Get's chunks are borrowed until the next iteration, so the bytes
// it yields are not allocated per chunk and none are discounted. Catches a
// put or a get that gathers the bodies into one buffer, which a count of
// allocations alone passes.
func TestAllocsBytesDoNotGrowWithTheBlock(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/remote-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	const size = 64 << 10
	for _, k := range kinds {
		small, large := newAllocRig(t, k, (1<<20)/size, size), newAllocRig(t, k, (8<<20)/size, size)
		for _, o := range gates(t, small, large) {
			_, s := cost(o.small)
			_, l := cost(o.large)
			t.Logf("%s: %.0f bytes a call at 1 MiB, %.0f at 8 MiB", o.what, s, l)
			if l-s >= size {
				t.Errorf("%s: %.0f bytes a call for a block of %d bytes, %.0f for one of %d, want it to grow by less than one chunk of %d: the bodies gathered into one buffer, or garbage left per chunk", o.what, l, large.block, s, small.block, size)
			}
		}
	}
}
