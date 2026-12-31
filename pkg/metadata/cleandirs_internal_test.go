package metadata

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// foldAll runs the store's fold until it answers no more.
func foldAll(t *testing.T, s *Store) {
	t.Helper()
	for more, calls := true, 0; more; calls++ {
		if calls == 1000 {
			t.Fatal("FoldDeltas still answers More after 1000 calls")
		}
		fd, err := s.Nodes().FoldDeltas(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		more = fd.More
	}
}

// sameDirGet reports a difference between two Gets of one directory in the
// fields its deltas carry.
func sameDirGet(t *testing.T, what string, got, want entity.File) {
	t.Helper()
	if !got.Modify.Equal(want.Modify) || !got.Change.Equal(want.Change) || got.Version != want.Version || got.Subdirs != want.Subdirs {
		t.Errorf("%s: got modify %v change %v version %d subdirs %d, want %v %v %d %d", what,
			got.Modify, got.Change, got.Version.Counter(), got.Subdirs,
			want.Modify, want.Change, want.Version.Counter(), want.Subdirs)
	}
}

// dirRead reads d, the entry "d" of root and its only one, by one reader.
type dirRead func(ctx context.Context, s *Store, id entity.Identity, root, d entity.Handle) (entity.File, error)

// dirReads are the reads that answer a directory's attributes.
var dirReads = map[string]dirRead{
	"Get": func(ctx context.Context, s *Store, id entity.Identity, _, d entity.Handle) (entity.File, error) {
		return s.Files().Get(ctx, id, d)
	},
	"Lookup": func(ctx context.Context, s *Store, id entity.Identity, root, _ entity.Handle) (entity.File, error) {
		_, d, err := s.Namespace().Lookup(ctx, id, root, []byte("d"))
		return d, err
	},
	"LookupEntry": func(ctx context.Context, s *Store, id entity.Identity, root, _ entity.Handle) (entity.File, error) {
		l, err := s.Namespace().LookupEntry(ctx, id, root, []byte("d"))
		return l.File, err
	},
	"Named": func(ctx context.Context, s *Store, _ entity.Identity, root, _ entity.Handle) (entity.File, error) {
		_, d, _, err := s.Namespace().Named(ctx, root, []byte("d"))
		return d, err
	},
	"EntriesPlus": func(ctx context.Context, s *Store, id entity.Identity, root, _ entity.Handle) (entity.File, error) {
		for l, err := range s.Namespace().EntriesPlus(ctx, id, root, 0) {
			return l.File, err
		}
		return entity.File{}, nil
	},
}

// A directory whose deltas the fold emptied reads the same without the scan
// of its deltas as with it, by every reader, and the scan is skipped: one
// read call fewer, counted by a wrapper that passes every call to the real
// store. A store opened again over the same records knows nothing clean, so
// it scans once, and skips from then on.
func TestCleanDirectoryReadSkipsTheDeltaScan(t *testing.T) {
	for name, read := range dirReads {
		t.Run(name, func(t *testing.T) { cleanReadSkips(t, read) })
	}
}

func cleanReadSkips(t *testing.T, read dirRead) {
	var c *kv.Counting
	f := newContentFix(t, func(db kv.KV) kv.KV { c = &kv.Counting{KV: db}; return c })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	dh, _, err := ns.Create(ctx, id, root, []byte("d"), Dir(0o755))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, _, err := ns.Create(ctx, id, dh, fmt.Appendf(nil, "s%d", i), Dir(0o755)); err != nil {
			t.Fatal(err)
		}
	}
	get := func(s *Store) (entity.File, int) {
		t.Helper()
		c.TakeReads()
		d, err := read(ctx, s, id, root, dh)
		if err != nil {
			t.Fatal(err)
		}
		return d, c.TakeReads()
	}

	scanned, scanReads := get(f.s)
	foldAll(t, f.s)
	skipped, skipReads := get(f.s)
	sameDirGet(t, "read of the folded directory against the unfolded one", skipped, scanned)
	if skipped.Subdirs != 3 {
		t.Errorf("Subdirs of the folded directory: got %d, want 3", skipped.Subdirs)
	}
	if skipReads != scanReads-1 {
		t.Errorf("read calls of a folded directory's read: got %d, want %d, one fewer than the %d of one that scans its deltas", skipReads, scanReads-1, scanReads)
	}

	reopened, err := Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	// The first name read loads the share's name rules, which is not d's.
	if _, _, found, err := reopened.Namespace().Named(ctx, root, []byte("none")); err != nil || found {
		t.Fatalf("Named of a missing name: found %v, %v; want not found", found, err)
	}
	first, firstReads := get(reopened)
	again, againReads := get(reopened)
	sameDirGet(t, "first read after reopening", first, scanned)
	sameDirGet(t, "second read after reopening", again, scanned)
	if firstReads != scanReads || againReads != skipReads {
		t.Errorf("read calls of reads after reopening: got %d then %d, want %d (a scan) then %d (the scan skipped)", firstReads, againReads, scanReads, skipReads)
	}
}

