package node_test

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/vfs"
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

// "§9.4 loss reaches FLUSH", its open that is taken back: the window is lost under a durable
// open, whose connection then goes before a FLUSH. The first FLUSH through the open taken back
// is STATUS_IO_DEVICE_ERROR and the next a success. Catches a reconnect that starts the open
// afresh, whose client is never told that its WRITE was lost.
func TestALostSyncWindowFailsOneFlushOfAnOpenTakenBack(t *testing.T) {
	n := buildDurable(t)
	f := n.file(t, "lost")
	lost := n.durable(t, "lost")
	fail := n.failWindows(t)
	fail.arm()
	lost.writes(t, 0, []byte("unstable bytes the failed window lost"), false).atOnce(t, "the unstable WRITE", smbOK)
	if _, err := n.h.Node().Service().Commit(t.Context(), rootCall(), vfs.Anonymous(f.Handle), 0, 0); err != nil {
		t.Fatalf("another client's COMMIT, which syncs the window: %v", err)
	}
	fail.failedOnce(t, "another client's COMMIT")

	back := n.takesBack(t, lost, "lost")
	back.flushes(t).atOnce(t, "the first FLUSH once the open is taken back", smbIODeviceError)
	back.flushes(t).atOnce(t, "the second", smbOK)
}

// "§6.4 durable across primary loss" and RFC 20 section 7.5's "§3.2 reconnect": a durable open
// is taken back when its connection alone was lost, and what was written through it unstable
// is there. Once the node is lost it is gone, STATUS_OBJECT_NAME_NOT_FOUND. Catches a durable
// open given back over WRITEs the node lost, and one lost with its connection.
func TestADurableOpenGoesWithTheNodeAndNotWithItsConnection(t *testing.T) {
	n := buildDurable(t)
	n.file(t, "f")
	data := []byte("unstable bytes no FLUSH followed")
	lost := n.durable(t, "f")
	lost.writes(t, 0, data, false).atOnce(t, "the unstable WRITE", smbOK)
	back := n.takesBack(t, lost, "f")
	back.has(t, data, "the WRITE before the connection was lost")
	back.writes(t, uint64(len(data)), data, false).atOnce(t, "an unstable WRITE through the open taken back", smbOK)
	back.has(t, append(data, data...), "the WRITEs on either side of the lost connection")

	n.crash(t)
	on := n.machine(t, 1, 16).after(t, back.ID).on(t, n.sh)
	on.sends(t, smbCreate, 1, smbAsking(smbOpenBody("f"), 0, smbTaken(back, 1, false))).atOnce(t, "a reconnect of a durable open once the node was lost", smbNameNotFound)
}

// "§6.4, §9.4 stable on persistent", but for its volume, which the container's test writes: a
// persistent open is write-through, and stays so when a SET_INFO asks otherwise, so an unstable
// WRITE through it outlives the node. Catches one that stops writing through.
func TestAPersistentOpenStaysWriteThrough(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	n := buildAvailable(t, nil)
	f := n.file(t, "f")
	o := n.machine(t, 1, 16).signedIn(t).on(t, n.sh).also(t, smbAsking(smbOpenBody("f"), 0, smbKept(1, true)))
	for _, when := range []string{"as its CREATE made it", "once a SET_INFO clears it"} {
		if got := o.queries(t, smbFileMode); got != smbWriteThrough {
			t.Errorf("a persistent open's mode, %s: %#x, want write-through, %#x", when, got, smbWriteThrough)
		}
		o.does(t, smbSetInfo, smbSetInfoBody(o.id, smbFileMode, make([]byte, 4)))
	}
	data := []byte("bytes the client never asked to be stable")
	o.writes(t, 0, data, false).atOnce(t, "the unstable WRITE", smbOK)
	n.crash(t)
	n.has(t, f.Handle, 0, data, "the WRITE through the persistent open")
}

// has checks that o's file starts with want, by a READ through o: one through another open would
// take o's oplock back, and with it what keeps o once its connection is lost.
func (o *smbOpen) has(t *testing.T, want []byte, what string) {
	t.Helper()
	if f := o.reads(t, 0, len(want)).answered(t); f.err != nil || f.status != smbOK || !bytes.Equal(smbDataRead(f.body), want) {
		t.Errorf("%s: a READ was answered %v with %q, want %q", what, f, smbDataRead(f.body), want)
	}
}

// durable is a durable open of the file at path in n's share, under a batch oplock, on a
// connection of its own.
func (n *smbNode) durable(t *testing.T, path string) *smbOpen {
	t.Helper()
	return n.machine(t, 1, 16).signedIn(t).on(t, n.sh).also(t, smbAsking(smbOpenBody(path), smbBatch, smbKept(1, false)))
}

// takesBack is lost, which durable made of path, taken back on a new connection of its machine,
// whose session ends the one it was made by.
func (n *smbNode) takesBack(t *testing.T, lost *smbOpen, path string) *smbOpen {
	t.Helper()
	return n.machine(t, 1, 16).after(t, lost.ID).on(t, n.sh).also(t, smbAsking(smbOpenBody(path), 0, smbTaken(lost, 1, false)))
}
