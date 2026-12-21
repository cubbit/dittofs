package protocol

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// A back channel the client offered no slot for is no working channel: no
// call can go out on it, and the sender is told so at once, not made to wait
// for a slot that does not exist (RFC 21 section 3.1).
func TestBackChannelWithNoSlotIsSilent(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 0, &fakeClock{})

	err := b.Send(context.Background(), []cb.Argop{{Op: cb.OpRecall}})

	if !errors.Is(err, ErrChannelSilent) {
		t.Fatalf(
			"Send on a slotless back channel answered %v, want an error saying it is silent",
			err,
		)
	}
}

// A write that finds the connection closing keeps the call: the connection's
// own cleanup takes it and a later bind sends it, so it is neither dropped
// nor freed for the next call to step on (RFC 8881 section 2.10.6.2).
func TestBackChannelSendOnAClosingConnectionKeepsTheCall(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	one := &core.Conn{}

	if b.Bind(one, new(Bound)) != nil {
		t.Fatal("Bind of an open connection's state said no")
	}

	if err := b.Send(context.Background(), []cb.Argop{{Op: cb.OpRecall}}); err != nil {
		t.Fatalf("Send on the closing connection answered %v, want it kept", err)
	}

	if b.PathDown() {
		t.Error("PathDown held true with a connection still bound")
	}

	if !b.Unbind(one) {
		t.Fatal("Unbind of the only connection did not say last")
	}

	if !b.PathDown() {
		t.Error("after the Unbind the call is not held")
	}
}

// A bind that comes after the session's end binds nothing and takes no hold:
// the end already released every connection, so no one would release a hold
// taken after it, and the connection would never close idle (RFC 20 section
// 3.2).
func TestBackChannelBindAfterTheEndBindsNothing(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	one, two := &core.Conn{}, &core.Conn{}
	w1, w2 := new(Bound), new(Bound)

	if b.Bind(one, w1) != nil {
		t.Fatal("Bind of an open connection's state said no")
	}

	b.unbindAll()

	if b.Bind(two, w2) == nil {
		t.Error("Bind after the session's end said yes, want no")
	}

	if len(w2.backs) != 0 {
		t.Errorf("the late connection lists %d back channels, want 0", len(w2.backs))
	}

	if len(w1.backs) != 0 {
		t.Errorf("the ended connection lists %d back channels, want 0", len(w1.backs))
	}
}

// Bind answers its cases in order: a closed list and an ended channel bind
// nothing, whether or not the channel is silent; a silent channel binds the
// connection and answers ErrChannelSilent, so the handler skips Connect; a
// working channel binds it with no error (RFC 21 section 3.4).
func TestBindCasesInOrder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closed bool
		ended  bool
		// slots is the back slots granted: none makes the channel silent.
		slots uint32
		want  error
		bound bool
	}{
		{
			name:   "closed list",
			closed: true,
			slots:  1,
			want:   ErrBindClosed,
		},
		{
			name:   "closed list on a silent channel",
			closed: true,
			want:   ErrBindClosed,
		},
		{
			name:  "ended channel",
			ended: true,
			slots: 1,
			want:  ErrBindClosed,
		},
		{
			name:  "ended silent channel",
			ended: true,
			want:  ErrBindClosed,
		},
		{
			name:  "silent channel",
			want:  ErrChannelSilent,
			bound: true,
		},
		{
			name:  "working channel",
			slots: 1,
			bound: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, tc.slots, &fakeClock{})
			if tc.ended {
				b.unbindAll()
			}

			c, w := &core.Conn{}, new(Bound)
			w.closed = tc.closed

			if err := b.Bind(c, w); !errors.Is(err, tc.want) {
				t.Errorf("Bind answered %v, want %v", err, tc.want)
			}

			if got := b.Has(c); got != tc.bound {
				t.Errorf("the channel holds the connection %v, want %v", got, tc.bound)
			}
		})
	}
}

// A re-send on another connection carries its own bytes: the message the
// first connection's writer was handed keeps its XID, since that writer may
// still be sending it while the re-send rewrites the call's XID for the new
// connection.
func TestBackChannelResendLeavesTheFirstSendingsBytes(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	one, two := &core.Conn{}, &core.Conn{}

	if b.Bind(one, new(Bound)) != nil {
		t.Fatal("Bind of the first connection's state said no")
	}

	if err := b.Send(context.Background(), []cb.Argop{{Op: cb.OpRecall}}); err != nil {
		t.Fatalf("Send answered %v, want the call kept", err)
	}

	sent := b.callArgs(0)
	want := bytes.Clone(sent)

	// The second connection has issued one callback XID already, so its
	// next differs from the first connection's.
	w2 := new(Bound)
	w2.draw()

	if b.Bind(two, w2) != nil {
		t.Fatal("Bind of the second connection's state said no")
	}

	b.Unbind(one)

	if !bytes.Equal(sent, want) {
		t.Errorf("the first sending's message became %x after the re-send, want %x", sent, want)
	}

	if got := b.callArgs(0); bytes.Equal(got[:4], want[:4]) {
		t.Errorf("the re-sent call kept XID %x of the first connection", got[:4])
	}
}

