package datapath

import (
	"context"
	"fmt"
	"testing"
	"time"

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
// comparison that straddles it withholds the half. The row's sequencing
// pins the bump's place: the pass starts first and parks on its walk's
// first read with its first epoch read made; the forget starts only then
// and parks inside its window; the pass goes and draws its comparison
// while the forget sits there — so a bump placed after the drop loop, or
// after the figure release, falls outside the pass's two reads and the
// row fails, wherever in Forget the bump was written.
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

	// A quiet set before the pass: the pool's spare-making after the
	// write's roll moves the set's rows on its own clock, and a row whose
	// epoch-red the set's own movement masks proves nothing — the wait
	// holds the pass until the rows sit still, so only the forget's bump
	// can move under it.
	awaitSpares(t, c, 0)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		before := c.set.Snapshot()
		if now := time.Now(); now.After(deadline) {
			break // backstop only; the rows have usually settled long before
		}
		_ = before
		a := fmt.Sprint(c.set.Snapshot())
		time.Sleep(10 * time.Millisecond)
		if fmt.Sprint(c.set.Snapshot()) == a {
			break
		}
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

	// The forget sits in its window; the pass goes and draws its
	// comparison while it parks there — entries dropped, figures still
	// charged — and the epoch it re-reads names the forget that raced it.
	// The forget's completion waits for the pass's answer, so a bump
	// placed anywhere the pass's two reads do not span and the row fails.
	held.Release()
	out := <-done
	close(parked)
	if ferr := <-forget; ferr != nil {
		t.Fatalf("the forget beside the parked pass: %v", ferr)
	}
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
