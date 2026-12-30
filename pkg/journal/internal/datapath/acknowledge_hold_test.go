package datapath

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// A retirement waits for a claim only when the claim ends: the one a corrupt
// record's copy keeps while the copy itself no longer reads never does, so the
// call answers that the segment still stands rather than waiting on it.
func TestRetireAckedAnswersBesideACopyHoldThatNeverEnds(t *testing.T) {
	c, seam := newTestCore(t, func(o *coreOptions) {
		o.targets = segment.Targets{Content: 2 * testStreams, Headroom: 2, Reserve: 2}
	})
	s := mustShare(t, c, 1)
	ctx := context.Background()
	f := testFile(1)
	orig, cp := writeWithCopy(t, c, seam, s, f, pattern(4<<10, 11))
	// A second file's write holds the copy's segment beside the copy.
	g := sameStreamFile(c, f)
	if _, err := c.WriteAt(ctx, s, g, 0, pattern(4<<10, 3), 1); err != nil {
		t.Fatalf("WriteAt of the second file: %v", err)
	}
	if _, err := c.Streams().For(f).Seal(false); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	syncFiles(t, c, f)
	syncFiles(t, c, g)
	if got := recordOf(t, c, g, 0).Record.Segment; got != cp.Segment {
		t.Fatalf("the second file's record is in segment %d, want the copy's %d", got, cp.Segment)
	}

	// The copy goes bad after the read served it and before its first
	// re-append reads it, so every re-append fails and the hold stays.
	bad := make(chan struct{})
	var once sync.Once
	c.SetBeforeReappendAppend(func(core.ShareTag) {
		once.Do(func() {
			flip(t, seam, cp.Segment, cp.Off+format.RecordHeaderSize+8+100)
			close(bad)
		})
	})
	flip(t, seam, orig.Record.Segment, payloadStart(orig.Record)+100)
	if _, missing, _, _, err := c.ReadAt(ctx, s, f, 0, sentinels(4<<10)); err != nil || len(missing) != 0 {
		t.Fatalf("ReadAt served from the copy = missing %v, err %v, want the whole range", missing, err)
	}
	select {
	case <-bad:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the held copy was never re-appended")
	}
	if !c.dur.HoldsCopy(cp.Segment) {
		t.Fatalf("HoldsCopy(%d) = false, want the hold of a copy that no longer reads to stand", cp.Segment)
	}

	bounded, cancel := context.WithTimeout(ctx, 10*time.Second) // backstop only
	defer cancel()
	err := c.retireAcked(bounded, cp.Segment)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("retireAcked beside the hold = %v, want an error that the segment still stands, before the backstop", err)
	}
}