// A slot freed while one Send waits for it and another has just come in goes
// to one of them and never leaves the other holding the channel's mutex: the
// newcomer's take of the slot does not block on a receive the waiter wins, so
// the waiter's own claim on the mutex is not left behind it, and each wait
// still ends by its caller's deadline (RFC 24 section 5.1). The test holds
// the newcomer between its read of the free count and its receive until the
// waiter has taken the slot; it fails as a hang without the take being
// non-blocking.
func TestBackChannelFreedSlotTakenByAWaiterLeavesTheNewcomerWaiting(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	one := &core.Conn{}

	if b.Bind(one, new(Bound)) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	ops := []cb.Argop{{Op: cb.OpRecall}}

	// S1 takes the only slot, under XID 1 of the connection's allocator.
	if err := b.Send(context.Background(), ops); err != nil {
		t.Fatalf("the first Send answered %v, want it sent", err)
	}

	gate := make(chan struct{})

	b.pauseBeforeWait(func() {
		<-gate
	})

	// S2 finds no slot and registers to wait, held before its receive.
	second := make(chan error, 1)

	go func() {
		second <- b.Send(context.Background(), ops)
	}()

	deadline := time.Now().Add(5 * time.Second)

	for !b.waiting() {
		if time.Now().After(deadline) {
			t.Fatal("the second Send never registered to wait")
		}

		time.Sleep(time.Millisecond)
	}

	// S3 is held after it reads one free slot: S2 is let go then, and takes
	// it before S3 receives.
	var once sync.Once

	b.pauseAfterFreeLen(func() {
		once.Do(func() {
			close(gate)

			until := time.Now().Add(2 * time.Second)

			for len(b.free) > 0 && time.Now().Before(until) {
				time.Sleep(time.Millisecond)
			}
		})
	})

	if !b.Reply(one, wire.Reply{XID: 1, Denied: true}) {
		t.Fatal("Reply found no call under XID 1")
	}

	ctx, cancel := context.WithCancel(context.Background())

	defer cancel()

	third := make(chan error, 1)

	go func() {
		third <- b.Send(ctx, ops)
	}()

	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("the waiting Send answered %v, want it sent on the freed slot", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hang: the waiting Send never got the freed slot, the newcomer holds the mutex")
	}

	cancel()

	select {
	case err := <-third:
		if !errors.Is(err, ErrNoSlot) {
			t.Fatalf("the newcomer answered %v, want ErrNoSlot at its context's end", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the newcomer never ended with its context")
	}
}

// recallOf is a CB_RECALL of the stateid whose other field starts with id.
func recallOf(id byte) cb.Argop {
	return cb.Argop{
		Op:     cb.OpRecall,
		Recall: cb.RecallArgs{Stateid: cb.Stateid{Other: [12]byte{id}}},
	}
}

// carrying is a list of carried calls, a CB_RECALL for each id in order, all
// first sent at the clock's start.
func carrying(ids ...byte) *carryList {
	l := new(carryList)
	for _, id := range ids {
		l.calls = append(l.calls, carriedCall{op: recallOf(id)})
	}

	return l
}

// onSlot is the id of the CB_RECALL slot idx of b holds, 0 when it holds
// none.
func onSlot(b *BackChannel, idx int) byte {
	b.mu.Lock()

	defer b.mu.Unlock()

	if e := b.tab[idx].call; e != nil {
		return e.op.Recall.Stateid.Other[0]
	}

	return 0
}

// carriedLeft is how many calls b's carried list holds.
func carriedLeft(b *BackChannel) int {
	b.carry.mu.Lock()

	defer b.carry.mu.Unlock()

	return len(b.carry.calls)
}

// answered is the client's answer under xid to the call on slot of b at
// sequence ID 1: CB_SEQUENCE answered status, naming the target highest slot
// target.
func answered(t *testing.T, b *BackChannel, xid, slot, status, target uint32) wire.Reply {
	t.Helper()

	res := cb.CompoundRes{Res: []cb.Resop{{
		Op: cb.OpSequence,
		Sequence: cb.SequenceRes{
			Status: status,
			Ok: cb.SequenceResOk{
				SessionID:     b.ID,
				SequenceID:    1,
				SlotID:        slot,
				HighestSlot:   slot,
				TargetHighest: target,
			},
		},
	}}}

	var buf resources.Buf
	if err := res.EncodeWire(cb.Vers, &buf); err != nil {
		t.Fatalf("encoding the answer: %v", err)
	}

	return wire.Reply{
		XID:  xid,
		Body: buf.B,
	}
}

// waitingSend starts a Send of a recall on b, whose every slot is busy, and
// returns once it waits for one: its answer comes on the channel, after the
// cancel ends its wait if no slot reaches it.
func waitingSend(t *testing.T, b *BackChannel) (<-chan error, context.CancelFunc) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	done := make(chan error, 1)

	go func() {
		done <- b.Send(ctx, []cb.Argop{recallOf(9)})
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !b.waiting() {
		if time.Now().After(deadline) {
			t.Fatal("the Send never registered to wait for a slot")
		}

		runtime.Gosched()
	}

	return done, cancel
}

// wantStillWaiting fails t unless the Send whose answer comes on done got no
// slot: ended by cancel, it answers ErrNoSlot.
func wantStillWaiting(t *testing.T, done <-chan error, cancel context.CancelFunc) {
	t.Helper()

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, ErrNoSlot) {
			t.Errorf("the waiting Send answered %v, want ErrNoSlot: a carried call goes first", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting Send never ended with its context")
	}
}

// A slot an answer frees goes to the client's oldest carried call ahead of a
// Send already waiting for one, whatever the answer: a refusal, an answer, or
// a re-sent call's NFS4ERR_RETRY_UNCACHED_REP; the younger carried call waits
// for the next free slot (RFC 8881 section 2.10.6.2).
func TestFreedSlotGoesToACarriedCallFirst(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resent bool
		reply  func(t *testing.T, b *BackChannel, xid uint32) wire.Reply
	}{
		{
			name: "refused",
			reply: func(_ *testing.T, _ *BackChannel, xid uint32) wire.Reply {
				return wire.Reply{
					XID:    xid,
					Denied: true,
				}
			},
		},
		{
			name: "answered",
			reply: func(t *testing.T, b *BackChannel, xid uint32) wire.Reply {
				return answered(t, b, xid, 0, 0, 0)
			},
		},
		{
			name:   "re-sent and answered NFS4ERR_RETRY_UNCACHED_REP",
			resent: true,
			reply: func(t *testing.T, b *BackChannel, xid uint32) wire.Reply {
				return answered(t, b, xid, 0, wire.NFS4ErrRetryUncachedRep, 0)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
			b.carry = carrying(7, 8)
			on := &core.Conn{}

			if b.Bind(on, new(Bound)) != nil {
				t.Fatal("Bind of the connection's state said no")
			}

			if err := b.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
				t.Fatalf("the first Send answered %v, want it sent", err)
			}

			// Unbinding the first connection with a second bound re-sends
			// the call there.
			if tc.resent {
				two := &core.Conn{}
				if b.Bind(two, new(Bound)) != nil {
					t.Fatal("Bind of the second connection's state said no")
				}

				b.Unbind(on)
				on = two
			}

			b.mu.Lock()
			xid := b.tab[0].call.xid
			b.mu.Unlock()

			done, cancel := waitingSend(t, b)

			if !b.Reply(on, tc.reply(t, b, xid)) {
				t.Fatalf("Reply found no call under XID %d", xid)
			}

			if got := onSlot(b, 0); got != 7 {
				t.Errorf("the freed slot holds recall %d, want the oldest carried recall 7", got)
			}

			if n := carriedLeft(b); n != 1 {
				t.Errorf("the carried list holds %d calls, want 1, the younger 8", n)
			}

			wantStillWaiting(t, done, cancel)
		})
	}
}

