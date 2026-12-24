package core_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// ledgerReplay records how many replies the pipeline stores and how many
// looked-up calls it drops, and passes each call through to the cache below
// it: which runs store and which drop is the requirement (RFC 20 §4.7), and
// the cache itself is the protocol's real one.
type ledgerReplay struct {
	core.ReplayCache
	mu     sync.Mutex
	stores int
	drops  int
}

func (l *ledgerReplay) Store(h core.Header, reply *resources.Buf) {
	l.mu.Lock()
	l.stores++
	l.mu.Unlock()
	l.ReplayCache.Store(h, reply)
}

func (l *ledgerReplay) Drop(h core.Header) {
	l.mu.Lock()
	l.drops++
	l.mu.Unlock()
	l.ReplayCache.Drop(h)
}

// counts is the ledger's counts now.
func (l *ledgerReplay) counts() (stores, drops int) {
	l.mu.Lock()

	defer l.mu.Unlock()

	return l.stores, l.drops
}

// ledgered serves messages whose cache records through l, which wraps the
// protocol's own replay stage, whose counts start after the connection's
// setup.
func ledgered(t *testing.T, l *ledgerReplay) *served {
	t.Helper()

	return newServedOn(t, 1<<20, adapter.Deps{}, func(p core.Protocol) core.Protocol {
		return edited{p, func(st *core.Stages) {
			l.ReplayCache = st.Replay
			st.Replay = l
		}}
	})
}

// A single call, each member of a chain among them, is stored only when its
// row is Cacheable and it ran: a related Create that succeeded is stored,
// its PutFH before it, whose row is not Cacheable, is dropped, and a Create
// whose handler answered ErrDelay, one the service answered with no row's
// error (the fault), and a Create refused before its handler by its row's
// checks are dropped, never stored, where one answered an error its table
// maps to a status that is no fault is stored (RFC 20 §4.7).
func TestASingleCallIsStoredOnlyWhereACacheableRowRan(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	l := &ledgerReplay{}
	s := ledgered(t, l)
	s0, d0 := l.counts()

	s.serve(testproto.Msg{
		Op: testproto.OpCreate, Version: 1, ID: 9, Session: 7, Tree: 1, Name: "z",
	})

	if r := s.read(); r.Status != testproto.StatusNoFH {
		t.Fatalf("the Create with no filehandle is answered %+v, want its row's refusal", r)
	}

	s.serve(testproto.Msg{
		Op: testproto.OpPutFH, Version: 1, ID: 8, Session: 7, Tree: 1, Handle: s.root,
	})

	if r := s.read(); r.Status != testproto.StatusOK {
		t.Fatalf("the PutFH is answered %+v", r)
	}

	if s1, d1 := l.counts(); d1-d0 != 2 || s1-s0 != 0 {
		t.Fatalf(
			"after the refusal and the PutFH: %d stored, %d dropped; want both dropped",
			s1-s0, d1-d0,
		)
	}

	s.serve(s.fhThenCreate(1, "a")...)

	okays := []core.Status{testproto.StatusOK, testproto.StatusOK}

	if st := s.statuses(); !slices.Equal(st, okays) {
		t.Fatalf("the chain's Create is answered %v", st)
	}

	if s1, d1 := l.counts(); s1-s0 != 1 || d1-d0 != 3 {
		t.Fatalf(
			"after a successful related Create: %d stored, %d dropped; want its reply alone",
			s1-s0, d1-d0,
		)
	}

	s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
	s.serve(s.fhThenCreate(3, "b")...)

	answers := []core.Status{testproto.StatusOK, testproto.StatusDelay}

	if st := s.statuses(); !slices.Equal(st, answers) {
		t.Fatalf("the delayed Create is answered %v, want the delay status", st)
	}

	s.faults.Disarm()

	if s1, d1 := l.counts(); s1-s0 != 1 || d1-d0 != 5 {
		t.Fatalf(
			"after the delayed Create: %d stored, %d dropped; want both members dropped",
			s1-s0, d1-d0,
		)
	}

	s.faults.Fail(vfs.OpCreate, vfs.ErrExist)
	s.serve(s.fhThenCreate(5, "c")...)

	cases := []core.Status{testproto.StatusOK, testproto.StatusFault}

	if st := s.statuses(); !slices.Equal(st, cases) {
		t.Fatalf("the faulted Create is answered %v, want the fault", st)
	}

	s.faults.Disarm()

	if s1, d1 := l.counts(); s1-s0 != 1 || d1-d0 != 7 {
		t.Fatalf(
			"after the faulted Create: %d stored, %d dropped; want both members dropped",
			s1-s0, d1-d0,
		)
	}

	s.faults.Fail(vfs.OpCreate, vfs.ErrIO)
	s.serve(s.fhThenCreate(7, "d")...)

	failed := []core.Status{testproto.StatusOK, testproto.StatusIO}

	if st := s.statuses(); !slices.Equal(st, failed) {
		t.Fatalf("the Create answered an I/O error is answered %v, want its row's status", st)
	}

	s.faults.Disarm()

	s1, d1 := l.counts()
	if s1-s0 != 2 {
		t.Errorf(
			"the run stored %d replies, want the successful Create's and the one answered a "+
				"mapped error that is no fault: a delay, a fault and a refusal before the "+
				"handler are never stored",
			s1-s0,
		)
	}

	if d1-d0 != 8 {
		t.Errorf(
			"the run dropped %d calls, want eight: the refusal, the lone PutFH, the PutFH "+
				"of each of the four chains, and the two Creates the delay and the fault "+
				"ended (1+1+4+2)",
			d1-d0,
		)
	}
}

