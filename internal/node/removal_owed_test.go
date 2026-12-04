package node_test

import (
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// damageJournal plants, in the stopped node's device, a segment cut short and
// the one after it, which names it: the journal then opens owing the
// metadata reconcile.
func damageJournal(t *testing.T, h *nodetest.Harness, dev string) {
	t.Helper()

	id, err := h.Store().Lifecycle().JournalID(t.Context(), h.NodeID(), entity.JournalDir(dev))
	if err != nil {
		t.Fatalf("read the journal identity: %v", err)
	}

	seam, err := kit.NewSeam(dev)
	if err != nil {
		t.Fatal(err)
	}

	n := newestID(t, seam)

	for seg, b := range map[uint64][]byte{
		n + 1: make([]byte, 20),
		n + 2: raw.SegmentHeader{Identity: id, ID: n + 2, Predecessor: n + 1}.Bytes(),
	} {
		if err := plant(t, seam, fmt.Sprintf("%020d.seg", seg), b); err != nil {
			t.Fatalf("plant segment %d: %v", seg, err)
		}
	}
}

// keptRefused reports whether the engine's Stats name share id refused.
func keptRefused(h *nodetest.Harness, id entity.ShareID) bool {
	return h.Node().Engine().Stats().Shares[id].Refused != nil
}

// A node over a journal that owes the metadata reconcile starts, refuses the
// share that stays after every start, and still finishes the removal of the
// other: at its mark, found by Start and run at its step 3, and midway, begun
// on the refused node and cut by a restart.
func TestAShareIsRemovedFromAJournalThatOwesAReconcile(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, midway := range []bool{false, true} {
		name := "at its mark"
		if midway {
			name = "midway"
		}

		t.Run(name, func(t *testing.T) {
			h, dev := harnessDevice(t, nil)

			started(t, h)

			configure(t, h, storeA)
			sh := createShare(t, h, "sh", storeA)
			kept := createShare(t, h, "kept", storeA)
			caughtUp(t, h)
			h.Restart(t)
			damageJournal(t, h, dev)

			var op entity.Operation

			if midway {
				g := gateRunner(h)
				defer g.release()

				started(t, h)

				if !keptRefused(h, kept.ID) {
					t.Fatal("the first start serves the share that stays, want it refused")
				}

				op = deleteShare(t, h, sh)
				g.took(t)
				g.offloaded(t, sh.ID)
				h.Restart(t)
			} else {
				op = deleteShare(t, h, sh)
			}

			started(t, h)

			if !keptRefused(h, kept.ID) {
				t.Error("the last start serves the share that stays, want it refused")
			}

			if got := ended(t, h, op.ID); got.State != entity.OpSucceeded {
				t.Errorf("the deletion ended %v, want %v", got.State, entity.OpSucceeded)
			}
		})
	}
}
