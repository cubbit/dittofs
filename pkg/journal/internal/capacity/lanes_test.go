package capacity

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// smallReq is a write of 100 bytes on stream 1, which the primed rig's room
// covers whole.
func smallReq() Request {
	q := req()
	q.Payload, q.Extent.Len = 100, 100
	return q
}

// TestLane_AWriteItsLaneCoversTakesNoCapacityMutex checks a write its
// stream's lane covers is admitted, landed, claimed and released while the
// capacity mutex is held elsewhere: the first take leases the lane's credit
// under the section, and the next runs on the lane alone.
func TestLane_AWriteItsLaneCoversTakesNoCapacityMutex(t *testing.T) {
	r := newRig(t, std())
	ctx := context.Background()
	q := smallReq()
	g, err := r.c.Take(ctx, q)
	if err != nil {
		t.Fatalf("the first take, which leases the lane: %v", err)
	}
	g.Release()

	r.c.mu.Lock()
	done := make(chan error, 1)
	go func() {
		g, err := r.c.Take(ctx, q)
		if err == nil {
			g.Wrote(segment.RecordBytes(q.Payload))
			g.Claimed(1)
			g.Release()
		}
		done <- err
	}()
	// No clock can stand in for a goroutine blocked on a mutex: the bounded
	// wait is the assertion that the write never asked for it.
	select {
	case err := <-done:
		r.c.mu.Unlock()
		if err != nil {
			t.Fatalf("the take on the lane = %v, want a grant", err)
		}
	case <-time.After(10 * time.Second):
		r.c.mu.Unlock()
		err := <-done
		t.Fatalf("the take on a leased lane waited on the capacity mutex (it returned %v once released), want it admitted on the lane alone", err)
	}
	if got := r.c.ReservedBytes(); got != 0 {
		t.Fatalf("after the lane's write landed and released, ReservedBytes = %d, want 0", got)
	}
	if got := r.c.PendingEntries(); got != 0 {
		t.Fatalf("after the lane's write claimed its entry, PendingEntries = %d, want 0", got)
	}
}

// TestLane_ATakeRecallsTheVersionsAnotherLaneLeased checks a lane's leased
// versions never refuse a write on another lane: stream 0's take leases every
// version left, and stream 1's writes are then granted exactly those versions,
// the one past them refused naming the version limit.
func TestLane_ATakeRecallsTheVersionsAnotherLaneLeased(t *testing.T) {
	r := newRig(t, std())
	ctx := context.Background()
	const k = 10
	used := limitBig - r.ctr.VersionsLeft()
	if err := r.ctr.SetVersionLimit(core.Version{Counter: used + k}); err != nil {
		t.Fatalf("SetVersionLimit: %v", err)
	}
	// Stream 0 has no active segment, so its take rolls onto a spare: the
	// section admits it and leases its lane the k-1 versions left.
	q0 := smallReq()
	q0.Stream = 0
	g, err := r.c.Take(ctx, q0)
	if err != nil {
		t.Fatalf("stream 0's take: %v", err)
	}
	g.Release()
	if ln := r.c.laneOf(0); ln == nil || ln.versions.Load() != k-1 {
		t.Fatalf("stream 0's lane holds %v, want the %d versions left leased to it", ln, k-1)
	}

	granted := 0
	for {
		g, err := r.c.Take(ctx, smallReq())
		if err != nil {
			var ns *core.NoSpaceError
			if !errors.As(err, &ns) || ns.Limit != core.LimitVersion {
				t.Fatalf("stream 1's take %d = %v, want a grant or a version refusal", granted+1, err)
			}
			break
		}
		g.Release()
		granted++
		if granted > k {
			t.Fatalf("stream 1 was granted %d versions of the %d left", granted, k-1)
		}
	}
	if granted != k-1 {
		t.Fatalf("stream 1 was granted %d versions while stream 0's lane leased them, want all %d left", granted, k-1)
	}
}

