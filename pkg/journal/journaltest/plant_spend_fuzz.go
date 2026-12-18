//go:build journal_plant_fuzz

package journaltest

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/model"
)

// PlantedSpendTwoTarget opens a fixture target whose first write attempt
// draws two versions and is then refused for want of a spare, or, when
// succeed is set, draws one and goes on to the real write, so the retry's
// at-most-one-spend check reports the multi-version burn on the refused or
// the successful path.
func PlantedSpendTwoTarget(t testing.TB, succeed bool) (model.Target, func(), error) {
	open, _ := ModelTargets(t)
	tgt, done, err := open()
	if err != nil {
		return nil, nil, err
	}

	return &plantedSpendTwo{fixtureTarget: tgt.(*fixtureTarget), armed: true, succeed: succeed}, done, nil
}

type plantedSpendTwo struct {
	*fixtureTarget
	armed   bool
	succeed bool
}

func (x *plantedSpendTwo) Share(i int) model.Handle {
	return plantedSpendHandle{x.fixtureTarget.Share(i).(spareRetry), x}
}

type plantedSpendHandle struct {
	spareRetry
	x *plantedSpendTwo
}

func (h plantedSpendHandle) WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (v journal.Version, err error) {
	err = h.retry(func() error {
		if h.x.armed {
			h.x.armed = false
			draws := 2
			if h.x.succeed {
				draws = 1
			}
			for range draws {
				if _, err := h.f.J.Draw(); err != nil {
					return err
				}
			}
			if !h.x.succeed {
				return &journal.NoSpaceError{Limit: journal.LimitSpare, Missing: 1, Unit: journal.UnitSegments}
			}
		}
		v, err = h.Handle.WriteAt(ctx, id, off, p, mtime)
		return err
	})
	return v, err
}
