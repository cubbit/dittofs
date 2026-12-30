package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// newHeld is a chained seam in version 2, the version that holds, whose
// server reads clk from here on.
func newHeld(t *testing.T, reply int64, d adapter.Deps, clk core.Clock, edit ...func(*core.Stages)) *served {
	t.Helper()
	s := newChained(t, reply, d, edit...)
	synctest.Wait() // the last set-up reply's buffer is given back after its send
	core.SetClock(s.sh, clk)
	return s
}

// heldChain is a version 2 chain under session 7 and tree 1: a PutFH of the
// root's handle, then a related Create of name, whose message ID is id+1.
func (s *served) heldChain(id uint64, name string) []testproto.Msg {
	return []testproto.Msg{
		{Op: testproto.OpPutFH, Version: 2, ID: id, Session: 7, Tree: 1, Handle: s.root},
		{Op: testproto.OpCreate, Version: 2, ID: id + 1, Session: inherited, Tree: 1, Name: name, Related: true},
	}
}

// keyOf is the ID the interim and final replies to message id carry.
func keyOf(id uint64) uint64 { return id | 1<<63 }

// pendingRecv is a read of the next record, started before the test moves
// the clock, so it can say whether the record has come.
type pendingRecv struct {
	started
	rs  []testproto.Reply
	err error
}

func (s *served) recvLater() *pendingRecv {
	r := &pendingRecv{}
	r.started = start(func() { r.rs, r.err = s.client.Recv() })
	return r
}

// arrived says, once everything in the bubble has settled, whether the
// record has come.
func (r *pendingRecv) arrived() bool {
	synctest.Wait()
	return r.returned()
}

// interimOf reads the record a held chain's first answer goes out in: the
// PutFH's success and the Create's interim, keyed by its message ID. It
// returns once the pipeline has settled: a hold arms its re-drive after its
// interim goes out, so a clock moved at once could pass the re-drive's time
// before it is armed.
func (s *served) interimOf(id uint64) testproto.Reply {
	s.t.Helper()
	rs, err := s.client.Recv()
	if err != nil || len(rs) != 2 || rs[0].Status != testproto.StatusOK || !rs[1].Interim || rs[1].ID != keyOf(id) {
		s.t.Fatalf("the chain is answered %+v (%v), want the PutFH's success and the Create's interim keyed %d", rs, err, id)
	}
	synctest.Wait()
	return rs[1]
}

// finalOf reads a held Create's final reply, keyed by its message ID.
func (s *served) finalOf(id uint64) testproto.Reply {
	s.t.Helper()
	r := s.recvOne()
	if r.Interim || r.ID != keyOf(id) {
		s.t.Fatalf("the held Create's final reply is %+v, want a final keyed %d", r, id)
	}
	return r
}

// In version 2 a Create the service answers ErrDelay twice gets one interim
// and is re-driven on the backoff, at 10 ms and 20 ms after that, the third
// attempt answered success; in version 1 it is answered the delay status at
// once (§4.6).
func TestADelayedCreateIsReDrivenOnTheBackoff(t *testing.T) {
	t.Run("version 2", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clk := newManualClock()
			s := newHeld(t, 1<<20, adapter.Deps{}, clk)
			s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
			s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
			s.serve(s.heldChain(1, "f")...)
			s.interimOf(2)
			clk.Advance(10 * time.Millisecond)
			next := s.recvLater()
			clk.Advance(20*time.Millisecond - time.Nanosecond)
			if next.arrived() {
				t.Fatalf("the held Create got %+v before its third attempt", next.rs)
			}
			clk.Advance(time.Nanosecond)
			<-next.done
			if next.err != nil || len(next.rs) != 1 || next.rs[0].Interim || next.rs[0].Status != testproto.StatusOK || next.rs[0].ID != keyOf(2) {
				t.Errorf("the third attempt is answered %+v (%v), want its final success", next.rs, next.err)
			}
			if n := s.creates(); n != 1 {
				t.Errorf("%d files made, want 1", n)
			}
		})
	})
	t.Run("version 1", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newServed(t, 1<<20, adapter.Deps{})
			s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
			s.serve(s.fhThenCreate(1, "f")...)
			if st := s.statuses(); !slices.Equal(st, []core.Status{testproto.StatusOK, testproto.StatusDelay}) {
				t.Errorf("the chain is answered %v, want the PutFH's success and the delay status", st)
			}
		})
	})
}

// A re-drive runs Resolve again: a session logged off between attempts ends
// the hold with the no-session status, and no file is made (§4.6).
func TestALogoffBetweenAttemptsEndsTheHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(1, "f")...)
		s.interimOf(2)
		s.serve(testproto.Msg{Op: testproto.OpLogoff, Version: 2, ID: 3, Session: 7})
		if r := s.recvOne(); r.Status != testproto.StatusOK {
			t.Fatalf("the Logoff is answered %+v", r)
		}
		clk.Advance(10 * time.Millisecond)
		if r := s.finalOf(2); r.Status != testproto.StatusNoSession || s.creates() != 0 {
			t.Errorf("the re-drive is answered %d with %d files made, want the no-session status and none", r.Status, s.creates())
		}
	})
}

// A re-drive runs the expiry check again: a credential that expires between
// attempts ends the hold with the expired status, and the Create does not
// reach the service (§4.4, §4.6).
func TestACredentialExpiredBetweenAttemptsEndsTheHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.serve(testproto.Msg{Op: testproto.OpSession, Version: 2, ID: 1, Session: 7, Expires: t0.Add(5 * time.Millisecond)})
		if r := s.recvOne(); r.Status != testproto.StatusOK {
			t.Fatalf("the Session is answered %+v", r)
		}
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(2, "f")...)
		s.interimOf(3)
		clk.Advance(10 * time.Millisecond)
		if r := s.finalOf(3); r.Status != testproto.StatusExpired || s.creates() != 0 {
			t.Errorf("the re-drive is answered %d with %d files made, want the expired status and none", r.Status, s.creates())
		}
	})
}

// A Create the service keeps answering ErrDelay is answered the delay status
// when the clock reaches its hold's bound, and not before; with the bound
// shortened between attempts, at the new bound: the row's Hold is read
// afresh (§4.6).
func TestAHoldEndsAtItsBound(t *testing.T) {
	for _, c := range []struct {
		name    string
		shorten time.Duration // the bound set at 1.5 s; 0: none
		at      time.Duration // the answer, after t0
	}{
		{"left failing", 0, testproto.HoldFor},
		{"its bound shortened between attempts", 2270 * time.Millisecond, 2270 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				s := newHeld(t, 1<<20, adapter.Deps{}, clk)
				for range 20 {
					s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
				}
				s.serve(s.heldChain(1, "f")...)
				s.interimOf(2)
				next := s.recvLater()
				// Every re-drive falls on a multiple of 10 ms: the backoff
				// doubles from 10 ms to 1 s.
				for d := 10 * time.Millisecond; d < c.at; d += 10 * time.Millisecond {
					clk.Advance(10 * time.Millisecond)
					if d == 1500*time.Millisecond && c.shorten != 0 {
						s.tp.SetHold(c.shorten)
					}
				}
				if next.arrived() {
					t.Fatalf("the held Create got %+v before its bound", next.rs)
				}
				clk.Advance(10 * time.Millisecond)
				if !next.arrived() {
					t.Fatal("the held Create is not answered at its bound")
				}
				if next.err != nil || len(next.rs) != 1 || next.rs[0].Status != testproto.StatusDelay || next.rs[0].ID != keyOf(2) {
					t.Errorf("at its bound the Create is answered %+v (%v), want its final delay status", next.rs, next.err)
				}
			})
		})
	}
}

// Between attempts a held request keeps its record, so its decoded
// arguments stay valid, and holds no reply reservation: each attempt takes
// its own (§4.6; RFC 24 §4.3).
func TestBetweenAttemptsAHeldRequestKeepsItsRecordAndNoReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(1, "f")...)
		s.interimOf(2)
		for _, after := range []string{"its interim", "its second attempt"} {
			synctest.Wait()
			if recv, reply := s.budgets.Receive.Reserved(), s.budgets.Reply.Reserved(); recv == 0 || reply != 0 {
				t.Errorf("after %s the receive budget holds %d and the reply budget %d, want the record and no reply", after, recv, reply)
			}
			clk.Advance(10 * time.Millisecond)
		}
		clk.Advance(10 * time.Millisecond)
		if r := s.finalOf(2); r.Status != testproto.StatusOK || s.creates() != 1 {
			t.Errorf("the third attempt is answered %d with %d files, want success and the file", r.Status, s.creates())
		}
	})
}

// Each attempt reaches the service with its own deadline: a re-drive at
// 10 ms held in the service is answered 30 s from its own start, and, 5 s
// before its hold's bound, at the bound, not before (§4.6, §6.4).
func TestEachAttemptHasItsOwnDeadline(t *testing.T) {
	for _, c := range []struct {
		name string
		hold time.Duration
		at   time.Duration // the answer, after t0
	}{
		{"30 s from its start", time.Minute, 10*time.Millisecond + 30*time.Second},
		{"the hold's bound, 5 s on", 5*time.Second + 10*time.Millisecond, 5*time.Second + 10*time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				s := newHeld(t, 1<<20, adapter.Deps{}, clk)
				s.tp.SetHold(c.hold)
				s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
				hold := s.faults.Hold(vfs.OpCreate)
				defer hold.Release()
				s.serve(s.heldChain(1, "f")...)
				s.interimOf(2)
				redrive := start(func() { clk.Advance(10 * time.Millisecond) })
				<-hold.Reached()
				next := s.recvLater()
				clk.Advance(c.at - 10*time.Millisecond - time.Nanosecond)
				if next.arrived() {
					t.Fatalf("the re-drive got %+v before its deadline", next.rs)
				}
				clk.Advance(time.Nanosecond)
				if !next.arrived() {
					t.Fatal("the re-drive is not answered at its deadline")
				}
				<-redrive.done
				if next.err != nil || len(next.rs) != 1 || next.rs[0].Status != testproto.StatusOK || next.rs[0].ID != keyOf(2) {
					t.Errorf("at its deadline the re-drive is answered %+v (%v), want the service's success", next.rs, next.err)
				}
			})
		})
	}
}

// ErrDelay of DelayResources from the service is a node pool's refusal,
// answered the delay status at once in version 2, with no interim (§6.3).
func TestTheServicesResourcesDelayIsNotHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		s.faults.Fail(vfs.OpCreate, &vfs.Delay{Cause: vfs.DelayResources})
		s.serve(s.heldChain(1, "f")...)
		rs, err := s.client.Recv()
		if err != nil || len(rs) != 2 || rs[1].Interim || rs[1].Status != testproto.StatusDelay || rs[1].ID != 2 {
			t.Errorf("the chain is answered %+v (%v), want the Create's delay status at once", rs, err)
		}
	})
}

// A Create still in the service a second after it reached it gets its
// interim from the adapter's timer, with the PutFH's reply before it, and
// its final reply carries its key (§4.6).
func TestACallStillInTheServiceGetsAnInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.heldChain(1, "f")...)
		<-hold.Reached()
		next := s.recvLater()
		clk.Advance(time.Second - time.Nanosecond)
		if next.arrived() {
			t.Fatalf("the chain got %+v before the interval", next.rs)
		}
		clk.Advance(time.Nanosecond)
		<-next.done
		if next.err != nil || len(next.rs) != 2 || next.rs[0].Status != testproto.StatusOK || !next.rs[1].Interim || next.rs[1].ID != keyOf(2) {
			t.Fatalf("at the interval the chain got %+v (%v), want the PutFH's success and the Create's interim", next.rs, next.err)
		}
		hold.Release()
		if r := s.finalOf(2); r.Status != testproto.StatusOK {
			t.Errorf("the Create's final reply is %+v, want success", r)
		}
	})
}