// A call whose CB_SEQUENCE the client answers NFS4ERR_DELAY frees no slot:
// it stays on its slot with its sequence ID, held for the sweep to send again
// under a new XID, so neither a carried call nor a waiting Send takes the
// slot and sequence ID it is sent again under (RFC 8881 section 15.1.1.3, its
// SEQUENCE case).
func TestSequenceDelayKeepsTheCallOnItsSlot(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	b.carry = carrying(7, 8)
	on, w := &core.Conn{}, new(Bound)

	if b.Bind(on, w) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	if err := b.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
		t.Fatalf("the Send answered %v, want it sent", err)
	}

	b.mu.Lock()
	xid := b.tab[0].call.xid
	b.mu.Unlock()

	done, cancel := waitingSend(t, b)

	if !b.Reply(on, answered(t, b, xid, 0, wire.NFS4ErrDelay, 0)) {
		t.Fatalf("Reply found no call under XID %d", xid)
	}

	if w.issued(xid) != nil {
		t.Errorf("XID %d still routes to the channel, want it withdrawn with its answer", xid)
	}

	if got := onSlot(b, 0); got != 1 {
		t.Errorf("the slot holds recall %d, want the delayed recall 1", got)
	}

	if n := carriedLeft(b); n != 2 {
		t.Errorf("the carried list holds %d calls, want both, 7 and 8", n)
	}

	b.mu.Lock()
	s := b.tab[0]
	held := s.busy && s.call != nil && s.call.c == nil && s.call.xid == 0
	seq := s.seq
	b.mu.Unlock()

	if !held || seq != 1 {
		t.Errorf("the slot is held %t at seq %d, want held for a resend at seq 1", held, seq)
	}

	wantStillWaiting(t, done, cancel)
}

// The sweep sends a call held by NFS4ERR_DELAY again on the connection bound
// last, as a bind does, on its slot and sequence ID under a new XID that
// connection routes back to the channel (RFC 8881 section 2.10.6.2).
func TestSweepSendsADelayedCallOnTheLatestConnection(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
	older, newer := &core.Conn{}, &core.Conn{}
	wOlder, wNewer := new(Bound), new(Bound)

	if b.Bind(older, wOlder) != nil || b.Bind(newer, wNewer) != nil {
		t.Fatal("Bind of a connection's state said no")
	}

	if err := b.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
		t.Fatalf("the Send answered %v, want it sent", err)
	}

	b.mu.Lock()
	first, on := b.tab[0].call.xid, b.tab[0].call.c
	b.mu.Unlock()

	if !b.Reply(on, answered(t, b, first, 0, wire.NFS4ErrDelay, 0)) {
		t.Fatalf("Reply found no call under XID %d", first)
	}

	b.sweepLocked()

	b.mu.Lock()
	e, seq := b.tab[0].call, b.tab[0].seq
	b.mu.Unlock()

	if e == nil || e.c != newer || !e.resent || seq != 1 {
		t.Fatalf("after the sweep the slot holds %+v at seq %d, "+
			"want the call sent again on the newer connection at seq 1", e, seq)
	}

	if wNewer.issued(e.xid) != b {
		t.Errorf("the newer connection does not route XID %d to the channel", e.xid)
	}
}

// A slot the client's answer lets back after a lower target parked it goes
// to a carried call too, as the answered slot does, so two carried calls
// take both slots ahead of a waiting Send; while parked, no carried call is
// put on it (RFC 8881 section 20.9.3).
func TestSlotLetBackGoesToACarriedCallFirst(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, &fakeClock{})
	b.carry = carrying(7, 8)
	one := &core.Conn{}

	if b.Bind(one, new(Bound)) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	for id := range byte(2) {
		if err := b.Send(context.Background(), []cb.Argop{recallOf(id + 1)}); err != nil {
			t.Fatalf("Send %d answered %v, want it sent", id+1, err)
		}
	}

	// The answer to slot 1 lowers the target to 0: slot 1 is parked.
	if !b.Reply(one, answered(t, b, 2, 1, 0, 0)) {
		t.Fatal("Reply found no call under XID 2")
	}

	if got, n := onSlot(b, 1), carriedLeft(b); got != 0 || n != 2 {
		t.Fatalf("the parked slot holds recall %d with %d carried left, want none and 2", got, n)
	}

	done, cancel := waitingSend(t, b)

	// The answer to slot 0 raises the target to 1: slot 1 comes back.
	if !b.Reply(one, answered(t, b, 1, 0, 0, 1)) {
		t.Fatal("Reply found no call under XID 1")
	}

	if s0, s1 := onSlot(b, 0), onSlot(b, 1); s0 == 0 || s1 == 0 || s0 == 9 || s1 == 9 {
		t.Errorf("the slots hold recalls %d and %d, want the carried 7 and 8", s0, s1)
	}

	if n := carriedLeft(b); n != 0 {
		t.Errorf("the carried list holds %d calls, want 0", n)
	}

	wantStillWaiting(t, done, cancel)
}

