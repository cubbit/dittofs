package node_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

// A metadata store whose KV calls fail for 30 s, the store's window (RFC 16
// §8.3), raises metadata_store_unhealthy in the node's health naming this
// node, and clears it once the window passes with none. Catches the store's
// conditions never added to the evaluator, the condition left without the
// node's ID, and the store's window read from a clock other than the node's.
func TestAFailingMetadataStoreIsUnhealthyOnTheNode(t *testing.T) {
	const window = 30 * time.Second
	h := nodetest.New(t, nodetest.Faults())
	injected := errors.New("injected store failure")
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpUpdate, Key: "*", Action: sim.FaultAction{Err: injected}})
	if err != nil {
		t.Fatal(err)
	}
	h.KV().SetFault(sched)
	unhealthy := func() []health.Condition {
		return slices.DeleteFunc(h.Node().Conditions(), func(c health.Condition) bool { return c.Name != "metadata_store_unhealthy" })
	}
	for i := range 3 {
		if i > 0 {
			h.Clock().Advance(window / 2)
		}
		if _, err := h.Node().Meta().NextID(t.Context(), metadata.IDClient); !errors.Is(err, injected) {
			t.Fatalf("an update through the node's store with the KV failing: %v, want %v", err, injected)
		}
	}
	want := health.Subject{Scope: health.ScopeNode, ID: nodeID(h)}
	if got := unhealthy(); len(got) != 1 || got[0].Subject != want {
		t.Fatalf("the node's health after %v of failed calls: %+v, want one metadata_store_unhealthy on %+v", window, got, want)
	}
	h.KV().SetFault(nil)
	h.Clock().Advance(window + time.Second)
	if got := unhealthy(); len(got) != 0 {
		t.Errorf("the node's health %v after the last failure: %+v, want no metadata_store_unhealthy", window+time.Second, got)
	}
}
