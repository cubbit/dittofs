package core_test

import (
	"context"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
)

// asked is what the hooks saw: for each of the two Echo members, the room and the
// reply budget's reservation at each ask.
type asked struct {
	rooms    [2][]int
	reserved [2][]int64
}

// boundSpy is the protocol of a compound of two Echo members, whose first
// member's call is counted, and whose second member's hook refuses the ask made
// after the first member ran: a member before it that lowered what is left, as a
// SEQUENCE's budget does. Each hook records every ask. The spy is the test's own
// protocol, not a double of the code under test. With over set, the second
// member's hook does not refuse: it answers one byte more than it reserved at its
// third ask.
func boundSpy(t *testing.T, a *asked, first *int, m *metrics.Registry, over bool) *served {
	t.Helper()

	return boundSpyRefusing(t, a, first, m, over, core.ErrReplyTooBig)
}

// boundSpyRefusing is boundSpy with the error the second member's hook refuses
// with, one a protocol's table maps to its own status.
func boundSpyRefusing(t *testing.T, a *asked, first *int, m *metrics.Registry, over bool, refuse error) *served {
	t.Helper()
	var (
		seen int
		s    *served
	)

	// The watch starts before the connection does, so what the close frees, and
	// every goroutine the server starts, is checked.
	b := adaptertest.Budgets()
	b.Reply = resources.NewWaitBudget("reply", 1<<20)
	adaptertest.CheckLeaks(t, b)

	s = newServedOn(t, 1<<20, adapter.Deps{Budgets: b, Metrics: m}, echoMember(func(inv core.Invocation) core.Invocation {
		i := seen % 2
		seen++

		if i == 0 {
			call := inv.Call
			inv.Call = func(ctx context.Context, r *core.Request) error {
				*first++
				return call(ctx, r)
			}
		}

		bound := inv.Bound
		inv.Bound = func(r *core.Request, room int) (int, error) {
			a.rooms[i] = append(a.rooms[i], room)
			a.reserved[i] = append(a.reserved[i], s.budgets.Reply.Reserved())

			n, err := bound(r, room)

			if over {
				if i == 1 && len(a.rooms[i]) == 3 {
					n++
				}

				return n, err
			}

			if err == nil && i != 0 && *first != 0 {
				err = refuse
			}

			return n, err
		}

		return inv
	}))

	return s
}

// A member's hook is asked a third time just before its member runs, with the
// room it was handed at the second ask, and the member it refuses is refused
// alone: the member before it ran and answered, and the compound is answered
// (RFC 20 section 4.3).
func TestAMembersHookIsAskedAgainBeforeItRuns(t *testing.T) {
	var (
		a     asked
		first int
	)

	m := metrics.New("v", "c")
	s := boundSpy(t, &a, &first, m, false)

	s.compound(1, testproto.Msg{Op: testproto.OpPutFH, Handle: s.root}, echo, echo)

	st, rs := s.results()
	if st != testproto.StatusReplyTooBig || !slices.Equal(rs, []core.Status{
		testproto.StatusOK, testproto.StatusOK, testproto.StatusReplyTooBig,
	}) {
		t.Fatalf(
			"the compound is answered %d with %v, want its first Echo run and its second refused alone, the compound's status that member's",
			st,
			rs,
		)
	}

	if first != 1 {
		t.Errorf("the first Echo ran %d times, want its effect kept once", first)
	}

	// The refusal counts under reply_too_big, not resolve_ids (RFC 20 section 10.1).
	got, _ := scrape(t, m)
	for stage, want := range map[string]float64{"reply_too_big": 1, "resolve_ids": 0} {
		if k := "adapter_refusals_total{protocol=" + testproto.Name + ",stage=" + stage + "}"; got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}

	for i, rooms := range a.rooms {
		if len(rooms) != 3 {
			t.Fatalf(
				"Echo %d's hook was asked %d times (rooms %v), want 3: before any member, with its room, and just before it runs",
				i,
				len(rooms),
				rooms,
			)
		}

		if rooms[2] != rooms[1] {
			t.Errorf(
				"Echo %d's third ask was handed room %d, want the %d its second was handed",
				i,
				rooms[2],
				rooms[1],
			)
		}

		if rooms[1] > rooms[0] {
			t.Errorf(
				"Echo %d's second ask was handed room %d, above the first's %d",
				i,
				rooms[1],
				rooms[0],
			)
		}
	}

	if a.rooms[1][1] >= a.rooms[1][0] {
		t.Errorf(
			"the second Echo's second ask was handed room %d, not below its first %d: the members before it were not counted",
			a.rooms[1][1],
			a.rooms[1][0],
		)
	}
}

// The third ask does not grow the reply reservation: the compound's reservation
// of the summed bounds is made after the second ask and held as it was at each
// member's third ask (RFC 20 section 4.3).
func TestTheThirdAskLeavesTheReplyReservationAsItWas(t *testing.T) {
	var (
		a     asked
		first int
	)

	s := boundSpy(t, &a, &first, nil, false)
	settled(t, s)

	s.compound(1, testproto.Msg{Op: testproto.OpPutFH, Handle: s.root}, echo, echo)
	s.results()

	for i := range a.reserved {
		if len(a.reserved[i]) != 3 {
			t.Fatalf("Echo %d's hook saw %d reservations, want 3 asks", i, len(a.reserved[i]))
		}
	}

	before, third0, third1 := a.reserved[0][1], a.reserved[0][2], a.reserved[1][2]
	if before != 0 || third0 <= 0 || third1 != third0 {
		t.Errorf(
			"reserved %d at the second ask, %d at the first Echo's third and %d at the second's, want none, the reservation, then the same",
			before,
			third0,
			third1,
		)
	}
}