// A freed slot carries nothing where the channel cannot send: the answer
// that frees it made the channel silent, or the session ended and left no
// connection bound. The carried call stays for a live channel.
func TestFreedSlotCarriesNothingWhereTheChannelCannotSend(t *testing.T) {
	t.Run("silent", func(t *testing.T) {
		b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, &fakeClock{})
		one := &core.Conn{}

		if b.Bind(one, new(Bound)) != nil {
			t.Fatal("Bind of the connection's state said no")
		}

		for id := range byte(2) {
			if err := b.Send(context.Background(), []cb.Argop{recallOf(id + 1)}); err != nil {
				t.Fatalf("Send %d answered %v, want it sent", id+1, err)
			}
		}

		b.Reply(one, wire.Reply{
			XID:    1,
			Denied: true,
		})

		b.carry = carrying(7)

		// The second refusal in a row makes the channel silent.
		b.Reply(one, wire.Reply{
			XID:    2,
			Denied: true,
		})

		if got, n := onSlot(b, 1), carriedLeft(b); got != 0 || n != 1 {
			t.Errorf("the silent channel's slot holds recall %d with %d carried left, "+
				"want none and 1", got, n)
		}
	})

	t.Run("ended", func(t *testing.T) {
		b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 1, &fakeClock{})
		b.carry = carrying(7)
		one := &core.Conn{}

		if b.Bind(one, new(Bound)) != nil {
			t.Fatal("Bind of the connection's state said no")
		}

		if err := b.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
			t.Fatalf("Send answered %v, want it sent", err)
		}

		b.unbindAll()

		if !b.Reply(one, wire.Reply{
			XID:    1,
			Denied: true,
		}) {
			t.Fatal("Reply found no call under XID 1")
		}

		if got, n := onSlot(b, 0), carriedLeft(b); got != 0 || n != 1 {
			t.Errorf("the ended channel's slot holds recall %d with %d carried left, "+
				"want none and 1", got, n)
		}
	})
}

// A session's end carries its held calls with those the client carries
// already, oldest first by their first sending.
func TestCarriedCallsOldestFirst(t *testing.T) {
	clk := &fakeClock{}
	ended := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, clk)
	one := &core.Conn{}

	if ended.Bind(one, new(Bound)) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	for id := range byte(2) {
		clk.advance(10 * time.Second)

		if err := ended.Send(context.Background(), []cb.Argop{recallOf(id + 1)}); err != nil {
			t.Fatalf("Send %d answered %v, want it sent", id+1, err)
		}
	}

	ended.Unbind(one)

	lim := new(limiter)
	lim.carried.calls = []carriedCall{{
		op:    recallOf(3),
		first: 15 * time.Second,
	}}

	new(Sessions).carryLocked(0, lim, ended)

	var got []byte
	for _, c := range lim.carried.calls {
		got = append(got, c.op.Recall.Stateid.Other[0])
	}

	// First sent at 10 s, 20 s and 15 s.
	if want := []byte{1, 3, 2}; !bytes.Equal(got, want) {
		t.Errorf("the client carries recalls %v, want %v", got, want)
	}
}

// A four-slot channel's end carries three calls, then a one-slot channel's
// end adds a fourth: the bound is the four slots that admitted the three, not
// the one slot's count nor the three the list held, so no call is dropped.
func TestCarryOfASmallChannelKeepsWhatTheClientCarried(t *testing.T) {
	clk := &fakeClock{}
	big := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 4, clk)
	small := NewBackChannel(SessionID{6}, 1, 0x40000000, 0, nil, 1, clk)
	bigConn, smallConn := &core.Conn{}, &core.Conn{}

	if big.Bind(bigConn, new(Bound)) != nil || small.Bind(smallConn, new(Bound)) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	for id := range byte(3) {
		clk.advance(1 * time.Second)

		if err := big.Send(context.Background(), []cb.Argop{recallOf(id + 1)}); err != nil {
			t.Fatalf("Send %d answered %v, want it sent", id+1, err)
		}
	}

	clk.advance(1 * time.Second)

	if err := small.Send(context.Background(), []cb.Argop{recallOf(4)}); err != nil {
		t.Fatalf("Send 4 answered %v, want it sent", err)
	}

	big.Unbind(bigConn)
	small.Unbind(smallConn)

	lim := new(limiter)
	s := new(Sessions)

	s.carryLocked(0, lim, big)
	s.carryLocked(0, lim, small)

	var got []byte
	for _, c := range lim.carried.calls {
		got = append(got, c.op.Recall.Stateid.Other[0])
	}

	if want := []byte{1, 2, 3, 4}; !bytes.Equal(got, want) {
		t.Errorf("the client carries recalls %v, want %v", got, want)
	}
}

// recalls is a carried CB_RECALL for each id, first sent id seconds after
// the clock's start.
func recalls(ids ...byte) []carriedCall {
	out := make([]carriedCall, 0, len(ids))
	for _, id := range ids {
		out = append(out, carriedCall{op: recallOf(id), first: time.Duration(id) * time.Second})
	}

	return out
}

// carriedIDs is the id of each CB_RECALL l carries, in the list's order.
func carriedIDs(l *carryList) []byte {
	l.mu.Lock()

	defer l.mu.Unlock()

	var out []byte
	for _, c := range l.calls {
		out = append(out, c.op.Recall.Stateid.Other[0])
	}

	return out
}

// A call past the bound still drops the oldest, within its deadline: the
// bound is what the largest channel's end can hand over, endCallsPerSlot
// calls per slot, not every call a client's sessions held.
func TestCarryPastTheLargestChannelDropsTheOldest(t *testing.T) {
	const slots = 2

	var l carryList

	l.add(slots, recalls(1, 2, 3, 4, 5, 6)...)
	l.add(1, recalls(7)...)

	if got, want := carriedIDs(&l), []byte{2, 3, 4, 5, 6, 7}; !bytes.Equal(got, want) {
		t.Errorf("the client carries recalls %v, want %v: %d calls of a %d-slot channel's end",
			got, want, endCallsPerSlot*slots, slots)
	}
}

