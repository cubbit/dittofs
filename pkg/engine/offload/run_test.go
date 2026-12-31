package offload_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// A pass captures, registers the offers while it still holds the guards,
// then releases them, and releases the registry entry once when Run
// returns.
func TestRunRegistersUnderTheGuardsAndReleasesOnce(t *testing.T) {
	f := enginetest.New(t)
	var files []entity.FileID
	for _, name := range []string{"a", "b"} {
		_, id := f.File(name)
		write(t, f, id, 0, []byte("data"))
		files = append(files, id)
	}
	c := newCarving(t, f, 0, files...)

	var events []string
	var offered []journal.FileID
	capture := c.p.Capture
	c.p.Capture = func(ctx context.Context, ids []entity.FileID) ([]journal.Capture, func(), error) {
		events = append(events, "capture")
		throughs, _, err := capture(ctx, ids)
		return throughs, func() { events = append(events, "unlock") }, err
	}
	c.p.Register = func(offers []journal.Offer) func() {
		events = append(events, "register")
		for _, o := range offers {
			if len(o.Dirty) > 0 {
				offered = append(offered, o.ID)
			}
		}
		return func() { events = append(events, "release") }
	}
	c.run(t)

	if want := []string{"capture", "register", "unlock", "release"}; !slices.Equal(events, want) {
		t.Errorf("events %v, want %v: register under the guards, release once at return", events, want)
	}
	if len(offered) != len(files) {
		t.Errorf("Register saw dirty offers for %d files, want %d", len(offered), len(files))
	}
}

// A failed capture offers nothing and ends each file Retry with its error,
// whatever Removed would answer, which it never asks: no offered content can
// have been removed. The pass has no handle: a call on it would panic.
func TestRunAfterAFailedCapture(t *testing.T) {
	errCapture := errors.New("capture failed")
	for _, c := range []struct {
		removed bool
		want    workqueue.Result
	}{
		{false, workqueue.Result{Outcome: workqueue.Retry, Err: errCapture}},
		{true, workqueue.Result{Outcome: workqueue.Retry, Err: errCapture}},
	} {
		files := []offload.File{{ID: entity.FileID{1}}, {ID: entity.FileID{2}}}
		rs := offload.Run(t.Context(), offload.Deps{Clock: sim.NewTestClock(time.Unix(0, 0)), Tracer: unsampled}, offload.Pass{
			Files: files, Stats: offload.NewStats(), Failures: offload.NewFailures(),
			Capture: func(context.Context, []entity.FileID) ([]journal.Capture, func(), error) {
				return nil, nil, errCapture
			},
			Register: func([]journal.Offer) func() {
				t.Errorf("removed %v: Register ran after a failed capture, want nothing offered", c.removed)
				return func() {}
			},
			Removed: func() bool {
				t.Errorf("removed %v: Removed asked after a failed capture, want it asked only inside the offer", c.removed)
				return c.removed
			},
		})
		if len(rs) != len(files) {
			t.Fatalf("removed %v: %d results, want one per file", c.removed, len(rs))
		}
		for i, r := range rs {
			if r.Outcome != c.want.Outcome || !errors.Is(r.Err, c.want.Err) || (c.want.Err == nil && r.Err != nil) {
				t.Errorf("removed %v, file %d: %v, %v; want %v, %v", c.removed, i, r.Outcome, r.Err, c.want.Outcome, c.want.Err)
			}
		}
	}
}