// settled waits until the reply budget holds nothing: the replies to the setup
// calls are released by the connection as it writes them, and a reservation
// read while they are still held is not the compound's alone.
func settled(t *testing.T, s *served) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); s.budgets.Reply.Reserved() != 0; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatalf("the reply budget still holds %d bytes of the setup replies", s.budgets.Reply.Reserved())
		}
	}
}

// A hook that answers more than it reserved at its third ask is refused like one
// with no byte left, and alone: the compound's reservation is not grown (RFC 20
// section 4.3).
func TestAHookThatAnswersMoreThanItReservedIsRefused(t *testing.T) {
	var (
		a     asked
		first int
	)

	m := metrics.New("v", "c")
	s := boundSpy(t, &a, &first, m, true)

	s.compound(1, testproto.Msg{Op: testproto.OpPutFH, Handle: s.root}, echo, echo)

	st, rs := s.results()
	if st != testproto.StatusReplyTooBig || !slices.Equal(rs, []core.Status{
		testproto.StatusOK, testproto.StatusOK, testproto.StatusReplyTooBig,
	}) {
		t.Fatalf("the compound is answered %d with %v, want its second Echo refused alone", st, rs)
	}

	if first != 1 {
		t.Errorf("the first Echo ran %d times, want 1", first)
	}

	got, _ := scrape(t, m)
	if k := "adapter_refusals_total{protocol=" + testproto.Name + ",stage=reply_too_big}"; got[k] != 1 {
		t.Errorf("%s = %v, want 1", k, got[k])
	}
}

// A hook refuses with the error its protocol's table maps, and the member is
// answered that error's status, not NFS-style reply-too-big, while the refusal
// still counts under reply_too_big (RFC 20 sections 4.7 and 10.1).
func TestAHookRefusesWithTheErrorItsTableMaps(t *testing.T) {
	var (
		a     asked
		first int
	)

	m := metrics.New("v", "c")
	s := boundSpyRefusing(t, &a, &first, m, false, core.ErrExpired)

	s.compound(1, testproto.Msg{Op: testproto.OpPutFH, Handle: s.root}, echo, echo)

	st, rs := s.results()
	if st != testproto.StatusExpired || !slices.Equal(rs, []core.Status{
		testproto.StatusOK, testproto.StatusOK, testproto.StatusExpired,
	}) {
		t.Fatalf("the compound is answered %d with %v, want its second Echo refused with the mapped status", st, rs)
	}

	got, _ := scrape(t, m)
	if k := "adapter_refusals_total{protocol=" + testproto.Name + ",stage=reply_too_big}"; got[k] != 1 {
		t.Errorf("%s = %v, want 1", k, got[k])
	}
}

// A hook that refuses at the second ask, before any member runs, with an error
// that is not ErrReplyTooBig, refuses the compound whole as ErrReplyTooBig, the
// one error every table is guaranteed to map, with nothing run (RFC 20 section
// 4.3).
func TestAHookRefusingBeforeAnyMemberRunsRefusesTheCompoundReplyTooBig(t *testing.T) {
	b := adaptertest.Budgets()
	b.Reply = resources.NewWaitBudget("reply", 1<<20)
	adaptertest.CheckLeaks(t, b)

	s := newServedOn(t, 1<<20, adapter.Deps{Budgets: b}, echoMember(func(inv core.Invocation) core.Invocation {
		inv.Bound = func(*core.Request, int) (int, error) { return 0, core.ErrExpired }
		return inv
	}))

	s.compound(1, testproto.Msg{Op: testproto.OpPutFH, Handle: s.root}, echo)

	r := s.read()
	if hd, rs, err := testproto.Results(r.Body); r.Status != testproto.StatusReplyTooBig || err != nil || !headIs(hd, testproto.StatusReplyTooBig, tagOf(1)) || len(rs) != 0 {
		t.Errorf("the compound is answered %d, head %d with %d results (%v), want the too-big status and no result", r.Status, hd.Status, len(rs), err)
	}
}

// A Read the room lowers only at its third ask, once the session's reply budget is
// known, is counted shortened once, and one lowered at the second ask and again at
// the third is counted once, not twice (RFC 20 section 4.3).
func TestAReadShortenedAtItsThirdAskIsCountedOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		drops [3]int
	}{
		{"only at the third ask", [3]int{0, 0, 1}},
		{"at the second ask and again at the third", [3]int{0, 1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asks int

			b := adaptertest.Budgets()
			b.Reply = resources.NewWaitBudget("reply", 1<<20)
			adaptertest.CheckLeaks(t, b)

			m := metrics.New("v", "c")
			deps := adapter.Deps{Budgets: b, Metrics: m}
			s := newServedOn(t, 1<<20, deps, echoMember(func(inv core.Invocation) core.Invocation {
				bound := inv.Bound
				inv.Bound = func(r *core.Request, room int) (int, error) {
					n, err := bound(r, room)
					if asks >= len(tc.drops) {
						t.Errorf("the hook was asked more than %d times", len(tc.drops))

						return n, err
					}

					n -= tc.drops[asks]
					asks++

					return n, err
				}

				return inv
			}))

			putFH := testproto.Msg{Op: testproto.OpPutFH, Handle: s.root}
			s.compound(1, putFH, testproto.Msg{Op: testproto.OpEcho, Payload: []byte("echo")})

			if st, _ := s.results(); st != testproto.StatusOK {
				t.Fatalf("the compound is answered %d, want OK", st)
			}

			if asks != 3 {
				t.Fatalf("the hook was asked %d times, want 3", asks)
			}

			got, _ := scrape(t, m)
			if k := "adapter_reads_shortened_total{protocol=" + testproto.Name + "}"; got[k] != 1 {
				t.Errorf("%s = %v, want 1", k, got[k])
			}
		})
	}
}
