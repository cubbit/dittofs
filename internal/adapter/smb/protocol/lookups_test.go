package protocol

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// The bound, from its own figures: a thousand and twenty-four at once, and a
// hundred a minute after.
const (
	atOnce    = 1024
	nextAfter = 600 * time.Millisecond
)

var errNobody = errors.New("nobody")

func findsNobody() error   { return errNobody }
func findsSomebody() error { return nil }

// ran is how many of n lookups run find, and fails for one whose answer is
// neither find's nor the refusal.
func (l *Lookups) ran(t *testing.T, n int, find func() error) (ran int) {
	t.Helper()
	for range n {
		called := false
		err := l.Do(func() error { called = true; return find() })
		if want := find(); called && !errors.Is(err, want) || !called && !errors.Is(err, ErrTooManyLookups) {
			t.Fatalf("a lookup that ran, %t, is answered %v, want %v or the refusal", called, err, want)
		}
		if called {
			ran++
		}
	}
	return ran
}

// A session's lookups that find nobody are bounded, and another's are not
// affected; one more runs for each interval that passes, and none past the bound
// however long it was idle. Those that find somebody are not counted.
func TestLookupsThatFindNobodyAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l, other Lookups
		if got := l.ran(t, 3*atOnce, findsSomebody); got != 3*atOnce {
			t.Errorf("%d of %d lookups that find somebody run, want all", got, 3*atOnce)
		}
		if got := l.ran(t, atOnce+10, findsNobody); got != atOnce {
			t.Errorf("%d lookups that find nobody run at once, want %d", got, atOnce)
		}
		if got := l.ran(t, 1, findsSomebody); got != 0 {
			t.Error("a lookup past the bound runs")
		}
		if got := other.ran(t, 1, findsNobody); got != 1 {
			t.Error("another session's lookup is refused")
		}
		time.Sleep(nextAfter - time.Nanosecond) // the bubble's clock, which moves once nothing runs
		if got := l.ran(t, 1, findsNobody); got != 0 {
			t.Errorf("a lookup runs before %s", nextAfter)
		}
		time.Sleep(time.Nanosecond)
		if got := l.ran(t, 5, findsNobody); got != 1 {
			t.Errorf("%d lookups run after %s, want 1", got, nextAfter)
		}
		time.Sleep(24 * time.Hour)
		if got := l.ran(t, atOnce+10, findsNobody); got != atOnce {
			t.Errorf("%d lookups run after a day idle, want %d", got, atOnce)
		}
	})
}

// Lookups that run at once are each counted while they do, so together they keep
// to the bound, and each that finds somebody makes room again.
func TestLookupsAreCountedWhileTheyRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lookups
		hold, ended := make(chan struct{}), make(chan error, atOnce)
		for range atOnce {
			go func() { ended <- l.Do(func() error { <-hold; return nil }) }()
		}
		synctest.Wait()
		if got := l.ran(t, 1, findsNobody); got != 0 {
			t.Errorf("a lookup runs beside %d others", atOnce)
		}
		close(hold)
		for range atOnce {
			if err := <-ended; err != nil {
				t.Errorf("a lookup that found somebody is answered %v", err)
			}
		}
		if got := l.ran(t, atOnce+1, findsNobody); got != atOnce {
			t.Errorf("%d lookups run once those found somebody, want %d", got, atOnce)
		}
	})
}

// However long one that finds somebody ran, it makes room for no more than it
// took: beside one, a session's others are one fewer, and once it ended one more.
func TestALookupMakesRoomForOne(t *testing.T) {
	for _, ranFor := range []time.Duration{0, nextAfter / 2, 10 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			var l Lookups
			hold, ended := make(chan struct{}), make(chan error)
			go func() { ended <- l.Do(func() error { <-hold; return nil }) }()
			synctest.Wait()
			time.Sleep(ranFor) // the bubble's clock
			if got := l.ran(t, atOnce+1, findsNobody); got != atOnce-1 {
				t.Errorf("%d lookups run beside one that has for %s, want %d", got, ranFor, atOnce-1)
			}
			close(hold)
			if err := <-ended; err != nil {
				t.Errorf("a lookup that found somebody is answered %v", err)
			}
			if got := l.ran(t, 3, findsNobody); got != 1 {
				t.Errorf("%d lookups run once it ended after %s, want 1", got, ranFor)
			}
		})
	}
}