// A request of an Unannounced row that lasts past the interval in the service
// gets no interim: its one reply, with the PutFH's before it, carries its own ID
// and grants what it asked (§4.6). Catches an interim sent to a client that does
// not expect one, and a reply in the form that follows one.
func TestAnUnannouncedRequestHasOneReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.tp.Tables()[1].Ops[testproto.OpCreate].Unannounced = true
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		msgs := s.heldChain(1, "f")
		msgs[0].Credits, msgs[1].Credits = 2, 2
		before := s.client.Balance()
		s.serve(msgs...)
		next := s.recvLater()
		<-hold.Reached()
		clk.Advance(time.Second)
		if next.arrived() {
			t.Fatalf("before the Create was answered the chain got %+v", next.rs)
		}
		hold.Release()
		<-next.done
		if next.err != nil || len(next.rs) != 2 || next.rs[0].Status != testproto.StatusOK || next.rs[1].Interim || next.rs[1].ID != 2 || next.rs[1].Status != testproto.StatusOK {
			t.Errorf("the chain is answered %+v (%v), want the PutFH's success and the Create's under its own ID", next.rs, next.err)
		}
		if got := s.client.Balance() - before; got != 4 {
			t.Errorf("the replies granted %d credits, want two each", got)
		}
	})
}

// A request of an Unannounced row that the service puts off gets no interim
// either: the PutFH's reply goes out alone as its hold starts, so nothing of the
// reply budget is kept while it waits, and its one reply, whatever ends the hold,
// carries its own ID and grants what it asked (§4.6; RFC 24 §4.3). Catches an
// interim, a hold that keeps the replies before it in their buffers, and an end
// answered in the form that follows an interim.
func TestAnUnannouncedHoldHasOneReply(t *testing.T) {
	for _, c := range []struct {
		name string
		hold time.Duration
		end  func(s *served, clk *manualClock)
		want core.Status
	}{
		{"served on its next attempt", time.Minute, func(_ *served, clk *manualClock) { clk.Advance(10 * time.Millisecond) }, testproto.StatusOK},
		{"cancelled", time.Minute, func(s *served, _ *manualClock) { s.serve(cancelOf(2, 7)) }, testproto.StatusCancelled},
		{"past its bound", 5 * time.Millisecond, func(_ *served, clk *manualClock) { clk.Advance(5 * time.Millisecond) }, testproto.StatusDelay},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				s := newHeld(t, 1<<20, adapter.Deps{}, clk)
				s.tp.SetHold(c.hold)
				s.tp.Tables()[1].Ops[testproto.OpCreate].Unannounced = true
				s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
				msgs := s.heldChain(1, "f")
				msgs[0].Credits, msgs[1].Credits = 2, 2
				before := s.client.Balance()
				s.serve(msgs...)
				if r := s.recvOne(); r.ID != 1 || r.Interim || r.Status != testproto.StatusOK {
					t.Fatalf("as the Create's hold starts the chain is answered %+v, want the PutFH's success alone", r)
				}
				synctest.Wait()
				if reply := s.budgets.Reply.Reserved(); reply != 0 {
					t.Errorf("while the Create is held the reply budget holds %d, want nothing", reply)
				}
				c.end(s, clk)
				if r := s.recvOne(); r.ID != 2 || r.Interim || r.Status != c.want {
					t.Errorf("the Create is answered %+v, want status %d under its own ID", r, c.want)
				}
				if got := s.client.Balance() - before; got != 4 {
					t.Errorf("the replies granted %d credits, want two each", got)
				}
			})
		})
	}
}

// A drain's refusal is an interim on an Unannounced row too, with the credits it
// asked and no final reply (§4.6). Catches a client left with fewer credits by
// each such request a drain refuses.
func TestADrainRefusesAnUnannouncedRequestWithAnInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newChained(t, 1<<20, adapter.Deps{})
		s.tp.Tables()[1].Ops[testproto.OpEcho].Unannounced = true
		s.p.Drain()
		before := s.client.Balance()
		echo := echoIn(1, 7)
		echo.Credits = 2
		s.serve(echo)
		if r := s.recvOne(); !r.Interim || r.ID != keyOf(1) {
			t.Errorf("the request the drain refused is answered %+v, want an interim", r)
		}
		if got := s.client.Balance() - before; got != 2 {
			t.Errorf("the refusal granted %d credits, want the 2 asked", got)
		}
		if !s.sentNothing() {
			t.Error("more was sent after the refusal")
		}
	})
}

// A request of an Unannounced row cannot park: it is answered the fault status at
// once and nothing is left waiting (§4.7). Catches a park whose client is sent an
// interim, or is told nothing for as long as it lasts.
func TestAnUnannouncedRequestCannotPark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		s.tp.Tables()[1].Ops[testproto.OpPark].Unannounced = true
		s.serve(s.parkChain(1, "f")...)
		rs, err := s.client.Recv()
		if err != nil || len(rs) != 2 || rs[0].Status != testproto.StatusOK || rs[1].Interim || rs[1].ID != 2 || rs[1].Status != testproto.StatusFault {
			t.Errorf("the chain is answered %+v (%v), want the PutFH's success and the Park's fault", rs, err)
		}
		synctest.Wait()
		if n := s.p.Runs(); n != 0 || s.exists("f") {
			t.Errorf("%d requests still run and the file was made (%v), want neither", n, s.exists("f"))
		}
	})
}

// A held Create whose interim does not encode closes its connection as a
// wiring fault, as the same stage failing off the held path does, never as a
// violation, which §10.1 keeps for a protocol's own Conn.Close.
func TestAnInterimThatDoesNotEncodeClosesAsWiring(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk, func(st *core.Stages) { st.Hold = failingInterim{st.Hold} })
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.heldChain(1, "f")...)
		<-hold.Reached()
		clk.Advance(time.Second) // the interim's interval
		if got := core.CloseReason(s.closeErr(t)); got != "wiring" {
			t.Errorf("the close counts under %s, want wiring", got)
		}
	})
}

// failingInterim is a HoldCodec whose Interim fails: a protocol's stage
// faulting on the held path, by fault injection.
type failingInterim struct{ core.HoldCodec }

func (failingInterim) Interim(core.Header, bool, []core.Header, *resources.Buf) error {
	return errors.New("the interim does not encode")
}

// A held last member's interim grants its own credits alone, though the
// PutFH answered before it is in its record: it is handed no headers, which
// testproto would grant the credits of too (§4.7).
func TestAHeldMembersInterimGrantsItsOwnCredits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		msgs := s.heldChain(1, "f")
		msgs[0].Credits, msgs[1].Credits = 1, 1
		before := s.client.Balance()
		s.serve(msgs...)
		s.interimOf(2)
		if got := s.client.Balance() - before; got != 2 {
			t.Errorf("the PutFH's reply and the interim granted %d credits, want one each", got)
		}
		clk.Advance(10 * time.Millisecond)
		if r := s.finalOf(2); r.Credits != 0 {
			t.Errorf("the final reply grants %d credits, want none: its interim granted them", r.Credits)
		}
	})
}

// mapErrorRefusals is the refusals core makes once the call has returned
// (§10.1's map_error).
var mapErrorRefusals = "adapter_refusals_total{protocol=" + testproto.Name + ",stage=map_error}"

// Past Stages.MaxPending, a hold starting on the service's error is answered
// the too-many-pending status at once; a call the interim timer finds in the
// service goes pending all the same, its interim granting one credit of its
// three and its final reply the other two (§4.6).
func TestPastMaxPending(t *testing.T) {
	none := func(st *core.Stages) { st.MaxPending = 0 }
	t.Run("a hold on the service's error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			spans := tracetest.NewSpanRecorder()
			tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
			m := metrics.New("v", "c")
			s := newHeld(t, 1<<20, adapter.Deps{Tracer: tracer, SampleRatio: 1, Metrics: m}, newManualClock(), none)
			s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
			s.serve(s.heldChain(1, "f")...)
			rs, err := s.client.Recv()
			if err != nil || len(rs) != 2 || rs[1].Interim || rs[1].Status != testproto.StatusTooManyPending {
				t.Errorf("the chain is answered %+v (%v), want the Create's too-many-pending status at once", rs, err)
			}
			synctest.Wait()
			if got, _ := scrape(t, m); got[mapErrorRefusals] != 1 {
				t.Errorf("%s = %v for the hold refused at MaxPending, want 1", mapErrorRefusals, got[mapErrorRefusals])
			}
			// A refusal after the call has its stage and no result (§10.2).
			if a := spanAttrs(requestSpan(t, spans, "Create")); a["stage"] != "map_error" || a["result"] != "" {
				t.Errorf("the refused Create's span carries stage %q and result %q, want map_error and none", a["stage"], a["result"])
			}
		})
	})
	t.Run("a call in the service", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clk := newManualClock()
			s := newHeld(t, 1<<20, adapter.Deps{}, clk, none)
			hold := s.faults.Hold(vfs.OpCreate)
			defer hold.Release()
			msgs := s.heldChain(1, "f")
			msgs[1].Credits = 3
			s.serve(msgs...)
			<-hold.Reached()
			clk.Advance(time.Second)
			if r := s.interimOf(2); r.Credits != 1 {
				t.Errorf("the interim grants %d credits, want one", r.Credits)
			}
			hold.Release()
			if r := s.finalOf(2); r.Status != testproto.StatusOK || r.Credits != 2 {
				t.Errorf("the final reply is %+v, want success granting the other two credits", r)
			}
		})
	})
}

// holdBudgets is a seam's budgets with a hold pool of hold bytes.
func holdBudgets(hold int64) *resources.Budgets {
	return &resources.Budgets{Receive: resources.NewWaitBudget("receive", 64<<20), Reply: resources.NewWaitBudget("reply", 1<<20), Hold: resources.NewBudget("hold", hold)}
}

// gauges reads the held requests', their bytes', the hold pool's and the
// hold refusals' series.
func gauges(t *testing.T, m *metrics.Registry) [4]float64 {
	t.Helper()
	got, _ := scrape(t, m)
	const p = "{protocol=" + testproto.Name + "}"
	return [4]float64{got["adapter_held_requests"+p], got["adapter_held_bytes"+p], got["adapter_hold_pool_bytes{}"], got["adapter_hold_refusals_total"+p]}
}

// With the floor lowered to two requests, the third held request moves its
// record's whole charge from the receive budget to the hold pool; the held
// gauges count all three and fall back to zero as they are answered (§4.6;
// RFC 24 §4.3).
func TestPastTheFloorAHoldMovesItsChargeToTheHoldPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		budgets, m := holdBudgets(64<<20), metrics.New("v", "c")
		s := newHeld(t, 0, adapter.Deps{Budgets: budgets, Metrics: m}, clk)
		core.SetFloor(s.sh, 2, 32<<20)
		var charge int64
		for i := range 3 {
			s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
			before := budgets.Receive.Reserved()
			s.serve(s.heldChain(uint64(10*i+1), "f"+strconv.Itoa(i))...)
			s.interimOf(uint64(10*i + 2))
			synctest.Wait()
			if i == 0 {
				charge = budgets.Receive.Reserved() - before
			}
		}
		if recv, hold := budgets.Receive.Reserved(), budgets.Hold.Reserved(); charge == 0 || recv != 2*charge || hold != charge {
			t.Errorf("three held of %d bytes each: the receive budget holds %d and the hold pool %d, want two and one", charge, recv, hold)
		}
		if got, want := gauges(t, m), [4]float64{3, float64(3 * charge), float64(charge), 0}; got != want {
			t.Errorf("held, their bytes, the pool's and the refusals read %v, want %v", got, want)
		}
		clk.Advance(10 * time.Millisecond)
		for range 3 {
			s.recvOne()
		}
		synctest.Wait()
		if got := gauges(t, m); got != [4]float64{} || budgets.Hold.Reserved() != 0 {
			t.Errorf("once answered the gauges read %v and the hold pool %d, want all zero", got, budgets.Hold.Reserved())
		}
	})
}

