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
// included, or is a day old or more, and otherwise writes nothing; a modify time
// a client set ahead keeps every read moving it. A move is one key and
// changes nothing else in the record, the change time and the version clients
// validate by among them; the read, its GetAttr and the store agree on the
// time. The reader holds no right to write the file or the share.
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
		a.count.Take()
		got := a.read(t, a.carol, vfs.Anonymous(a.h))
		if n := a.count.Take().Sets; n != sets {
			t.Errorf("%s wrote %d keys, want %d", c.name, n, sets)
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
// share, of an immutable file, through an open that suspends the access time,
// and when the store refuses the move; the next read without that moves it.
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
			a.must(t, errOf(a.fs.Store.Files().SetAttrs(t.Context(), a.fs.Admin, a.h, entity.Attrs{}.WithFlags(f), nil, nil)))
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
		{name: "a read whose move the store refuses", read: func(t *testing.T, a *accessFixture) {
			full, err := sim.NewSchedule(1, a.clk, sim.Rule{Op: kvtest.OpSet, Key: "*", Action: sim.FaultAction{Err: errors.New("the store is full")}})
			a.must(t, err)
			a.kv.SetFault(full)
			was := a.record(t, a.h).Access
			if got := a.read(t, a.carol, vfs.Anonymous(a.h)).Access; !got.Equal(was) {
				t.Errorf("the read answered the access time %v the store refused, want %v", got, was)
			}
			a.kv.SetFault(nil)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newAccessFixture(t)
			if c.set != nil {
				c.set(t, a)
			}
			was := a.record(t, a.h).Access
			c.read(t, a)
			if got := a.record(t, a.h).Access; !got.Equal(was) {
				t.Errorf("%s moved the access time from %v to %v", c.name, was, got)
			}
			if c.clear != nil {
				c.clear(t, a)
			}
			all(t, a)
			if got := a.record(t, a.h).Access; !got.After(was) {
				t.Errorf("the next read after %s left the access time at %v", c.name, got)
			}
		})
	}
}

// Reads side by side that all found the access time behind write it once, and
// each answers the time written.
func TestReadsSideBySideMoveTheAccessTimeOnce(t *testing.T) {
	a := newAccessFixture(t)
	const readers = 8
	var in, done sync.WaitGroup
	in.Add(readers)
	a.on(contenttest.OpRead, func(entity.FileID) { in.Done(); in.Wait() })
	a.count.Take()
	var got [readers]vfs.ReadResult
	var errs [readers]error
	for i := range readers {
		done.Go(func() {
			got[i], errs[i] = a.Read(t.Context(), a.carol, vfs.Anonymous(a.h), 0, make([]byte, 1))
		})
	}
	done.Wait()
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
