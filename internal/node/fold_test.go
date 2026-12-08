package node_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/health/monitor"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// The fold's interval, as the node sets it.
const foldInterval = monitor.IdleEvery

const unfoldedDeltas = "dittofs_metadata_unfolded_deltas"

func awaitFold(t *testing.T, ch <-chan []metadata.Folded) []metadata.Folded {
	t.Helper()
	select {
	case calls := <-ch:
		return calls
	case <-time.After(10 * time.Second):
		t.Fatal("no fold turn within 10 s")
		return nil
	}
}

// storeRows counts the keys under prefix in the node's store.
func storeRows(t *testing.T, h *nodetest.Harness, prefix []byte) int {
	t.Helper()
	n := 0
	if err := h.KV().View(t.Context(), func(r kv.Reader) error {
		for _, err := range r.Scan(prefix, nil) {
			if err != nil {
				return err
			}
			n++
		}
		return nil
	}); err != nil {
		t.Fatalf("count the keys under %x: %v", prefix, err)
	}
	return n
}

// The node folds the deltas creates and removes write without being asked:
// one fold turn after them leaves the directory's time deltas and the
// share's usage deltas empty, and the unfolded gauge at zero.
func TestNodeFoldsTheDeltas(t *testing.T) {
	const files = 20
	h := nodetest.New(t, nodetest.Watch(), nodetest.Faults()) // Faults, for h.KV: no fault is set
	ch := make(chan []metadata.Folded, 1024)
	h.Node().OnFold(func(calls []metadata.Folded) { ch <- calls })
	started(t, h)
	awaitFold(t, ch)

	sh := addShare(t, h)
	createFiles(t, h, sh, 0) // the owner and its grant
	root := entity.NewHandle(sh.ID, sh.Root)
	ns := h.Node().Meta().Namespace()
	for i := range files {
		if _, _, err := ns.Create(t.Context(), anAdmin, root, fmt.Appendf(nil, "f%d", i), metadata.Regular(0o644)); err != nil {
			t.Fatalf("create f%d: %v", i, err)
		}
	}
	for i := 0; i < files; i += 2 {
		if _, err := ns.Unlink(t.Context(), anAdmin, root, fmt.Appendf(nil, "f%d", i)); err != nil {
			t.Fatalf("unlink f%d: %v", i, err)
		}
	}
	timeDeltas := append(keys.ID(keys.ID([]byte{keys.KindF}, sh.ID[:]), sh.Root[:]), keys.FT)
	usageDeltas := append(keys.ID([]byte{keys.KindS}, sh.ID[:]), keys.SUd)
	if storeRows(t, h, timeDeltas) == 0 || storeRows(t, h, usageDeltas) == 0 {
		t.Fatal("no deltas written before the fold turn")
	}

	h.Clock().Advance(foldInterval)
	calls := awaitFold(t, ch)
	if len(calls) == 0 || calls[len(calls)-1].More {
		t.Fatalf("FoldDeltas answers in the turn: got %+v, want a last one with no more", calls)
	}
	for name, pre := range map[string][]byte{"the root's time": timeDeltas, "the share's usage": usageDeltas} {
		if n := storeRows(t, h, pre); n != 0 {
			t.Errorf("%s deltas after a fold turn: got %d, want none", name, n)
		}
	}
	for _, kind := range []string{"dirtime", "usage"} {
		if got := series(t, h, unfoldedDeltas, kind); got != 0 {
			t.Errorf("%s{kind=%q} after the fold turn: got %v, want 0", unfoldedDeltas, kind, got)
		}
	}
}
