package sim

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var (
	eio    = FaultAction{Err: syscall.EIO}
	enospc = FaultAction{Err: syscall.ENOSPC}
)

func newSchedule(t *testing.T, seed uint64, rules ...Rule) *Schedule {
	t.Helper()

	s, err := NewSchedule(seed, nil, rules...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// at returns the results s gives one call of op on key, as an action.
func at(s *Schedule, op, key string) FaultAction {
	d, tear, err := s.At(op, []byte(key))
	return FaultAction{Delay: d, Err: err, TearAfter: tear}
}

// atSite returns the results s gives one call of op on key from site, as an
// action.
func atSite(s *Schedule, op, key string, site Site) FaultAction {
	d, tear, err := s.AtSite(op, []byte(key), site)
	return FaultAction{Delay: d, Err: err, TearAfter: tear}
}

// frame is a site naming one function.
func frame(name string) Site {
	return func() []string { return []string{name} }
}

// calls returns the actions s gives n calls of op on key.
func calls(s *Schedule, op, key string, n int) []FaultAction {
	got := make([]FaultAction, n)
	for i := range got {
		got[i] = at(s, op, key)
	}
	return got
}

// fires returns the 1-based numbers of the calls in got that did not pass.
func fires(got []FaultAction) []int {
	var n []int
	for i, a := range got {
		if a != (FaultAction{}) {
			n = append(n, i+1)
		}
	}
	return n
}

// mixed drives s with a fixed interleaving of ops and keys.
func mixed(s *Schedule) []FaultAction {
	ops := []string{"read", "write", "sync"}
	keys := []string{"seg-1", "seg-2", "format", "seg-3", "catalog"}

	got := make([]FaultAction, 1000)
	for i := range got {
		got[i] = at(s, ops[i%len(ops)], keys[i%len(keys)])
	}
	return got
}

var mixedRules = []Rule{
	{Op: "read", Key: "seg-*", Prob: 0.3, Action: eio},
	{Op: "write", Key: "*", Prob: 0.2, Action: FaultAction{TearAfter: 3}},
	{Op: "*", Key: "*", Prob: 0.1, Action: FaultAction{TearAfter: Lose}},
}

func TestSameSeedAndRulesGiveTheSameActions(t *testing.T) {
	want := mixed(newSchedule(t, 7, mixedRules...))
	got := mixed(newSchedule(t, 7, mixedRules...))

	if !slices.Equal(got, want) {
		t.Fatal("two schedules with the same seed and rules gave different actions")
	}
}

func TestDifferentSeedGivesADifferentSequence(t *testing.T) {
	a := mixed(newSchedule(t, 7, mixedRules...))
	b := mixed(newSchedule(t, 8, mixedRules...))

	if slices.Equal(a, b) {
		t.Fatal("seeds 7 and 8 gave the same 1000 actions")
	}
}

func TestTransientFailureFailsTheFirstCallsThenPasses(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "read", Key: "seg-7", Count: 3, Action: eio})

	if got := fires(calls(s, "read", "seg-7", 10)); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("Count 3 failed calls %v, want [1 2 3]", got)
	}
}

func TestPermanentFailureFailsEveryCall(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "read", Key: "seg-7", Action: eio})

	for i, a := range calls(s, "read", "seg-7", 100) {
		if a != eio {
			t.Fatalf("call %d: %v, want every call to fail with EIO", i+1, a)
		}
	}
}

func TestNthCallCountsOnlyItsOpAndKey(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "sync", Key: "seg-7", From: 3, Count: 1, Action: eio})

	var hit []int
	for i := 1; i <= 5; i++ {
		// Calls on another key and another op on the same key, which the
		// rule's count must not see.
		if a := at(s, "sync", "seg-8"); a != (FaultAction{}) {
			t.Fatalf("a sync of seg-8 got %v", a)
		}
		if a := at(s, "write", "seg-7"); a != (FaultAction{}) {
			t.Fatalf("a write of seg-7 got %v", a)
		}
		if at(s, "sync", "seg-7") == eio {
			hit = append(hit, i)
		}
	}

	if !slices.Equal(hit, []int{3}) {
		t.Fatalf("the rule for the 3rd sync of seg-7 fired on syncs %v, want [3]", hit)
	}
}

