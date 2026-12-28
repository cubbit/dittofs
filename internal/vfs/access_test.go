package vfs

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// accessFixture is a file f of the administrator's, mode 0644, made by an
// exclusive create and holding accessData, in a fixture whose store, content and filesystem read one clock only the test
// advances, and whose store counts its writes beneath its faults.
type accessFixture struct {
	*attrs
	h     vfs.Handle
	clk   *sim.TestClock
	count *kv.Counting
	kv    *kvtest.FaultKV
	admin vfs.Call
	carol vfs.Call // reads f by its mode alone, under a share grant of read
}

// accessData is f's content.
const accessData = "accessed"

// tick is an ordinary pause between two operations, far below a day.
const tick = time.Minute

func newAccessFixture(t *testing.T) *accessFixture {
	t.Helper()
	a := &accessFixture{clk: sim.NewTestClock(time.Unix(1_000_000, 0))}
	fs := metadatatest.NewFS(t, func(tb testing.TB) kv.KV {
		// The ceiling is raised on real time, so it is put past every advance.
		db, err := badgerkv.Open(badgerkv.Options{Clock: a.clk.Now, CeilingAhead: 100 * accessAge})
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() { _ = db.Close() })
		a.count = &kv.Counting{KV: db}
		a.kv = kvtest.NewFaultKV(a.count)
		return a.kv
	})
	f := newFixtureOver(t, Deps{Clock: a.clk}, fs)
	f.content = contentOver(a.clk, fs.Store, fs.Share.ID)
	f.engine = contenttest.Faults(f.content)
	f.Filesystem.engine = f.engine
	s := startShares(t, f, nil)
	a.attrs, a.admin = &attrs{shares: s}, proven(fs.Admin.Principal, inLab)
	a.carol = proven(s.user(t, "carol", "", s.share, entity.AccessRead).Principal, inLab)
	made, err := a.Create(t.Context(), a.admin, fs.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644), Verifier: &[8]byte{1}})
	a.must(t, err)
	a.h = made.Handle
	a.write(t)
	a.must(t, f.engine.CommitExistence(t.Context(), a.share, fileOf(a.h)))
	a.clk.Advance(tick)
	return a
}

// write writes f's content as the administrator, staged and not committed.
func (a *accessFixture) write(t *testing.T) {
	t.Helper()
	_, err := a.Write(t.Context(), a.admin, vfs.Anonymous(a.h), 0, []byte(accessData), vfs.Unstable)
	a.must(t, err)
}

// store stores the access times held.
func (a *accessFixture) store(t *testing.T) {
	t.Helper()
	a.must(t, a.atimes.store(t.Context(), a.fs.Store.Files()))
}

// answered is the access time GetAttr answers of f.
func (a *accessFixture) answered(t *testing.T) time.Time {
	t.Helper()
	f, err := a.GetAttr(t.Context(), a.admin, a.h)
	a.must(t, err)
	return f.Access
}

// read reads all of f as c through ref and answers the file the read
// answers.
func (a *accessFixture) read(t *testing.T, c vfs.Call, ref vfs.OpenRef) vfs.File {
	t.Helper()
	buf := make([]byte, len(accessData))
	r, err := a.Read(t.Context(), c, ref, 0, buf)
	if err != nil || string(buf[:r.N]) != accessData {
		t.Fatalf("Read: %q, %v, want %q", buf[:r.N], err, accessData)
	}
	return r.File
}