// TestLane_AReservationRecallsTheEntriesALaneLeased checks a lane's leased
// index entries never refuse a reservation the bound has room for: a take
// leases its lane every entry the bound leaves, and a reservation of exactly
// the bound is then granted, one entry more refused naming the index.
func TestLane_AReservationRecallsTheEntriesALaneLeased(t *testing.T) {
	const bytes = 100
	pieces, _ := PiecesFor(bytes, 1, testCap)
	o := std()
	o.indexBound = int64(pieces)
	r := newRig(t, o)
	ctx := context.Background()

	g, err := r.c.Take(ctx, smallReq())
	if err != nil {
		t.Fatalf("the take that leases the lane: %v", err)
	}
	g.Release()
	if ln := r.c.laneOf(1); ln == nil || ln.entries.Load() != int64(pieces) {
		t.Fatalf("stream 1's lane holds %v, want the whole bound of %d entries as its credit", ln, pieces)
	}

	rs, err := r.c.Reserve(ctx, ReserveRequest{Tag: tag1, Stream: 1, Bytes: bytes, Writes: 1})
	if err != nil {
		t.Fatalf("a reservation of the whole bound while the lane leased it = %v, want granted", err)
	}
	defer rs.Release()
	_, err = r.c.Reserve(ctx, ReserveRequest{Tag: tag1, Stream: 1, Bytes: bytes, Writes: 1})
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != core.LimitIndex {
		t.Fatalf("a reservation past the bound = %v, want a refusal naming the index", err)
	}
}

// TestLane_ATakeRecallsTheEntriesAnotherLaneLeased checks a lane's leased
// index entries never refuse a write on another lane: stream 0's take leases
// every entry the bound leaves, and stream 1's write is still granted.
func TestLane_ATakeRecallsTheEntriesAnotherLaneLeased(t *testing.T) {
	o := std()
	o.indexBound = 4
	r := newRig(t, o)
	ctx := context.Background()
	q0 := smallReq()
	q0.Stream = 0
	g, err := r.c.Take(ctx, q0)
	if err != nil {
		t.Fatalf("stream 0's take: %v", err)
	}
	g.Release()
	if ln := r.c.laneOf(0); ln == nil || ln.entries.Load() != 4 {
		t.Fatalf("stream 0's lane holds %v, want the whole bound of 4 entries as its credit", ln)
	}
	g, err = r.c.Take(ctx, smallReq())
	if err != nil {
		t.Fatalf("stream 1's take while stream 0's lane leased the bound = %v, want granted", err)
	}
	g.Release()
}