func TestFirstFiringRuleWinsAndEveryMatchingRuleCounts(t *testing.T) {
	s := newSchedule(t, 1,
		Rule{Op: "read", Key: "*", Count: 2, Action: eio},
		Rule{Op: "read", Key: "*", From: 2, Count: 2, Action: enospc},
	)

	// Call 2: both fire, the first wins. Call 3: the second fires, having
	// counted calls 1 and 2 although the first rule took them.
	want := []FaultAction{eio, eio, enospc, {}}
	if got := calls(s, "read", "seg-1", 4); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestARulesDrawsDoNotDependOnOtherRules(t *testing.T) {
	p := Rule{Op: "write", Key: "*", Prob: 0.5, Action: eio}
	other := Rule{Op: "read", Key: "*", Prob: 0.5, Action: FaultAction{TearAfter: Lose}}

	alone := fires(calls(newSchedule(t, 3, p), "write", "seg-1", 200))
	behind := fires(calls(newSchedule(t, 3, other, p), "write", "seg-1", 200))

	if !slices.Equal(alone, behind) {
		t.Fatal("inserting a rule for another op ahead of a Prob rule changed the calls it fires on")
	}
}

func TestRulesSelectingTheSameCallsDrawIndependently(t *testing.T) {
	// The same calls, the same odds, different errors: the second must fire
	// on some call the first leaves alone.
	s := newSchedule(t, 3,
		Rule{Op: "read", Key: "*", Prob: 0.5, Action: eio},
		Rule{Op: "read", Key: "*", Prob: 0.5, Action: enospc},
	)

	if !slices.Contains(calls(s, "read", "seg-1", 200), enospc) {
		t.Fatal("a rule behind one with the same selection never fired: the two share a stream")
	}
}

func TestACallerRuleCountsOnlyTheCallersCalls(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "put", Key: "*", Caller: "*pkg/a.(*T).store*", Count: 2, Action: eio})

	// Calls 1 and 2 of those that reached the seam through the named path
	// fail; calls through another path pass and count for nothing; a wrapper
	// frame of the named path above it still matches.
	sequence := []struct {
		site Site
		want FaultAction
	}{
		{frame("x/pkg/a.(*T).store"), eio},
		{frame("x/pkg/b.(*T).store"), FaultAction{}},
		{Site(func() []string {
			return []string{"x/pkg/a.(*T).wrap", "x/pkg/a.(*T).store"}
		}), eio},
		{frame("x/pkg/a.(*T).store"), FaultAction{}}, // matching call 3: Count 2 spent
		{frame("x/pkg/b.(*T).store"), FaultAction{}},
	}
	for i, c := range sequence {
		if got := atSite(s, "put", "seg-1", c.site); got != c.want {
			t.Errorf("put %d: %v, want %v", i+1, got, c.want)
		}
	}
}

func TestARuleWithoutACallerCountsEveryCallBesideOneWith(t *testing.T) {
	s := newSchedule(t, 1,
		Rule{Op: "put", Key: "*", Caller: "*pkg/a.(*T).store*", Count: 1, Action: eio},
		Rule{Op: "put", Key: "*", From: 2, Count: 2, Action: enospc},
	)

	// The rule without a Caller counts every put, from any path, and fires on
	// its own; the one with counts only the puts through the named path.
	sequence := []struct {
		site Site
		want FaultAction
	}{
		{frame("x/pkg/b.(*T).store"), FaultAction{}}, // put 1: counted, before From
		{frame("x/pkg/b.(*T).store"), enospc},        // put 2: fires
		{frame("x/pkg/a.(*T).store"), eio},           // put 3: both fire, the first wins
		{frame("x/pkg/a.(*T).store"), FaultAction{}}, // put 4: both spent
	}
	for i, c := range sequence {
		if got := atSite(s, "put", "seg-1", c.site); got != c.want {
			t.Errorf("put %d: %v, want %v", i+1, got, c.want)
		}
	}
}

