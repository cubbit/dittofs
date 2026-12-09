package engine_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// unsettledJournal is the fake journal with its spare pool held short until
// the test settles it.
type unsettledJournal struct {
	*enginetest.FakeJournal
	settled atomic.Bool
}

func (j *unsettledJournal) SparesReady() bool { return j.settled.Load() }

// SparesReady is false before Start and after Close. Once started it waits on
// every open journal's pool, and is true with no journal open, whose device
// was refused, since then no write waits on a spare.
func TestSparesReadyFollowsTheEnginesLife(t *testing.T) {
	refused := fmt.Errorf("the device is refused: %w", journal.ErrUnreadable)
	for _, tc := range []struct {
		name   string
		refuse bool
	}{{"a journal", false}, {"its device refused", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var j *unsettledJournal
			deps := []func(*engine.Deps){func(d *engine.Deps) { d.Holds = noHolds{} }}
			if tc.refuse {
				deps = append(deps, func(d *engine.Deps) {
					d.Open = func(context.Context, string, journal.Version, journal.JournalID, []entity.SyncMark) (engine.Journal, error) {
						return nil, refused
					}
				})
			}
			u := enginetest.NewUnit(t, enginetest.UnitOptions{
				Unstarted: true,
				Deps:      deps,
				Journal: func(f *enginetest.FakeJournal) engine.Journal {
					j = &unsettledJournal{FakeJournal: f}
					return j
				},
				Stop: func(*engine.Engine) {}, // the test closes it
			})
			if u.E.SparesReady() {
				t.Errorf("SparesReady before Start: got true, want false")
			}
			if err := u.E.Start(t.Context(), []engine.Share{u.Share}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if !tc.refuse {
				if u.E.SparesReady() {
					t.Errorf("SparesReady with the journal's pool short: got true, want false")
				}
				j.settled.Store(true)
			}
			if !u.E.SparesReady() {
				t.Errorf("SparesReady once started and settled: got false, want true")
			}
			if !tc.refuse {
				// A journal short again, as one attached after ready is,
				// does not take the engine back.
				j.settled.Store(false)
				if !u.E.SparesReady() {
					t.Errorf("SparesReady with a journal short after ready: got false, want true")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := u.E.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if u.E.SparesReady() {
				t.Errorf("SparesReady after Close: got true, want false")
			}
		})
	}
}