// The room that admitted the carried calls lasts only while the list holds
// any: a four-slot channel's calls go, and two one-slot channels' calls then
// meet the bound of one slot's end, not the four of a channel long gone.
func TestCarriedRoomEndsWithTheCallsItAdmitted(t *testing.T) {
	var l carryList

	l.add(4, recalls(1)...)

	// The four-slot channel's call is spent, as a send would.
	l.mu.Lock()
	l.calls = nil
	l.mu.Unlock()

	l.add(1, recalls(2, 3, 4)...)
	l.add(1, recalls(5)...)

	if got, want := carriedIDs(&l), []byte{3, 4, 5}; !bytes.Equal(got, want) {
		t.Errorf("the client carries recalls %v, want %v: one slot's end hands over %d",
			got, want, endCallsPerSlot)
	}
}

// Two DESTROY_SESSIONs of one session, both past the lookup when the first
// ends it, carry its held call once: the second finds the session gone under
// the client's lock and carries nothing.
func TestDestroyOfAGoneSessionCarriesNothing(t *testing.T) {
	reg, _ := registry(t, 1<<20)
	sess := mustCreate(t, reg, 7, Spec{
		Fore:     ask(1, 4<<10, 0, 1),
		Back:     ask(2, 4<<10, 0, 1),
		Callback: sysCallback(),
	})

	one := &core.Conn{}
	if sess.Back.Bind(one, new(Bound)) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	if err := sess.Back.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
		t.Fatalf("Send answered %v, want it sent", err)
	}

	sess.Back.Unbind(one)

	// Both Destroys pass the lookup, then wait for the client's lock.
	sess.lim.back.Lock()

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { reg.Destroy(context.Background(), sess.ID) })
	}

	// No clock can be injected here: the backstop is the bound on the wait.
	for waiting, deadline := 0, time.Now().Add(10*time.Second); waiting < 2; {
		if time.Now().After(deadline) {
			t.Fatalf("%d of 2 Destroys waiting for the client's lock after 10s", waiting)
		}

		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		waiting = 0

		for _, g := range bytes.Split(buf, []byte("\n\n")) {
			if bytes.Contains(g, []byte("[sync.Mutex.Lock")) &&
				bytes.Contains(g, []byte("(*Sessions).Destroy(")) {
				waiting++
			}
		}

		runtime.Gosched()
	}

	sess.lim.back.Unlock()
	wg.Wait()

	if got := len(sess.lim.carried.calls); got != 1 {
		t.Errorf("two Destroys of one session left %d carried calls, want 1", got)
	}
}

// A channel two refusals made silent sends its held call on no connection,
// neither on one a bind adds nor on the one left when another unbinds: the
// call stays held for the session's end, which carries it, or for the sweep
// to drop it at its deadline, since an answer to it would end the silence.
// The bind still answers ErrChannelSilent.
func TestSilentChannelResendsNoHeldCall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unbind bool
	}{
		{name: "bind"},
		{name: "unbind", unbind: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, &fakeClock{})
			one, two := &core.Conn{}, &core.Conn{}

			// Under unbind, two is bound first, so the calls go on one, the
			// connection bound last, and two is left when one unbinds.
			if tc.unbind && b.Bind(two, new(Bound)) != nil {
				t.Fatal("Bind of the second connection's state said no")
			}

			if b.Bind(one, new(Bound)) != nil {
				t.Fatal("Bind of the first connection's state said no")
			}

			// The first recall takes slot 0 under XID 1 and the second slot 1
			// under XID 2; the third takes slot 0 again under XID 3 once the
			// first refusal frees it, and the second refusal silences the
			// channel.
			ops := []cb.Argop{{Op: cb.OpRecall}}
			for i := range 2 {
				if err := b.Send(context.Background(), ops); err != nil {
					t.Fatalf("Send %d answered %v, want it sent", i+1, err)
				}
			}

			if !b.Reply(one, wire.Reply{XID: 1, Denied: true}) {
				t.Fatal("Reply found no call under XID 1")
			}

			if err := b.Send(context.Background(), ops); err != nil {
				t.Fatalf("Send 3 answered %v, want it sent", err)
			}

			if !b.Reply(one, wire.Reply{XID: 3, Denied: true}) {
				t.Fatal("Reply found no call under XID 3")
			}

			b.Unbind(one)

			if !tc.unbind {
				if err := b.Bind(two, new(Bound)); !errors.Is(err, ErrChannelSilent) {
					t.Errorf("Bind on the silent channel answered %v, want ErrChannelSilent", err)
				}
			}

			b.mu.Lock()
			e := b.tab[1].call
			b.mu.Unlock()

			if e == nil {
				t.Fatal("slot 1 holds no call, want the second recall held")
			}

			if e.c != nil || e.resent {
				t.Errorf(
					"the second recall was re-sent (on %p, resent %v), want it held",
					e.c,
					e.resent,
				)
			}
		})
	}
}