func TestACallerRuleWithProbDrawsOnlyOverItsCallersCalls(t *testing.T) {
	a := frame("x/pkg/a.(*T).store")
	b := frame("x/pkg/b.(*T).store")

	// Prob 1 fires on every call through the named path and on no other.
	s := newSchedule(t, 3, Rule{Op: "put", Key: "*", Caller: "*pkg/a.(*T).store*", Prob: 1, Action: eio})
	for i := range 20 {
		site, want := b, FaultAction{}
		if i%2 == 0 {
			site, want = a, eio
		}
		if got := atSite(s, "put", "seg-1", site); got != want {
			t.Fatalf("interleaved call %d: %v, want %v", i+1, got, want)
		}
	}

	// Calls through another path advance the draw stream not at all: the same
	// matching calls give the same fires however many others sit between them.
	half := Rule{Op: "put", Key: "*", Caller: "*pkg/a.(*T).store*", Prob: 0.5, Action: eio}
	alone, behind := newSchedule(t, 3, half), newSchedule(t, 3, half)
	for i := range 100 {
		if got := atSite(behind, "put", "seg-1", b); got != (FaultAction{}) {
			t.Fatalf("a put through another path under Prob 0.5 fired: %v", got)
		}
		l, r := atSite(alone, "put", "seg-1", a), atSite(behind, "put", "seg-1", a)
		if l != r {
			t.Fatalf("matching call %d: %v alone, %v behind a call that does not match", i+1, l, r)
		}
	}
}

func TestTheCallerJoinsARulesHash(t *testing.T) {
	// Two rules alike except the Caller string, both matching the same sites:
	// their draws must come from different streams.
	one := newSchedule(t, 3, Rule{Op: "put", Key: "*", Caller: "*pkg/a.(*T).store*", Prob: 0.5, Action: eio})
	two := newSchedule(t, 3, Rule{Op: "put", Key: "*", Caller: "*pkg/a.(*T).sto*", Prob: 0.5, Action: eio})
	site := frame("x/pkg/a.(*T).store")

	for range 200 {
		l, r := atSite(one, "put", "seg-1", site), atSite(two, "put", "seg-1", site)
		if l != r {
			return
		}
	}
	t.Fatal("two rules differing only in Caller drew the same 200 times")
}

func TestARuleWithoutACallerKeepsItsOriginalHash(t *testing.T) {
	r := Rule{Op: "put", Key: "seg-*", From: 2, Count: 3, Prob: 0.25, Action: FaultAction{Err: errors.New("boom"), Delay: 5, TearAfter: 1}}

	// The number these fields hashed to before Caller existed, not a
	// recomputation of the format: a change to the format or the fields
	// cannot leave this green.
	const want uint64 = 0xba5a0680ab58dad3
	if got := r.hash(); got != want {
		t.Fatalf("hash of a rule without a Caller = %#x, want %#x, the hash it had before Caller existed", got, want)
	}

	r.Caller = "*pkg/a.*"
	if r.hash() == want {
		t.Fatal("setting a Caller left the hash unchanged")
	}
}

func TestOnlyAnOpAndKeyMatchingCallerRuleDrawsTheSite(t *testing.T) {
	draws := 0
	site := Site(func() []string {
		draws++
		return []string{"x/pkg/a.(*T).store"}
	})

	// No rule names a caller: the site is never drawn.
	s := newSchedule(t, 1, Rule{Op: "put", Key: "*", Count: 1, Action: eio})
	for range 3 {
		atSite(s, "put", "seg-1", site)
	}
	if draws != 0 {
		t.Fatalf("the site was drawn %d times with no rule naming a caller, want 0", draws)
	}

	// Two rules do: once per call, not once per rule.
	two := newSchedule(t, 1,
		Rule{Op: "put", Key: "*", Caller: "*pkg/a.*", Action: eio},
		Rule{Op: "put", Key: "*", Caller: "*(*T).store", Action: eio},
	)
	for range 3 {
		atSite(two, "put", "seg-1", site)
	}
	if draws != 3 {
		t.Fatalf("the site was drawn %d times over 3 calls under two caller rules, want 3, once a call", draws)
	}

	// Caller rules for another op: a put never matches, so never draws.
	draws = 0
	other := newSchedule(t, 1, Rule{Op: "get", Key: "*", Caller: "*pkg/a.*", Action: eio})
	for range 3 {
		atSite(other, "put", "seg-1", site)
	}
	if draws != 0 {
		t.Fatalf("the site was drawn %d times by puts under a caller rule for get, want 0", draws)
	}
}

