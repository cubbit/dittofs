package workqueue_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/health/monitor"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// validLimits has a RunTimeout no test reaches, so only a test that sets its own
// sees a run end at its deadline.
func validLimits() workqueue.Limits {
	return workqueue.Limits{
		Batch:       1,
		Concurrency: 1,
		Weight:      1,
		Total:       1,
		RunTimeout:  1000 * time.Hour,
	}
}

// Register refuses, with a panic naming the field, every limit the scheduler
// cannot honour, and never substitutes a default.
func TestRegisterRefusesLimitsItCannotHonour(t *testing.T) {
	for _, c := range []struct {
		field string
		bad   func(*workqueue.Limits)
	}{
		{"Batch", func(l *workqueue.Limits) { l.Batch = 0 }},
		{"Concurrency", func(l *workqueue.Limits) { l.Concurrency = 0 }},
		{"Rate", func(l *workqueue.Limits) { l.Rate = 10 }},
		{"Rate", func(l *workqueue.Limits) { l.Rate = math.NaN() }},
		{"Weight", func(l *workqueue.Limits) { l.Weight = 0 }},
		{"Total", func(l *workqueue.Limits) { l.Total = 0 }},
		{"RunTimeout", func(l *workqueue.Limits) { l.RunTimeout = 0 }},
		{"Deadline", func(l *workqueue.Limits) { l.Deadline = -time.Second }},
	} {
		l := validLimits()
		c.bad(&l)

		got := panicOf(func() { newScheduler(t).Register(newWorkload(), l) })
		if !strings.Contains(got, "Limits."+c.field+" ") {
			t.Errorf("Register(%+v) panic = %q, want one naming Limits.%s", l, got, c.field)
		}
	}
}

// Register numbers the sources it accepts in registration order, a Deadline of
// 0 (retry for as long as the source asks) among them.
func TestRegisterNumbersSourcesInOrder(t *testing.T) {
	s := newScheduler(t)
	timed := validLimits()
	timed.Deadline = time.Minute

	for want, l := range []workqueue.Limits{validLimits(), timed} {
		var id workqueue.SourceID

		if got := panicOf(func() { id = s.Register(newWorkload(), l) }); got != "" {
			t.Fatalf("Register(%+v) panicked: %s", l, got)
		}

		if id != workqueue.SourceID(want) {
			t.Errorf("registration %d: SourceID = %d, want %d", want, id, want)
		}
	}
}

// newScheduler builds a scheduler over the set's test clock and a watchdog loop,
// as the node hands them over.
func newScheduler(t *testing.T) *workqueue.Scheduler {
	t.Helper()

	clk := sim.NewTestClock(time.Unix(0, 0))
	loop := monitor.NewWatchdog(clk).Loop("workqueue")
	t.Cleanup(loop.Close)

	s := workqueue.New(clk, loop)

	t.Cleanup(func() { stopWithin(t, s, context.Background()) })

	return s
}

// Register after Start panics naming it: dispatch has begun without the source.
func TestRegisterAfterStartPanics(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s := newScheduler(t)
	s.Start()

	if got := panicOf(func() { s.Register(newWorkload(), validLimits()) }); !strings.Contains(
		got,
		"Register after Start",
	) {
		t.Errorf("Register after Start: panic = %q, want one naming Register after Start", got)
	}
}

// New refuses a nil Clock or Loop, which the first dispatch would dereference.
func TestNewRefusesNilArguments(t *testing.T) {
	clk := sim.NewTestClock(time.Unix(0, 0))
	loop := monitor.NewWatchdog(clk).Loop("workqueue")
	t.Cleanup(loop.Close)

	for _, c := range []struct {
		name string
		clk  workqueue.Clock
		loop workqueue.Loop
	}{
		{"nil Clock", nil, loop},
		{"nil Loop", clk, nil},
	} {
		if got := panicOf(func() { workqueue.New(c.clk, c.loop) }); !strings.Contains(
			got,
			"nil Clock or Loop",
		) {
			t.Errorf("New with %s: panic = %q, want one naming the nil argument", c.name, got)
		}
	}
}

// Register refuses a nil Source, which it could never run.
func TestRegisterRefusesNilSource(t *testing.T) {
	if got := panicOf(func() { newScheduler(t).Register(nil, validLimits()) }); !strings.Contains(
		got,
		"nil Source",
	) {
		t.Errorf("Register(nil) panic = %q, want one naming the nil Source", got)
	}
}

// panicOf returns what f panics with, or "" when it returns.
func panicOf(f func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
		}
	}()

	f()

	return ""
}
