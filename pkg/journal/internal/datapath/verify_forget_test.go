package datapath

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestVerifyWithholdsTheUnindexedWhenAForgetRaces pins the forget epoch's
// rule (RFC 1 section 4.4 beside the forget's own ordering): a forget drops
// the live index's entries and their set figures in its mid, and nothing
// serializes Verify with it — a pass whose comparison reads that window
// would report the forgotten tag's records as unindexed, by a journal
// doing exactly what it was told. The epoch moves before the drop, so a
// comparison that straddles it withholds the half. The row parks the
// pass's own walk on its first segment read, lets the forget run through
// its drop while the pass waits, then lets the pass go: its comparison
// reads the live index a forget emptied while its fold holds what the
// segments say, and the epoch it re-reads names the race.
func TestVerifyWithholdsTheUnindexedWhenAForgetRaces(t *testing.T) {
	c, seam := newTestCore(t)
	ctx := context.Background()
	s, err := c.Share(core.ShareTag(1), 0, core.Version{})
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	id := core.NewFileID([16]byte{'f', 'o', 'r', 'g', 'e', 't'})
	if _, err := c.WriteAt(ctx, s, id, 0, []byte("planted-by-the-journal"), 1); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := c.Sync(ctx, s, id); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// The forget refuses a tag whose handle is open: the handle closes,
	// the charge its records hold in the set outliving it.
	if err := s.Close(); err != nil {
		t.Fatalf("close the share: %v", err)
	}

	// The record's segment, whose first read parks the pass's walk.
	es := c.index.FileEntries(id)
	if len(es) != 1 {
		t.Fatalf("the written file holds %d entries, want its one", len(es))
	}
	held := seam.HoldFirst(t, kit.OpRead, format.SegmentName(es[0].Record.Segment))

	// The pass runs and parks on its walk's first read of the segment,
	// its epoch read already made.
	type outcome struct {
		r   VerifyReport
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		r, err := c.Verify(ctx)
		done <- outcome{r, err}
	}()
	held.Reached() // the pass is inside, parked on the walk

	// The forget runs to its own pause — the seam the forget's flow
	// exposes — then on to its end while the pass still parks.
	entered := make(chan struct{})
	parked := make(chan struct{})
	c.afterForget = func() {
		close(entered)
		<-parked
	}
	forget := make(chan error, 1)
	go func() {
		forget <- c.Forget(ctx, core.ShareTag(1))
	}()
	<-entered
	close(parked)
	if ferr := <-forget; ferr != nil {
		t.Fatalf("the forget beside the parked pass: %v", ferr)
	}

	// Let the pass go: its fold re-derives the records the segments hold,
	// its comparison reads the emptied index, and the re-read epoch names
	// the race.
	held.Release()
	out := <-done
	if out.err != nil {
		t.Fatalf("verify beside the racing forget: %v", out.err)
	}
	if !out.r.UnindexedWithheld {
		t.Fatalf("a forget raced the comparison and the report answered UnindexedWithheld=false with rows %+v, want the half withheld", out.r.Unindexed)
	}
	if len(out.r.Unindexed) != 0 {
		t.Fatalf("a forget raced the comparison and the report drew rows %+v, want none: the forget's drop is the journal's own doing", out.r.Unindexed)
	}
}
