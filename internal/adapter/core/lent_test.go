package core_test

import (
	"bytes"
	"context"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// lentMark begins the body of a reply a lender lends; every other body is
// copied in, as testproto's encoders do.
const lentMark = "lent"

// lender has testproto's encoders lend their marked bodies, extra zero bytes
// after them, as a READ's encoder lends its data: each from a pooled buffer
// whose first reference is given back once the reply has attached it. held is
// what those buffers still reserve.
type lender struct {
	pool  *resources.BufPool
	held  *resources.WaitBudget
	extra int
	fail  int64 // the lend after which Encode fails with errEncode, counted from 1; 0 for none
	lends atomic.Int64
}

func newLender(extra int) *lender {
	held := resources.NewWaitBudget("lent", 64<<20)
	return &lender{pool: resources.NewBufPool(held), held: held, extra: extra}
}

func (l *lender) lend(inv core.Invocation) core.Invocation {
	enc, bound := inv.Encode, inv.Bound
	inv.Encode = func(out *resources.Buf, v core.Version) error {
		body := resources.Buf{B: make([]byte, 0, cap(out.B)-len(out.B))}
		if err := enc(&body, v); err != nil {
			return err
		}
		if !bytes.HasPrefix(body.B, []byte(lentMark)) {
			out.B = append(out.B, body.B...)
			return nil
		}
		seg, ok := l.pool.TryGet(netip.Addr{}, len(body.B)+l.extra)
		if !ok {
			panic("the lender's budget is full")
		}
		seg.B = append(append(seg.B, body.B...), make([]byte, l.extra)...)
		out.Attach(seg)
		seg.Release()
		if l.lends.Add(1) == l.fail {
			return errEncode
		}
		return nil
	}
	inv.Bound = func(r *core.Request, room int) (int, error) {
		n, err := bound(r, room)
		return n + l.extra, err
	}
	return inv
}

// empty fails the test unless every lent buffer went back.
func (l *lender) empty(t *testing.T) {
	t.Helper()
	if n := l.held.Reserved(); n != 0 {
		t.Errorf("the lent buffers still hold %d bytes once their replies are done, want 0", n)
	}
}

// echo1 is a version 1 Echo of payload.
func echo1(id uint64, payload string) testproto.Msg {
	return testproto.Msg{Op: testproto.OpEcho, Version: 1, ID: id, Payload: []byte(payload)}
}

// body is the next record's bytes, unread by the client.
func (s *seam) body() []byte {
	s.t.Helper()
	hdr := make([]byte, s.f.HeaderLen())
	if _, err := io.ReadFull(s.peer, hdr); err != nil {
		s.t.Fatal(err)
	}
	n, _, err := s.f.BodyLen(hdr)
	if err != nil {
		s.t.Fatal(err)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(s.peer, b); err != nil {
		s.t.Fatal(err)
	}
	return b
}

// A chain of three whose middle reply lends its body goes out as the same
// record, byte for byte, as when the body is copied in, and the lent buffer
// goes back.
func TestAChainsRecordHoldsALentBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLender(0)
		var records [2][]byte
		for i, p := range []core.Protocol{testproto.New(adapter.Deps{}).Bare(), wrapRows(testproto.New(adapter.Deps{}).Bare(), l.lend)} {
			s := newSeam(t, p, 1<<20)
			s.serve(echo1(1, "first"), echo1(2, lentMark+" bytes"), echo1(3, "last"))
			records[i] = s.body()
			s.finish()
		}
		if !bytes.Equal(records[1], records[0]) {
			t.Errorf("the record of the lent body is\n  %x\nwant the copied one's\n  %x", records[1], records[0])
		}
		l.empty(t)
	})
}

// Two replies whose lent bodies are each under the record cap and together
// past it, on a pool whose quarter is far above both, go out in two records,
// counted record.
func TestLentBodiesSplitAChainAtTheRecordCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit, _ := testproto.New(adapter.Deps{}).Framer().MaxRecord()
		l, m := newLender(limit*5/8), metrics.New("v", "c")
		d := adapter.Deps{Metrics: m}
		s := newSeamWith(t, wrapRows(testproto.New(d).Bare(), l.lend), 64<<20, d)
		s.serve(echo1(1, lentMark), echo1(2, lentMark))
		want := len(lentMark) + l.extra
		for id := uint64(1); id <= 2; id++ {
			if r := s.read(); r.ID != id || len(r.Body) != want {
				t.Errorf("record %d holds reply %d of %d bytes, want reply %d alone, of %d", id, r.ID, len(r.Body), id, want)
			}
		}
		got, _ := scrape(t, m)
		if k := "adapter_chain_splits_total{protocol=" + testproto.Name + ",reason=record}"; got[k] != 1 {
			t.Errorf("%s = %v, want 1", k, got[k])
		}
		s.finish()
		l.empty(t)
	})
}