// With the floor at zero and the hold pool full, a hold starting on the
// service's error is refused at once, the delay status with no interim, and
// counted; a call the interim timer finds in the service goes pending
// keeping its receive reservation, its interim withholding its credits
// (§4.6; RFC 24 §4.3).
func TestWithTheHoldPoolFull(t *testing.T) {
	t.Run("a hold on the service's error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := metrics.New("v", "c")
			s := newHeld(t, 0, adapter.Deps{Budgets: holdBudgets(0), Metrics: m}, newManualClock())
			core.SetFloor(s.sh, 0, 0)
			s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
			s.serve(s.heldChain(1, "f")...)
			rs, err := s.client.Recv()
			if err != nil || len(rs) != 2 || rs[1].Interim || rs[1].Status != testproto.StatusDelay {
				t.Errorf("the chain is answered %+v (%v), want the Create's delay status at once", rs, err)
			}
			if got := gauges(t, m); got != [4]float64{0, 0, 0, 1} {
				t.Errorf("held, their bytes, the pool's and the refusals read %v, want one refusal alone", got)
			}
		})
	})
	t.Run("a call in the service", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clk := newManualClock()
			budgets, m := holdBudgets(0), metrics.New("v", "c")
			s := newHeld(t, 0, adapter.Deps{Budgets: budgets, Metrics: m}, clk)
			core.SetFloor(s.sh, 0, 0)
			hold := s.faults.Hold(vfs.OpCreate)
			defer hold.Release()
			msgs := s.heldChain(1, "f")
			msgs[1].Credits = 3
			s.serve(msgs...)
			<-hold.Reached()
			recv := budgets.Receive.Reserved()
			clk.Advance(time.Second)
			if r := s.interimOf(2); r.Credits != 1 {
				t.Errorf("the interim grants %d credits, want one", r.Credits)
			}
			if got := budgets.Receive.Reserved(); got != recv || got == 0 {
				t.Errorf("the pending call's receive budget holds %d, want its %d kept", got, recv)
			}
			if got := gauges(t, m); got != [4]float64{1, float64(recv), 0, 0} {
				t.Errorf("held, their bytes, the pool's and the refusals read %v, want the one call", got)
			}
			hold.Release()
			if r := s.finalOf(2); r.Status != testproto.StatusOK || r.Credits != 2 {
				t.Errorf("the final reply is %+v, want success granting the other two credits", r)
			}
		})
	})
}

// close ends a held request at once, between attempts and while a re-drive
// is in the service: close returns without waiting for it, wait returns once
// it has ended, no timer is left, nothing more is sent, its request span
// ends unsent, and every budget is back at zero (§4.6, §6.5).
func TestCloseEndsAHold(t *testing.T) {
	for _, inCall := range []bool{false, true} {
		t.Run("in a re-drive's call "+strconv.FormatBool(inCall), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				m := metrics.New("v", "c")
				spans := tracetest.NewSpanRecorder()
				tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
				s := newHeld(t, 1<<20, adapter.Deps{Metrics: m, Tracer: tracer, SampleRatio: 1}, clk)
				s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
				hold := s.faults.Hold(vfs.OpCreate)
				defer hold.Release()
				s.serve(s.heldChain(1, "f")...)
				s.interimOf(2)
				redrive := started{done: make(chan struct{})}
				if inCall {
					redrive = start(func() { clk.Advance(10 * time.Millisecond) })
					<-hold.Reached()
				}
				closing := start(s.p.Close)
				synctest.Wait()
				if !closing.returned() {
					t.Fatal("close waited for the hold it ends")
				}
				wait, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := s.p.Wait(wait); err != nil {
					t.Fatalf("the hold outlived its connection: %v", err)
				}
				if inCall {
					<-redrive.done
				}
				if n := clk.pending(); n != 0 {
					t.Errorf("%d timers left armed", n)
				}
				if got := gauges(t, m); got != [4]float64{} {
					t.Errorf("held, their bytes, the pool's and the refusals read %v, want zero", got)
				}
				if sd := requestSpan(t, spans, "Create"); slices.ContainsFunc(sd.Attributes(), func(kv attribute.KeyValue) bool { return kv.Key == "reply_bytes" }) {
					t.Errorf("the closed hold's span ended as sent: %v", sd.Attributes())
				}
				if !s.sentNothing() {
					t.Error("the closed hold was answered")
				}
			})
		})
	}
}

// Eight requests held between attempts make no call until the clock moves,
// and none has a goroutine: no stack is in the hold table's code (§4.6;
// RFC 24 §6.1).
func TestEightHeldRequestsHaveNoGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		for i := range 8 {
			s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
			s.serve(s.heldChain(uint64(10*i+1), "f"+strconv.Itoa(i))...)
			s.interimOf(uint64(10*i + 2))
		}
		synctest.Wait()
		stacks := make([]byte, 1<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		if bytes.Contains(stacks, []byte("/core/hold.go:")) {
			t.Errorf("a goroutine waits in the hold table's code:\n%s", stacks)
		}
		if n := s.creates(); n != 0 {
			t.Errorf("%d files made before the clock moved, want none", n)
		}
		clk.Advance(10 * time.Millisecond)
		for range 8 {
			s.recvOne()
		}
		if n := s.creates(); n != 8 {
			t.Errorf("%d files made once re-driven, want 8", n)
		}
	})
}

// requestSpan is the ended request span of op's request, the one with no
// parent.
func requestSpan(t *testing.T, spans *tracetest.SpanRecorder, op string) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, sd := range spans.Ended() {
		if sd.Name() == "adapter."+testproto.Name+"."+op && !sd.Parent().IsValid() {
			return sd
		}
	}
	t.Fatalf("no request span ended for the %s", op)
	return nil
}

// spanAttrs is sd's attributes by key.
func spanAttrs(sd sdktrace.ReadOnlySpan) map[string]string {
	a := map[string]string{}
	for _, kv := range sd.Attributes() {
		a[string(kv.Key)] = kv.Value.String()
	}
	return a
}

// A held request keeps its request span across its re-drives, with one
// child per attempt (§10.2).
func TestEachAttemptOfAHeldRequestHasAChildSpan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spans := tracetest.NewSpanRecorder()
		tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{Tracer: tracer, SampleRatio: 1}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(1, "f")...)
		s.interimOf(2)
		clk.Advance(10 * time.Millisecond)
		clk.Advance(20 * time.Millisecond)
		s.finalOf(2)
		synctest.Wait()
		request := requestSpan(t, spans, "Create")
		children := 0
		for _, sd := range spans.Ended() {
			if sd.Parent().SpanID() == request.SpanContext().SpanID() {
				children++
			}
		}
		if children != 3 {
			t.Errorf("the Create's request span has %d children, want one per attempt, three", children)
		}
	})
}

// A second chain is answered while the first is in the service: the hold
// table's lock is never held across a call (§6.6). Its mutant, that lock held
// across the call, shows as the go test timeout, since synctest cannot settle
// a goroutine blocked on a mutex.
func TestASecondChainIsAnsweredWhileTheFirstIsInTheService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(1, "a")...)
		<-hold.Reached()
		s.serve(s.heldChain(11, "b")...)
		next := s.recvLater()
		if !next.arrived() {
			t.Fatal("the second chain is not answered while the first is in the service")
		}
		if len(next.rs) != 2 || !next.rs[1].Interim || next.rs[1].ID != keyOf(12) {
			t.Errorf("the second chain is answered %+v, want its Create's interim", next.rs)
		}
		hold.Release()
		if st := s.statuses(); !slices.Equal(st, []core.Status{testproto.StatusOK, testproto.StatusOK}) {
			t.Errorf("the first chain is answered %v, want two successes", st)
		}
		clk.Advance(10 * time.Millisecond)
		s.finalOf(12)
	})
}

// cancelOf is a version 2 Cancel, sealed under session, naming message id.
func cancelOf(id uint64, session uint32) testproto.Msg {
	return testproto.Msg{Op: testproto.OpCancel, Version: 2, Session: session, Target: id}
}

// A held request observes reply_wait and resolve_ids once, however many
// attempts run them, its runs summed: a PutFH and a Create the service
// answers ErrDelay twice, on a clock that steps 1 ms a read, observe each
// twice, once per request, summing 4 ms, the PutFH's 1 ms and the Create's
// three attempts' 1 ms each (RFC 20 §10.1).
func TestAHeldRequestObservesEachStageOnceItsAttemptsSummed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk, m := newManualClock(), metrics.New("v", "c")
		s := newHeld(t, 1<<20, adapter.Deps{Metrics: m}, clk)
		before, _ := scrape(t, m)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		clk.step = time.Millisecond
		s.serve(s.heldChain(1, "f")...)
		s.interimOf(2)
		clk.Advance(100 * time.Millisecond)
		synctest.Wait()
		clk.Advance(100 * time.Millisecond)
		if r := s.finalOf(2); r.Status != testproto.StatusOK {
			t.Fatalf("the held Create's third attempt is answered %+v, want success", r)
		}
		if err := s.p.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		after, _ := scrape(t, m)
		c0, s0 := wireSeconds(before)
		c1, s1 := wireSeconds(after)
		for _, st := range []string{"reply_wait", "resolve_ids"} {
			if n, sum := c1[st]-c0[st], s1[st]-s0[st]; n != 2 || math.Abs(sum-0.004) > 1e-9 {
				t.Errorf("%s observed %v times, %v s; want 2, 0.004 s", st, n, sum)
			}
		}
	})
}

// A cancel ends a hold between attempts at once, alone or as a chain's
// first or later member: its final reply is the cancel status, the cancel
// gets no reply of its own, no re-drive is left and no file is made. core
// matches the protocol's key alone, so a cancel under a second session of the
// connection ends it too (§4.7, §6.5).
func TestACancelEndsAHoldBetweenAttempts(t *testing.T) {
	for _, c := range []struct {
		name    string
		session uint32 // the cancel's, set up where not 7
		msgs    []testproto.Msg
	}{
		{"alone", 7, []testproto.Msg{cancelOf(2, 7)}},
		{"under a second session", 8, []testproto.Msg{cancelOf(2, 8)}},
		{"first in a chain", 7, []testproto.Msg{cancelOf(2, 7), cancelOf(92, 7)}},
		{"later in a chain", 7, []testproto.Msg{cancelOf(92, 7), cancelOf(2, 7)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				s := newHeld(t, 1<<20, adapter.Deps{}, clk)
				if c.session != 7 {
					s.serve(testproto.Msg{Op: testproto.OpSession, Version: 2, Session: c.session})
					if r := s.read(); r.Status != testproto.StatusOK {
						t.Fatalf("the second session is answered %+v", r)
					}
				}
				s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
				s.serve(s.heldChain(1, "f")...)
				s.interimOf(2)
				s.serve(c.msgs...)
				if r := s.finalOf(2); r.Status != testproto.StatusCancelled {
					t.Errorf("the cancelled hold is answered %+v, want the cancel status", r)
				}
				if n, files := clk.pending(), s.creates(); n != 0 || files != 0 {
					t.Errorf("%d timers left armed and %d files made, want none", n, files)
				}
				if !s.sentNothing() {
					t.Error("the cancel got a reply of its own")
				}
			})
		})
	}
}

// A cancel sent while an attempt is in the service, where the interim timer
// found it, lets the attempt finish: its final reply is its own success, and
// the file is made (§6.5).
func TestACancelLetsARunningAttemptFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.heldChain(1, "f")...)
		<-hold.Reached()
		clk.Advance(time.Second)
		s.interimOf(2)
		s.serve(cancelOf(2, 7))
		synctest.Wait()
		hold.Release()
		if r := s.finalOf(2); r.Status != testproto.StatusOK || s.creates() != 1 {
			t.Errorf("the attempt is answered %+v with %d files made, want its success and the file", r, s.creates())
		}
	})
}

// A cancel that finds nothing is remembered: its target, sent next and
// answered ErrDelay, ends as cancelled once it holds, right after its
// interim, with no re-drive (§4.7).
func TestACancelBeforeItsTargetHoldsEndsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		s.serve(cancelOf(2, 7))
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(1, "f")...)
		s.interimOf(2)
		if r := s.finalOf(2); r.Status != testproto.StatusCancelled || s.creates() != 0 {
			t.Errorf("the target is answered %+v with %d files made, want the cancel status and none", r, s.creates())
		}
	})
}

