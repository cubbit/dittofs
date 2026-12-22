package segment_test

import (
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestEntriesAreAscendingWhenWritesCompleteOutOfOrder checks that the
// stream's catalog entries are kept ascending by record offset even when a
// later append completes first, so the seal writes them without sorting.
func TestEntriesAreAscendingWhenWritesCompleteOutOfOrder(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := streamOver(t, streamCap, func(streamEnv) {}).built(t)
	t.Cleanup(func() { _ = e.s.Close() })

	h0, b0 := streamWriteHeader(streamFileID(1), 0, streamTestBody(64, 0x10), 7, core.Version{Counter: 1})
	p0 := streamAppendWrite(t, e, h0, b0)
	seg := streamSegName(p0.Loc.Segment)
	hold := e.seam.HoldFirst(t, kit.OpWrite, seg)

	type result struct {
		p   segment.Placed
		err error
	}
	early := make(chan result, 1)
	go func() {
		h, b := streamWriteHeader(streamFileID(2), 0, streamTestBody(64, 0x20), 7, core.Version{Counter: 2})
		p, err := e.s.Append(h, b)
		early <- result{p, err}
	}()
	select {
	case <-hold.Reached():
	case r := <-early:
		t.Fatalf("the held append returned (%v, %v) before reaching its write", r.p, r.err)
	case <-time.After(10 * time.Second):
		t.Fatal("the held append did not reach its write")
	}

	h2, b2 := streamWriteHeader(streamFileID(3), 0, streamTestBody(64, 0x30), 7, core.Version{Counter: 3})
	late := streamAppendWrite(t, e, h2, b2)
	hold.Release()
	var r result
	select {
	case r = <-early:
	case <-time.After(10 * time.Second):
		t.Fatal("the held append did not return after its write was released")
	}
	if r.err != nil {
		t.Fatalf("the held append: %v", r.err)
	}
	if r.p.Loc.Off >= late.Loc.Off {
		t.Fatalf("the held append landed at %d, want below the later append's %d", r.p.Loc.Off, late.Loc.Off)
	}

	want := []int64{p0.Loc.Off, r.p.Loc.Off, late.Loc.Off}
	got := e.s.EntriesOffsetsForTest()
	if !slices.Equal(got, want) {
		t.Fatalf("the stream keeps entry offsets %v, want ascending reservation order %v", got, want)
	}
}
