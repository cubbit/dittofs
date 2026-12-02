package rpcclient_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/rpcclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// A result that finds the queue full is dropped and counted, never sent; one
// whose host cannot be reached is dropped and counted once its call fails.
func TestAQueueCountsEachResultItDrops(t *testing.T) {
	from := netip.MustParseAddr("127.0.0.3")
	h := startHost(t, "127.0.0.2", nil)
	c := rpcclient.New(nfsclient.DialHosts(h), newClock(), conns(t))

	full := rpcclient.NewQueue(c, 0)
	full.Send(from, h.Addr, wire.ProgNLM, wire.VersNLM4, procGranted, nil)
	if n := rpcclient.Dropped(full); n != 1 {
		t.Errorf("a full queue counted %d results dropped, want 1", n)
	}

	q := rpcclient.NewQueue(c, 4)
	q.Send(from, h.Addr, wire.ProgNLM, wire.VersNLM4, procGranted, nil)
	until(t, h, "the queued result's call", func() bool { return calls(h, nfsclient.ServiceNLM) == 1 })
	q.Send(from, netip.MustParseAddr("127.0.0.9"), wire.ProgNLM, wire.VersNLM4, procGranted, nil)
	deadline := time.Now().Add(waitFor)
	for rpcclient.Dropped(q) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the queue counted %d results dropped, want 1, the unreachable host's", rpcclient.Dropped(q))
		}
		time.Sleep(time.Millisecond)
	}
	if n := calls(h, nfsclient.ServiceNLM); n != 1 {
		t.Errorf("the answering host received %d calls, want 1: the full queue's result was sent", n)
	}
}
