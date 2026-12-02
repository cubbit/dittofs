package api

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/sim"
)

// A panic of a call that answers in time is its caller's, as it is of a
// call run on the caller's own goroutine; a panic of a call past its bound
// reaches no caller, so it is logged, before what the call held is given back.
func TestBoundedHandsAPanicOn(t *testing.T) {
	clock := sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	var log bytes.Buffer
	s := &Server{d: Deps{Bound: clock.After, Logger: slog.New(slog.NewTextHandler(&log, nil))}}

	t.Run("in time", func(t *testing.T) {
		defer func() {
			if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "in time") || !strings.Contains(fmt.Sprint(p), "bound_internal_test.go") {
				t.Errorf("bounded with its call panicking: recovered %v, want the call's own panic with the call's stack", p)
			}
			if log.Len() != 0 {
				t.Errorf("the log after a call panicked in time: %q, want nothing, since its caller has the panic", log.String())
			}
		}()
		_, _, _ = s.bounded(func() { t.Error("late called for a call that answered in time") }, func() (answer, error) { panic("in time") })
	})

	t.Run("past its bound", func(t *testing.T) {
		answered, late, held := make(chan struct{}), make(chan struct{}), clock.Armed(callBound)
		go func() {
			<-held
			clock.Advance(callBound)
		}()
		type result struct {
			left bool
			err  error
		}
		got := make(chan result, 1)
		go func() {
			_, left, err := s.bounded(func() { close(late) }, func() (answer, error) {
				<-answered
				panic("past the bound")
			})
			got <- result{left, err}
			close(answered)
		}()
		select {
		case r := <-got:
			if !r.left || r.err != errUnanswered {
				t.Fatalf("bounded with its call held past the bound: left %v err %v, want left and errUnanswered", r.left, r.err)
			}
		// No clock reaches a bound that never ends its call, so this bounded
		// wait is the assertion.
		case <-time.After(10 * time.Second):
			t.Fatal("bounded with its call held past the bound: no answer once the bound passed")
		}
		select {
		case <-late:
		case <-time.After(10 * time.Second):
			t.Fatal("bounded with its call ended past the bound: late was not called")
		}
		if !strings.Contains(log.String(), "past the bound") {
			t.Errorf("the log after a call past its bound panicked: %q, want the panic logged", log.String())
		}
	})
}
