package engine_test

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// shortPool is a journal whose spare pool is still making its first spares.
type shortPool struct{ engine.Journal }

func (shortPool) SparesReady() bool { return false }

// A journal the retried open attaches after Start is waited for as one Start
// opened: SparesReady stays false until its pool settles.
func TestSparesReadyWaitsForTheJournalALateAttachOpens(t *testing.T) {
	s := newStarter(t, withOpens(unsuitable()), withStartDeps(func(d *engine.Deps) {
		inner := d.Open
		d.Open = func(ctx context.Context, dir string, floor journal.Version, expect journal.JournalID, marks []entity.SyncMark) (engine.Journal, error) {
			j, err := inner(ctx, dir, floor, expect, marks)
			if err != nil {
				return nil, err
			}
			return shortPool{j}, nil
		}
	}))
	s.closeAtEnd(t)
	if err := s.start(t); err != nil {
		t.Fatal(err)
	}
	if !s.e.SparesReady() {
		t.Fatal("SparesReady with the device refused and its open retried: got false, want true for the refused device")
	}

	s.retry(t, retryEvery)
	s.attached(t)

	if s.e.SparesReady() {
		t.Errorf("SparesReady once the retried open attached a journal whose pool made no spare: got true, want false until that pool settles")
	}
}
