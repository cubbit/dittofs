package segment

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// slackPool builds a started pool of n content spares over its own seam and
// set, and waits until its refill has every one of them ready: the pool a
// slack test starts from. The cap is the segment cap the maker builds at.
func slackPool(t *testing.T, content int, cap int64) *Pool {
	t.Helper()

	seam, err := kit.NewSeam(t.TempDir())
	if err != nil {
		t.Fatalf("the seam could not be made: %v", err)
	}
	set := NewSet(cap, nil)
	maker := NewMaker(seam.FS(), set, 1<<62, 0, nil)
	pool := NewPool(maker, Targets{Content: content}, nil, nil)
	pool.Start()
	t.Cleanup(func() { pool.Stop() })
	waitUntil(t, "the pool to ready its content target", func() bool {
		return pool.Counters().Spares == int64(content)
	})
	return pool
}

// refillPoll is the pause between two reads of a condition the refill
// worker brings about: short beside the file it makes, so the wait ends soon
// after the condition holds.
const refillPoll = time.Millisecond

// waitUntil polls cond until it holds: the refill runs on its own worker and
// makes real files, so the condition is real work, and the test waits for it
// rather than for a time. hookDeadline is only the backstop that turns a
// condition the pool cannot reach into a failure on this assertion.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for deadline := time.Now().Add(hookDeadline); !cond(); time.Sleep(refillPoll) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the condition never held within %v", what, hookDeadline)
		}
	}
}

// TestHoldSlackLedger checks the borrowed slack rides the hold's own books
// exactly: a Hold of two with one slack spends the hold's genuine portion
// before the slack (a take of the split's own portion leaves the slack
// counted, for the piece it insures may still draw), consumes the slack on
// the next take, keeps it below a Replace that raises only the genuine
// portion, and returns the whole of what is left at Close so the pool's
// figures end where they began.
func TestHoldSlackLedger(t *testing.T) {
	pool := slackPool(t, 2, 16<<10)
	h, err := pool.Hold(2, 1)
	if err != nil {
		t.Fatalf("Hold(2,1): %v", err)
	}

	pool.mu.Lock()
	if h.left != 2 || h.slack != 1 {
		t.Fatalf("the hold opened at left %d slack %d, want 2 and 1", h.left, h.slack)
	}
	if pool.held.Load() != 2 || pool.slack != 1 {
		t.Fatalf("the pool holds %d with %d slack, want 2 and 1", pool.held.Load(), pool.slack)
	}
	pool.mu.Unlock()

	if _, err := h.Take(); err != nil {
		t.Fatalf("the hold's first take: %v", err)
	}
	pool.mu.Lock()
	if h.left != 1 || h.slack != 1 {
		t.Fatalf("after the genuine take left %d slack %d, want 1 and 1: the slack is consumed last", h.left, h.slack)
	}
	if pool.slack != 1 {
		t.Fatalf("the pool's slack fell to %d on the genuine take, want 1 held", pool.slack)
	}
	pool.mu.Unlock()

	if _, err := h.Take(); err != nil {
		t.Fatalf("the hold's second take: %v", err)
	}
	pool.mu.Lock()
	if h.left != 0 || h.slack != 0 {
		t.Fatalf("after the slack take left %d slack %d, want 0 and 0", h.left, h.slack)
	}
	if pool.slack != 0 || pool.held.Load() != 0 {
		t.Fatalf("the pool holds %d with slack %d after both takes, want 0 and 0", pool.held.Load(), pool.slack)
	}
	pool.mu.Unlock()

	// A replacement raises the genuine portion alone: the spare it stands
	// for is one a roll the reservation did not draw took, never the slack.
	h.Replace()
	pool.mu.Lock()
	if h.left != 1 || h.slack != 0 {
		t.Fatalf("after the replace left %d slack %d, want 1 and 0: the slack rides below the replace", h.left, h.slack)
	}
	if pool.slack != 0 {
		t.Fatalf("the pool's slack rose to %d on the replace, want 0", pool.slack)
	}
	pool.mu.Unlock()

	h.Close()
	pool.mu.Lock()
	if h.left != 0 || h.slack != 0 {
		t.Fatalf("after the close left %d slack %d, want 0 and 0", h.left, h.slack)
	}
	if pool.slack != 0 || pool.held.Load() != 0 {
		t.Fatalf("the pool holds %d with slack %d after the close, want 0 and 0", pool.held.Load(), pool.slack)
	}
	pool.mu.Unlock()
}