// A cancel that comes while a re-drive waits for its reply buffer is
// remembered, and ends the hold once that attempt, answered ErrDelay again,
// holds: its final reply is the cancel status, no re-drive is left and no
// file is made (§4.7).
func TestACancelDuringAReDriveEndsItWhenItHoldsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, smallCharge, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(1, "f")...)
		s.recvOne() // the reply pool's one buffer splits the PutFH's reply off
		if r := s.recvOne(); !r.Interim || r.ID != keyOf(2) {
			t.Fatalf("the Create is answered %+v, want its interim", r)
		}
		s.serve(echoIn(3, 7)) // its reply, unread, holds the one buffer
		redrive := start(func() { clk.Advance(10 * time.Millisecond) })
		synctest.Wait()
		s.serve(cancelOf(2, 7))
		synctest.Wait()
		if r := s.recvOne(); r.ID != 3 {
			t.Fatalf("read %+v, want the Echo's reply", r)
		}
		final := s.recvLater()
		if !final.arrived() {
			t.Fatalf("the hold is not answered once its re-drive holds again, %d timers armed", clk.pending())
		}
		<-redrive.done
		if final.err != nil || len(final.rs) != 1 || final.rs[0].Interim || final.rs[0].ID != keyOf(2) || final.rs[0].Status != testproto.StatusCancelled {
			t.Errorf("the hold is answered %+v (%v), want its final cancel status", final.rs, final.err)
		}
		if n, files := clk.pending(), s.creates(); n != 0 || files != 0 {
			t.Errorf("%d timers left armed and %d files made, want none", n, files)
		}
	})
}

// A cancel sent clear under its session fails Unwrap and is refused there,
// never asked of Cancels: the hold it names goes on, and its re-drive's
// success is its final reply (§4.7, §5.5).
func TestAnUnsealedCancelEndsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.heldChain(1, "f")...)
		s.interimOf(2)
		unsealed := cancelOf(2, 7)
		unsealed.Clear = true
		s.serve(unsealed)
		if r := s.recvOne(); r.Status != testproto.StatusChecksum {
			t.Fatalf("the unsealed cancel is answered %+v, want the checksum status", r)
		}
		clk.Advance(10 * time.Millisecond)
		if r := s.finalOf(2); r.Status != testproto.StatusOK || s.creates() != 1 {
			t.Errorf("the hold is answered %+v with %d files made, want its re-drive's success and the file", r, s.creates())
		}
	})
}

// A remembered cancel is forgotten 5 s after it came, on the clock, and at
// most MaxPending of them, eight in testproto, are kept, the oldest dropped
// first: a target that holds past either is re-driven, not cancelled (§4.7).
func TestARememberedCancelIsBounded(t *testing.T) {
	for _, c := range []struct {
		name      string
		cancels   int           // naming messages 2, 12, 22 and on
		after     time.Duration // on the clock, before the targets come
		cancelled []bool        // per target, messages 2, 12 and on
	}{
		{"just under 5 s on", 1, 5*time.Second - time.Nanosecond, []bool{true}},
		{"5 s on", 1, 5 * time.Second, []bool{false}},
		{"the ninth", 9, 0, []bool{false, true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				s := newHeld(t, 1<<20, adapter.Deps{}, clk)
				for i := range c.cancels {
					s.serve(cancelOf(uint64(10*i+2), 7))
				}
				clk.Advance(c.after)
				for i, want := range c.cancelled {
					id := uint64(10*i + 2)
					s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
					s.serve(s.heldChain(id-1, "f"+strconv.Itoa(i))...)
					s.interimOf(id)
					if !want {
						continue
					}
					if r := s.finalOf(id); r.Status != testproto.StatusCancelled {
						t.Errorf("target %d is answered %+v, want the cancel status", id, r)
					}
				}
				clk.Advance(10 * time.Millisecond)
				for i, want := range c.cancelled {
					if want {
						continue
					}
					if r := s.finalOf(uint64(10*i + 2)); r.Status != testproto.StatusOK {
						t.Errorf("target %d is answered %+v, want its re-drive's success", 10*i+2, r)
					}
				}
			})
		})
	}
}

// pendChain is a version 2 chain of three under session 7 and tree 1: a PutFH
// of the root's handle, a related Create of "f", message id+1, with the pend
// flag where pend, and an unrelated Echo, message id+2.
func (s *served) pendChain(id uint64, pend bool) []testproto.Msg {
	msgs := append(s.heldChain(id, "f"), echoIn(id+2, 7))
	msgs[1].Pend = pend
	return msgs
}

// A chain's member before the last that the service answers ErrDelay goes
// pending where Pends says so: the PutFH's reply and its interim go out as
// one record, the Echo after it runs only once the Create is answered, and
// the re-drive's success goes out with the Echo's reply (§4.7).
func TestAPendingMemberRunsTheMembersAfterItOnItsAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.pendChain(1, true)...)
		s.interimOf(2)
		next := s.recvLater()
		if next.arrived() {
			t.Fatalf("the chain sent %+v before its Create was answered", next.rs)
		}
		clk.Advance(10 * time.Millisecond)
		<-next.done
		if next.err != nil || len(next.rs) != 2 || next.rs[0].Interim || next.rs[0].ID != keyOf(2) || next.rs[0].Status != testproto.StatusOK || next.rs[1].ID != 3 || next.rs[1].Status != testproto.StatusOK {
			t.Errorf("the re-drive is answered %+v (%v), want the Create's final success and the Echo's reply in one record", next.rs, next.err)
		}
		if n := s.creates(); n != 1 {
			t.Errorf("%d files made, want 1", n)
		}
	})
}

// The credits of the PutFH, answered before the pending Create, are granted
// in full in its interim's record, which grants the Create's in full too; its
// final reply then grants none, and the Echo's reply its own (§4.6, §4.7).
func TestTheCreditsBeforeAPendingMemberRideOnItsInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		msgs := s.pendChain(1, true)
		msgs[0].Credits, msgs[1].Credits = 2, 2
		before := s.client.Balance()
		s.serve(msgs...)
		s.interimOf(2)
		if got := s.client.Balance() - before; got != 4 {
			t.Errorf("the PutFH's reply and the interim granted %d credits, want two each", got)
		}
		clk.Advance(10 * time.Millisecond)
		if _, err := s.client.Recv(); err != nil {
			t.Fatal(err)
		}
		if got := s.client.Balance() - before; got != 5 {
			t.Errorf("the chain granted %d credits, want five: none more for the Create, one for the Echo", got)
		}
	})
}

// A call that returns an error no row maps is answered the fault status, and
// its request span's result is unmapped (§4.5, §10.2).
func TestAnErrorNoRowMapsIsTheSpansResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spans := tracetest.NewSpanRecorder()
		tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
		s := newHeld(t, 1<<20, adapter.Deps{Tracer: tracer, SampleRatio: 1}, newManualClock())
		s.faults.Fail(vfs.OpCreate, errUnmappable)
		s.serve(s.heldChain(1, "f")...)
		rs, err := s.client.Recv()
		if err != nil || len(rs) != 2 || rs[1].Status != testproto.StatusFault {
			t.Fatalf("the chain is answered %+v (%v), want the Create's fault status", rs, err)
		}
		synctest.Wait()
		var result string
		for _, kv := range requestSpan(t, spans, "Create").Attributes() {
			if kv.Key == "result" {
				result = kv.Value.AsString()
			}
		}
		if result != "unmapped" {
			t.Errorf("the Create's span result is %q, want unmapped", result)
		}
	})
}

// Without the pend flag, a chain's member before the last that the service
// answers ErrDelay is answered the not-last status at once, with no interim,
// since the delay row's status would speak for a hold that does not happen,
// and the Echo after it runs; its span's result is the delay the service
// returned (§4.7, §10.2).
func TestAMemberThatDoesNotPendIsAnsweredNotLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spans := tracetest.NewSpanRecorder()
		tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
		m := metrics.New("v", "c")
		s := newHeld(t, 1<<20, adapter.Deps{Tracer: tracer, SampleRatio: 1, Metrics: m}, newManualClock())
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(s.pendChain(1, false)...)
		rs, err := s.client.Recv()
		if err != nil || len(rs) != 3 || rs[1].Interim || rs[1].ID != 2 || rs[1].Status != testproto.StatusNotLast || rs[2].ID != 3 || rs[2].Status != testproto.StatusOK {
			t.Errorf("the chain is answered %+v (%v), want the Create's not-last status at once and the Echo's success", rs, err)
		}
		synctest.Wait()
		if got, _ := scrape(t, m); got[mapErrorRefusals] != 1 {
			t.Errorf("%s = %v for the not-last answer, want 1", mapErrorRefusals, got[mapErrorRefusals])
		}
		// Refused at map_error, it keeps the held error as its result (§10.2).
		if a := spanAttrs(requestSpan(t, spans, "Create")); a["result"] != "delay" || a["stage"] != "map_error" {
			t.Errorf("the Create's span carries result %q and stage %q, want the service's delay and map_error", a["result"], a["stage"])
		}
	})
}

// A chain's member before the last still in the service a second after it
// reached it goes pending without the pend flag, since its call may still
// apply: its interim goes out with the PutFH's reply, and its final success
// with the Echo's (§4.6, §4.7).
func TestAMemberInTheServicePendsWithoutTheFlag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.pendChain(1, false)...)
		<-hold.Reached()
		clk.Advance(time.Second)
		s.interimOf(2)
		hold.Release()
		rs, err := s.client.Recv()
		if err != nil || len(rs) != 2 || rs[0].Interim || rs[0].ID != keyOf(2) || rs[0].Status != testproto.StatusOK || rs[1].ID != 3 || rs[1].Status != testproto.StatusOK {
			t.Errorf("the Create's call is answered %+v (%v), want its final success and the Echo's reply in one record", rs, err)
		}
		if n := s.creates(); n != 1 {
			t.Errorf("%d files made, want 1", n)
		}
	})
}

// With the reply pool full when the interim timer fires, a chain's Create
// still in the service gets no interim, not even once the pool has room, and
// goes on unannounced: answered success, its reply carries its own header,
// not Final's; answered ErrDelay, it is asked Pends as any member is and,
// without the pend flag, answered the not-last status at once. Either way
// the Echo after it runs and the chain goes out as one record (§4.6, §4.7).
func TestWithTheReplyPoolFullAtTheInterval(t *testing.T) {
	for _, c := range []struct {
		name string
		fail bool
		want core.Status
	}{
		{"the call answered success", false, testproto.StatusOK},
		{"the call answered ErrDelay", true, testproto.StatusNotLast},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The Create waits in the service on the outer fault's hold
				// and, let through, is answered by the inner one.
				svc := memory.New(t)
				root, _, err := svc.Root(t.Context(), svc.Admin(), vfs.ShareRef{Name: svc.Store.Share.Name})
				if err != nil {
					t.Fatal(err)
				}
				inner := vfstest.Faults(svc)
				outer := vfstest.Faults(inner)
				d := adapter.Deps{VFS: outer}
				s := &served{seam: newSeamWith(t, testproto.New(d).WithCall(svc.Admin()), 1<<20, d), svc: svc, faults: outer, root: root}
				s.setUp(7)
				synctest.Wait() // the last set-up reply's buffer is given back after its send
				clk := newManualClock()
				core.SetClock(s.sh, clk)
				if c.fail {
					inner.Fail(vfs.OpCreate, vfs.ErrDelay)
				}
				hold := outer.Hold(vfs.OpCreate)
				defer hold.Release()
				s.serve(s.pendChain(1, false)...)
				<-hold.Reached()
				synctest.Wait()
				full, err := s.budgets.Reply.Reserve(context.Background(), peer, (1<<20)-s.budgets.Reply.Reserved())
				if err != nil {
					t.Fatal(err)
				}
				next := s.recvLater()
				fired := start(func() { clk.Advance(time.Second) })
				synctest.Wait()
				full.Release()
				<-fired.done
				clk.Advance(time.Second)
				if next.arrived() {
					t.Fatalf("with no reply buffer at the interval the chain got %+v, want no interim", next.rs)
				}
				hold.Release()
				if !next.arrived() {
					t.Fatal("the chain is unanswered once the Create's call returned")
				}
				if rs := next.rs; next.err != nil || len(rs) != 3 || rs[1].Interim || rs[1].ID != 2 || rs[1].Status != c.want || rs[2].ID != 3 || rs[2].Status != testproto.StatusOK {
					t.Errorf("the chain is answered %+v (%v), want the Create's status %d under its own header and the Echo's success", rs, next.err, c.want)
				}
			})
		})
	}
}

