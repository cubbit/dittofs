// Package clock reads the real clock, under its own name and a renamed one,
// and through context deadlines.
package clock

import (
	"context"
	"time"
	tm "time"
)

func reads(ctx context.Context) {
	_ = time.Now()
	f := time.Since
	_ = f
	tm.Sleep(time.Second)
	_, cancel := context.WithTimeout(ctx, tm.Duration(1))
	cancel()
	<-time.After(time.Millisecond)
}
