package openstate

import (
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

// recorded reports whether c's record is still in the store.
func (f *fixture) recorded(t *testing.T, c Caller) bool {
	t.Helper()
	_, err := f.fs.Store.Clients().Get(ctx, c.Client)
	if err != nil && !merrs.IsNotFoundError(err) {
		t.Fatal(err)
	}
	return err == nil
}

// A process that ends sends no Disconnect, so the clients it served stay listed
// in it, and none need ever come back to name its record. The next one's first
// sweep releases those that hold nothing: a machine's and a guest's, one that held
// a volatile open included. One whose persistent open was restored goes once that
// open's Timeout closes it, one whose client is back stays, and an NFS client's is
// not touched, as its lease ends it. Catches a record kept for ever, one released
// under an open or a session, and one its client may still reclaim under.
func TestRecordsAnEndedProcessLeftAreReleased(t *testing.T) {
	f := newFixture(t)
	idle, held, back := f.caller(t, smbMachine("idle")), f.caller(t, smbMachine("held")), f.caller(t, smbMachine("back"))
	visitor, _ := f.guestSession(t, "session 1")
	nfs := f.caller(t, nfsAs("nfs", entity.RecoverStatus))
	if _, err := f.AddSession(ctx, nfs.Client, entity.NodeID{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	on := entity.SessionRef{ID: 1}
	f.mustOpen(t, idle, anyFile(), OpenRequest{Access: rd, Session: on})
	disk, r := f.fileIn(t, "disk")
	r.Access = rd
	f.mustOpen(t, held, disk, keep(r, entity.DurabilityPersistent, on, time.Hour, 1))

	g := f.restart(t)
	g.caller(t, smbMachine("back"))
	g.sweep(ctx)
	g.Stop() // waits for the steps the sweep started
	for name, c := range map[string]Caller{"a machine's": idle, "a guest's": visitor} {
		if g.recorded(t, c) {
			t.Errorf("%s record is kept after a restart's first sweep, want it released", name)
		}
	}
	for name, c := range map[string]Caller{"a persistent open's client": held, "a client that is back": back, "an NFS client": nfs} {
		if !g.recorded(t, c) {
			t.Errorf("the record of %s is released, want it kept", name)
		}
	}

	if rec, err := g.fs.Store.Clients().Get(ctx, nfs.Client); err != nil || len(rec.Reach.Sessions) != 1 {
		t.Errorf("the NFS client's record is now %+v, %v; want it as it was left", rec, err)
	}

	h := g.restart(t)
	h.releaseLeftBehind(ctx)
	if h.recorded(t, back) {
		t.Error("a client that came back and was left again keeps its record")
	}
	h.idle(time.Hour)
	h.releaseLeftBehind(ctx)
	if h.recorded(t, held) {
		t.Error("a record outlives its last open's Timeout, want it released at the next sweep")
	}
}

// A record waits for every shard it marks, whose restored opens may be its
// client's, though its open in a served one ends meanwhile, and is released at the
// first sweep after the last of them is served. Catches a record released while a
// share is still starting, by one failed read of it too, one forgotten since it could
// not be released at once, and every client's record read again at each sweep while
// one waits.
func TestALeftRecordWaitsForItsShards(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	pc := f.caller(t, smbMachine("pc"))
	for _, s := range []ShardID{1, 7} {
		f.mustOpen(t, pc, in(s), OpenRequest{Access: rd, Session: entity.SessionRef{ID: 1}})
	}
	file, r := f.fileIn(t, "disk")
	r.Access = rd
	f.mustOpen(t, pc, file, keep(r, entity.DurabilityPersistent, entity.SessionRef{ID: 1}, time.Hour, 1))
	f.Stop()
	g := reopenServing(t, fs, f.clock, []ShardID{0, 1})
	g.releaseLeftBehind(ctx)
	st.reads.Store(0)
	st.readAt.Store(1 << 40) // never reached: the store only counts its reads
	g.releaseLeftBehind(ctx)
	st.readAt.Store(0)
	if n := st.reads.Load(); n != 0 {
		t.Errorf("a sweep that can release nothing read the store %d times, want none once the records are listed", n)
	}
	g.idle(time.Hour) // the restored open's Timeout
	st.reads.Store(0)
	st.once.Store(true)
	st.readAt.Store(1)
	g.releaseLeftBehind(ctx)
	if st.readAt.Swap(0) != 0 {
		t.Fatal("the sweep after an open's end read no record")
	}
	if !g.recorded(t, pc) {
		t.Fatal("a record that could not be read is taken for one that marks no shard")
	}
	g.releaseLeftBehind(ctx)
	if !g.recorded(t, pc) {
		t.Fatal("the record is released with a shard it marks not served")
	}
	if err := g.Recovery().ServeShard(ctx, fs.Share.ID, 7, instances.Add(1)); err != nil {
		t.Fatal(err)
	}
	g.releaseLeftBehind(ctx)
	if g.recorded(t, pc) {
		t.Error("the record is kept with every shard it marks served and nothing held")
	}
}

// taking makes r an open under one app instance at version, which a later version's
// open takes over.
func taking(r OpenRequest, version uint64) OpenRequest {
	r.Durable.Instance, r.MaxRead = AppInstance{ID: [16]byte{9}, Version: [2]uint64{1, version}}, true
	return r
}

// A client whose last session ended with a durable open disconnected has no
// Disconnect left to release its record, so the sweep after that open ends does,
// whatever ended it. Catches a record kept until the node restarts, and one released
// under its open.
func TestARecordGoesWithItsDisconnectedOpen(t *testing.T) {
	const timeout = time.Hour
	on := entity.SessionRef{ID: 1}
	for name, c := range map[string]struct {
		kept entity.Durability
		ends func(*testing.T, *fixture, FileKey, OpenRequest)
	}{
		"its Timeout passed": {entity.DurabilityDurable, func(_ *testing.T, f *fixture, _ FileKey, _ OpenRequest) {
			f.idle(timeout)
		}},
		"another client's open broke its grant": {entity.DurabilityDurable, func(t *testing.T, f *fixture, file FileKey, r OpenRequest) {
			f.mustOpen(t, f.caller(t, smbMachine("other")), file, keep(r, entity.DurabilityNone, on, 0, 0))
		}},
		"another client took its app instance over": {entity.DurabilityPersistent, func(t *testing.T, f *fixture, file FileKey, r OpenRequest) {
			f.mustOpen(t, f.caller(t, smbMachine("other")), file, taking(keep(r, entity.DurabilityPersistent, on, timeout, 2), 6))
		}},
		"its share was removed": {entity.DurabilityDurable, func(t *testing.T, f *fixture, _ FileKey, _ OpenRequest) {
			if err := f.Recovery().DropShare(ctx, f.fs.Share.ID, ShareRemoved, netip.Addr{}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			file, r := f.fileIn(t, "disk")
			r.Access, r.Want = rd|wr, rwh
			pc := f.leaves(t, file, taking(keep(r, c.kept, on, timeout, 1), 5))
			f.releaseLeftBehind(ctx)
			if !f.recorded(t, pc) {
				t.Fatal("the record is released while its client's open can be reconnected")
			}
			c.ends(t, f, file, r)
			f.releaseLeftBehind(ctx)
			if f.recorded(t, pc) {
				t.Error("the record is kept with its client's last open ended and no session left")
			}
		})
	}
}

// leaves is a machine that opened file as r and ended its last session, r's.
func (f *fixture) leaves(t *testing.T, file FileKey, r OpenRequest) Caller {
	t.Helper()
	pc := f.caller(t, smbMachine("pc"))
	f.mustOpen(t, pc, file, r)
	rec, err := f.Record(ctx, pc.Client)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Disconnect(ctx, pc.Client, r.Session, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(r.Session))}); err != nil {
		t.Fatal(err)
	}
	return pc
}

// A record that could not be read once its client's open ended is read at the next
// sweep, and no sweep reads one with nothing to release. Catches a failed read that
// leaves the record until a restart, and a read at each sweep for every client that
// closed a file.
func TestAFailedReadOfAnIdleRecordIsRepeated(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	on := entity.SessionRef{ID: 1}
	file, r := f.fileIn(t, "disk")
	r.Access, r.Want = rd|wr, rwh
	pc := f.leaves(t, file, keep(r, entity.DurabilityDurable, on, time.Hour, 1))
	f.releaseLeftBehind(ctx) // lists the records, as the first sweep does
	f.idle(time.Hour)
	st.readAt.Store(1)
	f.releaseLeftBehind(ctx)
	st.readAt.Store(0)
	if !f.recorded(t, pc) {
		t.Fatal("the record is gone with its read failing")
	}
	f.releaseLeftBehind(ctx)
	if f.recorded(t, pc) {
		t.Error("the record is kept once the store works again")
	}

	live := f.caller(t, smbMachine("live"))
	f.close(t, live, f.mustOpen(t, live, anyFile(), OpenRequest{Access: rd, Session: on}))
	st.reads.Store(0)
	st.readAt.Store(1 << 40) // never reached: the store only counts its reads
	f.releaseLeftBehind(ctx)
	st.readAt.Store(0)
	if n := st.reads.Load(); n != 0 {
		t.Errorf("a sweep with nothing to release read the store %d times, want none", n)
	}
}

// A left record that holds a restored open is released at the sweep after that open
// closes: another client's create took the open's app instance over, or its Timeout
// passed, and the store refused the first release. Catches a record let go of while
// it held something, which nothing looks at again.
func TestALeftRecordGoesOnceItsOpenCloses(t *testing.T) {
	const timeout = time.Hour
	for name, closes := range map[string]func(*testing.T, *fixture, *failing, FileKey, OpenRequest){
		"taken over": func(t *testing.T, g *fixture, _ *failing, file FileKey, r OpenRequest) {
			other := g.caller(t, smbMachine("other"))
			g.mustOpen(t, other, file, taking(keep(r, entity.DurabilityPersistent, s1, timeout, 2), 6))
		},
		"timed out, the release refused": func(t *testing.T, g *fixture, st *failing, _ FileKey, _ OpenRequest) {
			g.idle(timeout)
			g.onLeaving(func() { st.fail.Store(true) })
			g.releaseLeftBehind(ctx)
			g.onLeaving(nil)
			if !st.fail.Swap(false) {
				t.Fatal("no release was tried at the sweep after the Timeout")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fs, st := failingFS(t)
			f := reopen(t, fs, &fakeClock{})
			pc := f.caller(t, smbMachine("pc"))
			file, r := f.fileIn(t, "disk")
			r.Access = rd
			f.mustOpen(t, pc, file, taking(keep(r, entity.DurabilityPersistent, s1, timeout, 1), 5))
			g := f.restart(t)
			g.idle(leasePeriod) // past grace, inside the open's Timeout
			g.releaseLeftBehind(ctx)
			closes(t, g, st, file, r)
			if !g.recorded(t, pc) {
				t.Fatal("the record is gone before the sweep that follows")
			}
			g.releaseLeftBehind(ctx)
			if g.recorded(t, pc) {
				t.Error("the record is kept with its last open closed, want it released at the next sweep")
			}
		})
	}
}

// A session listed between the check of a left record and its release keeps it.
// Catches a connected client's record deleted under it.
func TestAConnectKeepsALeftRecord(t *testing.T) {
	f := newFixture(t)
	pc := f.caller(t, smbMachine("pc"))
	g := f.restart(t)
	raced := false
	g.onLeaving(func() {
		raced = true
		rec, err := g.fs.Store.Clients().Get(ctx, pc.Client)
		if err == nil {
			_, err = g.AddSession(ctx, pc.Client, entity.NodeID{}, rec.Adapter, rec.Adapter)
		}
		if err != nil {
			t.Errorf("the racing listing: %v", err)
		}
	})
	g.releaseLeftBehind(ctx)
	if !raced {
		t.Fatal("no release was tried")
	}
	if !g.recorded(t, pc) {
		t.Error("the record of a client listed meanwhile is gone")
	}
}

// A store that fails the listing, or one release, has the next sweep do it.
// Catches a failure that leaves every record, or that one, for ever.
func TestAFailedReleaseOfALeftRecordIsRepeated(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	pc := f.caller(t, smbMachine("pc"))
	g := f.restart(t)
	for _, c := range []struct {
		name string
		fail func()
	}{
		{"the listing", func() { st.reads.Store(0); st.readAt.Store(1) }},
		{"the release", func() { st.fail.Store(true) }},
	} {
		c.fail()
		g.releaseLeftBehind(ctx)
		st.readAt.Store(0)
		st.fail.Store(false)
		if !g.recorded(t, pc) {
			t.Fatalf("with %s failing, the record is gone", c.name)
		}
	}
	g.releaseLeftBehind(ctx)
	if g.recorded(t, pc) {
		t.Error("the record is kept once the store works again")
	}
}