// A CB_SEQUENCE the client answers with a session error, NFS4ERR_BADSESSION
// or NFS4ERR_CONN_NOT_BOUND_TO_SESSION, faults the back channel, which goes
// silent, and carries the call, with its first sending's reading, for the
// client's next back channel to send: nothing is sent on this one again, a
// call already carried included (RFC 8881 sections 2.10.6.2 and 18.46.3).
// The carried list keeps at most what the channel's end can hand over,
// endCallsPerSlot calls per slot, the oldest dropped. Catches the recall freed and lost, a freed slot handing a carried
// call to the faulted channel, the connection left routing the answered XID,
// the carried list growing past that bound, and the carried call's first
// sending's reading replaced by the answer's.
func TestSessionErrorCarriesTheCall(t *testing.T) {
	answer := carriedCall{op: recallOf(1), first: 5 * time.Second}

	for name, row := range map[string]struct {
		status  uint32
		carried []byte
		want    []carriedCall
	}{
		"NFS4ERR_BADSESSION": {
			wire.NFS4ErrBadSession,
			[]byte{7},
			[]carriedCall{{op: recallOf(7)}, answer},
		},
		"NFS4ERR_CONN_NOT_BOUND_TO_SESSION": {
			wire.NFS4ErrConnNotBound,
			[]byte{7},
			[]carriedCall{{op: recallOf(7)}, answer},
		},
		"carried list already full": {
			wire.NFS4ErrBadSession,
			[]byte{7, 8, 9, 10, 11, 12},
			[]carriedCall{
				{op: recallOf(8)}, {op: recallOf(9)}, {op: recallOf(10)},
				{op: recallOf(11)}, {op: recallOf(12)}, answer,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			clk := &fakeClock{mono: 5 * time.Second}
			b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, clk)
			b.carry = carrying(row.carried...)
			on, bound := &core.Conn{}, new(Bound)

			if b.Bind(on, bound) != nil {
				t.Fatal("Bind of the connection's state said no")
			}

			if err := b.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
				t.Fatalf("Send answered %v, want it sent", err)
			}

			clk.advance(time.Second)

			if !b.Reply(on, answered(t, b, 1, 0, row.status, 1)) {
				t.Fatal("Reply found no call under XID 1")
			}

			if bound.issued(1) != nil {
				t.Error("the connection still routes XID 1 to the channel after its answer")
			}

			if !b.Silent() {
				t.Error("the channel answered with a session error is not silent")
			}

			for idx := range 2 {
				if got := onSlot(b, idx); got != 0 {
					t.Errorf("slot %d holds recall %d, want nothing sent on the faulted channel",
						idx, got)
				}
			}

			b.carry.mu.Lock()
			got := slices.Clone(b.carry.calls)
			b.carry.mu.Unlock()

			if !reflect.DeepEqual(got, row.want) {
				t.Errorf("the carried calls are %+v, want %+v", got, row.want)
			}
		})
	}
}

// A Send waiting for a slot when the client answers a session error on a
// slot above the target it lowered since, which the answer parks, is told
// at once that the channel is silent, not left to wait out its context.
// Catches the faulted channel waking no waiter.
func TestSessionErrorWakesAWaitingSend(t *testing.T) {
	b := NewBackChannel(SessionID{5}, 1, 0x40000000, 0, nil, 2, &fakeClock{})
	on := &core.Conn{}

	if b.Bind(on, new(Bound)) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	for _, id := range []byte{1, 2} {
		if err := b.Send(context.Background(), []cb.Argop{recallOf(id)}); err != nil {
			t.Fatalf("Send of recall %d answered %v, want it sent", id, err)
		}
	}

	if !b.Reply(on, answered(t, b, 1, 0, 0, 0)) {
		t.Fatal("Reply found no call under XID 1")
	}

	if err := b.Send(context.Background(), []cb.Argop{recallOf(3)}); err != nil {
		t.Fatalf("Send of recall 3 answered %v, want it sent on slot 0", err)
	}

	done, _ := waitingSend(t, b)

	if !b.Reply(on, answered(t, b, 2, 1, wire.NFS4ErrBadSession, 0)) {
		t.Fatal("Reply found no call under XID 2")
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrChannelSilent) {
			t.Errorf("the waiting Send answered %v, want ErrChannelSilent", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting Send was never woken by the session error")
	}
}

// A recall the client refuses at the RPC level, every time it is sent while
// the session lives, goes to the client's next back channel once the client
// destroys the session: a refused call is one the client never ran, so the
// delegation it recalls is still to be returned (RFC 8881 section 18.37.3).
func TestDestroyCarriesARecallRefusedAtTheRPCLevelToTheNextBackChannel(t *testing.T) {
	reg, _ := registry(t, 1<<20)
	spec := Spec{
		Fore:     ask(1, 4<<10, 0, 1),
		Back:     ask(2, 4<<10, 0, 1),
		Callback: sysCallback(),
	}
	old := mustCreate(t, reg, 7, spec)

	one := &core.Conn{}
	if old.Back.Bind(one, new(Bound)) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	if err := old.Back.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
		t.Fatalf("Send answered %v, want it sent", err)
	}

	// The client answers SYSTEM_ERR to every call on this session, the recall
	// and each sending of it again, until the channel is silent.
	refused := 0
	for range backRefusalLimit {
		old.Back.mu.Lock()
		e := old.Back.tab[0].call
		old.Back.mu.Unlock()
		if e == nil {
			break
		}
		if !old.Back.Reply(one, wire.Reply{XID: e.xid, Stat: wire.AcceptSystemErr}) {
			t.Fatalf("Reply found no call under XID %d", e.xid)
		}
		refused++
	}
	if refused == 0 {
		t.Fatal("no recall was sent to refuse")
	}

	reg.Destroy(context.Background(), old.ID)

	next := mustCreate(t, reg, 7, spec)
	if next.Back.Bind(&core.Conn{}, new(Bound)) != nil {
		t.Fatal("Bind of the new session's connection said no")
	}

	reg.tick(context.Background())

	if got := onSlot(next.Back, 0); got != 1 {
		t.Errorf("the new session's slot 0 holds recall %d, want 1: the recall refused at the RPC level on the destroyed session is sent again", got)
	}
}

// A recall in flight on a connection still bound when its session is
// destroyed, unanswered, goes to the client's next back channel: the client
// destroyed the only session that could answer it, and the delegation
// outlives the session (RFC 8881 section 18.37.3). Its XID no longer routes to
// the ended channel, so a late answer to it is not applied there.
func TestDestroyCarriesARecallInFlightToTheNextBackChannel(t *testing.T) {
	reg, _ := registry(t, 1<<20)
	spec := Spec{
		Fore:     ask(1, 4<<10, 0, 1),
		Back:     ask(2, 4<<10, 0, 1),
		Callback: sysCallback(),
	}
	old := mustCreate(t, reg, 7, spec)

	one, bound := &core.Conn{}, new(Bound)
	if old.Back.Bind(one, bound) != nil {
		t.Fatal("Bind of the connection's state said no")
	}

	if err := old.Back.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
		t.Fatalf("Send answered %v, want it sent", err)
	}

	reg.Destroy(context.Background(), old.ID)

	if bound.issued(1) != nil {
		t.Error("the connection still routes XID 1 to the destroyed session's channel")
	}

	next := mustCreate(t, reg, 7, spec)
	if next.Back.Bind(&core.Conn{}, new(Bound)) != nil {
		t.Fatal("Bind of the new session's connection said no")
	}

	reg.tick(context.Background())

	if got := onSlot(next.Back, 0); got != 1 {
		t.Errorf("the new session's slot 0 holds recall %d, want 1: the recall left unanswered on the destroyed session is sent again", got)
	}
}

