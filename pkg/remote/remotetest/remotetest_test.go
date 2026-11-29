package remotetest_test

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/remote/remotetest"
	"github.com/cubbit/dittofs/pkg/sim"
)

// The suite through its own exported surface, against the in-memory store:
// every row it holds runs and passes on a conforming store.
func TestRun(t *testing.T) {
	remotetest.Run(t, func(t *testing.T) remotetest.Subject {
		s := memory.New(sim.NewTestClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)).Now, remote.ChecksumCRC32C)
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})

		return remotetest.Subject{Store: s}
	})
}