// refutedReplay answers its armed error from Lookup and passes every other
// call through to the cache below it: the refusal a copy of a call still
// running meets at the replay check, injected there, since this protocol's
// cache keeps no in-progress mark of its own to refuse with.
type refutedReplay struct {
	core.ReplayCache
	mu    sync.Mutex
	armed bool
	err   error
}

func (r *refutedReplay) Lookup(ctx context.Context, h core.Header) (*resources.Buf, error) {
	r.mu.Lock()

	defer r.mu.Unlock()

	if !r.armed {
		return r.ReplayCache.Lookup(ctx, h)
	}

	r.armed = false

	return nil, r.err
}

// arm makes the next lookup answer err.
func (r *refutedReplay) arm(err error) {
	r.mu.Lock()

	defer r.mu.Unlock()

	r.armed, r.err = true, err
}

// A request the replay check refused, its lookup answered an error, ends
// clearing no mark: it made none, so its end dropping one would delete the
// mark the call it disturbed left running, which then never answers its own
// retransmissions (RFC 20 §4.7). ErrMoved stands for any lookup error the
// stages map: this protocol's cache refuses no lookup of its own, and the
// delayed copy's refusal its stages map instead would come out of a wait the
// pipeline retries under the request's own deadline.
func TestALookupRefusedByAnErrorDropsNoMark(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	synctest.Test(t, func(t *testing.T) {
		l := &ledgerReplay{}
		refuted := &refutedReplay{}
		s := newSeam(t, edited{testproto.New(adapter.Deps{}), func(st *core.Stages) {
			l.ReplayCache = st.Replay
			refuted.ReplayCache = l
			st.Replay = refuted
		}}, 1<<20)

		refuted.arm(core.ErrMoved)
		s.serve(testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: 1})

		synctest.Wait()

		if r := s.read(); r.ID != 1 || r.Status != testproto.StatusFault {
			t.Errorf("the refused lookup is answered %+v, want the fault no stages' row maps", r)
		}

		if _, drops := l.counts(); drops != 0 {
			t.Errorf("the refused lookup's end dropped %d marks, want none it did not make", drops)
		}

		s.serve(testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: 2})

		if r := s.read(); r.ID != 2 || r.Status != testproto.StatusOK {
			t.Errorf("the Echo after the refusal is answered %+v, want the connection serving", r)
		}
	})
}

