package node_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/journal"
)

// buildDurable is an smbNode for the rows below, its journal opened with extra after the
// harness's own options.
func buildDurable(t *testing.T, extra ...journal.Option) *smbNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	return buildSMBNode(t, nil, extra)
}

// RFC 22 section 18's "§9.4 stability", its first step: with the metadata store committing
// nothing, appends write-through WRITEs to a new file are each answered a success. Catches
// a stable append that waits for a metadata transaction, which recovery makes for it from
// the journal. The journal keeps stalledSpares, as in
// TestStableAppendsAreAnsweredWithTheStoreStalled.
func TestSMBStableAppendsAreAnsweredWithTheStoreStalled(t *testing.T) {
	js := fillSettings(0)
	js.SpareTarget = stalledSpares
	n := buildDurable(t, journal.WithSettings(js))
	f := n.file(t, "appends")
	o := n.open(t, n.sh, "appends")
	store := n.holdCommits(t)
	var last []byte
	for k := range appends {
		last = pattern(fmt.Sprint("smb", k), appendLen)
		if f := o.writes(t, uint64(k*appendLen), last, true).answered(t); f.err != nil || f.status != smbOK {
			t.Fatalf("write-through append %d with the store stalled was answered %v, want STATUS_SUCCESS", k, f)
		}
	}
	store.release()
	n.has(t, f.Handle, (appends-1)*appendLen, last, "the last append")
}

// "§9.4 stability", its other steps: with the store committing nothing, a write-through
// WRITE over committed bytes, and the FLUSH after an unstable one, get STATUS_PENDING and
// no success before the store commits. Catches an overwrite answered stable before its
// existence commit, which recovery could not tell from the bytes under it.
func TestAnSMBStableOverwriteWaitsForItsExistenceCommit(t *testing.T) {
	n := buildDurable(t)
	const what = "a store that commits nothing"
	old, over := []byte("committed bytes, overwritten"), []byte("new bytes over committed ones")
	through, unstable := n.stored(t, "through", old), n.stored(t, "unstable", old)
	c := n.connect(t, 16)
	a, b := c.open(t, n.sh, "through"), c.open(t, n.sh, "unstable")
	store := n.holdCommits(t)
	sent := []*smbSent{a.writes(t, 0, over, true)}
	b.writes(t, 0, over, false).atOnce(t, "the unstable overwrite", smbOK)
	sent = append(sent, b.flushes(t))
	for _, s := range sent {
		s.waits(t, what)
	}
	for _, s := range sent {
		s.outlives(t, what, 3*time.Second)
	}
	store.release()
	for _, s := range sent {
		s.ends(t, what+", now committing", smbOK, 0)
	}
	n.has(t, through.Handle, 0, over, "the write-through overwrite")
	n.has(t, unstable.Handle, 0, over, "the flushed overwrite")
}

// "§9.4 loss reaches FLUSH", its first step: the journal loses an unstable WRITE's sync
// window under two opens of its file. The next FLUSH of each is STATUS_IO_DEVICE_ERROR and
// the one after a success, and what is written again reads back. Catches a loss that one
// open's client is not told of, or is told of at every later FLUSH.
func TestALostSyncWindowFailsOneFlushOfEachOpen(t *testing.T) {
	n := buildDurable(t)
	data := []byte("unstable bytes the failed window lost")
	f := n.file(t, "lost")
	opens := []*smbOpen{n.open(t, n.sh, "lost"), n.open(t, n.sh, "lost")}
	fail := n.failWindows(t)
	fail.arm()
	opens[0].writes(t, 0, data, false).atOnce(t, "the unstable WRITE", smbOK)
	for _, step := range []struct {
		what   string
		status uint32
	}{{"first", smbIODeviceError}, {"second", smbOK}} {
		for i, o := range opens {
			o.flushes(t).atOnce(t, fmt.Sprintf("open %d's %s FLUSH after the loss", i, step.what), step.status)
		}
	}
	fail.failedOnce(t, "the FLUSHes")
	opens[0].writes(t, 0, data, false).atOnce(t, "the WRITE sent again", smbOK)
	opens[0].flushes(t).atOnce(t, "its FLUSH", smbOK)
	n.has(t, f.Handle, 0, data, "the WRITE sent again")
}
