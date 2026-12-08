package core_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/testproto"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
)

// failMarker is the size of the failure body these tests give Echo: a member
// whose arguments did not decode still writes a body beside its result head.
const failMarker = 4

// badPayload is the Echo payload whose member fails to decode.
var badPayload = []byte("bad")

// malformed is a Decode that refuses the member whose payload is badPayload,
// leaving every other member to the row's own Decode.
func malformed(dec func([]byte, core.Version) (core.Invocation, int, error)) func([]byte, core.Version) (core.Invocation, int, error) {
	return func(b []byte, v core.Version) (core.Invocation, int, error) {
		if len(b) >= 8 {
			n := int(binary.BigEndian.Uint32(b))
			if n >= 4 && n <= len(b)-4 && bytes.HasSuffix(b[4:4+n], badPayload) {
				return core.Invocation{}, 0, errors.New("malformed")
			}
		}
		return dec(b, v)
	}
}

// failBody is a failure body of failMarker bytes: testproto's result head holds
// the body's length word, which nothing but the member's Encode sets, so it is
// set here as a member's encoder sets it.
func failBody(out *resources.Buf, _ core.Version) error {
	at := len(out.B)
	out.B = append(out.B, make([]byte, failMarker)...)
	binary.BigEndian.PutUint32(out.B[at-4:], failMarker)
	return nil
}

// failingEcho is p with the Echo row's failure body declared and, for the test
// of the record cap, a member whose payload is badPayload refused as malformed:
// a protocol declared in the test, not a double.
func failingEcho() func(core.Protocol) core.Protocol {
	return func(p core.Protocol) core.Protocol {
		return retable(p, func(op *core.Op, member bool) {
			if !member || op.Code != testproto.OpEcho {
				return
			}
			op.Decode = malformed(op.Decode)
			op.Fail = failBody
			op.FailBound = func(core.Version) int { return failMarker }
		})
	}
}

// A member that does not decode is answered its result head and its row's
// failure body, both reserved before any member runs. A compound whose members'
// bounds fill the record cap exactly leaves no room for the body, so it is
// refused whole and its members do not run: the body is counted in the cap,
// never written past what the reply reserved (RFC 20 §4.3, §4.7).
func TestAFailureBodyCountsAgainstTheRecordCap(t *testing.T) {
	s := newServedOn(t, 64<<20, adapter.Deps{}, failingEcho())
	record, _ := testproto.New(adapter.Deps{}).Framer().MaxRecord()
	// The reply before the malformed member's body: ReplyLen's header and
	// compound head, four result heads (the PutFH's, the Echo's, the Create's
	// and the malformed Echo's), and the filling Echo's bound, its payload.
	payload := record - headerLen - compoundHead - 4*resultHead
	s.compound(1,
		testproto.Msg{Op: testproto.OpPutFH, Handle: s.root},
		testproto.Msg{Op: testproto.OpEcho, Payload: make([]byte, payload)},
		testproto.Msg{Op: testproto.OpCreate, Name: "a"},
		testproto.Msg{Op: testproto.OpEcho, Payload: badPayload},
	)

	r := s.read()
	if r.Status != testproto.StatusReplyTooBig {
		t.Fatalf("status %d, want the too-big status", r.Status)
	}
	if n := s.creates(); n != 0 {
		t.Errorf("the compound made %d files, want none: its reply, the failure body counted, is past the cap before any member runs", n)
	}
}

// closeAtEcho is a Router that, on its first Route, gives the Echo row a call
// that closes the connection and answers, and the failure body the test
// counts: a protocol declared in the test, not a double.
type closeAtEcho struct {
	core.Router
	close func()
	once  sync.Once
}

func (r *closeAtEcho) Route(h core.Header, prev *core.Request) (*core.OpTable, *core.Request, error) {
	tb, req, err := r.Router.Route(h, prev)
	if err == nil {
		r.once.Do(func() {
			m := tb.Ops[testproto.OpCompound].Members.Ops[testproto.OpEcho]
			dec := m.Decode
			m.Decode = func(body []byte, v core.Version) (core.Invocation, int, error) {
				inv, n, err := dec(body, v)
				if err == nil {
					inv.Call = func(context.Context, *core.Request) error {
						r.close()
						return nil
					}
				}
				return inv, n, err
			}
			m.Fail = failBody
			m.FailBound = func(core.Version) int { return failMarker }
		})
	}
	return tb, req, err
}

// A member that never runs because the close cancelled the compound after one
// answered is still given a result, the table's delay for it, and that result
// carries its row's failure body: the reply kept for the cancelled compound is
// whole, with the body the member would have written (RFC 20 §6.5, §4.7).
func TestACutMembersFailureBodyIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s *served

		o := &orderedReplay{}
		s = newServedOn(t, 1<<20, adapter.Deps{}, func(p core.Protocol) core.Protocol {
			return edited{p, func(st *core.Stages) {
				flow := &countedFlow{FlowControl: core.NewCapped(), held: map[core.Header]bool{}}
				o.flow, st.Flow = flow, flow
				o.ReplayCache = st.Replay
				st.Replay = o
				st.Router = &closeAtEcho{Router: st.Router, close: func() { s.p.Close() }}
			}}
		})

		s.compound(1,
			testproto.Msg{Op: testproto.OpPutFH, Handle: s.root},
			testproto.Msg{Op: testproto.OpCreate, Name: "cut"},
			testproto.Msg{Op: testproto.OpEcho},
			testproto.Msg{Op: testproto.OpEcho, Payload: make([]byte, failMarker)},
		)

		if !s.sentNothing() {
			t.Fatal("a reply was sent on the connection the close cancelled")
		}
		if n := o.stored.Load(); n != 1 {
			t.Fatalf("%d replies stored, want the close-cancelled compound's", n)
		}
		if n := s.creates(); n != 1 {
			t.Errorf("the compound made %d files, want the one Create that ran", n)
		}

		_, rs, err := testproto.Results(o.last[headerLen:])
		if err != nil || len(rs) != 4 {
			t.Fatalf("the kept reply has %d results (%v), want four", len(rs), err)
		}
		if rs[3].Status != testproto.StatusDelay {
			t.Errorf("the member that never ran is kept as status %d, want the delay %d", rs[3].Status, testproto.StatusDelay)
		}
		if !bytes.Equal(rs[3].Body, make([]byte, failMarker)) {
			t.Errorf("the member that never ran is kept with a %d-byte failure body, want %d bytes", len(rs[3].Body), failMarker)
		}
	})
}