// slotXID is the XID of the call on slot idx of b.
func slotXID(t *testing.T, b *BackChannel, idx int) uint32 {
	t.Helper()

	b.mu.Lock()

	defer b.mu.Unlock()

	e := b.tab[idx].call
	if e == nil {
		t.Fatalf("slot %d holds no call", idx)
	}

	return e.xid
}

// refuse has the client refuse the call on slot idx of b at the RPC level,
// SYSTEM_ERR, on the connection c.
func refuse(t *testing.T, b *BackChannel, c *core.Conn, idx int) {
	t.Helper()

	xid := slotXID(t, b, idx)
	if !b.Reply(c, wire.Reply{XID: xid, Stat: wire.AcceptSystemErr}) {
		t.Fatalf("Reply found no call under XID %d", xid)
	}
}

// sortedCarried is the id of each CB_RECALL l carries, in ascending order.
func sortedCarried(l *carryList) []byte {
	ids := carriedIDs(l)
	slices.Sort(ids)

	return ids
}

// Every call a one-slot channel's end hands over is carried: a recall the
// client refused at the RPC level, the recall that took its freed slot and is
// in flight, and a recall the client answered NFS4ERR_DELAY, held to send
// again. Each is one the client still has to return the delegation for (RFC
// 8881 section 18.37.3), and a carried call dropped is never sent again.
func TestDestroyCarriesEveryCallOfTheSessionsEnd(t *testing.T) {
	for name, row := range map[string]struct {
		delayed bool
		want    []byte
	}{
		"refused and in flight":            {false, []byte{1, 2}},
		"refused, in flight and overtaken": {true, []byte{1, 2, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			reg, _ := registry(t, 1<<20)
			sess := mustCreate(t, reg, 7, Spec{
				Fore:     ask(1, 4<<10, 0, 1),
				Back:     ask(1, 4<<10, 0, 1),
				Callback: sysCallback(),
			})

			one := &core.Conn{}
			if err := sess.Back.Bind(one, new(Bound)); err != nil {
				t.Fatalf("Bind answered %v, want nil", err)
			}

			if row.delayed {
				if err := sess.Back.Send(context.Background(), []cb.Argop{recallOf(3)}); err != nil {
					t.Fatalf("Send 3 answered %v, want it sent", err)
				}

				reply := answered(t, sess.Back, slotXID(t, sess.Back, 0), 0, 0, 0)
				res := cb.CompoundRes{}
				if _, err := res.DecodeWire(reply.Body, cb.Vers); err != nil {
					t.Fatalf("decoding the answer: %v", err)
				}

				res.Res = append(res.Res, cb.Resop{Op: cb.OpRecall, Recall: cb.StatusRes{Status: wire.NFS4ErrDelay}})

				var buf resources.Buf
				if err := res.EncodeWire(cb.Vers, &buf); err != nil {
					t.Fatalf("encoding the answer: %v", err)
				}

				reply.Body = buf.B
				if !sess.Back.Reply(one, reply) {
					t.Fatalf("Reply found no call under XID %d", reply.XID)
				}

				if got := len(sess.Back.Overtaken()); got != 1 {
					t.Fatalf("the channel holds %d overtaken recalls, want 1", got)
				}
			}

			if err := sess.Back.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
				t.Fatalf("Send 1 answered %v, want it sent", err)
			}

			refuse(t, sess.Back, one, 0)

			if err := sess.Back.Send(context.Background(), []cb.Argop{recallOf(2)}); err != nil {
				t.Fatalf("Send 2 answered %v, want it sent", err)
			}

			reg.Destroy(context.Background(), sess.ID)

			if got := sortedCarried(&sess.lim.carried); !bytes.Equal(got, row.want) {
				t.Errorf("the client carries recalls %v, want %v", got, row.want)
			}
		})
	}
}

// A recall the client carries already, taken by the slot its refusal of
// another recall frees, and that refused recall are both carried by the
// session's end, whichever of the refusal and the end comes first, as a
// connection's records are served concurrently: the list the slot emptied
// keeps both, not one slot's worth.
func TestDestroyCarriesARefusedRecallBesideACarriedOne(t *testing.T) {
	for name, refuseFirst := range map[string]bool{
		"refusal before the end": true,
		"end before the refusal": false,
	} {
		t.Run(name, func(t *testing.T) {
			reg, _ := registry(t, 1<<20)
			small := mustCreate(t, reg, 7, Spec{
				Fore:     ask(1, 4<<10, 0, 1),
				Back:     ask(1, 4<<10, 0, 1),
				Callback: sysCallback(),
			})

			one := &core.Conn{}
			if err := small.Back.Bind(one, new(Bound)); err != nil {
				t.Fatalf("Bind answered %v, want nil", err)
			}

			if err := small.Back.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
				t.Fatalf("Send 1 answered %v, want it sent", err)
			}

			// A four-slot session's end leaves recall 9 carried: the one-slot
			// channel, its slot busy, cannot take it yet.
			big := mustCreate(t, reg, 7, Spec{
				Fore:     ask(1, 4<<10, 0, 1),
				Back:     ask(4, 4<<10, 0, 1),
				Callback: sysCallback(),
			})
			if err := big.Back.Bind(&core.Conn{}, new(Bound)); err != nil {
				t.Fatalf("Bind answered %v, want nil", err)
			}

			if err := big.Back.Send(context.Background(), []cb.Argop{recallOf(9)}); err != nil {
				t.Fatalf("Send 9 answered %v, want it sent", err)
			}

			reg.Destroy(context.Background(), big.ID)

			if got, want := carriedIDs(&small.lim.carried), []byte{9}; !bytes.Equal(got, want) {
				t.Fatalf("the client carries recalls %v, want %v before the one-slot session's end", got, want)
			}

			xid := slotXID(t, small.Back, 0)
			if refuseFirst {
				refuse(t, small.Back, one, 0)

				if got := onSlot(small.Back, 0); got != 9 {
					t.Fatalf("the freed slot holds recall %d, want the carried 9", got)
				}
			}

			reg.Destroy(context.Background(), small.ID)

			if !refuseFirst && small.Back.Reply(one, wire.Reply{XID: xid, Stat: wire.AcceptSystemErr}) {
				t.Error("the ended channel applied a refusal under the XID its end forgot")
			}

			if got, want := sortedCarried(&small.lim.carried), []byte{1, 9}; !bytes.Equal(got, want) {
				t.Errorf("the client carries recalls %v, want %v", got, want)
			}
		})
	}
}