// pauseKV pauses an Update that sets a key under prefix twice: once its
// function returned, inside the transaction, and once the transaction
// committed, before Update returns to its caller. Armed by viewOnce, it
// pauses the next View before it takes its snapshot. At each pause it sends
// the stage on reached and waits on resume.
type pauseKV struct {
	kv.KV
	prefix   []byte
	viewOnce atomic.Bool
	reached  chan string
	resume   chan struct{}
}

func (p *pauseKV) View(ctx context.Context, fn func(kv.Reader) error) error {
	if p.viewOnce.CompareAndSwap(true, false) {
		p.reached <- "before the snapshot"
		<-p.resume
	}
	return p.KV.View(ctx, fn)
}

type pauseTxn struct {
	kv.Txn
	prefix []byte
	hit    *bool
}

func (t pauseTxn) Set(k, v []byte) error {
	if t.prefix != nil && bytes.HasPrefix(k, t.prefix) {
		*t.hit = true
	}
	return t.Txn.Set(k, v)
}

func (p *pauseKV) Update(ctx context.Context, fn func(kv.Txn) error) error {
	var hit bool
	err := p.KV.Update(ctx, func(tx kv.Txn) error {
		hit = false
		err := fn(pauseTxn{Txn: tx, prefix: p.prefix, hit: &hit})
		if hit {
			p.reached <- "in the transaction"
			<-p.resume
		}
		return err
	})
	if hit {
		p.reached <- "committed"
		<-p.resume
	}
	return err
}

// A Get racing a write into a directory known clean never misses the
// write's delta, for every write that adds one: while the write's
// transaction is open, a Get that scans and finds nothing must not mark the
// directory clean, and once it has committed, before the call returns, a
// Get must read its delta.
func TestCleanDirectoryGetSeesAConcurrentWrite(t *testing.T) {
	type op func(ctx context.Context, ns Namespace, id entity.Identity, d, o, x entity.Handle) error
	for name, write := range map[string]op{
		"create": func(ctx context.Context, ns Namespace, id entity.Identity, d, _, _ entity.Handle) error {
			_, _, err := ns.Create(ctx, id, d, []byte("late"), Regular(0o644))
			return err
		},
		"link": func(ctx context.Context, ns Namespace, id entity.Identity, d, _, x entity.Handle) error {
			return ns.Link(ctx, id, d, []byte("linked"), x)
		},
		"unlink": func(ctx context.Context, ns Namespace, id entity.Identity, d, _, _ entity.Handle) error {
			_, err := ns.Unlink(ctx, id, d, []byte("early"), nil)
			return err
		},
		"rename into": func(ctx context.Context, ns Namespace, id entity.Identity, d, o, _ entity.Handle) error {
			_, err := ns.Rename(ctx, id, o, []byte("x"), d, []byte("moved"), nil)
			return err
		},
		"rename out of": func(ctx context.Context, ns Namespace, id entity.Identity, d, o, _ entity.Handle) error {
			_, err := ns.Rename(ctx, id, d, []byte("early"), o, []byte("out"), nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) { cleanDirectoryRace(t, write) })
	}
}

