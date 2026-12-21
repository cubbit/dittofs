//go:build syncer_fairness

package pool_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
)

// Two flows on one store, kept backlogged, both uploading blocks an eighth of
// the largest, one flow's link four times as long per byte as the other's. It
// asserts the worker-time each was credited stays within one quantum, and logs
// that the slow flow moves about a quarter of the other's bytes. A scheduler
// charging bytes gives the slow flow four times the workers. With blocks this
// small a turn ends at the cap before it spends its quantum, which accounts for
// at least part of the gap, and the row fails.
func TestFairWorkerTimePerFlow(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const slowBy = 4
	cfg, largest := fairConfig(t)
	synctest.Test(t, func(t *testing.T) {
		credited, moved, quantum := fairRun(t, cfg, [2]int64{largest / 8, largest / 8}, [2]time.Duration{xferPerByte, slowBy * xferPerByte})
		t.Logf("worker-time credited %v, bytes moved %v, largest quantum %v", credited, moved, quantum)
		if d := (credited[0] - credited[1]).Abs(); d > quantum {
			t.Errorf("worker-time credited: the fast flow %v, the slow flow %v, %v apart; want within one quantum, %v", credited[0], credited[1], d, quantum)
		}
	})
}
