package protocol

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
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

	if !b.Bind(one, new(Bound)) {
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
