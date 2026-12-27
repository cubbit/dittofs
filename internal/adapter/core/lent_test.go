package core_test

import (
	"bytes"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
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
	err   error // what Encode answers once it has lent, nil for success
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
		return l.err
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

// joinsParts is the stages' Security, its Wrap making a reply one part first,
// as a stage that seals does (RFC 20 section 5.5).
type joinsParts struct{ core.Security }

func (j joinsParts) Wrap(h core.Header, reply *resources.Buf) error {
	if !reply.Join() {
		panic("a reply with no room for its own lent bytes")
	}
	return j.Security.Wrap(h, reply)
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
		return edited{wrapRows(p, l.lend), func(st *core.Stages) { st.Security = joinsParts{st.Security} }}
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

// A parked reply whose lent body does not fit the small buffer's charge it
// kept is answered the fault status alone, none of the refused reply's bytes
// before it, and the lent buffer goes back.
func TestAParkedReplyOutgrownByItsLentBodyIsAnsweredTheFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, l := newLentPark(t, smallCharge, adapter.Deps{})
		if r := s.parkedReply(lentMark); r.Status != testproto.StatusFault || len(r.Body) != 0 {
			t.Errorf("the park is answered %d with %d bytes, want the fault status alone", r.Status, len(r.Body))
		}
		s.finish()
		l.empty(t)
	})
}

// A reply that lent its body and is never sent gives the buffer back, once:
// one whose encoder fails after lending, and one whose record does not wrap,
// alone and in a chain.
func TestALentBodyGoesBackWithAnUnsentReply(t *testing.T) {
	alone := []testproto.Msg{echo1(1, lentMark)}
	chained := []testproto.Msg{echo1(1, lentMark), echo1(2, lentMark)}
	for _, c := range []struct {
		name      string
		encodeErr error
		msgs      []testproto.Msg
		want      string
	}{
		{"an encoder's error alone", errEncode, alone, errEncode.Error()},
		{"an encoder's error in a chain", errEncode, chained, errEncode.Error()},
		{"a wrap's error alone", nil, alone, errWrap.Error()},
		{"a wrap's error in a chain", nil, chained, errWrap.Error()},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLender(0)
				l.err = c.encodeErr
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