// A chain whose members hold in turn, past a floor of none, charges the hold
// pool its record once: the Create the interim timer finds in the service
// moves the record's charge there, filling a pool that fits one record, pends
// and is answered, and the related Create after it holds on ErrDelay with
// that charge, refused nothing. Once the chain ends, the gauges and the hold
// pool read zero, as before the chain (§4.6, §4.7; RFC 24 §4.3).
func TestAChainWhoseMembersHoldInTurnGivesTheHoldPoolBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		budgets, m := holdBudgets(smallCharge), metrics.New("v", "c")
		s := newHeld(t, 0, adapter.Deps{Budgets: budgets, Metrics: m}, clk)
		core.SetFloor(s.sh, 0, 0)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
		s.serve(append(s.heldChain(1, "f"), testproto.Msg{Op: testproto.OpCreate, Version: 2, ID: 3, Session: inherited, Tree: 1, Name: "g", Related: true})...)
		<-hold.Reached()
		clk.Advance(time.Second)
		s.interimOf(2)
		if got := budgets.Hold.Reserved(); got != smallCharge {
			t.Fatalf("the first Create pends with %d bytes in the hold pool, want it full with its record's %d", got, smallCharge)
		}
		hold.Release()
		rs, err := s.client.Recv()
		if err != nil || len(rs) != 2 || rs[0].Interim || rs[0].ID != keyOf(2) || rs[0].Status != testproto.StatusOK || !rs[1].Interim || rs[1].ID != keyOf(3) {
			t.Fatalf("the first Create is answered %+v (%v), want its final success and the second's interim", rs, err)
		}
		synctest.Wait() // the second Create's re-drive is armed after its interim goes out
		if got := gauges(t, m); got != [4]float64{1, smallCharge, smallCharge, 0} {
			t.Errorf("while the second Create holds, held, their bytes, the pool's and the refusals read %v, want its record's charge once and no refusal", got)
		}
		clk.Advance(10 * time.Millisecond)
		if r := s.finalOf(3); r.Status != testproto.StatusOK {
			t.Fatalf("the second Create's final reply is %+v, want success", r)
		}
		synctest.Wait()
		if got, rsv := gauges(t, m), budgets.Hold.Reserved(); got != [4]float64{} || rsv != 0 {
			t.Errorf("once the chain ends the gauges read %v and the hold pool %d, want all zero as before it", got, rsv)
		}
	})
}

// parkChain is a version 2 chain under session 7 and tree 1: a PutFH of the
// root's handle, then a related Park of name, whose message ID is id+1.
func (s *served) parkChain(id uint64, name string) []testproto.Msg {
	msgs := s.heldChain(id, name)
	msgs[1].Op = testproto.OpPark
	return msgs
}

// parkWait holds a park's wait, its second read of the current filehandle:
// the first, made before Park, passes.
func (s *served) parkWait() *vfstest.Hold {
	s.faults.Hold(vfs.OpGetAttr).Release()
	return s.faults.Hold(vfs.OpGetAttr)
}

// exists says whether the root holds a file of name.
func (s *served) exists(name string) bool {
	_, _, err := s.svc.Lookup(context.Background(), s.svc.Admin(), s.root, []byte(name))
	return err == nil
}

// A parked request gets its interim at once; while it waits the receive
// budget holds nothing, the reply budget one small buffer, and no timer is
// armed, its interim timer stopped; released, it is answered under its key,
// with its name, and its file is made (§4.7; RFC 24 §3.3).
func TestAParkedRequestKeepsOneSmallReplyAndNoRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		synctest.Wait()
		if recv, reply := s.budgets.Receive.Reserved(), s.budgets.Reply.Reserved(); recv != 0 || reply != smallCharge {
			t.Errorf("while parked the receive budget holds %d and the reply budget %d, want 0 and one small buffer, %d", recv, reply, smallCharge)
		}
		if n := clk.pending(); n != 0 {
			t.Errorf("while parked %d timers are armed, want none", n)
		}
		hold.Release()
		if r := s.finalOf(2); r.Status != testproto.StatusOK || string(r.Body) != "f" || !s.exists("f") {
			t.Errorf("released, the park is answered %+v, file made %v; want success with its name, and the file", r, s.exists("f"))
		}
	})
}

// A park has no deadline: left while the clock passes 30 s and the hold's
// bound it is still parked, with no second interim, and is answered when
// released (§4.7, §6.4).
func TestAParkOutlivesTheDeadlineAndTheHoldsBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		next := s.recvLater()
		clk.Advance(30*time.Second + testproto.HoldFor)
		if next.arrived() {
			t.Fatalf("the park got %+v past 30 s and the hold's bound, want nothing", next.rs)
		}
		hold.Release()
		<-next.done
		if next.err != nil || len(next.rs) != 1 || next.rs[0].Interim || next.rs[0].ID != keyOf(2) || next.rs[0].Status != testproto.StatusOK {
			t.Errorf("released, the park is answered %+v (%v), want its final success", next.rs, next.err)
		}
	})
}

// A parked request's map_error and encode are timed from done: the 30 s it
// waits parked lands in no stage, and its answer observes map_error and
// encode once each (RFC 20 §10.1).
func TestAParksWaitIsNoStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk, m := newManualClock(), metrics.New("v", "c")
		s := newHeld(t, 1<<20, adapter.Deps{Metrics: m}, clk)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		next := s.recvLater()
		synctest.Wait()
		before, _ := scrape(t, m)
		wasN, wasS := wireSeconds(before)
		clk.Advance(30 * time.Second)
		hold.Release()
		<-next.done
		if next.err != nil || len(next.rs) != 1 || next.rs[0].Status != testproto.StatusOK {
			t.Fatalf("the park is answered %+v (%v), want its final success", next.rs, next.err)
		}
		if err := s.p.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		after, _ := scrape(t, m)
		counts, sums := wireSeconds(after)
		for _, st := range []string{"map_error", "encode"} {
			if got := counts[st] - wasN[st]; got != 1 {
				t.Errorf("%s observed %v times at the park's answer, want once", st, got)
			}
		}
		for st, v := range sums {
			if got := v - wasS[st]; got != 0 {
				t.Errorf("%s gained %v s over the park's wait, want none", st, got)
			}
		}
	})
}

// A park whose name does not fit the small class keeps a small buffer, not
// its own, while it waits, and is answered the overflow status alone (§4.7;
// RFC 24 §3.3).
func TestALongParkedNameIsAnsweredTheOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		name := strings.Repeat("n", 5000)
		s.serve(s.parkChain(1, name)...)
		s.interimOf(2)
		synctest.Wait()
		if reply := s.budgets.Reply.Reserved(); reply != smallCharge {
			t.Errorf("while parked the reply budget holds %d, want one small buffer, %d", reply, smallCharge)
		}
		hold.Release()
		if r := s.finalOf(2); r.Status != testproto.StatusOverflow || len(r.Body) != 0 {
			t.Errorf("released, the park is answered %d with %d bytes, want the overflow status alone", r.Status, len(r.Body))
		}
	})
}

// A parked reply leaves Wrap the room its header's ReplyLen counts, in the small
// buffer it kept: the longest name that does goes out whole, and one a byte longer
// is answered the overflow status alone. Catches a reply that fills the buffer,
// which a Wrap that adds to it in place refuses, and so closes the connection.
func TestAParkedReplyLeavesWrapItsRoom(t *testing.T) {
	const added = 68 // what Wrap may add
	for over, name := range []string{"the longest", "a byte longer"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &wrapRoom{}
				s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock(), func(st *core.Stages) {
					st.Header = grownHeader{st.Header, added}
					w.Security, w.codec = st.Security, st.Header
					st.Security = w
				})
				small, ok := s.reply.TryGet(peer, 0)
				if !ok {
					t.Fatal("the small buffer does not fit")
				}
				longest := cap(small.B) - headerLen - (headerLen + added)
				small.Release()
				sent := strings.Repeat("n", longest+over)
				r := s.parkedReply(sent)
				if over > 0 {
					if r.Status != testproto.StatusOverflow || len(r.Body) != 0 {
						t.Errorf("a name of %d bytes is answered %d with %d bytes, want the overflow status alone", len(sent), r.Status, len(r.Body))
					}
					return
				}
				if string(r.Body) != sent {
					t.Errorf("a name of %d bytes is answered %d with %d bytes, want it whole", len(sent), r.Status, len(r.Body))
				}
				w.mu.Lock()
				defer w.mu.Unlock()
				if last := len(w.room) - 1; w.room[last] < w.need[last] {
					t.Errorf("Wrap is handed a room of %d bytes, want at least %d", w.room[last], w.need[last])
				}
			})
		})
	}
}

// A park whose service error no row maps, answered the overflow status as its
// reply outgrows the buffer it kept, has unmapped as its span's result: the
// overflow's own mapping, which a row answers, is core's, not the service's
// (§10.2).
func TestAnOutgrownParksResultIsItsServiceErrorsMapping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spans := tracetest.NewSpanRecorder()
		tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
		s := newHeld(t, 1<<20, adapter.Deps{Tracer: tracer, SampleRatio: 1}, newManualClock())
		wait := s.parkWait()
		defer wait.Release()
		s.faults.Fail(vfs.OpCreate, vfs.ErrExist) // a closed error this protocol has no row for
		s.serve(s.parkChain(1, strings.Repeat("n", 5000))...)
		s.interimOf(2)
		wait.Release()
		if r := s.finalOf(2); r.Status != testproto.StatusOverflow {
			t.Errorf("released, the park is answered %d, want the overflow status", r.Status)
		}
		if err := s.p.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		if a := spanAttrs(requestSpan(t, spans, "Park")); a["result"] != "unmapped" {
			t.Errorf("the outgrown park's span carries result %q, want unmapped, as no row maps the service's error", a["result"])
		}
	})
}

// parkEight parks eight requests, each waiting in its held Create.
func (s *served) parkEight() {
	s.t.Helper()
	for i := range 8 {
		s.faults.Hold(vfs.OpCreate)
		s.serve(s.parkChain(uint64(10*i+1), "f"+strconv.Itoa(i))...)
		s.interimOf(uint64(10*i + 2))
	}
}

// bigCharge is what a reply of a directory-class buffer reserves: 64 KiB,
// its 4 KiB of header room and the per-request overhead.
const bigCharge = 76 << 10

// A park before the last member, a ninth park, a park while draining, a park
// with the reply budget full and one past its address's share of that budget
// each make no call and send no interim: each is answered its status at once,
// after the PutFH's reply, the drain's refusal its interim alone, and nothing
// more is sent (§4.7). The full
// budget's park, its name past the small class, finds no room for a small
// buffer: the pool is filled to the byte by unread replies on another
// connection, at four times what the chain holds, so the chain does not split
// at a quarter of it.
func TestARefusedParkMakesNoCallAndSendsNoInterim(t *testing.T) {
	for _, c := range []struct {
		name  string
		reply int64
		park  func(s *served) ([]testproto.Msg, func()) // set up: the chain to serve, and what frees the budget after
		want  testproto.Reply                           // the Park's reply, after the PutFH's
	}{
		{"before the last", 1 << 20, func(s *served) ([]testproto.Msg, func()) {
			return append(s.parkChain(1, "f"), echoIn(3, 7)), func() {}
		}, testproto.Reply{ID: 2, Status: testproto.StatusNotLast}},
		{"the ninth", 1 << 20, func(s *served) ([]testproto.Msg, func()) {
			s.parkEight()
			return s.parkChain(91, "g"), func() {}
		}, testproto.Reply{ID: 92, Status: testproto.StatusTooManyPending}},
		{"while draining", 1 << 20, func(s *served) ([]testproto.Msg, func()) {
			read := s.faults.Hold(vfs.OpGetAttr)
			go func() {
				<-read.Reached()
				s.p.Drain()
				read.Release()
			}()
			return s.parkChain(1, "f"), func() {}
		}, testproto.Reply{ID: keyOf(2), Interim: true}},
		{"with the reply budget full", 4 * (smallCharge + bigCharge), func(s *served) ([]testproto.Msg, func()) {
			o := s.another(netip.MustParseAddr("192.0.2.2"), 8)
			n := 3 * (smallCharge + bigCharge) / smallCharge
			for i := range n {
				o.serve(echoIn(uint64(100+i), 8))
			}
			synctest.Wait()
			return s.parkChain(1, strings.Repeat("n", 5000)), func() {
				for range n {
					o.recvOne()
				}
			}
		}, testproto.Reply{ID: 2, Status: testproto.StatusDelay}},
		{"past its address's share of the reply budget", 4 * 8 * smallCharge, func(s *served) ([]testproto.Msg, func()) {
			s.another(peer, 7).parkEight()
			return s.parkChain(1, "f"), func() {}
		}, testproto.Reply{ID: 2, Status: testproto.StatusDelay}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				spans := tracetest.NewSpanRecorder()
				tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
				m := metrics.New("v", "c")
				s := newHeld(t, c.reply, adapter.Deps{Tracer: tracer, SampleRatio: 1, Metrics: m}, newManualClock())
				msgs, free := c.park(s)
				s.serve(msgs...)
				next := s.recvLater()
				if !next.arrived() {
					t.Fatal("the refused park is not answered at once")
				}
				if next.err != nil || len(next.rs) < 2 || next.rs[0].Status != testproto.StatusOK {
					t.Fatalf("the chain is answered %+v (%v), want the PutFH's success first", next.rs, next.err)
				}
				if r := next.rs[1]; r.ID != c.want.ID || r.Interim != c.want.Interim || r.Status != c.want.Status {
					t.Errorf("the Park is answered %+v, want %+v", r, c.want)
				}
				if ops := s.svc.Ops(); len(ops) != 0 {
					t.Errorf("the refused park made %v, want no call", ops)
				}
				if got, _ := scrape(t, m); got[mapErrorRefusals] != 1 {
					t.Errorf("%s = %v for the refused park, want 1", mapErrorRefusals, got[mapErrorRefusals])
				}
				free()
				if !s.sentNothing() {
					t.Error("more was sent after the refusal")
				}
				if err := s.p.Wait(context.Background()); err != nil {
					t.Fatal(err)
				}
				if a := spanAttrs(requestSpan(t, spans, "Park")); a["stage"] != "map_error" || a["result"] != "" {
					t.Errorf("the refused park's span carries stage %q and result %q, want map_error and none", a["stage"], a["result"])
				}
			})
		})
	}
}

