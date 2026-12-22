package protocol

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

const (
	retiredMsg   = "nfs: retired a back channel slot past its deadline"
	unhandledMsg = "nfs: back channel reply with an unhandled status"
	refusedMsg   = "nfs: retired a back channel slot the client refused"
	expiredMsg   = "nfs: dropped back channel calls past their deadline"
)

// written is how many records s holds.
func written(s *sink) int {
	s.mu.Lock()

	defer s.mu.Unlock()

	return len(s.recs)
}

// wantRecord fails t unless r is a Debug record with msg and attributes want.
func wantRecord(t *testing.T, r slog.Record, msg string, want map[string]string) {
	t.Helper()

	if r.Level != slog.LevelDebug || r.Message != msg {
		t.Errorf("the record is %v %q, want DEBUG %q", r.Level, r.Message, msg)
	}

	if got := attrs(r); !maps.Equal(got, want) {
		t.Errorf("the record's attributes are %v, want %v", got, want)
	}
}

// sent binds a connection to b and sends one recall on it: the connection's
// state and the call's XID.
func sent(t *testing.T, b *BackChannel) (*core.Conn, *Bound, uint32) {
	t.Helper()

	c, w := &core.Conn{}, new(Bound)
	if b.Bind(c, w) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	if err := b.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
		t.Fatalf("Send answered %v, want it sent", err)
	}

	b.mu.Lock()
	xid := b.tab[0].call.xid
	b.mu.Unlock()

	return c, w, xid
}

// sentSecond sends a second recall on b, after sent: the XID of the call on
// slot 1.
func sentSecond(t *testing.T, b *BackChannel) uint32 {
	t.Helper()

	if err := b.Send(context.Background(), []cb.Argop{recallOf(2)}); err != nil {
		t.Fatalf("the second Send answered %v, want it sent", err)
	}

	b.mu.Lock()

	defer b.mu.Unlock()

	return b.tab[1].call.xid
}

// The sweep that finds a call past its deadline, held by NFS4ERR_DELAY or
// still in flight, retires its slot with one Debug line, on the sessions'
// logger, naming the session, the slot and the call's XID, 0 for a held
// call, which is on no connection (RFC 24 section 5.1).
func TestSweepRetiresACallPastItsDeadlineWithALog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		delayed bool
	}{
		{name: "held by NFS4ERR_DELAY", delayed: true},
		{name: "in flight"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, clk := new(sink), &fakeClock{}
			budgets := &resources.Budgets{Connection: resources.NewBudget("sweep-"+t.Name(), 8<<20)}
			s := NewSessions(budgets, clk, &ramp{}, MarkDown(nil, slog.New(out)))
			sess := mustCreate(t, s, 1, Spec{
				Fore:     ask(1, 1<<20, 4<<10, 8),
				Back:     ask(1, 1<<20, 4<<10, 8),
				Callback: sysCallback(),
			})
			b := sess.Back

			c, w, xid := sent(t, b)

			logged := xid
			if tc.delayed {
				if !b.Reply(c, answered(t, b, xid, 0, wire.NFS4ErrDelay, 0)) {
					t.Fatalf("Reply found no call under XID %d", xid)
				}

				logged = 0
			}

			clk.advance(backCallDeadline + time.Second)
			b.sweepLocked()

			wantRecord(t, out.only(t), retiredMsg, map[string]string{
				"session": fmt.Sprintf("%x", b.ID),
				"slot":    "0",
				"xid":     strconv.FormatUint(uint64(logged), 10),
			})

			b.mu.Lock()
			retired, left := b.tab[0].retired, b.tab[0].call
			b.mu.Unlock()

			if !retired || left != nil {
				t.Errorf("the slot is retired %t holding %v, want retired and empty", retired, left)
			}

			if w.issued(xid) != nil {
				t.Errorf("XID %d still routes to the channel, want it withdrawn", xid)
			}
		})
	}
}