// A lone reply's, a chain's member's and a parked reply's span counts the
// bytes it sent, its lent body among them.
func TestASpanCountsALentBody(t *testing.T) {
	const body = lentMark + " bytes"
	want := strconv.Itoa(headerLen + len(body))
	tracing := func() (*tracetest.SpanRecorder, adapter.Deps) {
		spans := tracetest.NewSpanRecorder()
		return spans, adapter.Deps{Tracer: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test"), SampleRatio: 1}
	}
	for _, c := range []struct {
		name string
		msgs []testproto.Msg
	}{
		{"alone", []testproto.Msg{echo1(1, body)}},
		{"chained", []testproto.Msg{echo1(1, body), echo1(2, body)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLender(0)
				spans, d := tracing()
				s := newSeamWith(t, wrapRows(testproto.New(d).Bare(), l.lend), 1<<20, d)
				s.serve(c.msgs...)
				if b := s.body(); len(b) != len(c.msgs)*(headerLen+len(body)) {
					t.Fatalf("the record is %d bytes, want %d replies of %s", len(b), len(c.msgs), want)
				}
				s.finish()
				ended := spans.Ended()
				if len(ended) != len(c.msgs) {
					t.Fatalf("%d spans ended for %d requests", len(ended), len(c.msgs))
				}
				for _, sd := range ended {
					if got := spanAttrs(sd)["reply_bytes"]; got != want {
						t.Errorf("reply_bytes = %q, want the %s sent", got, want)
					}
				}
				l.empty(t)
			})
		})
	}
	t.Run("parked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			spans, d := tracing()
			s, l := newLentPark(t, 0, d)
			if r := s.parkedReply(body); r.Status != testproto.StatusOK || string(r.Body) != body {
				t.Fatalf("the park is answered %d with %q, want its name", r.Status, r.Body)
			}
			s.finish()
			if got := spanAttrs(requestSpan(t, spans, "Park"))["reply_bytes"]; got != want {
				t.Errorf("reply_bytes = %q, want the %s sent", got, want)
			}
			l.empty(t)
		})
	})
}

// newLentPark is newHeld over a lender of extra bytes.
func newLentPark(t *testing.T, extra int, d adapter.Deps) (*served, *lender) {
	l := newLender(extra)
	s := newChainedOn(t, 1<<20, d, func(p core.Protocol) core.Protocol {
		return wrapRows(p, l.lend)
	})
	synctest.Wait()
	core.SetClock(s.sh, newManualClock())
	return s, l
}

// parkedReply parks a request of name, completes it and is its final reply.
func (s *served) parkedReply(name string) testproto.Reply {
	s.t.Helper()
	wait := s.parkWait()
	defer wait.Release()
	s.serve(s.parkChain(1, name)...)
	s.interimOf(2)
	wait.Release()
	return s.finalOf(2)
}

// A parked reply that lent its body and is refused, since the body does not
// fit the small buffer the park kept or its encoder fails after lending it, is
// answered the fault status alone, none of the refused reply's bytes before
// it, and the lent buffer goes back.
func TestAParkedReplyRefusedAfterItLentIsAnsweredTheFault(t *testing.T) {
	for _, c := range []struct {
		name  string
		extra int
		fail  int64
	}{{"outgrown", smallCharge, 0}, {"an encoder's error", 0, 1}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, l := newLentPark(t, c.extra, adapter.Deps{})
				l.fail = c.fail
				if r := s.parkedReply(lentMark); r.Status != testproto.StatusFault || len(r.Body) != 0 {
					t.Errorf("the park is answered %d with %d bytes, want the fault status alone", r.Status, len(r.Body))
				}
				s.finish()
				l.empty(t)
			})
		})
	}
}

// On a reply pool with no room and requests of another connection waiting on
// it, two parked replies of one connection that their lent bodies outgrow are
// each answered the fault status at once, in the buffer each kept: neither
// gives that buffer up and waits for another behind those requests.
func TestOutgrownParksWaitForNoBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 1 << 20
		s, l := newLentPark(t, smallCharge, adapter.Deps{})
		o := s.another(netip.MustParseAddr("192.0.2.2"), 8)
		var waits []*vfstest.Hold
		for i := range uint64(2) {
			wait := s.parkWait()
			defer wait.Release()
			waits = append(waits, wait)
			s.serve(s.parkChain(10*i+1, lentMark)...)
			s.interimOf(10*i + 2)
			<-wait.Reached() // holds pair with calls in arrival order
		}
		if n := s.budgets.Reply.Reserved(); n != 2*smallCharge {
			t.Fatalf("two parks hold %d reply bytes, want a small buffer each, %d", n, 2*smallCharge)
		}
		full, err := s.budgets.Reply.Reserve(context.Background(), peer, budget-2*smallCharge)
		if err != nil {
			t.Fatal(err)
		}
		defer full.Release()
		for id := range uint64(3) {
			o.serve(echoIn(100+id, 8)) // waits on the full pool, ahead of any later wait
		}
		synctest.Wait()
		for _, w := range waits {
			w.Release()
		}
		start := time.Now()
		for range waits {
			rs, err := s.client.Recv()
			if err != nil || len(rs) != 1 || rs[0].Interim || rs[0].Status != testproto.StatusFault || len(rs[0].Body) != 0 {
				t.Fatalf("an outgrown park is answered %+v (%v), want the fault status alone", rs, err)
			}
		}
		if waited := time.Since(start); waited != 0 {
			t.Errorf("the statuses took %v on the clock, want none", waited)
		}
		l.empty(t)
	})
}

