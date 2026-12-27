package node_test

import (
	"testing"

	"github.com/cubbit/dittofs/internal/node/nodetest"
)

// A default node, offload off, builds its engine with no Salvage, so it runs
// no salvage round: its stranded tags stay held as before and nothing is
// exported. A node that hands its engine a Salvage fails here.
func TestTheNodesEngineRunsNoSalvage(t *testing.T) {
	h := nodetest.New(t)
	if h.Node().Engine().Salvages() {
		t.Error("the node's engine runs the salvage rounds, want none until offload is on")
	}
}
