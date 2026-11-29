// Package clock reads the real clock and the default logger, under their own
// names and a renamed one, as function values and through context deadlines.
package clock

import (
	"context"
	"log/slog"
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
	_, cancel = context.WithDeadlineCause(ctx, time.Time{}, nil)
	cancel()
	slog.Info("syncer")
	var l *slog.Logger
	l.Info("given")
}