// TestARefusedHoldRetriesBesideOutstandingSlack checks the borrowed slack
// cannot starve a refused hold's retry: the goal's target term gives the
// borrow back to the figure a demand has to reach, so a hold refused beside
// an open slack hold — its demand recorded above the reduced target — is
// served once the refill has made the demand's own spares beside the slack
// the outstanding hold carries.
func TestARefusedHoldRetriesBesideOutstandingSlack(t *testing.T) {
	pool := slackPool(t, 2, 16<<10)
	a, err := pool.Hold(2, 1)
	if err != nil {
		t.Fatalf("Hold(2,1) over the pool's two spares: %v", err)
	}
	defer a.Close()
	// The goal names the reduced target beside the hold: one spare over the
	// two the column holds, ready for the hold's own takes.
	waitUntil(t, "the refill to serve the goal the slack hold names", func() bool {
		return pool.Counters().Spares == 3
	})

	// The second hold cannot be served at the settled goal: one ready spare
	// stands beside the two held. Its refusal records the two it asked.
	_, err = pool.Hold(2, 0)
	if err == nil {
		t.Fatal("Hold(2,0) was served beside the slack hold, want the spare refusal")
	}
	ns, ok := err.(*core.NoSpaceError)
	if !ok || ns.Limit != core.LimitSpare {
		t.Fatalf("the refusal beside the slack hold = %v, want the spare limit", err)
	}
	// The demand raises the target term back to its own ask — the slack
	// borrows against the target, never against a refused hold's demand —
	// and the refill makes the spares the retry needs.
	waitUntil(t, "the refill to serve the refused hold's demand", func() bool {
		return pool.Counters().Spares == 4
	})
	b, rerr := pool.Hold(2, 0)
	if rerr != nil {
		t.Fatalf("the refused hold's retry: %v, want nil", rerr)
	}
	b.Close()
}

// TestUnreservedTakesBorrowAgainstAnOpenSlackHold pins the trade the slack
// makes explicit on the unreserved side: with the column at one spare, a
// slack hold of it leaves an unreserved take nothing — the pool's last free
// spare is the one the slack borrowed, and the refill makes none back while
// the borrow stands. The take is served the moment the hold goes home.
func TestUnreservedTakesBorrowAgainstAnOpenSlackHold(t *testing.T) {
	pool := slackPool(t, 1, 16<<10)
	a, err := pool.Hold(1, 1)
	if err != nil {
		t.Fatalf("Hold(1,1) over the pool's one spare: %v", err)
	}
	if _, err := pool.Take(Content); err == nil {
		t.Fatal("an unreserved take was served beside the open slack hold, want the spare refusal")
	} else if ns, ok := err.(*core.NoSpaceError); !ok || ns.Limit != core.LimitSpare {
		t.Fatalf("the unreserved refusal beside the slack hold = %v, want the spare limit", err)
	}
	a.Close()
	if _, err := pool.Take(Content); err != nil {
		t.Fatalf("the unreserved take after the hold went home: %v", err)
	}
}

// emptyHandle is a covered write's handle in its own storage.
func emptyHandle(p *Pool) *Hold {
	h := new(Hold)
	p.HandleInto(h)
	return h
}

