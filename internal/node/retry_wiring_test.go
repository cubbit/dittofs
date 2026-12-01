package node_test

import (
	"context"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/nodetest"
)

// A node built through New hands its adapters its own retrier: a call an
// adapter hands to Deps.Retry runs once the first wait on the node's clock ends.
// Catches a node that builds its adapters without one, so a Disconnect that
// failed is dropped and the client's durable opens never get their timeout.
func TestTheNodeBuiltByNewHandsItsAdaptersItsRetrier(t *testing.T) {
	h := nodetest.New(t)

	d := h.Node().AdapterDeps()
	if d.Retry == nil {
		t.Fatal("the adapters' Deps carry no retrier")
	}

	ran := make(chan struct{})
	armed := h.Clock().Armed(time.Second)

	d.Retry(func(context.Context) error {
		close(ran)

		return nil
	})

	select {
	case <-armed:
	case <-time.After(10 * time.Second):
		t.Fatal("no wait of 1 s was set")
	}

	h.Clock().Advance(time.Second)

	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the call handed to Deps.Retry did not run")
	}
}
