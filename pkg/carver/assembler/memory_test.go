package assembler_test

import (
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/assembler"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// held folds total bytes of distinct carried chunks of size bytes, 16 to a
// block, dropping every plan Add returns, and returns the live heap the fold
// holds after its last Add, signed because the heap can end lower than it
// began, and the number of plans Add closed.
func held(t *testing.T, size int32, total int64) (int64, int) {
	t.Helper()
	cfg := carver.AssemblerConfig{BlockTarget: 16 * int64(size), MaxChunks: 1024, KeyBudget: 1 << 30}
	var file entity.FileID
	binary.BigEndian.PutUint64(file[:], 1)

	plans := 0
	before := prof.LiveHeap()
	f, err := assembler.New(cfg)
	if err != nil {
		t.Fatalf("New(%+v): %v", cfg, err)
	}
	// Chunks are made one at a time, not by stream, so no input slice that
	// grows with the chunk count sits in the measured heap.
	for i := range total / int64(size) {
		var h entity.ChunkHash
		binary.BigEndian.PutUint64(h[:], uint64(i+1))
		closed, _ := f.Add(carver.ChunkInfo{File: file, Chunk: carver.Chunk{Offset: i * int64(size), Length: size, Hash: h}, Keys: 1, Oldest: t0})
		plans += len(closed)
	}
	after := prof.LiveHeap()
	runtime.KeepAlive(f)
	return int64(after) - int64(before), plans
}

// TestAllocsFoldMemory checks that the fold's memory grows neither with the
// bytes or chunks it folds nor with its chunks' sizes (RFC 2 §5.5). After an
// unmeasured fold that pays the runtime's one-time setup, 1 GiB and 4 GiB
// folded as 64 KiB chunks differ by at most 8 KiB, which a fold keeping even
// one byte per chunk fails, and 1 GiB folded as 64 KiB chunks into 1 MiB
// blocks, or as 4 MiB chunks into 64 MiB blocks, leaves at most 32 KiB live,
// so the two chunk sizes differ by far less than the 1 MiB §5.5 allows. A
// constant fold holds a few KiB; one that kept every closed plan holds about
// 3.5 MiB, and one that kept a buffer of each chunk's length about 4 MiB at
// 4 MiB chunks.
func TestAllocsFoldMemory(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes how much heap the runtime keeps")
	}
	const (
		bound  = 32 << 10
		growth = 8 << 10
		gib    = int64(1) << 30
	)

	// With more than one P the runtime now and then leaves a few KiB of its
	// own live in one measure and not another, about 5.5 KiB at a time,
	// which alone can exceed growth. The fold runs on one goroutine, so one
	// P measures the same fold without that noise.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	held(t, 64<<10, gib)
	runs := []struct {
		name  string
		size  int32
		total int64
		got   int64
	}{{name: "1 GiB at 64 KiB chunks", size: 64 << 10, total: gib}, {name: "4 GiB at 64 KiB chunks", size: 64 << 10, total: 4 * gib}, {name: "1 GiB at 4 MiB chunks", size: 4 << 20, total: gib}}
	for i := range runs {
		r := &runs[i]
		var plans int
		r.got, plans = held(t, r.size, r.total)
		t.Logf("%s: %d bytes live, %d plans closed", r.name, r.got, plans)
		// 16 chunks to a block, the last plan left open.
		if want := int(r.total/int64(r.size))/16 - 1; plans != want {
			t.Errorf("%s: Add closed %d plans, want %d", r.name, plans, want)
		}
		if r.got > bound {
			t.Errorf("%s: live heap held got %d bytes, want at most %d", r.name, r.got, bound)
		}
	}
	if d := runs[1].got - runs[0].got; d > growth {
		t.Errorf("live heap held: 4 GiB folds %d bytes more than 1 GiB at 64 KiB chunks, want at most %d", d, growth)
	}
}
