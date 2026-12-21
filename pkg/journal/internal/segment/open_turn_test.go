package segment

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestStreamOpeningTurn checks the opening turn a fresh stream's first writers
// share: one writer holds it until it ends, a waiter takes it only after a
// failed attempt ends, and a writer arriving once the stream has reserved a
// record still waits for the held turn to end before it proceeds.
func TestStreamOpeningTurn(t *testing.T) {
	s, _, _, _ := idleOver(t, 64<<10, kit.NewStopwatchClock())
	if !s.Opening() {
		t.Fatal("a fresh stream reports its opening done")
	}

	var first OpenTurn
	s.BeginOpen(&first)
	if first.s == nil {
		t.Fatal("the first writer took no opening turn")
	}

	waiting := make(chan struct{}, 4)
	s.SetOpenWaitHook(func() { waiting <- struct{}{} })

	var second OpenTurn
	secondGot := make(chan bool, 1)
	go func() {
		s.BeginOpen(&second)
		secondGot <- second.s != nil
	}()
	<-waiting
	select {
	case held := <-secondGot:
		t.Fatalf("a second writer's BeginOpen returned (held=%v) while the turn was held", held)
	default:
	}
	// The first attempt ended with the stream still fresh: the waiter takes
	// the turn.
	first.End()
	if held := <-secondGot; !held {
		t.Fatal("the waiter did not take the opening turn after the first writer ended its failed attempt")
	}

	// While the turn is held, the stream reserves its first record. A writer
	// arriving now must still wait for the turn to end, so the opener's grant
	// is released before any covered write is admitted.
	idleAppend(t, s, 1, 0)
	var third OpenTurn
	thirdGot := make(chan bool, 1)
	go func() {
		s.BeginOpen(&third)
		thirdGot <- third.s != nil
	}()
	<-waiting
	select {
	case held := <-thirdGot:
		t.Fatalf("a writer arriving after the first reservation returned (held=%v) while the turn was held", held)
	default:
	}
	second.End()
	if held := <-thirdGot; held {
		t.Fatal("the writer arriving after the first reservation took the opening turn, want none")
	}
	if s.Opening() {
		t.Fatal("an opened stream still reports an opening turn")
	}
	var fourth OpenTurn
	s.BeginOpen(&fourth)
	if fourth.s != nil {
		t.Fatal("a writer took an opening turn after the stream was opened")
	}
}