// TestLane_ConcurrentTakesAreGrantedExactlyTheVersionsLeft checks the lanes
// keep the version limit exact under concurrency: writers on two streams take
// and release until refused, and together they are granted exactly the
// versions the limit leaves — never more, which the counter alone already
// keeps, and never fewer, which a credit stranded on one lane while another's
// writer is refused would make.
func TestLane_ConcurrentTakesAreGrantedExactlyTheVersionsLeft(t *testing.T) {
	r := newRig(t, std())
	ctx := context.Background()
	// Stream 0 takes a segment of its own first, so both lanes' writers fit
	// their streams' room and no take rolls onto a spare the other lane's
	// writers race for.
	seq := r.seq.Add(1)
	if _, err := r.streams.Stream(0).AppendRoll(format.RecordHeader{
		Kind: format.KindWrite, File: r.file(), Seq: core.Seq(seq),
		Version: core.Version{Counter: seq}, Tag: tagOther,
	}, format.RecordBody{MTime: 1}, segment.Roll{}); err != nil {
		t.Fatalf("priming stream 0: %v", err)
	}
	const k = 300
	used := limitBig - r.ctr.VersionsLeft()
	if err := r.ctr.SetVersionLimit(core.Version{Counter: used + k}); err != nil {
		t.Fatalf("SetVersionLimit: %v", err)
	}
	left := r.ctr.VersionsLeft()
	var granted atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for w := range 16 {
		wg.Go(func() {
			q := smallReq()
			q.Stream = w % 2
			for {
				g, err := r.c.Take(ctx, q)
				if err != nil {
					var ns *core.NoSpaceError
					if !errors.As(err, &ns) || ns.Limit != core.LimitVersion {
						errs <- err
					}
					return
				}
				granted.Add(1)
				g.Release()
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a writer's take = %v, want a grant or a version refusal", err)
	}
	if got := granted.Load(); got != int64(left) {
		t.Fatalf("the writers were granted %d versions, want exactly the %d the limit left", got, left)
	}
}

// TestLane_ATakeRecallsCreditAfterATransientPublish checks a take whose first
// index read had room does not refuse on a publish that raised the count before
// Claimed lowered the held figure; it recalls the leased credit and grants.
func TestLane_ATakeRecallsCreditAfterATransientPublish(t *testing.T) {
	const bound = int64(10)
	var armed, dropped atomic.Bool
	o := std()
	o.indexBound = bound
	o.cfg = func(c *Config) {
		real := c.EntriesLeft
		c.EntriesLeft = func() int64 {
			v := real()
			if armed.Load() {
				if !dropped.Swap(true) {
					return v
				}
				return v - 1
			}
			return v
		}
	}
	r := newRig(t, o)
	ctx := context.Background()
	rs, err := r.c.Reserve(ctx, ReserveRequest{Tag: tag1, Bytes: 100, Writes: 1})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	defer rs.Release()
	held := r.c.heldEntries.Load()
	if held == 0 {
		t.Fatal("Reserve held no entries")
	}

	r.failHolds(errors.New("refused"), 1)
	q0 := smallReq()
	q0.Stream, q0.File = 0, r.file()
	if _, err := r.c.Take(ctx, q0); err == nil {
		t.Fatal("the first take on stream 0 was granted, want its hold refused")
	}
	if pending := r.c.pendingEntries.Load(); pending != bound-held-1 {
		t.Fatalf("after the refused hold pendingEntries = %d, want %d, leaving one entry beside held %d",
			pending, bound-held-1, held)
	}

	armed.Store(true)
	q1 := smallReq()
	q1.File = r.file()
	g, err := r.c.Take(ctx, q1)
	if err != nil {
		t.Fatalf("the take after the transient publish = %v, want granted after recalling the leased credit", err)
	}
	g.Release()
}

// TestLane_TheSectionChecksTheBoundAfterAFoldLeftNothingPending checks a take
// whose lane sent it to the section with the index's answer already taken is
// still held to the bound there: between the pre-check and the section another
// write publishes the last entry and claims it, and the section's fold then
// leaves nothing pending. The take must be refused naming the index, not
// granted on a pre-check the publish made stale — its own publish would meet
// the bound after it drew a version and wrote its record.
func TestLane_TheSectionChecksTheBoundAfterAFoldLeftNothingPending(t *testing.T) {
	ctx := context.Background()
	fz := core.NewFileID([16]byte{7, 1})
	fg := core.NewFileID([16]byte{7, 2})
	ft := core.NewFileID([16]byte{7, 3})
	// between runs once, right after the pre-check of ft's write answers:
	// the wrapper passes the real check through and only delivers the
	// publish at that point.
	var between func()
	o := std()
	o.indexBound = 1
	o.cfg = func(c *Config) {
		inner := c.CheckIndex
		c.CheckIndex = func(f core.FileID, e core.Extent) (int64, error) {
			n, err := inner(f, e)
			if f == ft && between != nil {
				between()
				between = nil
			}
			return n, err
		}
	}
	r := newRig(t, o)
	on := func(f core.FileID, stream int) Request {
		q := smallReq()
		q.File, q.Stream = f, stream
		return q
	}
	// Stream 0's lane is made, its credit then recalled by stream 1's take,
	// which holds the bound's one entry in flight.
	z, err := r.c.Take(ctx, on(fz, 0))
	if err != nil {
		t.Fatalf("stream 0's first take: %v", err)
	}
	z.Release()
	g, err := r.c.Take(ctx, on(fg, 1))
	if err != nil {
		t.Fatalf("stream 1's take of the last entry: %v", err)
	}
	between = func() {
		seq := core.Seq(r.seq.Add(1))
		p := index.Placed{Extent: core.Extent{Len: 100}, Record: index.RecordAt{Segment: 1}, Version: g.Version()}
		if _, err := r.idx.WriteRetain(tag1, fg, p, seq); err != nil {
			t.Fatalf("stream 1's publish: %v", err)
		}
		g.Claimed(1)
	}
	tg, err := r.c.Take(ctx, on(ft, 0))
	if err == nil {
		tg.Release()
		t.Fatalf("the take was granted with the index full (EntriesLeft = %d), want a refusal naming the index", r.idx.EntriesLeft())
	}
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != core.LimitIndex {
		t.Fatalf("the take with the index full = %v, want a refusal naming the index", err)
	}
}