// A session's end takes the calls the client refused at the RPC level before
// those still held or in flight: taking a call in flight retires its slot,
// and once every slot is retired the channel is silent and drops its refused
// calls. Slot 1 is retired by NFS4ERR_BADSLOT and recall 1 is refused on slot
// 0, which frees it for recall 3; taking recall 3 then retires the last slot,
// so recall 1 is carried only if it was taken first.
func TestDestroyTakesTheRefusedCallsBeforeTheHeldOnes(t *testing.T) {
	reg, _ := registry(t, 1<<20)
	sess := mustCreate(t, reg, 7, Spec{
		Fore:     ask(1, 4<<10, 0, 1),
		Back:     ask(2, 4<<10, 0, 1),
		Callback: sysCallback(),
	})

	one := &core.Conn{}
	if err := sess.Back.Bind(one, new(Bound)); err != nil {
		t.Fatalf("Bind answered %v, want nil", err)
	}

	for _, id := range []byte{1, 2} {
		if err := sess.Back.Send(context.Background(), []cb.Argop{recallOf(id)}); err != nil {
			t.Fatalf("Send of recall %d answered %v, want it sent", id, err)
		}
	}

	sess.Back.mu.Lock()
	refused, badSlot := sess.Back.tab[0].call.xid, sess.Back.tab[1].call.xid
	sess.Back.mu.Unlock()

	if !sess.Back.Reply(one, answered(t, sess.Back, badSlot, 1, wire.NFS4ErrBadSlot, 1)) {
		t.Fatal("Reply applied no NFS4ERR_BADSLOT answer to recall 2 on slot 1")
	}

	if !sess.Back.Reply(one, wire.Reply{XID: refused, Stat: wire.AcceptSystemErr}) {
		t.Fatal("Reply applied no SYSTEM_ERR refusal of recall 1 on slot 0")
	}

	if err := sess.Back.Send(context.Background(), []cb.Argop{recallOf(3)}); err != nil {
		t.Fatalf("Send of recall 3 answered %v, want it sent on the freed slot 0", err)
	}

	if got := onSlot(sess.Back, 0); got != 3 {
		t.Fatalf("slot 0 holds recall %d before the session's end, want 3", got)
	}

	reg.Destroy(context.Background(), sess.ID)

	sess.lim.carried.mu.Lock()

	var got []byte
	for _, c := range sess.lim.carried.calls {
		got = append(got, c.op.Recall.Stateid.Other[0])
	}

	sess.lim.carried.mu.Unlock()

	if want := []byte{1, 3}; !bytes.Equal(got, want) {
		t.Errorf("the client carries recalls %v, want %v: the refused recall 1 is taken before the held recall 3 silences the channel", got, want)
	}
}

// raceRounds is how many times TestRefusalRacingDestroyIsCarriedOnce races a
// refusal against a session's end: enough that, on more than one CPU, the
// refusal lands inside the session's end's take of the channel's calls many
// times over.
const raceRounds = 3000

// A recall the client refuses at the RPC level while DESTROY_SESSION ends its
// session, the two applied concurrently as a connection's records are, is
// carried to the client's next back channel exactly once: refused before the
// session's end takes its calls, or in flight when it does, never lost between
// the two (RFC 8881 sections 2.10.6.2 and 18.37.3).
//
// The two goroutines race only when they run at once, so on one CPU the test
// cannot reach the take's middle and is skipped rather than passed.
func TestRefusalRacingDestroyIsCarriedOnce(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("the refusal and the session's end race only on more than one CPU; GOMAXPROCS is 1")
	}

	for round := range raceRounds {
		reg, _ := registry(t, 1<<20)
		sess := mustCreate(t, reg, 7, Spec{
			Fore:     ask(1, 4<<10, 0, 1),
			Back:     ask(2, 4<<10, 0, 1),
			Callback: sysCallback(),
		})

		one := &core.Conn{}
		if err := sess.Back.Bind(one, new(Bound)); err != nil {
			t.Fatalf("round %d: Bind answered %v, want nil", round, err)
		}

		if err := sess.Back.Send(context.Background(), []cb.Argop{recallOf(1)}); err != nil {
			t.Fatalf("round %d: Send answered %v, want it sent", round, err)
		}

		sess.Back.mu.Lock()
		xid := sess.Back.tab[0].call.xid
		sess.Back.mu.Unlock()

		var wg sync.WaitGroup

		start := make(chan struct{})

		wg.Go(func() {
			<-start
			sess.Back.Reply(one, wire.Reply{XID: xid, Stat: wire.AcceptSystemErr})
		})
		wg.Go(func() {
			<-start
			reg.Destroy(context.Background(), sess.ID)
		})

		close(start)
		wg.Wait()

		sess.lim.carried.mu.Lock()

		var got []byte
		for _, c := range sess.lim.carried.calls {
			got = append(got, c.op.Recall.Stateid.Other[0])
		}

		sess.lim.carried.mu.Unlock()

		if want := []byte{1}; !bytes.Equal(got, want) {
			t.Fatalf("round %d: the client carries recalls %v, want %v", round, got, want)
		}
	}
}
