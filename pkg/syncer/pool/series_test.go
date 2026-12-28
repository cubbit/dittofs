package pool

import (
	"log/slog"
	"testing"
	"time"
)

// handClock is a Clock the test moves by hand; nothing here waits on After.
type handClock struct{ at time.Duration }

func (c *handClock) Elapsed() time.Duration              { return c.at }
func (c *handClock) After(time.Duration) <-chan struct{} { return nil }

// seriesStore is a store whose upload half starts healthy, as registration
// leaves it, its lines discarded.
func seriesStore() *store {
	st := &store{name: "a", log: slog.New(slog.DiscardHandler)}
	st.halves[upHalf].hs, st.halves[upHalf].lines = newDirState(), make(chan struct{}, 1)
	return st
}

// feed steps st's upload half through steps, in order.
func (st *store) feed(steps ...step) {
	for _, s := range steps {
		st.step(upHalf, s.e, s.at)
	}
}

// A re-admission that read its clock before Stats read an open outage
// records less time than Stats showed; the next read shows no less, since
// syncer_store_unhealthy_seconds_total is a counter.
func TestHealthSeriesNeverStepsBack(t *testing.T) {
	st, c := seriesStore(), &handClock{}
	sh := &st.halves[upHalf]
	st.feed(sharedFail(0, errProbe1), sharedFail(0, errProbe2))

	c.at = 10 * time.Second
	if healthy, d := sh.healthSeries(c); healthy || d != c.at {
		t.Fatalf("healthSeries during the outage = %t, %v; want false, %v", healthy, d, c.at)
	}
	readmitAt := 8 * time.Second
	st.feed(sharedPass(readmitAt-time.Second), sharedPass(readmitAt))
	if got := time.Duration(sh.unhealthyFor.Load()); got != readmitAt {
		t.Fatalf("the re-admission recorded %v unhealthy, want %v, less than Stats showed", got, readmitAt)
	}
	if healthy, d := sh.healthSeries(c); !healthy || d != c.at {
		t.Errorf("healthSeries after the re-admission = %t, %v; want true, %v, never less than shown", healthy, d, c.at)
	}
}

// An own probe failure that marks a shared outage as the store's own
// publishes the snapshot again; the time unhealthy still runs from the turn,
// not from the failure.
func TestHealthSeriesRunsFromTheTurnWhenAnOutageBecomesOwn(t *testing.T) {
	st, c := seriesStore(), &handClock{}
	sh := &st.halves[upHalf]
	st.feed(sharedFail(0, errProbe1), sharedFail(0, errProbe2), ownFail(3*time.Second, accessErr))
	if !sh.hs.byWindow {
		t.Fatal("the own probe failure left the outage shared, want it marked the store's own")
	}

	c.at = 10 * time.Second
	if healthy, d := sh.healthSeries(c); healthy || d != c.at {
		t.Errorf("healthSeries after the outage became own = %t, %v; want false, %v, from the turn at 0", healthy, d, c.at)
	}
}
