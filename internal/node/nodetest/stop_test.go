package nodetest

import (
	"context"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/sim"
)

func TestStopLetsTheTestClockRun(t *testing.T) {
	clock := sim.NewTestClock(start)
	returned := make(chan struct{})
	go func() {
		stop(t, clock, func(context.Context) error {
			<-clock.After(100 * time.Millisecond)
			return nil
		})
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not let the test clock reach the stop's timer")
	}
}
