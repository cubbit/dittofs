package node_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	dto "github.com/prometheus/client_model/go"
)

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
		if _, err := ns.Unlink(t.Context(), anAdmin, root, fmt.Appendf(nil, "f%d", i), nil); err != nil {
			t.Fatalf("unlink f%d: %v", i, err)
		}
	}
	timeDeltas := append(keys.ID(keys.ID([]byte{keys.KindF}, sh.ID[:]), sh.Root[:]), keys.FT)
	usageDeltas := append(keys.ID([]byte{keys.KindS}, sh.ID[:]), keys.SUd)
	if storeRows(t, h, timeDeltas) == 0 || storeRows(t, h, usageDeltas) == 0 {
		t.Fatal("no deltas written before the fold turn")
	}

	h.Clock().Advance(node.FoldInterval)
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

// A fold turn that folds everything it found is timed, and the node opens
// its store exporting the store's series: its format, and the transactions
// the node's start ran.
func TestNodeExportsTheStoreSeries(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())
	ch := make(chan []metadata.Folded, 1024)
	h.Node().OnFold(func(calls []metadata.Folded) { ch <- calls })
	started(t, h)
	awaitFold(t, ch)

	mfs, err := h.Metrics().Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	got := map[string]*dto.MetricFamily{}
	for _, mf := range mfs {
		got[mf.GetName()] = mf
	}
	first := func(name string) *dto.Metric {
		if mf := got[name]; mf != nil && len(mf.GetMetric()) > 0 {
			return mf.GetMetric()[0]
		}
		return nil
	}
	if n := first("dittofs_metadata_fold_seconds").GetHistogram().GetSampleCount(); n == 0 {
		t.Errorf("dittofs_metadata_fold_seconds after a fold turn: %d samples, want at least 1", n)
	}
	if v := first("dittofs_metadata_format_version").GetGauge().GetValue(); v != metadata.MaxFormat {
		t.Errorf("dittofs_metadata_format_version = %v, want %d", v, metadata.MaxFormat)
	}
	if mf := got["dittofs_metadata_txn_keys"]; mf == nil || len(mf.GetMetric()) == 0 {
		t.Error("dittofs_metadata_txn_keys after the node's start: no series, want the start's transactions")
	}
}