// Under the relative policy a read moves the access time to the server's
// when it is not newer than the modify or the change time, staged writes'
// included, or is a day old or more; a modify time a client set ahead keeps
// every read moving it. No read writes to the store: the time is stored later,
// one key a move, and changes nothing else in the record, the change time and
// the version clients validate by among them. The read, its GetAttr and, once
// stored, the store agree on the time. The reader holds no right to write the
// file or the share.
func TestAReadMovesTheAccessTimeRelatively(t *testing.T) {
	a := newAccessFixture(t)
	ctx := t.Context()
	for _, c := range []struct {
		name  string
		do    func() error
		wait  time.Duration
		moves bool
	}{
		{"the first read after a write", nil, 0, true},
		{"a second read", nil, tick, false},
		{"a read after a staged write", func() error { a.write(t); return nil }, tick, true},
		{"a read once that write committed", func() error { return a.engine.CommitExistence(ctx, a.share, fileOf(a.h)) }, tick, false},
		{"a read after a chmod", func() error {
			return errOf(a.SetAttr(ctx, a.admin, vfs.Target{H: a.h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(0o604)}))
		}, tick, true},
		{"a read just under a day after the last move", nil, accessAge - time.Nanosecond, false},
		{"a read a day after it", nil, time.Nanosecond, true},
		{"a read after a client set the modify time ahead", func() error {
			return errOf(a.SetAttr(ctx, a.admin, vfs.Target{H: a.h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithModify(a.clk.Now().Add(time.Hour))}))
		}, tick, true},
		{"a second read before that modify time", nil, tick, true},
	} {
		if c.do != nil {
			a.must(t, c.do())
		}
		a.clk.Advance(c.wait)
		before, err := a.GetAttr(ctx, a.carol, a.h)
		a.must(t, err)
		want, sets := a.record(t, a.h), 0
		if c.moves {
			want.Access, sets = a.clk.Now(), 1
		}
		a.atimes.storing.Lock() // the background store, if its delay passed, waits
		a.count.Take()
		got := a.read(t, a.carol, vfs.Anonymous(a.h))
		if n := a.count.Take().Sets; n != 0 {
			t.Errorf("%s wrote %d keys before it answered, want none", c.name, n)
		}
		held, err := a.GetAttr(ctx, a.carol, a.h)
		a.must(t, err)
		if !held.Access.Equal(got.Access) {
			t.Errorf("GetAttr after %s, before its time is stored: access %v, the read answered %v", c.name, held.Access, got.Access)
		}
		a.count.Take()
		a.atimes.storing.Unlock()
		a.store(t)
		if n := a.count.Take().Sets; n != sets {
			t.Errorf("storing the time of %s wrote %d keys, want %d", c.name, n, sets)
		}
		rec := a.record(t, a.h)
		if d := rec.Access.Sub(want.Access); d < 0 || d >= time.Microsecond {
			t.Errorf("%s: the stored access time is %v, want %v", c.name, rec.Access, want.Access)
		}
		want.Access = rec.Access
		if !reflect.DeepEqual(rec, want) {
			t.Errorf("%s changed more than the access time:\n got %+v\nwant %+v", c.name, rec, want)
		}
		if !got.Access.Equal(rec.Access) {
			t.Errorf("%s answered the access time %v, the store holds %v", c.name, got.Access, rec.Access)
		}
		after, err := a.GetAttr(ctx, a.carol, a.h)
		a.must(t, err)
		if !after.Access.Equal(rec.Access) || after.Version != before.Version || !after.Change.Equal(before.Change) || !after.Modify.Equal(before.Modify) {
			t.Errorf("GetAttr after %s: access %v version %v change %v modify %v; want %v %v %v %v", c.name,
				after.Access, after.Version, after.Change, after.Modify, rec.Access, before.Version, before.Change, before.Modify)
		}
	}
}

// A read that would move the access time leaves it, and still answers as any
// read does, when it asks no byte, when the engine fails it, in a read-only
// share, of an immutable file, and through an open that suspends the access
// time; the next read without that moves it.
func TestAReadThatLeavesTheAccessTime(t *testing.T) {
	policy := func(readOnly bool) func(*testing.T, *accessFixture) {
		return func(t *testing.T, a *accessFixture) {
			p, err := a.cp.ExportPolicy(t.Context(), a.share)
			a.must(t, err)
			p.ReadOnly = readOnly
			a.must(t, errOf(a.cp.PutExportPolicy(t.Context(), p, p.Version)))
		}
	}
	flags := func(f entity.FileFlags) func(*testing.T, *accessFixture) {
		return func(t *testing.T, a *accessFixture) {
			a.must(t, errOf(a.fs.Store.Files().SetAttrs(t.Context(), a.fs.Admin, a.h, entity.Attrs{}.WithFlags(f), nil, nil, nil)))
			a.clk.Advance(tick)
		}
	}
	all := func(t *testing.T, a *accessFixture) { a.read(t, a.carol, vfs.Anonymous(a.h)) }
	for _, c := range []struct {
		name        string
		set         func(*testing.T, *accessFixture)
		read, clear func(*testing.T, *accessFixture)
	}{
		{name: "a read of no byte", read: func(t *testing.T, a *accessFixture) {
			a.must(t, errOf(a.Read(t.Context(), a.carol, vfs.Anonymous(a.h), 0, nil)))
		}},
		{name: "a failed read", read: func(t *testing.T, a *accessFixture) {
			a.fail(contenttest.OpRead, vfs.ErrLost)
			if _, err := a.Read(t.Context(), a.carol, vfs.Anonymous(a.h), 0, make([]byte, 1)); err == nil {
				t.Fatal("the read the engine fails succeeded")
			}
			a.fail(contenttest.OpRead, nil)
		}},
		{name: "a read in a read-only share", set: policy(true), read: all, clear: policy(false)},
		{name: "a read of an immutable file", set: flags(entity.FlagImmutable), read: all, clear: flags(entity.FlagAppendOnly)},
		{name: "a read through an open suspending the access time", read: func(t *testing.T, a *accessFixture) {
			pc := a.smb(t, "pc", a.fs.Admin.Principal)
			ref := a.opener(t, pc, "f", entity.ReadData|entity.WriteAttributes)
			a.must(t, errOf(a.SetAttr(t.Context(), pc, vfs.Target{H: a.h, Open: &ref}, vfs.AttrChange{Suspend: entity.TimeAccess})))
			a.read(t, pc, ref)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newAccessFixture(t)
			if c.set != nil {
				c.set(t, a)
			}
			was := a.answered(t)
			c.read(t, a)
			if got := a.answered(t); !got.Equal(was) {
				t.Errorf("%s moved the access time from %v to %v", c.name, was, got)
			}
			if c.clear != nil {
				c.clear(t, a)
			}
			all(t, a)
			if got := a.answered(t); !got.After(was) {
				t.Errorf("the next read after %s left the access time at %v", c.name, got)
			}
		})
	}
}

