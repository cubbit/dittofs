package protocol

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// sink keeps the log records a handler is given, for a test to read back.
type sink struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (s *sink) Enabled(context.Context, slog.Level) bool { return true }

func (s *sink) Handle(_ context.Context, r slog.Record) error {
	s.mu.Lock()

	defer s.mu.Unlock()

	s.recs = append(s.recs, r)

	return nil
}

func (s *sink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *sink) WithGroup(string) slog.Handler      { return s }

// only is the sink's one record, with a fatal when it holds any other count.
func (s *sink) only(t *testing.T) slog.Record {
	t.Helper()

	s.mu.Lock()

	defer s.mu.Unlock()

	if len(s.recs) != 1 {
		t.Fatalf("the drop wrote %d records, want 1", len(s.recs))
	}

	return s.recs[0]
}

// attrs is r's attributes as text, so a test can name what it expects and
// nothing else.
func attrs(r slog.Record) map[string]string {
	m := map[string]string{}

	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.String()

		return true
	})

	return m
}

// backReply is the record a client answers the call under xid with: its
// CB_SEQUENCE result names session, slot and seq (RFC 8881 section 20.9.2).
func backReply(t *testing.T, xid uint32, session [16]byte, slot, seq uint32) []byte {
	t.Helper()

	res := cb.CompoundRes{Res: []cb.Resop{{
		Op: cb.OpSequence,
		Sequence: cb.SequenceRes{Ok: cb.SequenceResOk{
			SessionID: session, SlotID: slot, SequenceID: seq,
		}},
	}}}

	var buf resources.Buf
	if err := res.EncodeWire(cb.Vers, &buf); err != nil {
		t.Fatalf("encoding the reply's CB_SEQUENCE result: %v", err)
	}

	return append(wire.AppendAccepted(nil, xid, wire.AcceptSuccess), buf.B...)
}

// newOutstanding is a stage with one call outstanding on a bound channel: the
// call's XID, drawn from the connection's allocator, and the channel it is on.
func newOutstanding(t *testing.T, log *slog.Logger) (*stage, *BackChannel, uint32) {
	t.Helper()

	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	conn, w := &core.Conn{}, new(Bound)

	if b.Bind(conn, w) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	if err := b.Send(context.Background(), []cb.Argop{{Op: cb.OpRecall}}); err != nil {
		t.Fatalf("Send answered %v, want the call outstanding", err)
	}

	if b.tab[0].call == nil {
		t.Fatal("the call is not held on its slot")
	}

	return &stage{bound: w, conn: conn, log: log}, b, b.tab[0].call.xid
}

// A back channel reply the channel drops is logged at Debug with the session
// and the XID, and the connection's address is never among its attributes:
// a reply naming another session, another slot or another sequence ID, or a
// call the channel no longer holds (RFC 25 section 5.4).
func TestADroppedBackChannelReplyLogsTheSessionAndXID(t *testing.T) {
	next := [16]byte{9}

	for _, c := range []struct {
		name string
		// reply names what the client answers with, given the channel's own
		// session, slot and sequence ID.
		reply func(ch *BackChannel, xid uint32) []byte
	}{
		{"another session", func(ch *BackChannel, xid uint32) []byte {
			return backReply(t, xid, next, 0, ch.tab[0].seq)
		}},
		{"another slot", func(ch *BackChannel, xid uint32) []byte {
			return backReply(t, xid, ch.ID, 1, ch.tab[0].seq)
		}},
		{"another sequence ID", func(ch *BackChannel, xid uint32) []byte {
			return backReply(t, xid, ch.ID, 0, ch.tab[0].seq+1)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := new(sink)
			stg, ch, xid := newOutstanding(t, slog.New(out))

			if _, _, err := stg.Route(headOf(c.reply(ch, xid)), nil); err != errNotCall {
				t.Fatalf("Route answered %v, want the reply dropped as not a call", err)
			}

			rec := out.only(t)
			if rec.Level != slog.LevelDebug {
				t.Errorf("the drop is at %v, want Debug", rec.Level)
			}

			if got, want := attrs(rec), map[string]string{
				"session": fmt.Sprintf("%x", ch.ID),
				"xid":     fmt.Sprint(xid),
			}; len(got) != len(want) || got["session"] != want["session"] || got["xid"] != want["xid"] {
				t.Errorf("the drop's attributes are %v, want %v and no address", got, want)
			}
		})
	}

	t.Run("a call no longer outstanding", func(t *testing.T) {
		out := new(sink)
		b, w := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{}), new(Bound)
		const xid = 42
		// The XID is the connection's, but the channel holds no call under
		// it: a reply that names it names no outstanding call.
		w.assume(xid, b)

		if _, _, err := (&stage{bound: w, log: slog.New(out)}).Route(headOf(backReply(t, xid, b.ID, 0, 1)), nil); err != errNotCall {
			t.Fatalf("Route answered %v, want the reply dropped as not a call", err)
		}

		rec := out.only(t)
		if got, want := attrs(rec), map[string]string{"session": fmt.Sprintf("%x", b.ID), "xid": fmt.Sprint(xid)}; len(got) != len(want) || got["session"] != want["session"] || got["xid"] != want["xid"] {
			t.Errorf("the drop's attributes are %v, want %v and no address", got, want)
		}
	})
}

// A reply under a XID no channel of the connection issued names no session:
// it is logged at Debug with the XID alone, and no address.
func TestABackChannelReplyNamingNoChannelLogsTheXID(t *testing.T) {
	out := new(sink)
	const xid = 7

	if _, _, err := (&stage{bound: new(Bound), log: slog.New(out)}).Route(headOf(backReply(t, xid, [16]byte{9}, 0, 1)), nil); err != errNotCall {
		t.Fatalf("Route answered %v, want the reply dropped as not a call", err)
	}

	rec := out.only(t)
	if rec.Level != slog.LevelDebug {
		t.Errorf("the drop is at %v, want Debug", rec.Level)
	}

	if got, want := attrs(rec), map[string]string{"xid": fmt.Sprint(xid)}; len(got) != len(want) || got["xid"] != want["xid"] {
		t.Errorf("the drop's attributes are %v, want %v and no address", got, want)
	}
}

// A protocol built without a logger discards: its drops are written nowhere
// and none panics.
func TestAProtocolWithoutALoggerDiscards(t *testing.T) {
	p := New(Tables{}, nil, nil, &fakeClock{})
	if p.log == nil {
		t.Fatal("the protocol built no logger, want one that discards")
	}

	stg, _, xid := newOutstanding(t, p.log)
	if _, _, err := stg.Route(headOf(backReply(t, xid, [16]byte{9}, 0, 1)), nil); err != errNotCall {
		t.Fatalf("Route answered %v, want the reply dropped as not a call", err)
	}
}