// A bind that finds a call held by NFS4ERR_DELAY past its deadline retires
// its slot with one Debug line and sends nothing on it, so a channel of one
// slot is silent (RFC 24 section 5.1).
func TestBindRetiresAHeldCallPastItsDeadlineWithALog(t *testing.T) {
	out, clk := new(sink), &fakeClock{}
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, clk)
	b.log = slog.New(out)

	c, _, xid := sent(t, b)
	if !b.Reply(c, answered(t, b, xid, 0, wire.NFS4ErrDelay, 0)) {
		t.Fatalf("Reply found no call under XID %d", xid)
	}

	clk.advance(backCallDeadline + time.Second)

	// The one slot retired, the channel is silent: the bind says so.
	if err := b.Bind(&core.Conn{}, new(Bound)); !errors.Is(err, ErrChannelSilent) {
		t.Fatalf("Bind of the second connection answered %v, want ErrChannelSilent", err)
	}

	wantRecord(t, out.only(t), retiredMsg, map[string]string{
		"session": fmt.Sprintf("%x", b.ID),
		"slot":    "0",
		"xid":     "0",
	})

	b.mu.Lock()
	retired, left := b.tab[0].retired, b.tab[0].call
	b.mu.Unlock()

	if !retired || left != nil {
		t.Errorf("the slot is retired %t holding %v, want retired and empty", retired, left)
	}
}

// The line names the slot it retires: with slot 0's call answered, only the
// call on slot 1 reaches its deadline.
func TestRetireLogNamesItsSlot(t *testing.T) {
	out, clk := new(sink), &fakeClock{}
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, clk)
	b.log = slog.New(out)

	c, _, first := sent(t, b)
	xid := sentSecond(t, b)

	if !b.Reply(c, answered(t, b, first, 0, 0, 1)) {
		t.Fatalf("Reply found no call under XID %d", first)
	}

	clk.advance(backCallDeadline + time.Second)
	b.sweepLocked()

	wantRecord(t, out.only(t), retiredMsg, map[string]string{
		"session": fmt.Sprintf("%x", b.ID),
		"slot":    "1",
		"xid":     strconv.FormatUint(uint64(xid), 10),
	})
}

// A CB_SEQUENCE status no case handles frees the call with its sequence ID
// unchanged, and writes one Debug line naming the status
// (RFC 8881 section 2.10.6.1.2).
func TestUnhandledSequenceStatusLogs(t *testing.T) {
	for _, status := range []uint32{wire.NFS4ErrServerFault, wire.NFS4ErrRetryUncachedRep} {
		t.Run(strconv.FormatUint(uint64(status), 10), func(t *testing.T) {
			out := new(sink)
			b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, &fakeClock{})
			b.log = slog.New(out)

			c, _, _ := sent(t, b)
			xid := sentSecond(t, b)

			if !b.Reply(c, answered(t, b, xid, 1, status, 0)) {
				t.Fatalf("Reply found no call under XID %d", xid)
			}

			wantRecord(t, out.only(t), unhandledMsg, map[string]string{
				"session": fmt.Sprintf("%x", b.ID),
				"slot":    "1",
				"xid":     strconv.FormatUint(uint64(xid), 10),
				"status":  strconv.FormatUint(uint64(status), 10),
			})

			b.mu.Lock()
			busy, seq := b.tab[1].busy, b.tab[1].seq
			b.mu.Unlock()

			if busy || seq != 1 {
				t.Errorf("the slot is busy %t at seq %d, want free at seq 1", busy, seq)
			}
		})
	}
}

// A status a case handles with the call answered or kept, success or
// NFS4ERR_DELAY, writes no line.
func TestHandledSequenceStatusLogsNothing(t *testing.T) {
	for _, status := range []uint32{0, wire.NFS4ErrDelay} {
		t.Run(strconv.FormatUint(uint64(status), 10), func(t *testing.T) {
			out := new(sink)
			b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
			b.log = slog.New(out)

			c, _, xid := sent(t, b)
			if !b.Reply(c, answered(t, b, xid, 0, status, 0)) {
				t.Fatalf("Reply found no call under XID %d", xid)
			}

			if n := written(out); n != 0 {
				t.Errorf("status %d wrote %d records, want 0", status, n)
			}
		})
	}
}

// A call the session's end carries within its deadline, to the client's next
// back channel, is not retired at its deadline: it writes no line.
func TestCarriedCallLogsNothing(t *testing.T) {
	out := new(sink)
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	b.log = slog.New(out)

	_, w, xid := sent(t, b)

	if got := b.heldLocked(); len(got) != 1 {
		t.Fatalf("the session's end carried %d calls, want 1", len(got))
	}

	if n := written(out); n != 0 {
		t.Errorf("the carry wrote %d records, want 0", n)
	}

	if w.issued(xid) != nil {
		t.Errorf("XID %d still routes to the channel, want it withdrawn", xid)
	}
}

