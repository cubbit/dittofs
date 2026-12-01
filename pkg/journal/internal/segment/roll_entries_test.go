package segment_test

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestRollKeepsTheCatalogEntriesCapacity checks that a roll empties the
// stream's catalog entries but keeps their capacity: segments of equal-sized
// records after the first complete every record without growing the slice,
// which their completions would otherwise regrow from nothing under the
// append lock, once per segment. It catches a roll that drops the slice.
func TestRollKeepsTheCatalogEntriesCapacity(t *testing.T) {
	prof.Watch(t, prof.Options{})

	e := rollBuild(t, 4096, segment.Targets{Content: 4}, nil).withStream(t, 1)
	awaitCounters(t, "the content spares ready", e.pool,
		func(c segment.PoolCounters) bool { return c.Spares >= 2 })

	payload := make([]byte, 16)
	var seg core.SegmentID
	segs, firstCap := 0, 0
	for i := 0; segs < 4; i++ {
		h, body := streamWriteHeader(streamFileID(1), int64(i)*16, payload, 7, core.Version{Counter: uint64(i + 1)})
		before := e.s.EntriesCapForTest()
		var p segment.Placed
		for {
			var err error
			p, err = e.s.AppendRoll(h, body, segment.Roll{})
			var ns *core.NoSpaceError
			if err == nil {
				break
			}
			if !errors.As(err, &ns) || ns.Limit != core.LimitSpare {
				t.Fatalf("append %d: %v", i, err)
			}
			e.pool.Kick()
			awaitCounters(t, "a content spare ready", e.pool,
				func(c segment.PoolCounters) bool { return c.Spares >= 1 })
		}
		if p.N != int64(len(payload)) {
			t.Fatalf("append %d placed %d bytes, want the whole %d", i, p.N, len(payload))
		}
		if p.Loc.Segment != seg {
			if segs == 1 {
				// The roll out of the first segment: what it grew to is all a
				// segment of these records needs.
				firstCap = before
			}
			seg = p.Loc.Segment
			segs++
		}
		if segs < 2 {
			continue
		}
		if got := e.s.EntriesCapForTest(); got != firstCap {
			t.Fatalf("append %d in segment %d: the catalog entries' capacity is %d, want the first segment's %d kept across the roll", i, segs, got, firstCap)
		}
	}
}