func TestAtPanicsWhenARuleNamesACaller(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "put", Key: "*", Caller: "*pkg/a.(*T).store*", Action: eio})

	defer func() {
		r := recover()
		msg, ok := r.(string)
		if !ok || !strings.Contains(msg, `"put"`) || !strings.Contains(msg, `*pkg/a.(*T).store*`) || !strings.Contains(msg, `Key "*"`) {
			t.Fatalf("At panicked with %v, want a message naming op put and the rule's Caller", r)
		}
	}()
	at(s, "put", "seg-1")
	t.Fatal("At on a schedule whose rule names a caller returned")
}

func TestKeyPatterns(t *testing.T) {
	s := newSchedule(t, 1,
		Rule{Op: "read", Key: "seg-*", Action: eio},
		Rule{Op: "read", Key: "format", Action: enospc},
	)

	cases := map[string]FaultAction{
		"seg-7":      eio,
		"seg-":       eio,
		"format":     enospc,
		"format.tmp": {},
		"catalog":    {},
	}
	for key, want := range cases {
		if got := at(s, "read", key); got != want {
			t.Errorf("read of %q: %v, want %v", key, got, want)
		}
	}

}

func TestStarMatchesEveryKey(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "read", Key: "*", Action: eio})

	for _, key := range []string{
		"seg-1",
		"",          // the key of list and sync_dir
		"shard/1",   // a '/' path.Match's star stops at
		"a\x2fb",    // a binary key holding the byte '/'
		"\xff/\xfe", // not valid UTF-8
	} {
		if got := at(s, "read", key); got != eio {
			t.Errorf("read of %q under Key \"*\": %v, want %v", key, got, eio)
		}
	}
}

func TestAStarCrossesSlashesAndBacktracks(t *testing.T) {
	s := newSchedule(t, 1,
		Rule{Op: "read", Key: "shard/*", Action: eio},
		Rule{Op: "read", Key: "*.seg", Action: enospc},
	)

	cases := map[string]FaultAction{
		"shard/1":   eio,
		"shard/a/b": eio,
		"shard/":    eio,
		"shard":     {},
		"shards/1":  {},
		"a.b.seg":   enospc, // the star must give back the first '.'
		"a.seg.tmp": {},
	}
	for key, want := range cases {
		if got := at(s, "read", key); got != want {
			t.Errorf("read of %q: %v, want %v", key, got, want)
		}
	}
}

func TestMoreThanOneStar(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "read", Key: "a*b*c", Action: eio})

	cases := map[string]FaultAction{
		"abc":    eio, // each star takes nothing
		"aXbYc":  eio,
		"aXbYcZ": {}, // a byte after the last literal
		"acb":    {}, // the literals out of order
	}
	for key, want := range cases {
		if got := at(s, "read", key); got != want {
			t.Errorf("read of %q under Key \"a*b*c\": %v, want %v", key, got, want)
		}
	}
}

func TestProbability(t *testing.T) {
	half := len(fires(calls(newSchedule(t, 5, Rule{Op: "read", Key: "*", Prob: 0.5, Action: eio}), "read", "k", 1000)))
	if half < 400 || half > 600 {
		t.Fatalf("Prob 0.5 fired on %d of 1000 calls", half)
	}

	all := len(fires(calls(newSchedule(t, 5, Rule{Op: "read", Key: "*", Prob: 1, Action: eio}), "read", "k", 1000)))
	if all != 1000 {
		t.Fatalf("Prob 1 fired on %d of 1000 calls", all)
	}
}

