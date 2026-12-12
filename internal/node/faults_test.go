package node_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// faultNode is a started node built with nodetest.Faults, serving one share
// that lets everyone read and write and squashes nobody, so rootCall lays
// out and reads its files.
type faultNode struct {
	h    *nodetest.Harness
	sh   entity.Share
	root vfs.Handle
}

func newFaultNode(t *testing.T) *faultNode {
	t.Helper()
	h := nodetest.New(t, nodetest.Faults(), nodetest.Watch())
	configure(t, h, storeA)
	sh := createShare(t, h, "faults", storeA)
	cp := h.Store().ControlPlane()
	if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatalf("grant everyone the share: %v", err)
	}
	pol, err := cp.ExportPolicy(t.Context(), sh.ID)
	if err != nil {
		t.Fatal(err)
	}
	pol.Squash = entity.SquashNone
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatal(err)
	}
	started(t, h)
	caughtUp(t, h)
	return &faultNode{h: h, sh: sh, root: entity.NewHandle(sh.ID, sh.Root)}
}

// file creates the regular file name in the share's root, mode 0666.
func (n *faultNode) file(t *testing.T, name string) vfs.CreateResult {
	t.Helper()
	r, err := n.h.Node().Service().Create(t.Context(), rootCall(), n.root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return r
}

// A write the journal synced outlives a crash under the node, and one it did
// not sync does not: the node built again over what the crash left reads the
// first back and not the second. A crash that stopped the node cleanly, or
// left the unsynced bytes on the device, reads both.
func TestCrashKeepsOnlyTheSyncedWrite(t *testing.T) {
	n := newFaultNode(t)
	ctx := t.Context()
	synced, unsynced := n.file(t, "synced"), n.file(t, "unsynced")
	data := []byte("written before the crash")
	fs := n.h.Node().Service()
	if _, err := fs.Write(ctx, rootCall(), vfs.Anonymous(synced.Handle), 0, data, vfs.FileSync); err != nil {
		t.Fatalf("FILE_SYNC write of synced: %v", err)
	}
	if _, err := fs.Write(ctx, rootCall(), vfs.Anonymous(unsynced.Handle), 0, data, vfs.Unstable); err != nil {
		t.Fatalf("unstable write of unsynced: %v", err)
	}

	n.h.Crash(t)
	if err := n.h.Node().Start(ctx); err != nil {
		t.Fatalf("Start after the crash: %v", err)
	}
	caughtUp(t, n.h)

	fs = n.h.Node().Service()
	got := make([]byte, len(data))
	if rd, err := fs.Read(ctx, rootCall(), vfs.Anonymous(synced.Handle), 0, got); err != nil || !bytes.Equal(got[:rd.N], data) {
		t.Errorf("read of synced after the crash: got %q, %v; want %q", got[:rd.N], err, data)
	}
	got = make([]byte, len(data))
	// The write is lost whole: a store ahead of the journal, which only a
	// crashed node's stop could leave, reads as acknowledged writes lost.
	if rd, err := fs.Read(ctx, rootCall(), vfs.Anonymous(unsynced.Handle), 0, got); err != nil || rd.N != 0 {
		t.Errorf("read of unsynced after the crash: got %q, %v; want no bytes and no error, the write lost whole", got[:rd.N], err)
	}
}

// errIndex is the store's answer to the one read the fault fails.
var errIndex = errors.New("the file's record could not be read")

// A fault set on the harness's KV reaches the node's service: one failed read
// of a file's record fails the GetAttr that makes it, and the next GetAttr,
// the fault spent, is served. A KV wrapper beside the node's path fails
// nothing.
func TestKVFaultReachesTheService(t *testing.T) {
	n := newFaultNode(t)
	ctx := t.Context()
	f := n.file(t, "f")
	_, id, err := f.Handle.Parse()
	if err != nil {
		t.Fatalf("parse f's handle: %v", err)
	}
	record := keys.Describe(keys.ID(keys.ID([]byte{keys.KindF}, n.sh.ID[:]), id[:]))
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpGet, Key: record, Count: 1, Action: sim.FaultAction{Err: errIndex}})
	if err != nil {
		t.Fatalf("fault schedule: %v", err)
	}
	n.h.KV().SetFault(sched)

	fs := n.h.Node().Service()
	if _, err := fs.GetAttr(ctx, rootCall(), f.Handle); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("GetAttr with the record's read failed: got %v, want %v", err, vfserr.ErrUnavailable)
	}
	if _, err := fs.GetAttr(ctx, rootCall(), f.Handle); err != nil {
		t.Errorf("GetAttr once the fault is spent: got %v, want success", err)
	}
}