// TestATransferredSlackSpareServesTheReceivingHold checks the covered
// write's protection: a spare-holding take can hand one borrowed spare to
// an empty handle, and the receiver's roll takes it ahead of every
// unreserved write even when no free spare is left. The pool's held and
// slack figures do not move — only the spare's owner.
func TestATransferredSlackSpareServesTheReceivingHold(t *testing.T) {
	pool := slackPool(t, 2, 16<<10)
	from, err := pool.Hold(2, 1)
	if err != nil {
		t.Fatalf("Hold(2,1): %v", err)
	}
	to := emptyHandle(pool)
	if to == nil {
		t.Fatal("Handle returned nil on a started pool")
	}
	if !pool.TransferSlack(from, to) {
		t.Fatal("TransferSlack refused an open slack hold")
	}
	pool.mu.Lock()
	if from.left != 1 || from.slack != 0 || to.left != 1 || to.slack != 1 {
		t.Fatalf("after the transfer from left %d slack %d, to left %d slack %d, want 1/0 and 1/1", from.left, from.slack, to.left, to.slack)
	}
	if pool.held.Load() != 2 || pool.slack != 1 {
		t.Fatalf("the pool holds %d with %d slack, want 2 and 1: the spare only changed owner", pool.held.Load(), pool.slack)
	}
	pool.mu.Unlock()
	if _, err := to.Take(); err != nil {
		t.Fatalf("the receiving hold's take: %v", err)
	}
	if _, err := from.Take(); err != nil {
		t.Fatalf("the giving hold's take: %v", err)
	}
	from.Close()
	to.Close()
	if pool.TransferSlack(from, to) {
		t.Fatal("TransferSlack moved a spare out of a closed hold")
	}
}

// TestHoldIsEmptyOnlyUntilATransferFillsIt checks the classification a
// covered write's empty handle carries: it is empty until a transfer fills
// it, and a real hold is never empty, not even after its last spare is
// spent. The roll's journal-maximum answer reads the difference.
func TestHoldIsEmptyOnlyUntilATransferFillsIt(t *testing.T) {
	pool := slackPool(t, 1, 16<<10)
	real, err := pool.Hold(1, 1)
	if err != nil {
		t.Fatalf("Hold(1,1): %v", err)
	}
	if real.IsEmpty() {
		t.Fatal("a real hold is empty, want it classified as a hold")
	}
	empty := emptyHandle(pool)
	if !empty.IsEmpty() {
		t.Fatal("a fresh handle is not empty")
	}
	if !pool.TransferSlack(real, empty) {
		t.Fatal("TransferSlack refused an open slack hold")
	}
	if empty.IsEmpty() {
		t.Fatal("a filled handle is still empty, want it classified as a hold")
	}
	if _, err := empty.Take(); err != nil {
		t.Fatalf("the filled handle's take: %v", err)
	}
	if empty.IsEmpty() {
		t.Fatal("a filled handle is empty again after spending its spare, want it classified as a hold")
	}
	real.Close()
	empty.Close()
}

// TestLendSpareAddsAReplacementToTheRefillGoal checks a lent protection spare
// is a real debt, not slack: the pool's content goal rises so its refill makes
// the replacement that keeps the reservation's own spares backed.
func TestLendSpareAddsAReplacementToTheRefillGoal(t *testing.T) {
	pool := slackPool(t, 1, 16<<10)
	from, err := pool.Hold(1, 0)
	if err != nil {
		t.Fatalf("Hold(1,0): %v", err)
	}
	to := emptyHandle(pool)
	pool.mu.Lock()
	before := pool.contentGoalLocked()
	pool.mu.Unlock()
	if !pool.LendSpare(from, to) {
		t.Fatal("LendSpare refused an open holds pair")
	}
	pool.mu.Lock()
	after, slack, held := pool.contentGoalLocked(), pool.slack, pool.held.Load()
	pool.mu.Unlock()
	if after != before+1 {
		t.Fatalf("content goal after lend = %d, want %d: the loan must ask the refill for a replacement", after, before+1)
	}
	if slack != 0 || held != 2 {
		t.Fatalf("after lend slack=%d held=%d, want slack 0 and held 2", slack, held)
	}
	waitUntil(t, "the refill to make the loan replacement", func() bool {
		return pool.Counters().Spares >= int64(after)
	})
	if _, err := to.Take(); err != nil {
		t.Fatalf("the protected hold's take: %v", err)
	}
	if _, err := from.Take(); err != nil {
		t.Fatalf("the reservation's own take: %v", err)
	}
	from.Close()
	to.Close()
}
