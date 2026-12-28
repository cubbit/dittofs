package protocol

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Once a session's opens begin to close, a LOCK that waits is taken back and answered,
// and none is taken any more. Catches a wait that starts behind the session's end,
// which nothing ends.
func TestASessionsOpensCloseToLocks(t *testing.T) {
	f := newFileIDs(1)
	var answers []error
	withdrawn := 0
	takes := func(o Open) bool {
		return o.Locks.Take(t.Context(), &core.Request{}, func() *LockWait {
			return &LockWait{
				Cancel: func(context.Context) (bool, error) { withdrawn++; return false, nil },
				Done:   func(err error) { answers = append(answers, err) },
			}
		})
	}
	o, _ := f.Get(1, mustOpen(t, f, openOf(1, 1)))
	if !takes(o) {
		t.Fatal("an open takes no LOCK")
	}
	f.closeLocks(t.Context())
	if withdrawn != 1 || len(answers) != 1 || !errors.Is(answers[0], vfs.ErrRangeNotLocked) {
		t.Errorf("the LOCK that waited was taken back %d times and answered %v; want once, and %v", withdrawn, answers, vfs.ErrRangeNotLocked)
	}
	if takes(o) {
		t.Error("the open takes a LOCK while its session ends")
	}
}

// A wait's request is answered what taking the wait back says, before what ended it: a
// lock granted first is a success, and a withdrawal that failed is no lock. Catches a
// client told it holds a lock because the service was too busy to say.
func TestAWaitIsAnsweredWhatItsWithdrawalSays(t *testing.T) {
	for name, c := range map[string]struct {
		granted   bool
		err, want error
	}{
		"taken back":                {want: vfs.ErrLocked},
		"granted first":             {granted: true},
		"of a share that is gone":   {err: vfs.ErrStale, want: vfs.ErrStale},
		"refused by a busy service": {err: &vfs.Delay{Cause: vfs.DelayConflict}, want: vfs.ErrRangeNotLocked},
	} {
		var l OpenLocks
		answer := errors.New("none")
		l.Take(t.Context(), &core.Request{}, func() *LockWait {
			return &LockWait{
				Cancel: func(context.Context) (bool, error) { return c.granted, c.err },
				Done:   func(err error) { answer = err },
			}
		})
		l.End(t.Context(), vfs.ErrLocked, func(*LockWait) bool { return true })
		if !errors.Is(answer, c.want) {
			t.Errorf("a wait %s is answered %v, want %v", name, answer, c.want)
		}
	}
}