// A compound's reply is stored only when a member that ran has a Cacheable
// row, whatever the members after it answered: a PutFH and a Create is
// stored, a compound whose delayed Read ends it after a Create is stored too,
// a compound whose delayed member is the Create itself is dropped, a delay
// being no final reply, a compound of members with no Cacheable row among
// them is dropped, and one refused whole at its arguments is dropped
// (RFC 20 §4.7).
func TestACompoundIsStoredWhereAMemberThatRanIsCacheable(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	l := &ledgerReplay{}
	s := ledgered(t, l)
	s0, d0 := l.counts()
	put := testproto.Msg{Op: testproto.OpPutFH, Handle: s.root}
	create := testproto.Msg{Op: testproto.OpCreate, Name: "a"}
	echo := testproto.Msg{Op: testproto.OpEcho, Payload: []byte("x")}

	s.compound(1, put, create)

	if st, rs := s.results(); st != testproto.StatusOK || len(rs) != 2 {
		t.Fatalf("the compound of a Create is answered %d with %v", st, rs)
	}

	if s1, _ := l.counts(); s1-s0 != 1 {
		t.Fatalf("the compound of a Create stored %d replies, want its one reply", s1-s0)
	}

	s.compound(2, put, echo)

	if st, _ := s.results(); st != testproto.StatusOK {
		t.Fatalf("the compound of an Echo is answered %d", st)
	}

	_, d1 := l.counts()

	if d1-d0 != 1 {
		t.Fatalf("the compound of an Echo dropped %d calls, want its one", d1-d0)
	}

	s.faults.Fail(vfs.OpRead, vfs.ErrDelay)
	s.compound(3, put,
		testproto.Msg{Op: testproto.OpCreate, Name: "b"},
		testproto.Msg{Op: testproto.OpRead, Count: 4},
	)

	if st, rs := s.results(); st != testproto.StatusDelay || len(rs) < 2 {
		t.Fatalf("the compound ended at the delayed Read with %d and %v", st, rs)
	}

	// The delayed member itself, on the row a compound stores, keeps its
	// reply out of the cache as well: a delay is nothing final, so the
	// compound ends at it dropped, and a PutFH before it ran no Cacheable
	// member the cache counts.
	s.faults.Fail(vfs.OpCreate, vfs.ErrDelay)
	s.compound(4, put, testproto.Msg{Op: testproto.OpCreate, Name: "c"})

	if st, rs := s.results(); st != testproto.StatusDelay || len(rs) != 2 {
		t.Fatalf("the compound ended at the delayed Create with %d and %v", st, rs)
	}

	s.faults.Disarm()

	if s1, d1 := l.counts(); s1-s0 != 2 || d1-d0 != 2 {
		t.Fatalf(
			"after the delayed Create: %d stored, %d dropped; want the compound dropped, "+
				"the delayed Create stored no reply",
			s1-s0,
			d1-d0,
		)
	}

	// A compound whose arguments hold a byte after its last member is refused
	// whole at its arguments: no member runs, so nothing is stored and the
	// call is dropped.
	refused := testproto.Msg{
		Op: testproto.OpCompound, Version: 1, ID: 5, Session: 7, Tree: 1,
		Members: []testproto.Msg{put}, Tag: tagOf(5),
	}
	s.serveBody(append(body(s.f, refused), 0))

	if r := s.read(); r.Status != testproto.StatusDecode {
		t.Fatalf("the compound refused whole is answered %+v, want the decode refusal", r)
	}

	s1, d1 := l.counts()

	if s1-s0 != 2 {
		t.Errorf(
			"the compounds stored %d replies, want two: the Create that ran is stored "+
				"whichever member ended the compound after it",
			s1-s0,
		)
	}

	if d1-d0 != 3 {
		t.Errorf(
			"the compounds dropped %d calls, want three: the Echo compound, "+
				"the delayed Create and the one refused whole",
			d1-d0,
		)
	}
}

// A status whose buffer the wait's bound never granted ends its request with
// the mark dropped: nothing was ever built to answer the retransmission with,
// so the mark cannot hold the call answering nothing forever. The bound's own
// close is the only end a status of a connection whose reply budget holds
// full has (RFC 20 §4.7). The select's own minute timer is what moves the
// bubble's clock while every goroutine in it blocks, so the bound's 30 s
// pass without the test sleeping them.
func TestAStatusHeldToItsBoundDropsTheMark(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	synctest.Test(t, func(t *testing.T) {
		l := &ledgerReplay{}
		s := newSeam(t, edited{testproto.New(adapter.Deps{}), func(st *core.Stages) {
			l.ReplayCache = st.Replay
			st.Replay = l
		}}, smallCharge)

		defer s.full()()

		s.serve(testproto.Msg{Op: testproto.OpTree, Version: 1, ID: 1, Session: 7})

		select {
		case err := <-s.closed:
			if !errors.Is(err, core.ErrReplyWait) {
				t.Fatalf("the status closed with %v, want the reply-wait error", err)
			}
		case <-time.After(time.Minute):
			t.Fatal("the status never closed within a minute of the bubble's time")
		}

		synctest.Wait()

		if _, drops := l.counts(); drops != 1 {
			t.Errorf(
				"the status held to its bound dropped %d marks, want the one its own lookup made",
				drops,
			)
		}
	})
}