// A status that refuses the slot's use retires the slot with one Debug line
// naming the status (RFC 8881 section 2.10.6).
func TestSlotTheClientRefusesLogs(t *testing.T) {
	for _, status := range []uint32{wire.NFS4ErrBadSlot, wire.NFS4ErrSeqMisordered} {
		t.Run(strconv.FormatUint(uint64(status), 10), func(t *testing.T) {
			out := new(sink)
			b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, &fakeClock{})
			b.log = slog.New(out)

			c, _, _ := sent(t, b)
			xid := sentSecond(t, b)

			if !b.Reply(c, answered(t, b, xid, 1, status, 0)) {
				t.Fatalf("Reply found no call under XID %d", xid)
			}

			wantRecord(t, out.only(t), refusedMsg, map[string]string{
				"session": fmt.Sprintf("%x", b.ID),
				"slot":    "1",
				"xid":     strconv.FormatUint(uint64(xid), 10),
				"status":  strconv.FormatUint(uint64(status), 10),
			})
		})
	}
}

// A session's end that finds a call past its deadline on its slot carries
// nothing and retires the slot, its XID withdrawn, with the sweep's line; a
// second take finds nothing left to report.
func TestEndRetiresACallPastItsDeadlineWithALog(t *testing.T) {
	out, clk := new(sink), &fakeClock{}
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, clk)
	b.log = slog.New(out)

	_, w, xid := sent(t, b)

	clk.advance(backCallDeadline)

	for range 2 {
		if got := b.endedLocked(); len(got) != 0 {
			t.Fatalf("the end carries %d calls, want none", len(got))
		}
	}

	wantRecord(t, out.only(t), retiredMsg, map[string]string{
		"session": fmt.Sprintf("%x", b.ID),
		"slot":    "0",
		"xid":     strconv.FormatUint(uint64(xid), 10),
	})

	if w.issued(xid) != nil {
		t.Errorf("XID %d still routes to the channel, want it withdrawn", xid)
	}
}

// Calls held on no slot and dropped past their deadline write one Debug line
// that names the list and counts them, wherever the drop is found, and write
// none within it. An overtaken recall already sent again is not counted: its
// call is on a slot of its own.
func TestCallsDroppedPastTheirDeadlineLog(t *testing.T) {
	refused := func(b *BackChannel) {
		b.refused = []carriedCall{{op: recallOf(1)}, {op: recallOf(2)}}
	}
	overtaken := func(b *BackChannel) {
		b.overtaken = []heldRecall{{args: recallOf(1).Recall}, {args: recallOf(2).Recall}, {args: recallOf(3).Recall, sent: true}}
	}

	for name, row := range map[string]struct {
		from string
		hold func(b *BackChannel)
		drop func(b *BackChannel)
	}{
		"refused, at the end": {"refused", refused, func(b *BackChannel) { b.endedLocked() }},
		"refused, at the next refusal": {"refused", refused, func(b *BackChannel) {
			b.mu.Lock()

			defer b.mu.Unlock()

			b.keepRefusedLocked(carriedCall{op: recallOf(4), first: b.clk.Elapsed()})
		}},
		"overtaken, at the end":   {"overtaken", overtaken, func(b *BackChannel) { b.endedLocked() }},
		"overtaken, at the sweep": {"overtaken", overtaken, func(b *BackChannel) { b.sweepLocked() }},
		"carried, at the next free slot": {"carried", func(b *BackChannel) { b.carry = carrying(1, 2) }, func(b *BackChannel) {
			b.sendCarried()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, past := range []bool{false, true} {
				out, clk := new(sink), &fakeClock{}
				b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 4, clk)
				b.log = slog.New(out)

				if err := b.Bind(&core.Conn{}, new(Bound)); err != nil {
					t.Fatalf("Bind answered %v, want nil", err)
				}

				row.hold(b)

				if !past {
					clk.advance(backCallDeadline - time.Nanosecond)
					row.drop(b)

					if n := written(out); n != 0 {
						t.Errorf("within the deadline the drop wrote %d records, want 0", n)
					}

					continue
				}

				clk.advance(backCallDeadline)
				row.drop(b)

				wantRecord(t, out.only(t), expiredMsg, map[string]string{
					"session": fmt.Sprintf("%x", b.ID),
					"from":    row.from,
					"calls":   "2",
				})
			}
		})
	}
}
