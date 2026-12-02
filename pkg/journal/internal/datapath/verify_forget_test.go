package datapath

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// TestVerifyWithholdsTheUnindexedWhenAForgetRaces pins the forget epoch's
// rule (RFC 1 section 4.4 beside the forget's own ordering): a forget drops
// the live index's entries and their set figures in its mid, and nothing
// serializes Verify with it — a pass whose comparison reads that window
// would report the forgotten tag's records as unindexed, by a journal
// doing exactly what it was told. The epoch moves before the drop, so a
// comparison that straddles it withholds the half.
//
// The row's sequencing pins the epoch's one contract: the bump must land
// before Forget drops the entries, so a pass whose two reads straddle a
// forget sees the moved epoch at its re-read. The pass parks ON ITS OWN
// SEAM, exactly between its two checkpoint reads (the epoch read and the
// listing both made, the comparison not begun), and the forget runs to
// completion — bump, drop, figure release, all of it — inside that
// pause: wherever the bump sits in Forget, it lands before the re-read,
// so the row cannot fail a placement that is inside Forget; what it fails
// is a bump that never moves the epoch at all (missing entirely), or one
// a change moves outside Forget's reach. The set-moved withholder is held
// back for the row's run (a forget moves the rows on its own, and the two
// withholders overlap on the same window), so the epoch is the only door
// the red can come through.
func TestVerifyWithholdsTheUnindexedWhenAForgetRaces(t *testing.T) {
	c, _ := newTestCore(t)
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

	// The set-moved withholder answers stable for this row's run, so the
	// epoch is the only withholder the row names; it is nil again before
	// the row ends.
	c.testSetMoved = func() bool { return false }
	defer func() { c.testSetMoved = nil }()

	// The pass parks between its two checkpoint reads: the epoch read and
	// the listing both made, the comparison not begun.
	parked := make(chan struct{})
	released := make(chan struct{})
	c.afterVerifyListing = func() {
		close(parked)
		<-released
	}
	defer func() { c.afterVerifyListing = nil }()

	type outcome struct {
		r   VerifyReport
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		r, err := c.Verify(ctx)
		done <- outcome{r, err}
	}()
	<-parked // the pass is inside its window, both checkpoint reads made

	// The forget runs to completion inside the pause, the bump and the
	// drop and the figure release alike: the row does not depend on any
	// interleaving the forget's mid could leave open.
	forget := make(chan error, 1)
	go func() {
		forget <- c.Forget(ctx, core.ShareTag(1))
	}()
	if ferr := <-forget; ferr != nil {
		close(released)
		<-done
		t.Fatalf("the forget inside the pass's window: %v", ferr)
	}

	// The pass goes: its comparison reads the index a forget emptied
	// with the tag's figures released, and the re-read epoch names the
	// forget that ran inside its window.
	close(released)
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