// A status the wait's bound ends drops no mark the request did not make: a
// request whose lookup refused, so never marked, ends the same wait, and its
// own mark is nothing, while dropping would delete the mark of a call still
// running whose next copy would then run it again (RFC 20 §4.7). The mark it
// found running belongs to the refused reply the stage below answers, whose
// count the ledger keeps.
func TestAStatusHeldToItsBoundDropsNoMarkItDidNotMake(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	synctest.Test(t, func(t *testing.T) {
		l := &ledgerReplay{}
		refuted := &refutedReplay{}
		s := newSeam(t, edited{testproto.New(adapter.Deps{}), func(st *core.Stages) {
			l.ReplayCache = st.Replay
			refuted.ReplayCache = l
			st.Replay = refuted
		}}, smallCharge)

		defer s.full()()

		refuted.arm(core.ErrMoved)
		s.serve(testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: 1})

		select {
		case err := <-s.closed:
			if !errors.Is(err, core.ErrReplyWait) {
				t.Fatalf("the status closed with %v, want the reply-wait error", err)
			}
		case <-time.After(time.Minute):
			t.Fatal("the status never closed within a minute of the bubble's time")
		}

		synctest.Wait()

		if _, drops := l.counts(); drops != 0 {
			t.Errorf(
				"the refused lookup's status dropped %d marks, want none the request made",
				drops,
			)
		}
	})
}

// failingEncode is the real header codec with one encode of a reply failing
// once armed: a fault wrapper around the implementation, which everything else
// answers.
type failingEncode struct {
	core.HeaderCodec
	nth int // the encode that fails, counted from when it is set; 0 for none
}

func (f *failingEncode) Encode(h core.Header, s core.Status, out *resources.Buf) error {
	if err := f.next(); err != nil {
		return err
	}

	return f.HeaderCodec.Encode(h, s, out)
}

// next counts one encode, the header's or one of another encoder the test
// hands it, and is its fault.
func (f *failingEncode) next() error {
	if f.nth--; f.nth == 0 {
		return errNoEncode
	}

	return nil
}

// A reply whose encoding fails ends its request with the mark dropped: no
// reply was ever built to answer the retransmission with, and the mark
// holding the call would answer nothing forever (RFC 20 §4.7).
func TestAReplyThatDoesNotEncodeDropsTheMark(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	synctest.Test(t, func(t *testing.T) {
		l := &ledgerReplay{}
		enc := &failingEncode{}
		s := newSeam(t, edited{testproto.New(adapter.Deps{}), func(st *core.Stages) {
			l.ReplayCache = st.Replay
			st.Replay = l
			enc.HeaderCodec = st.Header
			st.Header = enc
		}}, 1<<20)

		enc.nth = 1

		mark := testproto.Msg{
			Op: testproto.OpEcho, Version: 1, ID: 1, Payload: []byte("x"),
		}
		s.serve(mark)
		synctest.Wait()

		if _, drops := l.counts(); drops != 1 {
			t.Errorf(
				"the reply that did not encode dropped %d marks, want the one its own lookup made",
				drops,
			)
		}
	})
}

var errNoEncode = errors.New("a reply that does not encode")

// A reply whose encoding fails drops no mark the request did not make: a
// request whose lookup refused, so never marked, ends at the same failed
// encode, and dropping would delete the mark of a call still running whose
// next copy would then run it again (RFC 20 §4.7).
func TestAReplyThatDoesNotEncodeDropsNoMarkItDidNotMake(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	synctest.Test(t, func(t *testing.T) {
		l := &ledgerReplay{}
		refuted := &refutedReplay{}
		enc := &failingEncode{}
		s := newSeam(t, edited{testproto.New(adapter.Deps{}), func(st *core.Stages) {
			l.ReplayCache = st.Replay
			refuted.ReplayCache = l
			st.Replay = refuted
			enc.HeaderCodec = st.Header
			st.Header = enc
		}}, 1<<20)

		refuted.arm(core.ErrMoved)

		enc.nth = 1

		mark := testproto.Msg{
			Op: testproto.OpEcho, Version: 1, ID: 1, Payload: []byte("x"),
		}
		s.serve(mark)
		synctest.Wait()

		if _, drops := l.counts(); drops != 0 {
			t.Errorf("the reply that did not encode dropped %d marks, want none it made", drops)
		}
	})
}

