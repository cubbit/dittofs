package durability

import (
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// An empty window of a segment the stream has already left resolves without
// rolling the newer ended segment the stream is on now: its resolution must
// not wait on a roll the older segment does not need.
// An empty window behind one whose re-append is refused still resolves: it
// has no record to order behind the refusal.
func TestAnEmptyWindowResolvesBehindARefusedOne(t *testing.T) {
	r := newRigUnstarted(t, 1)
	st := r.d.made[0]
	st.s = r.streams.Stream(0)
	r.streams.OnEnd(r.d.onEnd)
	r.d.BindStreams(r.streams)
	f := file(1)

	// A holds an unsynced header-only record when a failed append ends it,
	// so its window has a record to re-append and the stream's stop is the
	// only reason the re-append can refuse.
	a := r.appendKind(t, f, format.KindDelete, format.RecordBody{})
	r.failNextWrite(t, a.Segment, errors.New("write boom A"))
	r.appendFailing(t, f, 1)

	// A failed append in the next segment before any sync of it stops the
	// stream: the re-append of A's record then meets a stopped stream, an
	// ordinary refusal that leaves the record in its window.
	b := r.appendWrite(t, f, 2, "b")
	r.failNextWrite(t, b.Segment, errors.New("write boom B"))
	r.appendFailing(t, f, 3)

	eventually(t, "the two end events", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.ends) == 2
	})
	r.d.takeWindows(st)
	empty := &window{id: 1 << 40, seg: 1 << 20}
	st.windows = append(st.windows, empty)

	r.d.resolveWindows(st)

	if slices.Contains(st.windows, empty) {
		t.Fatal("the empty window still waits behind the refused one")
	}
	if len(st.windows) == 0 {
		t.Fatal("the refused window was resolved too")
	}
}

// A dead view resolves nothing more, here or in any later window: the
// resolution would announce a segment over a view that can take no append.
func TestAnEmptyWindowWaitsBehindADeadView(t *testing.T) {
	r := newRigUnstarted(t, 1)
	st := r.d.made[0]
	st.s = r.streams.Stream(0)
	blocked := &window{id: 1 << 40, seg: 1, deadView: true}
	empty := &window{id: 1<<40 + 1, seg: 2}
	st.windows = []*window{blocked, empty}

	r.d.resolveWindows(st)

	if len(st.windows) != 2 {
		t.Fatalf("the windows left are %v, want both: a dead view resolves no later window", st.windows)
	}
}

func TestAnEmptyWindowDoesNotWaitForANewerEndedSegment(t *testing.T) {
	r := newRigUnstarted(t, 1)
	st := r.d.made[0]
	st.s = r.streams.Stream(0)
	r.streams.OnEnd(r.d.onEnd)
	r.d.BindStreams(r.streams)
	f := file(1)

	// A: synced, then a failed append ends it with an empty window.
	a := r.appendWrite(t, f, 0, "a")
	r.syncStream(t, f)
	r.failNextWrite(t, a.Segment, errors.New("write boom A"))
	r.appendFailing(t, f, 1)

	// Roll to B, prove B durable once, then end B with a failed append, so
	// the stream is on an ended B and is not stopped.
	b := r.appendWrite(t, f, 2, "b")
	if b.Segment == a.Segment {
		t.Fatalf("B is A: %d", b.Segment)
	}
	r.syncStream(t, f)
	r.failNextWrite(t, b.Segment, errors.New("write boom B"))
	r.appendFailing(t, f, 3)

	eventually(t, "both end events", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.ends) == 2
	})

	// No content spare can be had: hold the makes, drain the class.
	made := r.seam.Hold(t, kit.OpCreate, "*.spare.tmp")
	defer made.Release()
	for {
		_, err := r.pool.Take(segment.Content)
		var ns *core.NoSpaceError
		if errors.As(err, &ns) {
			break
		}
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
	}

	r.d.takeWindows(st)
	r.d.resolveWindows(st)

	if r.d.WindowOpen(a.Segment) {
		t.Errorf("A's empty window is still open: resolving it waits on a roll of the newer ended segment B")
	}
	sel := reclaim.NewSelector(r.set, r.ix, unread.New(r.clock), r.d, nil)
	got := sel.Select(reclaim.Scope{}, 10)
	if !slices.ContainsFunc(got, func(c reclaim.Candidate) bool { return c.ID == a.Segment }) {
		t.Errorf("reclamation cannot select A (%d): %+v", a.Segment, got)
	}
	sel.Done(a.Segment)
}
