package offload_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// openHandle is a share's handle on a real journal under a temporary
// directory, its version limit raised and its spares made.
func openHandle(t *testing.T) *journal.Handle {
	t.Helper()
	h, err := journaltest.New(t).J.Share(1, 0, journal.Version{})
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	return h
}

// A pass over a real journal captures, registers the offers while it still
// holds the guards, then releases them, and releases the registry entry once
// when Run returns; nothing is carved yet, so each file is Retry.
func TestRunRegistersUnderTheGuardsAndReleasesOnce(t *testing.T) {
	h := openHandle(t)
	files := []entity.FileID{{1}, {2}}
	var throughs []journal.Capture
	for _, f := range files {
		id := journal.NewFileID(f)
		v, err := h.WriteAt(t.Context(), id, 0, []byte("data"), 1)
		if err != nil {
			t.Fatalf("WriteAt %v: %v", f, err)
		}
		throughs = append(throughs, journal.Capture{ID: id, Through: v})
	}

	var events []string
	var offered []journal.FileID
	rs := offload.Run(t.Context(), offload.Deps{Offers: h}, offload.Pass{
		Files: files,
		Capture: func(context.Context, []entity.FileID) ([]journal.Capture, func(), error) {
			events = append(events, "capture")
			return throughs, func() { events = append(events, "unlock") }, nil
		},
		Register: func(offers []journal.Offer) func() {
			events = append(events, "register")
			for _, o := range offers {
				if len(o.Dirty) > 0 {
					offered = append(offered, o.ID)
				}
			}
			return func() { events = append(events, "release") }
		},
		Removed: func() bool { return false },
	})

	if want := []string{"capture", "register", "unlock", "release"}; !slices.Equal(events, want) {
		t.Errorf("events %v, want %v: register under the guards, release once at return", events, want)
	}
	if len(offered) != len(files) {
		t.Errorf("Register saw dirty offers for %d files, want %d", len(offered), len(files))
	}
	if len(rs) != len(files) {
		t.Fatalf("%d results, want one per file", len(rs))
	}
	for i, r := range rs {
		if r.Outcome != workqueue.Retry || r.Err != nil {
			t.Errorf("file %d: %v, %v; want Retry with no error until the pipeline carves", i, r.Outcome, r.Err)
		}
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
		files := []entity.FileID{{1}, {2}}
		rs := offload.Run(t.Context(), offload.Deps{}, offload.Pass{
			Files: files,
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