func cleanDirectoryRace(t *testing.T, write func(ctx context.Context, ns Namespace, id entity.Identity, d, o, x entity.Handle) error) {
	const waitBackstop = 10 * time.Second
	p := &pauseKV{reached: make(chan string), resume: make(chan struct{})}
	f := newContentFix(t, func(db kv.KV) kv.KV { p.KV = db; return p })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	dh, _, err := ns.Create(ctx, id, root, []byte("d"), Dir(0o755))
	if err != nil {
		t.Fatal(err)
	}
	oh, _, err := ns.Create(ctx, id, root, []byte("o"), Dir(0o755))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ns.Create(ctx, id, dh, []byte("early"), Regular(0o644)); err != nil {
		t.Fatal(err)
	}
	xh, _, err := ns.Create(ctx, id, oh, []byte("x"), Regular(0o644))
	if err != nil {
		t.Fatal(err)
	}
	foldAll(t, f.s)
	get := func() entity.File {
		t.Helper()
		d, err := f.s.Files().Get(ctx, id, dh)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	clean := get()

	share, dir, err := dh.Parse()
	if err != nil {
		t.Fatal(err)
	}
	p.prefix = deltasPrefix(share, dir)
	done := make(chan error, 1)
	go func() { done <- write(ctx, ns, id, dh, oh, xh) }()
	at := func(want string) {
		t.Helper()
		select {
		case got := <-p.reached:
			if got != want {
				t.Fatalf("write paused %s, want %s", got, want)
			}
		case <-time.After(waitBackstop):
			t.Fatalf("write never paused %s", want)
		}
	}
	newer := func(what string, d entity.File) {
		t.Helper()
		if !d.Modify.After(clean.Modify) || d.Version.Counter() <= clean.Version.Counter() {
			t.Errorf("%s: got modify %v version %d, want later than %v and above %d, the write's delta",
				what, d.Modify, d.Version.Counter(), clean.Modify, clean.Version.Counter())
		}
	}

	at("in the transaction")
	sameDirGet(t, "Get while the write's transaction is open", get(), clean)
	p.resume <- struct{}{}
	at("committed")
	newer("Get after the write committed, before the call returned", get())
	p.resume <- struct{}{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(waitBackstop):
		t.Fatal("write never returned")
	}
	p.prefix = nil
	newer("Get after the call returned", get())
}

// A read of a clean directory that took its mark before a create began, and
// its snapshot after the create returned, reads the create's delta: the
// directory is judged against the mark once the snapshot is fixed. It holds
// for a read that finds the directory by its name as for Get.
func TestCleanDirectoryReadSeesACreateBeforeItsSnapshot(t *testing.T) {
	for name, read := range dirReads {
		t.Run(name, func(t *testing.T) { createBeforeSnapshot(t, read) })
	}
}

func createBeforeSnapshot(t *testing.T, read dirRead) {
	const waitBackstop = 10 * time.Second
	p := &pauseKV{reached: make(chan string), resume: make(chan struct{})}
	f := newContentFix(t, func(db kv.KV) kv.KV { p.KV = db; return p })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	dh, _, err := ns.Create(ctx, id, root, []byte("d"), Dir(0o755))
	if err != nil {
		t.Fatal(err)
	}
	foldAll(t, f.s)
	clean, err := read(ctx, f.s, id, root, dh)
	if err != nil {
		t.Fatal(err)
	}

	type got struct {
		d   entity.File
		err error
	}
	done := make(chan got, 1)
	p.viewOnce.Store(true)
	go func() {
		d, err := read(ctx, f.s, id, root, dh)
		done <- got{d, err}
	}()
	select {
	case <-p.reached:
	case <-time.After(waitBackstop):
		t.Fatal("the read never paused before its snapshot")
	}
	if _, _, err := ns.Create(ctx, id, dh, []byte("late"), Regular(0o644)); err != nil {
		t.Fatal(err)
	}
	p.resume <- struct{}{}
	var r got
	select {
	case r = <-done:
	case <-time.After(waitBackstop):
		t.Fatal("the read never returned")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !r.d.Modify.After(clean.Modify) || r.d.Version.Counter() <= clean.Version.Counter() {
		t.Errorf("a read whose snapshot followed the create: got modify %v version %d, want later than %v and above %d, the create's delta",
			r.d.Modify, r.d.Version.Counter(), clean.Modify, clean.Version.Counter())
	}
}

// afterSnapshot runs between once the next View has its snapshot, before the
// View's function reads.
type afterSnapshot struct {
	kv.KV
	between func()
}

func (a *afterSnapshot) View(ctx context.Context, fn func(kv.Reader) error) error {
	between := a.between
	a.between = nil
	return a.KV.View(ctx, func(r kv.Reader) error {
		if between != nil {
			between()
			between = nil
		}
		return fn(r)
	})
}

// A read whose snapshot precedes the fold that cleaned the directory scans
// it, since that snapshot still holds the deltas and a record without them:
// every reader takes its mark before its snapshot.
func TestDirectoryReadSeesTheDeltasAFoldRemovedAfterItsSnapshot(t *testing.T) {
	for name, read := range dirReads {
		t.Run(name, func(t *testing.T) {
			a := &afterSnapshot{}
			f := newContentFix(t, func(db kv.KV) kv.KV { a.KV = db; return a })
			ctx := context.Background()
			id, root := foldAdmin(t, f)
			dh, _, err := f.s.Namespace().Create(ctx, id, root, []byte("d"), Dir(0o755))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.s.Namespace().Create(ctx, id, dh, []byte("sub"), Dir(0o755)); err != nil {
				t.Fatal(err)
			}
			a.between = func() { foldAll(t, f.s) }
			d, err := read(ctx, f.s, id, root, dh)
			if err != nil {
				t.Fatal(err)
			}
			if d.Subdirs != 1 {
				t.Errorf("Subdirs read beside a fold after the snapshot: got %d, want 1", d.Subdirs)
			}
		})
	}
}

// A create that commits after a fold's transaction, before the fold marks the
// directory clean, is read by the next Get: the fold takes its mark before
// its snapshot.
func TestAFoldMarksNoDirectoryCleanPastALaterCreate(t *testing.T) {
	const waitBackstop = 10 * time.Second
	p := &pauseKV{reached: make(chan string), resume: make(chan struct{})}
	f := newContentFix(t, func(db kv.KV) kv.KV { p.KV = db; return p })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	dh, _, err := ns.Create(ctx, id, root, []byte("d"), Dir(0o755))
	if err != nil {
		t.Fatal(err)
	}
	foldAll(t, f.s) // leaves d the one directory to fold
	if _, _, err := ns.Create(ctx, id, dh, []byte("early"), Dir(0o755)); err != nil {
		t.Fatal(err)
	}
	share, dir, err := dh.Parse()
	if err != nil {
		t.Fatal(err)
	}
	p.prefix = fileKey(share, dir) // the record, which the fold rewrites
	done := make(chan error, 1)
	go func() { _, err := f.s.Nodes().FoldDeltas(ctx); done <- err }()
	for _, want := range []string{"in the transaction", "committed"} {
		select {
		case got := <-p.reached:
			if got != want {
				t.Fatalf("fold paused %s, want %s", got, want)
			}
		case <-time.After(waitBackstop):
			t.Fatalf("fold never paused %s", want)
		}
		if want == "committed" {
			p.prefix = nil // the create is not to pause
			if _, _, err := ns.Create(ctx, id, dh, []byte("late"), Dir(0o755)); err != nil {
				t.Fatal(err)
			}
		}
		p.resume <- struct{}{}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(waitBackstop):
		t.Fatal("the fold never returned")
	}
	d, err := f.s.Files().Get(ctx, id, dh)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subdirs != 2 {
		t.Errorf("Subdirs after a create that followed the fold's transaction: got %d, want 2", d.Subdirs)
	}
}

// A directory a fold found clean after a read took its mark is not skipped by
// that read, whose snapshot may hold the deltas the fold removed; nor does a
// scan mark a directory clean when a write on it was in flight at the scan's
// mark, or its entry was dropped since. A mark taken later skips it. An entry
// with a write in flight is not dropped.
func TestDirStatesJudgeAReadByItsMark(t *testing.T) {
	share, dir := entity.NewShareID(), entity.NewFileID()
	h, ref := entity.NewHandle(share, dir), dirRef{share, dir}
	s := &Store{}
	d := &s.dirStates

	s.beginDirWrite(h)
	during := d.mark()
	if d.markClean(during, ref); d.skip(d.mark(), ref) {
		t.Error("skip after a scan that ended with a write in flight: got true, want false")
	}
	s.endDirWrite(h)
	if d.markClean(during, ref); d.skip(d.mark(), ref) {
		t.Error("skip after a scan whose mark a write was in flight at: got true, want false")
	}
	before := d.mark()
	if d.markClean(before, ref); d.skip(before, ref) {
		t.Error("skip by a read whose mark precedes the clean scan: got true, want false")
	}
	if !d.skip(d.mark(), ref) {
		t.Error("skip by a read whose mark follows the clean scan: got false, want true")
	}

	busyDir := entity.NewFileID()
	busy := dirRef{share, busyDir}
	s.beginDirWrite(entity.NewHandle(share, busyDir))
	stale := d.mark()
	for range dirStatesMax { // the last one finds the map full and drops ref
		s.beginDirWrite(entity.NewHandle(share, entity.NewFileID()))
	}
	if d.markClean(stale, ref); d.skip(d.mark(), ref) {
		t.Error("skip after a scan older than the drop of its directory's entry: got true, want false")
	}
	if d.markClean(d.mark(), busy); d.skip(d.mark(), busy) {
		t.Error("skip of a directory whose write was in flight over a drop: got true, want false")
	}
	if d.markClean(d.mark(), ref); !d.skip(d.mark(), ref) {
		t.Error("skip after a scan newer than the drop of its directory's entry: got false, want true")
	}
}
