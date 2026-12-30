package node_test

import (
	"testing"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/adapter"
)

// The node hands its adapters the installation's ID, the same on every node,
// and its own ID, so an NFSv4.1 client is told a server scope and owner that
// are the installation's and a minor ID that is the node's (RFC 21 section
// 3.3): neither is zero.
func TestNodeFillsTheAdaptersServerIdentity(t *testing.T) {
	h := nodetest.New(t)
	in, err := h.Store().Installation(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	got := h.Node().AdapterServer()
	if got == (adapter.Server{}) {
		t.Fatal("the adapters' Deps.Server is zero")
	}

	want := adapter.Server{Installation: in.ID, Node: h.NodeID()}
	if got != want {
		t.Errorf("Deps.Server = %x, want the installation %x and the node %x", got, in.ID, h.NodeID())
	}
}

// The node hands its adapters the epoch its start raised, which its record holds,
// so the sessions they name are told from an earlier process's (RFC 22 section
// 4.3).
func TestNodeFillsTheAdaptersNodeEpoch(t *testing.T) {
	h := nodetest.New(t)
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Stop(t) })
	rec, _, err := h.Store().Nodes().Node(t.Context(), h.NodeID())
	if err != nil {
		t.Fatal(err)
	}
	epoch := h.Node().AdapterDeps().NodeEpoch
	if epoch == nil {
		t.Fatal("Deps.NodeEpoch is not set")
	}
	if got := epoch(); got == 0 || got != rec.Epoch {
		t.Errorf("Deps.NodeEpoch = %d, want the %d of the node's record", got, rec.Epoch)
	}
}