// Reads side by side that all found the access time behind move it once, and
// each answers the time stored.
func TestReadsSideBySideMoveTheAccessTimeOnce(t *testing.T) {
	a := newAccessFixture(t)
	const readers = 8
	var in, done sync.WaitGroup
	in.Add(readers)
	// Each read then draws its own time, so only the first's may stand.
	a.on(contenttest.OpRead, func(entity.FileID) { in.Done(); in.Wait(); a.clk.Advance(time.Millisecond) })
	a.count.Take()
	var got [readers]vfs.ReadResult
	var errs [readers]error
	for i := range readers {
		done.Go(func() {
			got[i], errs[i] = a.Read(t.Context(), a.carol, vfs.Anonymous(a.h), 0, make([]byte, 1))
		})
	}
	done.Wait()
	a.store(t)
	if n := a.count.Take().Sets; n != 1 {
		t.Errorf("%d reads side by side wrote %d keys, want 1", readers, n)
	}
	want := a.record(t, a.h).Access
	for i := range readers {
		if errs[i] != nil || !got[i].File.Access.Equal(want) {
			t.Errorf("read %d: access time %v, %v, want the stored %v", i, got[i].File.Access, errs[i], want)
		}
	}
}

// refuse has the store refuse every write until the fault is lifted.
func (a *accessFixture) refuse(t *testing.T) (lift func()) {
	t.Helper()
	full, err := sim.NewSchedule(1, a.clk, sim.Rule{Op: kvtest.OpSet, Key: "*", Action: sim.FaultAction{Err: errors.New("the store is full")}})
	a.must(t, err)
	a.kv.SetFault(full)
	return func() { a.kv.SetFault(nil) }
}

// A time the store refuses is still answered, and is stored once the store
// takes it.
func TestAnAccessTimeTheStoreRefusesIsKept(t *testing.T) {
	a := newAccessFixture(t)
	was := a.record(t, a.h).Access
	lift := a.refuse(t)
	moved := a.read(t, a.carol, vfs.Anonymous(a.h)).Access
	if !moved.After(was) {
		t.Fatalf("the read answered the access time %v, want it moved past %v", moved, was)
	}
	if err := a.atimes.store(t.Context(), a.fs.Store.Files()); err == nil {
		t.Fatal("storing the time succeeded on a full store")
	}
	if got := a.answered(t); !got.Equal(moved) {
		t.Errorf("after the store refused it, GetAttr answers the access time %v, want %v", got, moved)
	}
	lift()
	a.store(t)
	if got := a.record(t, a.h).Access; !got.Equal(moved) {
		t.Errorf("the store holds the access time %v once it takes writes, want %v", got, moved)
	}
}

// An access time a client sets replaces the one a read moved, even an earlier
// one, as a backup restoring it sets, and storing the moves does not bring
// the read's back. A set the store refuses leaves the read's.
func TestASetAccessTimeReplacesAReads(t *testing.T) {
	a := newAccessFixture(t)
	set := func(at time.Time) error {
		return errOf(a.SetAttr(t.Context(), a.admin, vfs.Target{H: a.h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithAccess(at)}))
	}
	want := a.record(t, a.h).Access
	moved := a.read(t, a.carol, vfs.Anonymous(a.h)).Access
	lift := a.refuse(t)
	if err := set(want); err == nil {
		t.Fatal("setting the access time succeeded on a full store")
	}
	lift()
	if got := a.answered(t); !got.Equal(moved) {
		t.Errorf("after a refused set, the access time is %v, want the read's %v", got, moved)
	}
	a.must(t, set(want))
	if got := a.answered(t); !got.Equal(want) {
		t.Errorf("after the set, the access time is %v, want %v", got, want)
	}
	a.store(t)
	if got := a.record(t, a.h).Access; !got.Equal(want) {
		t.Errorf("once the moves are stored, the store holds the access time %v, want the one set %v", got, want)
	}
}