// lentCopies is the stages' ReplayCache, its hits' copies lending all past
// their header.
type lentCopies struct{ core.ReplayCache }

func (c lentCopies) Lookup(ctx context.Context, h core.Header) (*resources.Buf, error) {
	reply, err := c.ReplayCache.Lookup(ctx, h)
	if reply != nil {
		body := bytes.Clone(reply.B[headerLen:])
		reply.B = reply.B[:headerLen]
		reply.Attach(&resources.Buf{B: body})
	}
	return reply, err
}

// A chain's replay hit whose copy lends its body goes out whole in the
// chain's record, as it was answered the first time.
func TestAChainsHitHoldsALentBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		grow := func(p core.Protocol) core.Protocol { // a Create, the row the cache keeps, has no body of its own
			return edited{wrapRows(p, func(inv core.Invocation) core.Invocation {
				enc := inv.Encode
				inv.Encode = func(out *resources.Buf, v core.Version) error {
					err := enc(out, v)
					out.B = append(out.B, lentMark...)
					return err
				}
				return inv
			}), func(st *core.Stages) { st.Replay = lentCopies{st.Replay} }}
		}
		s := newChainedOn(t, 1<<20, adapter.Deps{Budgets: serverBudgets(1 << 20)}, grow)
		for i, what := range []string{"first", "replayed"} {
			s.serve(sequenced(s, 150)...)
			rs, err := s.client.Recv()
			if err != nil || len(rs) != 2 || rs[1].ID != 151 || string(rs[1].Body) != lentMark {
				t.Errorf("the %s chain is answered %+v, %v; want the Create's body %q", what, rs, err, lentMark)
			}
			if s.creates() != 1 {
				t.Errorf("after send %d the Create ran %d times, want once", i+1, s.creates())
			}
		}
	})
}

// A reply that lent its body and is never sent gives the buffer back, once:
// one whose encoder fails after lending, one held before such a one in its
// chain, and one whose record does not wrap, alone and in a chain.
func TestALentBodyGoesBackWithAnUnsentReply(t *testing.T) {
	alone := []testproto.Msg{echo1(1, lentMark)}
	chained := []testproto.Msg{echo1(1, lentMark), echo1(2, lentMark)}
	for _, c := range []struct {
		name string
		fail int64
		msgs []testproto.Msg
		want string
	}{
		{"an encoder's error alone", 1, alone, errEncode.Error()},
		{"an encoder's error after a held reply", 2, chained, errEncode.Error()},
		{"a wrap's error alone", 0, alone, errWrap.Error()},
		{"a wrap's error in a chain", 0, chained, errWrap.Error()},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLender(0)
				l.fail = c.fail
				fw := &failsWrap{}
				fw.armed.Store(true)
				s := newSeam(t, edited{wrapRows(testproto.New(adapter.Deps{}), l.lend), func(st *core.Stages) {
					fw.Security = st.Security
					st.Security = fw
				}}, 1<<20)
				s.serve(c.msgs...)
				if err := s.closeErr(t); err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("the connection closed with %v, want %q", err, c.want)
				}
				s.finish()
				l.empty(t)
			})
		})
	}
}

// A parked reply whose encoder writes past the small buffer the park kept, with
// no error, is answered the fault status alone.
func TestAParkWrittenPastItsBufferIsAnsweredTheFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newChainedOn(t, 1<<20, adapter.Deps{}, func(p core.Protocol) core.Protocol {
			return wrapRows(p, func(inv core.Invocation) core.Invocation {
				enc := inv.Encode
				inv.Encode = func(out *resources.Buf, v core.Version) error {
					err := enc(out, v)
					if string(out.B[headerLen:]) == "f" { // the Park's name
						out.B = append(out.B, make([]byte, smallCharge)...)
					}
					return err
				}
				return inv
			})
		})
		synctest.Wait()
		core.SetClock(s.sh, newManualClock())
		if r := s.parkedReply("f"); r.Status != testproto.StatusFault || len(r.Body) != 0 {
			t.Errorf("the park is answered %d with %d bytes, want the fault status alone", r.Status, len(r.Body))
		}
	})
}