// A compound's reply may fail to encode at its header, at its head, at a
// result, or at the head rewritten with the final status. Each ends the
// compound the same way: nothing is sent, its place and its own mark are let
// go, and the connection closes with the fault. A compound held as a call
// still running would answer every retransmission of it with the
// connection's close (RFC 20 section 4.7).
func TestACompoundWhoseReplyDoesNotEncodeLetsGoOfAllItHolds(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)

	echo := testproto.Msg{Op: testproto.OpEcho}
	for _, c := range []struct {
		name    string
		members []testproto.Msg
		closes  bool // an Echo closes the connection, then answers
		nth     int  // the encode that fails: the header, the head, each result, the head again
	}{
		{"its header", []testproto.Msg{echo}, false, 1},
		{"its head", []testproto.Msg{echo}, false, 2},
		{"a member's result", []testproto.Msg{echo}, false, 3},
		{"the head rewritten", []testproto.Msg{echo}, false, 4},
		{"the result of a member that did not decode", []testproto.Msg{{Op: testproto.OpEcho, Payload: badPayload}}, false, 3},
		{"the result of a member the close kept from running", []testproto.Msg{echo, echo}, true, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					s    *served
					flow core.FlowControl
				)

				l, enc := &ledgerReplay{}, &failingEncode{}
				s = newServedOn(t, 1<<20, adapter.Deps{}, func(p core.Protocol) core.Protocol {
					return edited{retable(p, func(op *core.Op, member bool) {
						dec := op.Decode

						switch {
						case op.Members != nil:
							op.Decode = func(b []byte, v core.Version) (core.Invocation, int, error) {
								inv, n, err := dec(b, v)
								head := inv.EncodeHead
								inv.EncodeHead = func(out *resources.Buf, status core.Status, count int, v core.Version) error {
									if err := enc.next(); err != nil {
										return err
									}

									return head(out, status, count, v)
								}

								return inv, n, err
							}
							result := op.Members.EncodeResult
							op.Members.EncodeResult = func(out *resources.Buf, code uint32, status core.Status, v core.Version) error {
								if err := enc.next(); err != nil {
									return err
								}

								return result(out, code, status, v)
							}
						case member && op.Code == testproto.OpEcho:
							dec = malformed(dec)
							op.Decode = func(b []byte, v core.Version) (core.Invocation, int, error) {
								inv, n, err := dec(b, v)
								if c.closes {
									inv.Call = func(context.Context, *core.Request) error {
										s.p.Close()

										return nil
									}
								}

								return inv, n, err
							}
						}
					}), func(st *core.Stages) {
						l.ReplayCache, st.Replay = st.Replay, l
						enc.HeaderCodec, st.Header = st.Header, enc
						flow = st.Flow
					}}
				})

				_, before := l.counts()
				enc.nth = c.nth
				s.compound(1, c.members...)

				if err := s.closeErr(t); !strings.Contains(err.Error(), errNoEncode.Error()) {
					t.Errorf("the connection closed with %v, want the encode's fault", err)
				}

				if _, drops := l.counts(); drops-before != 1 {
					t.Errorf("the compound dropped %d marks, want the one its own lookup made", drops-before)
				}

				if n, _ := flow.InFlight(); n != 0 {
					t.Errorf("%d requests still hold their place, want none", n)
				}

				if !s.sentNothing() {
					t.Error("a compound that did not encode was answered")
				}
			})
		})
	}
}

// wrapCount is a Security declared in the test that counts the replies
// wrapped to be sent.
type wrapCount struct {
	core.Security
	n *atomic.Int32
}

func (w wrapCount) Wrap(h core.Header, reply *resources.Buf) error {
	w.n.Add(1)

	return w.Security.Wrap(h, reply)
}

// placeCount is a FlowControl declared in the test that counts the places
// admitted and not yet released.
type placeCount struct {
	core.FlowControl
	held *atomic.Int32
}