// A time is answered by GetAttr, a lookup and a listing while it is only held, and
// when it is stored between a join's two reads.
func TestAHeldAccessTimeIsAnsweredByEveryJoin(t *testing.T) {
	for name, get := range map[string]func(*testing.T, *accessFixture) time.Time{
		"GetAttr": func(t *testing.T, a *accessFixture) time.Time { return a.answered(t) },
		"Lookup": func(t *testing.T, a *accessFixture) time.Time {
			_, f, err := a.Lookup(t.Context(), a.admin, a.fs.Root, []byte("f"))
			a.must(t, err)
			return f.Access
		},
		"LookupEntry": func(t *testing.T, a *accessFixture) time.Time {
			e, err := a.LookupEntry(t.Context(), a.admin, a.fs.Root, []byte("f"), vfs.EntryFile)
			a.must(t, err)
			return e.File.Access
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAccessFixture(t)
			moved := a.read(t, a.carol, vfs.Anonymous(a.h)).Access
			if got := get(t, a); !got.Equal(moved) {
				t.Errorf("the access time answered while held is %v, want the read's %v", got, moved)
			}
			a.pauseJoinsWith(t, func() { a.store(t) })
			if got := get(t, a); !got.Equal(moved) {
				t.Errorf("the access time answered as it is stored is %v, want the read's %v", got, moved)
			}
		})
	}
}

// A serving filesystem stores a read's time accessDelay after it, with no
// other call, and Stop stores one that has not waited as long.
func TestAccessTimesAreStoredInTheBackgroundAndAtStop(t *testing.T) {
	a := newAccessFixture(t)
	armed := a.clk.Armed(accessDelay)
	moved := a.read(t, a.carol, vfs.Anonymous(a.h)).Access
	select {
	case <-armed:
	case <-time.After(30 * time.Second):
		t.Fatal("no store of the read's access time was armed")
	}
	if got := a.record(t, a.h).Access; got.Equal(moved) {
		t.Fatal("the access time was stored before its delay")
	}
	a.clk.Advance(accessDelay)
	for end := time.Now().Add(30 * time.Second); !a.record(t, a.h).Access.Equal(moved); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the store holds the access time %v after the delay, want %v", a.record(t, a.h).Access, moved)
		}
	}
	a.write(t)
	a.clk.Advance(tick)
	moved = a.read(t, a.carol, vfs.Anonymous(a.h)).Access
	a.must(t, a.Drain(t.Context()))
	a.must(t, a.Stop())
	if got := a.record(t, a.h).Access; !got.Equal(moved) {
		t.Errorf("after Stop the store holds the access time %v, want %v", got, moved)
	}
}

// fillAccess holds n more access times, of files that do not exist.
func fillAccess(m *accessMoves, share entity.ShareID, n int, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range n {
		m.to[accessKey{share: share, file: entity.FileID{0xff, byte(i >> 16), byte(i >> 8), byte(i)}}] = at
	}
}

// Half the bound of the times held has them stored with no delay passed: the
// fixture's clock never advances after the read.
func TestHalfTheHeldAccessTimesAreStoredBeforeTheDelay(t *testing.T) {
	a := newAccessFixture(t)
	fillAccess(a.atimes, a.share, maxAccessMoves/2-1, a.clk.Now())
	moved := a.read(t, a.carol, vfs.Anonymous(a.h)).Access
	for end := time.Now().Add(30 * time.Second); !a.record(t, a.h).Access.Equal(moved); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("with half the bound held and no delay passed, the store holds the access time %v, want the read's %v", a.record(t, a.h).Access, moved)
		}
	}
}

// A refused set holds the read's time again, though other reads took its place
// up to the bound meanwhile.
func TestARefusedSetKeepsTheAccessTimeAtTheBound(t *testing.T) {
	m := newAccessMoves(func() {})
	k, at := accessKey{file: entity.FileID{1}}, time.Unix(100, 0)
	if _, held := m.move(k, time.Time{}, at); !held {
		t.Fatal("the read's access time is not held in an empty set")
	}
	undo := m.drop(k)
	fillAccess(m, entity.ShareID{}, maxAccessMoves, at)
	undo()
	if got := m.at(k); !got.Equal(at) {
		t.Errorf("after the refused set, the access time held is %v, want the read's %v", got, at)
	}
}

// Past the bound of the times held, a read stores its own before it answers.
func TestAReadPastTheHeldAccessTimesStoresItsOwn(t *testing.T) {
	a := newAccessFixture(t)
	fillAccess(a.atimes, a.share, maxAccessMoves, a.clk.Now())
	moved := a.read(t, a.carol, vfs.Anonymous(a.h)).Access
	if got := a.record(t, a.h).Access; !got.Equal(moved) {
		t.Errorf("the store holds the access time %v, want the read's %v", got, moved)
	}
	if n := a.atimes.len(); n != maxAccessMoves {
		t.Errorf("%d times held, want the bound of %d", n, maxAccessMoves)
	}
}