// Eight parks are not held requests: the held gauges read nothing (§4.6).
func TestEightParksAreNotCountedAsHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := metrics.New("v", "c")
		s := newHeld(t, 1<<20, adapter.Deps{Metrics: m}, newManualClock())
		s.parkEight()
		if got := gauges(t, m); got != [4]float64{} {
			t.Errorf("with eight parked, held, their bytes, the pool's and the refusals read %v, want zero", got)
		}
	})
}

// A park its client cancels during its wait is answered the cancel status,
// the error done reports replaced, and makes no file; the cancel gets no
// reply of its own, and counts as no refusal (§4.7, §6.5, §10.1).
func TestACancelledParkIsAnsweredTheCancelStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := metrics.New("v", "c")
		s := newHeld(t, 1<<20, adapter.Deps{Metrics: m}, newManualClock())
		wait := s.parkWait()
		defer wait.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		<-wait.Reached()
		s.serve(cancelOf(2, 7))
		if r := s.finalOf(2); r.Status != testproto.StatusCancelled || s.exists("f") {
			t.Errorf("the cancelled park is answered %+v, file made %v; want the cancel status and no file", r, s.exists("f"))
		}
		if !s.sentNothing() {
			t.Error("the cancel got a reply of its own")
		}
		if got, _ := scrape(t, m); got[mapErrorRefusals] != 0 {
			t.Errorf("%s = %v for a park its client cancelled, want 0", mapErrorRefusals, got[mapErrorRefusals])
		}
	})
}

// A park whose call the service applies as its client cancels it, done
// reporting no error, is answered success, and its file exists: a call that
// took effect is never reported cancelled (§6.5).
func TestAParkCancelledAsItsCallCompletesIsAnsweredSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		<-hold.Reached()
		s.serve(cancelOf(2, 7))
		if r := s.finalOf(2); r.Status != testproto.StatusOK || !s.exists("f") {
			t.Errorf("the park is answered %+v, file made %v; want success and the file", r, s.exists("f"))
		}
	})
}

// A cancel that comes before its target parks is remembered, and ends the
// park as cancelled: its handler's cancel is called as it parks, and no file
// is made (§4.7).
func TestACancelBeforeItsTargetParksEndsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		s.serve(cancelOf(2, 7))
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		if r := s.finalOf(2); r.Status != testproto.StatusCancelled || s.exists("f") {
			t.Errorf("the park is answered %+v, file made %v; want the cancel status and no file", r, s.exists("f"))
		}
	})
}

// A park a drain refuses once its request has its interim, the timer's, is sent
// nothing more and holds nothing (§4.6, §4.7). Catches a second interim, of which
// a request gets one alone.
func TestADrainRefusesAPendingParkWithNoSecondInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		read := s.faults.Hold(vfs.OpGetAttr)
		s.serve(s.parkChain(1, "f")...)
		<-read.Reached()
		clk.Advance(time.Second) // the interim's interval
		s.interimOf(2)
		s.p.Drain()
		read.Release()
		synctest.Wait()
		if s.exists("f") {
			t.Error("the refused park made its file")
		}
		if !s.sentNothing() {
			t.Error("the refused park was sent more than its interim")
		}
		if n, reply := s.p.Runs(), s.budgets.Reply.Reserved(); n != 0 || reply != 0 {
			t.Errorf("once refused %d run and the reply budget holds %d, want the park ended", n, reply)
		}
	})
}

// answering has each version 2 Echo answered by h. An Echo needs no filehandle, so
// it can come alone.
func (s *served) answering(h func(r *core.Request) error) {
	type none struct{}
	s.tp.Tables()[1].Ops[testproto.OpEcho].Decode = core.Bind(
		func(b []byte, _ core.Version, _ *none) (int, error) { return len(b), nil },
		func(*core.Request, *none, int) (int, bool) { return 0, true }, nil, nil, nil,
		func(_ context.Context, r *core.Request, _ *none) (*none, error) { return &none{}, h(r) },
		func(*none, core.Version, *resources.Buf) error { return nil },
	)
}

// A lone request whose park a drain refuses is sent nothing after its interim,
// the timer's or the one its hold starts with (§4.6, §4.7). Catches the interim
// left out of a second one in chains alone.
func TestADrainRefusesALoneParkWithNoSecondInterim(t *testing.T) {
	park := func(r *core.Request) error {
		done, err := r.Park(func() {})
		if err == nil {
			done(nil)
		}
		return err
	}
	for _, held := range []bool{false, true} {
		t.Run("held "+strconv.FormatBool(held), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				s := newHeld(t, 1<<20, adapter.Deps{}, clk)
				s.tp.SetHold(time.Minute)
				drained, tries := make(chan struct{}), 0
				s.answering(func(r *core.Request) error {
					if tries++; held && tries == 1 {
						return vfs.ErrDelay
					}
					<-drained
					return park(r)
				})
				s.serve(echoIn(1, 7))
				synctest.Wait()
				if !held {
					clk.Advance(time.Second) // the interim's interval
				}
				if r := s.recvOne(); !r.Interim || r.ID != keyOf(1) {
					t.Fatalf("the request is answered %+v, want its interim", r)
				}
				s.p.Drain()
				close(drained)
				if held {
					clk.Advance(10 * time.Millisecond) // the hold's next attempt
				}
				if !s.sentNothing() {
					t.Error("the refused park was sent more than its interim")
				}
				if n, reply := s.p.Runs(), s.budgets.Reply.Reserved(); n != 0 || reply != 0 {
					t.Errorf("once refused %d run and the reply budget holds %d, want the park ended", n, reply)
				}
			})
		})
	}
}

// A held request of an Unannounced row that a drain refuses is owed the interim
// its hold never sent, with the credits it asked (§4.6). Catches a client left
// with fewer credits by each one.
func TestAnUnannouncedHoldADrainRefusesHasOneInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.tp.SetHold(time.Minute)
		s.tp.Tables()[1].Ops[testproto.OpEcho].Unannounced = true
		refusal := vfs.ErrDelay
		s.answering(func(*core.Request) error { return refusal })
		before := s.client.Balance()
		echo := echoIn(1, 7)
		echo.Credits = 2
		s.serve(echo)
		next := s.recvLater()
		if next.arrived() {
			t.Fatalf("the hold sent %+v", next.rs)
		}
		refusal = core.ErrDraining
		clk.Advance(10 * time.Millisecond) // the hold's next attempt
		<-next.done
		if next.err != nil || len(next.rs) != 1 || !next.rs[0].Interim || next.rs[0].ID != keyOf(1) {
			t.Errorf("the refused request is answered %+v (%v), want an interim", next.rs, next.err)
		}
		if got := s.client.Balance() - before; got != 2 {
			t.Errorf("the refusal granted %d credits, want the 2 asked", got)
		}
		if !s.sentNothing() {
			t.Error("more was sent after the interim")
		}
	})
}

// The start of a drain cancels a park during its wait, so it does not wait
// for the drain's deadline: the drain's error, whose row answers nothing,
// replaces the error done reports, nothing more is sent, no file is made and
// the park holds nothing (§3.1, §4.7).
func TestADrainCancelsAPark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spans := tracetest.NewSpanRecorder()
		tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
		m := metrics.New("v", "c")
		s := newHeld(t, 1<<20, adapter.Deps{Tracer: tracer, SampleRatio: 1, Metrics: m}, newManualClock())
		wait := s.parkWait()
		defer wait.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		<-wait.Reached()
		s.p.Drain()
		synctest.Wait()
		if n, reply := s.p.Runs(), s.budgets.Reply.Reserved(); n != 0 || reply != 0 {
			t.Errorf("once the drain began %d run and the reply budget holds %d, want the park ended", n, reply)
		}
		if s.exists("f") || !s.sentNothing() {
			t.Errorf("the drained park made its file (%v) or was answered", s.exists("f"))
		}
		if got, _ := scrape(t, m); got[mapErrorRefusals] != 1 {
			t.Errorf("%s = %v for the park the drain ended, want 1", mapErrorRefusals, got[mapErrorRefusals])
		}
		if a := spanAttrs(requestSpan(t, spans, "Park")); a["stage"] != "map_error" || a["result"] != "" {
			t.Errorf("the drained park's span carries stage %q and result %q, want map_error and none", a["stage"], a["result"])
		}
	})
}

// A park whose call the service applies as the drain cancels it, done
// reporting no error, is answered success, and its file exists (§3.1, §6.5).
func TestAParkDrainedAsItsCallCompletesIsAnsweredSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		<-hold.Reached()
		s.p.Drain()
		if r := s.finalOf(2); r.Status != testproto.StatusOK || !s.exists("f") {
			t.Errorf("the park is answered %+v, file made %v; want success and the file", r, s.exists("f"))
		}
	})
}

// close ends a park at once: close returns while the park waits, its
// handler's cancel is called, nothing is sent, its request span ends unsent,
// no error is counted as one no row maps, and every budget is back at zero
// once wait returns (§4.7, §6.5, §10.1).
func TestCloseEndsAPark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := metrics.New("v", "c")
		spans := tracetest.NewSpanRecorder()
		tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
		s := newHeld(t, 1<<20, adapter.Deps{Metrics: m, Tracer: tracer, SampleRatio: 1}, newManualClock())
		wait := s.parkWait()
		defer wait.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		<-wait.Reached()
		closing := start(s.p.Close)
		synctest.Wait()
		if !closing.returned() {
			t.Fatal("close waited for the park it ends")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.p.Wait(ctx); err != nil {
			t.Fatalf("the park outlived its connection: %v", err)
		}
		if recv, reply := s.budgets.Receive.Reserved(), s.budgets.Reply.Reserved(); recv != 0 || reply != 0 {
			t.Errorf("after the close the receive budget holds %d and the reply budget %d, want 0", recv, reply)
		}
		if sd := requestSpan(t, spans, "Park"); slices.ContainsFunc(sd.Attributes(), func(kv attribute.KeyValue) bool { return kv.Key == "reply_bytes" }) {
			t.Errorf("the closed park's span ended as sent: %v", sd.Attributes())
		}
		got, _ := scrape(t, m)
		if k := "adapter_unmapped_errors_total{protocol=" + testproto.Name + "}"; got[k] != 0 {
			t.Errorf("%s = %v, want 0", k, got[k])
		}
		if s.exists("f") || !s.sentNothing() {
			t.Errorf("the closed park made its file (%v) or was answered", s.exists("f"))
		}
	})
}

