package node_test

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// An NFSv3 GETATTR reaches the filesystem through the Service the node hands
// its adapters, and that Service times it: vfs_op_seconds counts one call
// more under op get_attr, protocol nfs3 and outcome ok. Catches the node
// handing adapters the untimed filesystem.
func TestNFSv3CallIsTimedByTheService(t *testing.T) {
	n := newIDNode(t, nil)
	f := n.file(t, "timed", 0o644, entity.Principal{}).Handle
	c := n.dialFrom(t, host(1))
	before := opCalls(t, n, "get_attr", "ok", "nfs3")
	if st, _ := getattr(t, c, nfsclient.AuthSys(0, 0), f, "GETATTR"); st != nfs3OK {
		t.Fatalf("GETATTR: status %d, want NFS3_OK", st)
	}
	if got := opCalls(t, n, "get_attr", "ok", "nfs3") - before; got != 1 {
		t.Errorf("vfs_op_seconds{op=get_attr,protocol=nfs3,outcome=ok} counted %d calls for one GETATTR, want 1", got)
	}
}

// opCalls is how many calls vfs_op_seconds has observed under these labels,
// given in the scrape's order: op, outcome, protocol.
func opCalls(t *testing.T, n *idNode, labels ...string) uint64 {
	t.Helper()
	mfs, err := n.h.Metrics().Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_vfs_op_seconds" {
			continue
		}
	metric:
		for _, m := range mf.GetMetric() {
			for i, l := range m.GetLabel() {
				if i >= len(labels) || l.GetValue() != labels[i] {
					continue metric
				}
			}
			return m.GetHistogram().GetSampleCount()
		}
	}
	return 0
}