func (f placeCount) Admit(ctx context.Context, h core.Header) (func(), error) {
	release, err := f.FlowControl.Admit(ctx, h)
	if err != nil {
		return release, err
	}

	f.held.Add(1)

	return func() {
		f.held.Add(-1)
		release()
	}, nil
}

// closingEcho is a Router declared in the test that makes the Echo row
// Cacheable and closes the connection once its handler answered, which then
// returns end in place of its own nil.
type closingEcho struct {
	core.Router
	closeConn func()
	end       error
	once      sync.Once
}

func (r *closingEcho) Route(
	h core.Header, prev *core.Request,
) (*core.OpTable, *core.Request, error) {
	tb, req, err := r.Router.Route(h, prev)
	if err == nil {
		r.once.Do(func() {
			op := tb.Ops[testproto.OpEcho]
			op.Cacheable = true
			decode := op.Decode
			op.Decode = func(body []byte, v core.Version) (core.Invocation, int, error) {
				inv, n, err := decode(body, v)
				if err == nil {
					call := inv.Call
					inv.Call = func(ctx context.Context, req *core.Request) error {
						if err := call(ctx, req); err != nil {
							return err
						}

						r.closeConn()

						return r.end
					}
				}

				return inv, n, err
			}
		})
	}

	return tb, req, err
}

// A request alone on a Cacheable row whose handler answered as its connection
// closed keeps its reply for the retransmission, wraps nothing to send and
// sends no byte, its span ended unsent. One whose error answers nothing has no
// reply to keep, and is dropped with no interim made in its place, though
// version 2's table holds. Both release their flow place, which on a session
// outliving the connection is its slot (RFC 20 §6.5, §4.7).
func TestARequestAloneThatAnsweredAsTheCloseCameIsKeptUnsent(t *testing.T) {
	for _, c := range []struct {
		name          string
		end           error
		stores, drops int
	}{
		{"its own result", nil, 1, 0},
		{"an error that answers nothing", core.ErrDraining, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			budgets := &resources.Budgets{
				Receive: resources.NewWaitBudget("receive", 64<<20),
				Reply:   resources.NewWaitBudget("reply", 1<<20),
			}
			adaptertest.CheckLeaks(t, budgets)
			synctest.Test(t, func(t *testing.T) {
				spans := tracetest.NewSpanRecorder()
				tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).
					Tracer("test")
				l := &ledgerReplay{}
				wraps := &atomic.Int32{}
				places := &atomic.Int32{}
				deps := adapter.Deps{
					Budgets:     budgets,
					Tracer:      tracer,
					SampleRatio: 1,
				}

				var s *seam

				proto := edited{testproto.New(deps), func(st *core.Stages) {
					l.ReplayCache = st.Replay
					st.Replay = l
					st.Security = wrapCount{st.Security, wraps}
					st.Flow = placeCount{st.Flow, places}
					st.Router = &closingEcho{
						Router: st.Router,
						closeConn: func() {
							s.p.Close()
						},
						end: c.end,
					}
				}}
				s = newSeamWith(t, proto, 0, deps)

				s.serve(testproto.Msg{
					Op:      testproto.OpEcho,
					Version: 2,
					ID:      5,
					Credits: 1,
					Payload: []byte("a"),
				})
				synctest.Wait()

				if stores, drops := l.counts(); stores != c.stores || drops != c.drops {
					t.Errorf("%d stored and %d dropped, want %d and %d",
						stores, drops, c.stores, c.drops)
				}

				if n := places.Load(); n != 0 {
					t.Errorf("%d flow places still held, want none", n)
				}

				if n := wraps.Load(); n != 0 {
					t.Errorf("%d replies wrapped to send after the close, want none", n)
				}

				ended := false

				for _, sd := range spans.Ended() {
					if sd.Name() != "adapter."+testproto.Name+".Echo" {
						continue
					}

					ended = true

					for _, kv := range sd.Attributes() {
						if kv.Key == "reply_bytes" || kv.Key == "status" {
							t.Errorf("the span ended with %s %s, want it unsent",
								kv.Key, kv.Value.String())
						}
					}
				}

				if !ended {
					t.Error("the Echo's span did not end")
				}

				if !s.sentNothing() {
					t.Error("the closed connection was answered")
				}
			})
		})
	}
}