// A close that finds a park whose handler has not returned yet ends its
// request only once both that handler and the park's cancel have returned,
// whichever is first: the request's time in resolve_ids is observed, its span
// ends once, and every budget is back at zero (§4.7, §6.5, §10.1). The handler
// is held in its Park, in the wrap of the interim. Catches a close that ends
// the request while its handler's goroutine still writes to it, and one whose
// connection is gone while the cancel still calls the service.
func TestACloseEndsAParkOnceItsHandlerAndCancelReturn(t *testing.T) {
	for _, first := range []string{"handler", "cancel"} {
		t.Run(first+" first", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := metrics.New("v", "c")
				spans := tracetest.NewSpanRecorder()
				tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
				w := &heldWrap{open: make(chan struct{})}
				open := sync.OnceFunc(func() { close(w.open) })
				defer open()
				s := newHeld(t, 1<<20, adapter.Deps{Metrics: m, Tracer: tracer, SampleRatio: 1}, newManualClock(), func(st *core.Stages) {
					w.Security = st.Security
					st.Security = w
				})
				// The handler's own read, then the park's wait, whose end would end
				// the cancel's call too.
				read, wait := s.faults.Hold(vfs.OpGetAttr), s.faults.Hold(vfs.OpGetAttr)
				cancel := s.faults.Hold(vfs.OpCancelLock)
				defer read.Release()
				defer wait.Release()
				defer cancel.Release()
				before, _ := scrape(t, m)
				s.serve(s.parkChain(1, "f")...)
				<-read.Reached()
				w.armed.Store(true)
				read.Release()
				synctest.Wait() // the handler waits in its Park, in the interim's wrap
				s.p.Close()
				<-cancel.Reached()

				release := map[string]func(){"handler": open, "cancel": cancel.Release}
				release[first]()
				synctest.Wait()
				if n := parksEnded(spans); n != 0 {
					t.Errorf("the request ended with only its %s returned", first)
				}
				open()
				cancel.Release()
				ctx, stop := context.WithTimeout(context.Background(), time.Minute)
				defer stop()
				if err := s.p.Wait(ctx); err != nil {
					t.Fatalf("the park outlived its connection: %v", err)
				}
				if n := parksEnded(spans); n != 1 {
					t.Errorf("the park's request span ended %d times, want once", n)
				}
				if counts, _ := wireSince(t, m, before); counts["resolve_ids"] != 2 {
					t.Errorf("resolve_ids was observed %v times, want once for the PutFH and once for the Park", counts["resolve_ids"])
				}
				if recv, reply := s.budgets.Receive.Reserved(), s.budgets.Reply.Reserved(); recv != 0 || reply != 0 {
					t.Errorf("after the close the receive budget holds %d and the reply budget %d, want 0", recv, reply)
				}
			})
		})
	}
}

// A close waits for a client's cancel that is still in the service, though it
// drops the request the cancel names (§4.7, §6.5). Catches a connection whose
// state goes while that cancel may still read it.
func TestACloseWaitsForAClientsCancelInTheService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
		wait := s.parkWait()
		defer wait.Release()
		cancel := s.faults.Hold(vfs.OpCancelLock)
		defer cancel.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		<-wait.Reached()
		s.serve(cancelOf(2, 7))
		<-cancel.Reached()
		s.p.Close()
		ctx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		gone := start(func() { _ = s.p.Wait(ctx) })
		synctest.Wait()
		if gone.returned() {
			t.Error("the connection is gone with a cancel in the service")
		}
		cancel.Release()
		synctest.Wait()
		if !gone.returned() {
			t.Error("the connection outlived its last cancel")
		}
	})
}

// parksEnded is how many Park request spans have ended.
func parksEnded(spans *tracetest.SpanRecorder) int {
	n := 0
	for _, sd := range spans.Ended() {
		if sd.Name() == "adapter."+testproto.Name+".Park" && !sd.Parent().IsValid() {
			n++
		}
	}
	return n
}

// A Park whose call starts only once its connection has closed parks on the
// closed connection and is dropped as a close drops a park: Park calls its
// cancel at once, so the service sees its one CancelLock and no file is made,
// nothing is sent, no error is counted as one no row maps, and every budget
// is back at zero once wait returns (§4.7, §10.1). Its chain is held in the wrap of the PutFH's reply, which goes out
// alone at a quarter of the pool before the Park reserves its own, until the
// close has returned.
func TestAParkOnAClosedConnectionIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := metrics.New("v", "c")
		w := &heldWrap{open: make(chan struct{})}
		open := sync.OnceFunc(func() { close(w.open) })
		defer open()
		s := newHeld(t, 3*smallCharge, adapter.Deps{Metrics: m}, newManualClock(), func(st *core.Stages) {
			w.Security = st.Security
			st.Security = w
		})
		w.armed.Store(true)
		s.serve(s.parkChain(1, "f")...)
		synctest.Wait() // the chain waits in the PutFH's wrap
		s.p.Close()
		open()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.p.Wait(ctx); err != nil {
			t.Fatalf("the park outlived its connection: %v", err)
		}
		synctest.Wait()
		got, _ := scrape(t, m)
		if k := "adapter_unmapped_errors_total{protocol=" + testproto.Name + "}"; got[k] != 0 {
			t.Errorf("%s = %v, want 0", k, got[k])
		}
		if recv, reply := s.budgets.Receive.Reserved(), s.budgets.Reply.Reserved(); recv != 0 || reply != 0 {
			t.Errorf("after the close the receive budget holds %d and the reply budget %d, want 0", recv, reply)
		}
		if ops := s.svc.Ops(); !slices.Equal(ops, []vfs.Op{vfs.OpCancelLock}) {
			t.Errorf("the service saw %v, want the park's one CancelLock", ops)
		}
		if s.exists("f") || !s.sentNothing() {
			t.Errorf("the park on a closed connection made its file (%v) or was answered", s.exists("f"))
		}
	})
}

// A handler that returns ErrParked without calling Park is a bug, an error
// no row maps: counted and logged at error as one on an open connection,
// where it is answered the fault status, and on a closed one, where nothing
// is sent. Only a Park its closed connection dropped makes its handler's
// ErrParked the close's own end (§4.5, §4.7, §10.1). The Park's first read
// fails ErrParked, so its handler returns that error before it parks; its
// chain is held in the wrap of the PutFH's reply until the close, where
// there is one, has returned.
func TestErrParkedWithoutParkIsAnErrorNoRowMaps(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run("closed="+strconv.FormatBool(closed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logged := &syncLog{}
				m := metrics.New("v", "c")
				w := &heldWrap{open: make(chan struct{})}
				open := sync.OnceFunc(func() { close(w.open) })
				defer open()
				s := newHeld(t, 3*smallCharge, adapter.Deps{Metrics: m, Logger: slog.New(slog.NewJSONHandler(logged, nil))}, newManualClock(), func(st *core.Stages) {
					w.Security = st.Security
					st.Security = w
				})
				s.faults.Fail(vfs.OpGetAttr, core.ErrParked)
				w.armed.Store(true)
				s.serve(s.parkChain(1, "f")...)
				synctest.Wait() // the chain waits in the PutFH's wrap
				if closed {
					s.p.Close()
				}
				open()
				if closed {
					if !s.sentNothing() {
						t.Error("the Park on a closed connection was answered")
					}
				} else {
					s.recvOne() // the PutFH's reply, alone
					if r := s.recvOne(); r.ID != 2 || r.Status != testproto.StatusFault {
						t.Errorf("the Park is answered %+v, want the fault status", r)
					}
				}
				got, _ := scrape(t, m)
				if k := "adapter_unmapped_errors_total{protocol=" + testproto.Name + "}"; got[k] != 1 {
					t.Errorf("%s = %v, want 1", k, got[k])
				}
				var lines []string
				for _, line := range logged.lines() {
					var l struct{ Level, Msg, Op, Error string }
					if json.Unmarshal([]byte(line), &l) == nil && l.Msg == "an error no row maps" {
						lines = append(lines, l.Level+" "+l.Op+" "+l.Error)
					}
				}
				if want := "ERROR Park " + core.ErrParked.Error(); !slices.Equal(lines, []string{want}) {
					t.Errorf("the handler's ErrParked logged %q, want one line %q", lines, want)
				}
			})
		})
	}
}

// Core calls a park's cancel once, whichever comes first: a client's cancel
// and a drain or a close, in either order, or a cancel remembered before the
// park, which calls cancel as it parks, then a drain or a close. With the
// first cancel's withdrawal held in the service, the service sees one
// CancelLock and no Create (§3.1, §4.7, §6.5).
func TestAParksCancelIsCalledOnce(t *testing.T) {
	cancel := func(s *served) { s.serve(cancelOf(2, 7)) }
	drain := func(s *served) { s.p.Drain() }
	closed := func(s *served) { s.p.Close() }
	for _, c := range []struct {
		name        string
		first, then func(*served) // first nil: the client's cancel comes before the park
	}{
		{"a client's cancel, then a drain", cancel, drain},
		{"a client's cancel, then a close", cancel, closed},
		{"a drain, then a client's cancel", drain, cancel},
		{"a remembered cancel, then a drain", nil, drain},
		{"a remembered cancel, then a close", nil, closed},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock())
				wait := s.parkWait()
				defer wait.Release()
				withdraw := s.faults.Hold(vfs.OpCancelLock)
				defer withdraw.Release()
				if c.first == nil {
					cancel(s)
				}
				s.serve(s.parkChain(1, "f")...)
				s.interimOf(2)
				if c.first != nil {
					<-wait.Reached()
					c.first(s)
				}
				<-withdraw.Reached()
				c.then(s)
				synctest.Wait()
				withdraw.Release()
				synctest.Wait()
				if ops := s.svc.Ops(); !slices.Equal(ops, []vfs.Op{vfs.OpCancelLock}) {
					t.Errorf("the service saw %v, want one CancelLock", ops)
				}
			})
		})
	}
}

// An answered park gives back its slot toward MaxPending: at a ceiling of
// one, a park sent after the first one's final reply is parked, its interim
// sent, not refused (§4.6, §4.7).
func TestAnAnsweredParkGivesBackItsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock(), func(st *core.Stages) { st.MaxPending = 1 })
		first := s.faults.Hold(vfs.OpCreate)
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		first.Release()
		s.finalOf(2)
		synctest.Wait() // the answered park leaves the table after its reply is sent
		second := s.faults.Hold(vfs.OpCreate)
		defer second.Release()
		s.serve(s.parkChain(11, "g")...)
		s.interimOf(12)
	})
}

// A parked request keeps no place of its connection's flow control: with one
// place, an Echo sent while a chain's Park waits is admitted and answered
// (§4.7, §6.3).
func TestAParkKeepsNoPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock(), func(st *core.Stages) { st.Flow = core.NewCappedN(1) })
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		next := s.recvLater()
		start(func() { s.serve(echoIn(3, 7)) })
		if !next.arrived() {
			t.Fatal("the Echo sent while the park waits is unanswered, want it admitted")
		}
		if next.err != nil || len(next.rs) != 1 || next.rs[0].ID != 3 || next.rs[0].Status != testproto.StatusOK {
			t.Errorf("the Echo is answered %+v (%v), want its success", next.rs, next.err)
		}
	})
}

// A park whose interim timer fired just before it parked has one interim:
// the timer's turn, which comes once the park has sent its own, finds the
// call out of the service and sends none (§4.6, §4.7). The turn waits behind
// an earlier Create's, whose interim is held in its wrap, so the park runs,
// its interim out, between the timer firing and its turn.
func TestAParkTheInterimTimerFiredForHasOneInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		w := &heldWrap{open: make(chan struct{})}
		open := sync.OnceFunc(func() { close(w.open) })
		defer open()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk, func(st *core.Stages) {
			w.Security = st.Security
			st.Security = w
		})
		create := s.faults.Hold(vfs.OpCreate)
		defer create.Release()
		s.serve(s.heldChain(1, "a")...)
		<-create.Reached()
		clk.Advance(time.Millisecond) // the park's interim timer is armed after the Create's
		read := s.faults.Hold(vfs.OpGetAttr)
		defer read.Release()
		wait := s.faults.Hold(vfs.OpGetAttr)
		defer wait.Release()
		s.serve(s.parkChain(11, "b")...)
		<-read.Reached()
		w.armed.Store(true)
		fired := start(func() { clk.Advance(time.Second) })
		synctest.Wait() // the Create's interim waits in its wrap, the park's timer fired and its turn to come
		w.armed.Store(false)
		read.Release()
		synctest.Wait() // the park has sent its interim
		open()
		<-fired.done
		interims := 0
		for range 2 {
			rs, err := s.client.Recv()
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rs {
				if r.Interim && r.ID == keyOf(12) {
					interims++
				}
			}
		}
		if more := !s.sentNothing(); interims != 1 || more {
			t.Errorf("the park got %d interims in the first two records, and more was sent after them: %v; want one and nothing more", interims, more)
		}
	})
}