func TestDelayWaitsOnTheClock(t *testing.T) {
	c := NewTestClock(start)
	s, err := NewSchedule(1, c, Rule{Op: "sync", Key: "*", Action: FaultAction{Delay: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan FaultAction)
	go func() { done <- at(s, "sync", "seg-1") }()

	// Wait for At to set its timer, or Advance below could run first and
	// leave it waiting forever. An At that waited in real time, or not at
	// all, never sets one.
	for deadline := time.Now().Add(2 * time.Second); c.Pending() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("At set no timer on the schedule's clock")
		}
		time.Sleep(time.Millisecond)
	}

	// The timer, not done: At woken early would need scheduling to show.
	c.Advance(4 * time.Second)
	if c.Pending() != 1 {
		t.Fatal("At's wait ended before its delay had elapsed on the clock")
	}

	c.Advance(time.Second)
	select {
	case a := <-done:
		if a.Delay != 5*time.Second {
			t.Fatalf("At returned %v, want the delay", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("At did not return once its delay had elapsed on the clock")
	}
}

func TestNewScheduleRefusesActionsASeamCannotApply(t *testing.T) {
	c := NewTestClock(start)
	cases := map[string]Rule{
		"negative delay":      {Op: "*", Key: "*", Action: FaultAction{Delay: -1}},
		"loss with an error":  {Op: "*", Key: "*", Action: FaultAction{Err: syscall.EIO, TearAfter: Lose}},
		"empty action":        {Op: "*", Key: "*"},
		"tear below Lose":     {Op: "*", Key: "*", Action: FaultAction{TearAfter: Lose - 1}},
		"probability above 1": {Op: "*", Key: "*", Prob: 1.5, Action: eio},
		"negative from":       {Op: "*", Key: "*", From: -1, Action: eio},
		"negative count":      {Op: "*", Key: "*", Count: -1, Action: eio},
		"empty op":            {Op: "", Key: "*", Action: eio},
		"empty key":           {Op: "*", Key: "", Action: eio},
	}
	for name, r := range cases {
		if _, err := NewSchedule(1, c, r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	if _, err := NewSchedule(1, nil, Rule{Op: "*", Key: "*", Action: FaultAction{Delay: time.Second}}); err == nil {
		t.Error("a delay with no clock: accepted")
	}
}

// TestConcurrentAt guards against data races only when run under -race.
func TestConcurrentAt(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "read", Key: "*", Count: 10, Action: eio})

	var mu sync.Mutex
	failed := 0

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				if at(s, "read", "seg-1") == eio {
					mu.Lock()
					failed++
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()

	if failed != 10 {
		t.Fatalf("Count 10 failed %d of 800 concurrent calls", failed)
	}
}

// TestFiredTellsAnArmThatActedFromOneThatAnsweredNoCall checks the answer a
// row discriminates a proven steal on: false before the schedule has acted
// on any call, true after one action, and true still over the later calls
// no rule fires on.
func TestFiredTellsAnArmThatActedFromOneThatAnsweredNoCall(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "read", Key: "seg-*", Count: 1, Action: eio})

	if s.Fired() {
		t.Fatal("Fired before any call: got true, want false")
	}
	if a := at(s, "write", "seg-7"); a != (FaultAction{}) {
		t.Fatalf("a write under a read rule: %v, want the empty action", a)
	}
	if s.Fired() {
		t.Fatal("Fired after a call no rule acted on: got true, want false")
	}
	if a := at(s, "read", "seg-7"); a != eio {
		t.Fatalf("the read the rule fired on: %v, want %v", a, eio)
	}
	if !s.Fired() {
		t.Fatal("Fired after the call the rule fired on: got false, want true")
	}
	for range 3 {
		if a := at(s, "read", "seg-7"); a != (FaultAction{}) {
			t.Fatalf("a later read the spent rule fired on: %v, want the empty action", a)
		}
		if !s.Fired() {
			t.Fatal("Fired after later calls no rule fired on: got false, want true")
		}
	}
}

// TestFiredIsGuardedBesideConcurrentCalls guards against a data race only
// when run under -race: one goroutine drives calls while another asks
// Fired.
func TestFiredIsGuardedBesideConcurrentCalls(t *testing.T) {
	s := newSchedule(t, 1, Rule{Op: "read", Key: "*", Action: eio})

	asked := make(chan struct{})
	go func() {
		defer close(asked)
		for range 1000 {
			_ = s.Fired()
		}
	}()
	for range 100 {
		_ = at(s, "read", "seg-1")
	}
	<-asked

	if !s.Fired() {
		t.Fatal("Fired after 100 calls the rule failed: got false, want true")
	}
}
