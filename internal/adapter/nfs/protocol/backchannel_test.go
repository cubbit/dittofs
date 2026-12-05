package protocol

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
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

// A channel two refusals made silent sends its held call on no connection,
// neither on one a bind adds nor on the one left when another unbinds: the
// call stays held for the sweep to drop at its deadline, since an answer to
// it would end the silence. The bind still answers ErrChannelSilent.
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