// A request held on its read, then parked on its re-drive, has received one
// interim: its slot moves from held to parked, its record goes, and its
// final reply comes when released (§4.6, §4.7).
func TestARequestHeldThenParkedHasOneInterim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk)
		s.faults.Fail(vfs.OpGetAttr, vfs.ErrDelay)
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		next := s.recvLater()
		clk.Advance(10 * time.Millisecond)
		<-hold.Reached()
		if next.arrived() {
			t.Fatalf("the re-drive that parked sent %+v, want nothing", next.rs)
		}
		if recv, reply := s.budgets.Receive.Reserved(), s.budgets.Reply.Reserved(); recv != 0 || reply != smallCharge {
			t.Errorf("parked on its re-drive the receive budget holds %d and the reply budget %d, want 0 and one small buffer", recv, reply)
		}
		hold.Release()
		<-next.done
		if next.err != nil || len(next.rs) != 1 || next.rs[0].Interim || next.rs[0].ID != keyOf(2) || next.rs[0].Status != testproto.StatusOK || string(next.rs[0].Body) != "f" {
			t.Errorf("released, the park is answered %+v (%v), want its final success with its name", next.rs, next.err)
		}
	})
}

// A request held at MaxPending of one, re-driven while a call the interim
// timer found takes the connection past it, parks: its slot moves from held
// to parked, so it is not refused, and it is answered when its wait ends
// (§4.6, §4.7).
func TestAHeldRequestParksPastMaxPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newManualClock()
		s := newHeld(t, 1<<20, adapter.Deps{}, clk, func(st *core.Stages) { st.MaxPending = 1 })
		s.faults.Fail(vfs.OpGetAttr, vfs.ErrDelay)
		read := s.faults.Hold(vfs.OpGetAttr)
		defer read.Release()
		create := s.faults.Hold(vfs.OpCreate)
		defer create.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		redrive := start(func() { clk.Advance(10 * time.Millisecond) })
		<-read.Reached()
		s.serve(s.heldChain(11, "g")...)
		<-create.Reached()
		clk.Advance(time.Second)
		s.interimOf(12)
		read.Release()
		<-redrive.done
		if r := s.finalOf(2); r.Status != testproto.StatusOK || string(r.Body) != "f" {
			t.Errorf("the held request that parked is answered %+v, want its final success with its name", r)
		}
		create.Release()
		s.finalOf(12)
	})
}

// A park whose own reply buffer is of the small class keeps it, and is not
// refused while another request waits on the reply pool: its interim waits
// for a status's buffer behind that request, and its final reply goes out in
// the buffer it kept (§4.7; RFC 24 §3.3).
func TestASmallParkKeepsItsReplyWhileARequestWaitsOnThePool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 4*smallCharge, adapter.Deps{}, newManualClock()) // one park an address
		o := s.another(netip.MustParseAddr("192.0.2.2"), 8)
		fill := s.another(netip.MustParseAddr("192.0.2.3"), 9)
		o.serve(echoIn(100, 8)) // the reply of each, unread, holds one buffer
		fill.serve(echoIn(300, 9))
		synctest.Wait()
		read := s.faults.Hold(vfs.OpGetAttr)
		s.serve(s.parkChain(1, "f")...)
		<-read.Reached() // the PutFH's reply, unread, and the Park's own hold the other two
		o.serve(echoIn(101, 8))
		synctest.Wait() // the second Echo waits on the pool
		read.Release()
		synctest.Wait() // the Park has parked, its interim waiting behind the Echo
		if r := s.recvOne(); r.ID != 1 || r.Status != testproto.StatusOK {
			t.Fatalf("read %+v, want the PutFH's success", r)
		}
		if r := o.recvOne(); r.ID != 100 {
			t.Fatalf("read %+v, want the first Echo's reply", r)
		}
		if r := s.recvOne(); !r.Interim || r.ID != keyOf(2) {
			t.Fatalf("the park is answered %+v, want its interim", r)
		}
		if r := s.finalOf(2); r.Status != testproto.StatusOK || string(r.Body) != "f" {
			t.Errorf("the park's final reply is %+v, want success with its name", r)
		}
		if r := o.recvOne(); r.ID != 101 || r.Status != testproto.StatusOK {
			t.Errorf("the waiting Echo is answered %+v, want its success", r)
		}
		fill.recvOne()
		synctest.Wait() // each reply's buffer is given back after its send
	})
}

// With the reply pool filled by the parks of three addresses, a quarter of it
// each, and an unread reply of a fourth, a request whose reply reservation's
// wait ends at 30 s gets its delay status once one park is released and its
// reply read; with none released, its connection is closed with the
// reply-wait error 30 s after its status began to wait, by the server's clock,
// and not before, and the request no longer runs (RFC 24 §3.3; §6.4).
func TestAStatusWaitingOnAPoolOfParks(t *testing.T) {
	for _, released := range []bool{true, false} {
		t.Run("one released "+strconv.FormatBool(released), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newManualClock()
				s := newHeld(t, 4*smallCharge, adapter.Deps{}, clk)
				w := s.another(netip.MustParseAddr("192.0.2.2"), 8)
				fill := s.another(netip.MustParseAddr("192.0.2.3"), 9)
				parkers := []*served{s, s.another(netip.MustParseAddr("192.0.2.4"), 7), s.another(netip.MustParseAddr("192.0.2.5"), 7)}
				synctest.Wait() // the last set-up reply's buffer is given back after its send
				var holds []*vfstest.Hold
				for i, o := range parkers {
					holds = append(holds, s.faults.Hold(vfs.OpCreate))
					o.serve(o.parkChain(1, "f"+strconv.Itoa(i))...)
					o.recvOne() // the PutFH's, split off at a quarter of the pool
					if r := o.recvOne(); !r.Interim {
						t.Fatalf("park %d is answered %+v, want its interim", i, r)
					}
					// Holds pair with calls in their arrival order: park i's
					// Create takes holds[i] before the next park's is armed.
					<-holds[i].Reached()
				}
				defer func() {
					for _, h := range holds {
						h.Release()
					}
				}()
				fill.serve(echoIn(300, 9)) // its reply, unread, holds the last buffer
				synctest.Wait()
				w.serve(echoIn(200, 8))
				synctest.Wait()
				clk.Advance(30 * time.Second)
				synctest.Wait() // the request's status waits for its buffer, its deadline armed
				if released {
					holds[0].Release()
					if r := s.finalOf(2); r.Status != testproto.StatusOK {
						t.Fatalf("the released park is answered %+v, want success", r)
					}
					if r := w.recvOne(); r.ID != 200 || r.Status != testproto.StatusDelay {
						t.Errorf("the request is answered %+v, want its delay status", r)
					}
				} else {
					clk.Advance(30*time.Second - time.Nanosecond)
					synctest.Wait()
					select {
					case err := <-w.closed:
						t.Fatalf("the connection was closed with %v before 30 s", err)
					default:
					}
					clk.Advance(time.Nanosecond)
					synctest.Wait()
					select {
					case err := <-w.closed:
						if !errors.Is(err, core.ErrReplyWait) {
							t.Errorf("the connection was closed with %v, want the reply-wait error", err)
						}
					default:
						t.Fatal("the status still waits at 30 s, want its connection closed")
					}
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					if err := w.p.Wait(ctx); err != nil {
						t.Errorf("the request still runs after its connection closed: %v", err)
					}
				}
				for _, o := range parkers {
					o.p.Close()
				}
				synctest.Wait()
			})
		})
	}
}

// The parks of one address keep at most a quarter of the reply pool, on
// however many connections: one past it is answered the delay status, whether
// its own reply buffer is of the small class or larger, while one of another
// address parks, and the server's log names the address. A park that is
// answered, one its client cancels and those a close ends each make room for
// one more, an answered one before its final reply goes out (RFC 24 §3.3).
func TestAnAddressParksWithinAQuarterOfTheReplyPool(t *testing.T) {
	for _, c := range []struct {
		name, file       string
		final, cancelled core.Status // once its wait ends, and once its client cancels it
	}{
		{"a small reply", "f", testproto.StatusOK, testproto.StatusCancelled},
		// Its name, which every reply to it carries, does not fit the small buffer a park keeps.
		{"a larger one", strings.Repeat("n", 5000), testproto.StatusOverflow, testproto.StatusOverflow},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var s *served
				// What the parks' shares hold as the last reply is wrapped.
				var shares atomic.Int64
				const reply = 4 * 8 * smallCharge // eight parks an address
				logged := &syncLog{}
				s = newHeld(t, reply, adapter.Deps{Logger: slog.New(slog.NewJSONHandler(logged, nil))}, newManualClock(), func(st *core.Stages) {
					st.Security = faultyWrap{Security: st.Security, fault: func() error {
						if s != nil {
							shares.Store(core.ParkedReplies(s.sh))
						}
						return nil
					}}
				})
				same, other := s.another(peer, 7), s.another(netip.MustParseAddr("192.0.2.2"), 7)
				// park has o park a request keyed id+1 until its wait is released,
				// or wants it refused.
				park := func(o *served, id uint64, parks bool) *vfstest.Hold {
					t.Helper()
					wait := s.parkWait()
					o.serve(o.parkChain(id, c.file)...)
					rs, err := o.client.Recv()
					if err != nil || len(rs) != 2 || rs[1].Interim != parks || !parks && rs[1].Status != testproto.StatusDelay {
						t.Fatalf("park %d is answered %+v (%v), want it parked %v, or else the delay status", id, rs, err, parks)
					}
					if parks {
						<-wait.Reached() // holds pair with calls in arrival order
					} else {
						s.faults.Disarm() // a refused park makes no call that waits
					}
					return wait
				}
				first := park(s, 1, true)
				for i := range uint64(7) {
					park([]*served{same, s}[i%2], 10*i+11, true)
				}
				park(s, 81, false)
				park(same, 91, false)
				park(other, 101, true)
				var line struct{ Level, Pool, Client string }
				if lines := logged.lines(); len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &line) != nil || line.Level != "WARN" || line.Pool != "parked replies" || line.Client != peer.String() {
					t.Errorf("two refusals of %s logged %q, want one warning that names it and the parked replies", peer, lines)
				}

				first.Release()
				if r := s.finalOf(2); r.Status != c.final || shares.Load() != 8*smallCharge {
					t.Fatalf("the first park is answered %+v with %d bytes of shares held, want status %d and %d, eight other parks'", r, shares.Load(), c.final, 8*smallCharge)
				}
				park(same, 111, true)
				park(same, 121, false)

				s.serve(cancelOf(22, 7))
				if r := s.finalOf(22); r.Status != c.cancelled {
					t.Fatalf("the cancelled park is answered %+v, want status %d", r, c.cancelled)
				}
				park(same, 131, true)
				park(same, 141, false)

				s.p.Close()
				synctest.Wait()
				park(same, 151, true)
			})
		})
	}
}

// noResult is the stages' HeaderCodec saying no status carries a result, as
// an RPC reply other than an accepted SUCCESS carries none.
type noResult struct{ core.HeaderCodec }

func (noResult) HasResult(core.Status) bool { return false }

// A park answered with a status the header codec says carries no result goes
// out with the header's bytes alone: the parked row's reply, its name, is not
// encoded after them (§4.2).
func TestAParkWhoseStatusCarriesNoResultIsAnsweredItsHeaderAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newHeld(t, 1<<20, adapter.Deps{}, newManualClock(), func(st *core.Stages) {
			st.Header = noResult{st.Header}
		})
		hold := s.faults.Hold(vfs.OpCreate)
		defer hold.Release()
		s.serve(s.parkChain(1, "f")...)
		s.interimOf(2)
		hold.Release()
		if r := s.finalOf(2); r.Status != testproto.StatusOK || len(r.Body) != 0 {
			t.Errorf("the park is answered %+v, body %q; want success with no body", r, r.Body)
		}
	})
}
