package metadata

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// foldAdmin is an admin of f's share and the share's root handle.
func foldAdmin(t testing.TB, f *cfix) (entity.Identity, entity.Handle) {
	t.Helper()
	ctx := context.Background()
	cp := f.s.ControlPlane()
	admin := entity.User{Principal: entity.Principal{Kind: entity.PrincipalUser, ID: entity.NewPrincipalID()}, Name: "admin"}
	if _, err := cp.PutUser(ctx, admin, 0, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.SetGrant(ctx, entity.ShareGrant{Share: f.share, Principal: admin.Principal, Access: entity.AccessAdmin}, 0); err != nil {
		t.Fatal(err)
	}
	id := entity.Identity{Principal: admin.Principal, Privileged: true}
	root, _, err := f.s.Files().Root(ctx, id, f.share)
	if err != nil {
		t.Fatal(err)
	}
	return id, root
}

// rows counts the keys under prefix.
func (f *cfix) rows(prefix []byte) int {
	f.t.Helper()
	n := 0
	if err := f.s.kv.View(context.Background(), func(r kv.Reader) error {
		for _, err := range r.Scan(prefix, nil) {
			if err != nil {
				return err
			}
			n++
		}
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// RFC 16 §4.4: the store's background fold empties a directory's time
// deltas and a share's usage deltas, in batches, and a directory's Get and
// the share's Usage read the same before and after.
func TestFoldDeltasEmptiesTheDeltas(t *testing.T) {
	const (
		files   = 30
		subdirs = 4
		budget  = 9 // three directory deltas a batch, one usage delta
	)
	f := newContentFix(t, nil)
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	_, rootID, err := root.Parse()
	if err != nil {
		t.Fatal(err)
	}
	ns := f.s.Namespace()
	dh, _, err := ns.Create(ctx, id, root, []byte("d"), Dir(0o755))
	if err != nil {
		t.Fatal(err)
	}
	_, dir, err := dh.Parse()
	if err != nil {
		t.Fatal(err)
	}
	for i := range files {
		if _, _, err := ns.Create(ctx, id, dh, fmt.Appendf(nil, "f%d", i), Regular(0o644)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range subdirs {
		if _, _, err := ns.Create(ctx, id, dh, fmt.Appendf(nil, "s%d", i), Dir(0o755)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < files; i += 2 {
		if _, err := ns.Unlink(ctx, id, dh, fmt.Appendf(nil, "f%d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ns.Unlink(ctx, id, dh, []byte("s0"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.Rename(ctx, id, dh, []byte("f1"), root, []byte("moved"), nil); err != nil {
		t.Fatal(err)
	}
	// Directories written by one kind of call only, so each call's own
	// remember is what the fold relies on: c is only created into, l only
	// linked into.
	only := map[string]entity.FileID{}
	for _, name := range []string{"c", "l"} {
		h, _, err := ns.Create(ctx, id, root, []byte(name), Dir(0o755))
		if err != nil {
			t.Fatal(err)
		}
		if _, only[name], err = h.Parse(); err != nil {
			t.Fatal(err)
		}
		if name == "c" {
			for i := range 3 {
				if _, _, err := ns.Create(ctx, id, h, fmt.Appendf(nil, "c%d", i), Regular(0o644)); err != nil {
					t.Fatal(err)
				}
			}
			continue
		}
		target, _, err := ns.Lookup(ctx, id, dh, []byte("f3"))
		if err != nil {
			t.Fatal(err)
		}
		if err := ns.Link(ctx, id, h, []byte("linked"), target); err != nil {
			t.Fatal(err)
		}
	}

	usagePrefix := shareKey(f.share, keys.SUd)
	if f.rows(deltasPrefix(f.share, dir)) == 0 || f.rows(usagePrefix) == 0 {
		t.Fatal("no deltas written before the fold")
	}
	before, err := f.s.Files().Get(ctx, id, dh)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := f.s.Capacity().Usage(ctx, f.share)
	if err != nil {
		t.Fatal(err)
	}

	f.s.SetKeyBudget(budget)
	var last Folded
	calls := 0
	for more := true; more; calls++ {
		if calls == 1000 {
			t.Fatal("FoldDeltas still answers More after 1000 calls")
		}
		if last, err = f.s.Nodes().FoldDeltas(ctx); err != nil {
			t.Fatal(err)
		}
		more = last.More
	}
	if calls < 2 {
		t.Errorf("FoldDeltas calls at a budget of %d: got %d, want several batches", budget, calls)
	}

	for name, pre := range map[string][]byte{"the directory's": deltasPrefix(f.share, dir), "the root's": deltasPrefix(f.share, rootID), "the share's usage": usagePrefix,
		"the created-into directory's": deltasPrefix(f.share, only["c"]), "the linked-into directory's": deltasPrefix(f.share, only["l"])} {
		if n := f.rows(pre); n != 0 {
			t.Errorf("%s deltas after the fold: got %d, want none", name, n)
		}
	}
	if last.UnfoldedTimes != 0 || last.UnfoldedUsage != 0 {
		t.Errorf("unfolded deltas the last call counted: got %d time and %d usage, want none", last.UnfoldedTimes, last.UnfoldedUsage)
	}
	if n := len(f.s.unfolded.dirs); n != 0 {
		t.Errorf("directories remembered after the fold: got %d, want none", n)
	}
	after, err := f.s.Files().Get(ctx, id, dh)
	if err != nil {
		t.Fatal(err)
	}
	if after.Modify != before.Modify || after.Change != before.Change || after.Version != before.Version || after.Subdirs != before.Subdirs || after.LinkCount() != before.LinkCount() {
		t.Errorf("Get of the directory after the fold: got modify %v change %v version %d subdirs %d links %d, want %v %v %d %d %d",
			after.Modify, after.Change, after.Version.Counter(), after.Subdirs, after.LinkCount(),
			before.Modify, before.Change, before.Version.Counter(), before.Subdirs, before.LinkCount())
	}
	if after.Subdirs != subdirs-1 {
		t.Errorf("Subdirs after the fold: got %d, want %d", after.Subdirs, subdirs-1)
	}
	if got, err := f.s.Capacity().Usage(ctx, f.share); err != nil || got != usage {
		t.Errorf("share usage after the fold: got %+v (%v), want %+v", got, err, usage)
	}
	f.checkUsage()
	f.checkFloor()
}

// hookUpdate runs hook once at the nth Update from its arming: before that
// Update starts, so what the hook commits is in its snapshot, or, with after
// set, once it returned.
type hookUpdate struct {
	kv.KV
	mu    sync.Mutex
	n     int
	after bool
	hook  func()
}

func (h *hookUpdate) arm(n int, after bool, hook func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n, h.after, h.hook = n, after, hook
}

func (h *hookUpdate) Update(ctx context.Context, fn func(kv.Txn) error) error {
	h.mu.Lock()
	var hook func()
	if h.hook != nil {
		if h.n--; h.n == 0 {
			hook, h.hook = h.hook, nil
		}
	}
	after := h.after
	h.mu.Unlock()
	if hook != nil && !after {
		hook()
	}
	err := h.KV.Update(ctx, fn)
	if hook != nil && after {
		hook()
	}
	return err
}

// foldAll calls FoldDeltas until it answers no more, failing the test on an
// error or a directory it reports failed.
func (f *cfix) foldAll() {
	f.t.Helper()
	for calls := 0; ; calls++ {
		if calls == 1000 {
			f.t.Fatal("FoldDeltas still answers More after 1000 calls")
		}
		fd, err := f.s.Nodes().FoldDeltas(context.Background())
		if err != nil || len(fd.Failed) != 0 {
			f.t.Fatalf("FoldDeltas: failed %+v, %v", fd.Failed, err)
		}
		if !fd.More {
			return
		}
	}
}

// remembered reports whether the fold still remembers dir of f's share.
func (f *cfix) remembered(dir entity.FileID) bool {
	f.s.unfolded.mu.Lock()
	defer f.s.unfolded.mu.Unlock()
	_, ok := f.s.unfolded.dirs[dirRef{f.share, dir}]
	return ok
}

// mkdir creates name under parent and returns its handle and FileID.
func mkdir(t *testing.T, f *cfix, id entity.Identity, parent entity.Handle, name string) (entity.Handle, entity.FileID) {
	t.Helper()
	h, _, err := f.s.Namespace().Create(context.Background(), id, parent, []byte(name), Dir(0o755))
	if err != nil {
		t.Fatalf("mkdir %s: %v", name, err)
	}
	_, dir, err := h.Parse()
	if err != nil {
		t.Fatal(err)
	}
	return h, dir
}

// RFC 7 §4.1: the recount the background fold runs while the directory's
// entries change writes a Subdirs that, with the deltas, is the directory's
// subdirectories. Subdirectory a's mkdir writes its delta under a later
// process's ID than its rmdir, as after a restart, so in key order the
// rmdir's -1 folds alone at a budget of one delta a fold and asks for the
// recount; b is created after the recount counted and before it writes.
func TestFoldRecountsWhileEntriesChange(t *testing.T) {
	const oneDelta = 5 // (K-3)/2: one delta a fold
	var h *hookUpdate
	f := newContentFix(t, func(db kv.KV) kv.KV { h = &hookUpdate{KV: db}; return h })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	dh, dir := mkdir(t, f, id, root, "d")
	f.foldAll()

	was := processID
	t.Cleanup(func() { processID = was })
	processID = [24]byte{0: 0xff}
	mkdir(t, f, id, dh, "a")
	processID = [24]byte{}
	if _, err := ns.Unlink(ctx, id, dh, []byte("a"), nil); err != nil {
		t.Fatal(err)
	}
	processID = was

	k := f.s.k
	f.s.SetKeyBudget(oneDelta)
	// Update 1 is d's fold, 2 the recount's write.
	h.arm(2, false, func() { mkdir(t, f, id, dh, "b") })
	fd, err := f.s.Nodes().FoldDeltas(ctx)
	if err != nil || len(fd.Failed) != 0 {
		t.Fatalf("FoldDeltas: failed %+v, %v", fd.Failed, err)
	}
	if fd.Recounted != 1 {
		t.Errorf("directories recounted by the fold that took d below zero: got %d, want 1", fd.Recounted)
	}
	f.s.SetKeyBudget(k)
	f.foldAll()
	got, err := f.s.Files().Get(ctx, id, dh)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subdirs != 1 || got.LinkCount() != 3 {
		t.Errorf("d holding b after the fold: got Subdirs %d, link count %d, want 1 and 3", got.Subdirs, got.LinkCount())
	}
	if f.get(dir).Subdirs != 1 {
		t.Errorf("d's stored Subdirs with every delta folded: got %d, want 1", f.get(dir).Subdirs)
	}
}

// A recount whose directory changes under every count it makes writes
// nothing once it runs out of tries: the directory stays remembered, below
// zero with nothing left to fold, and the next fold recounts it. Here the
// change is a mode change, which rewrites the record and remembers nothing.
func TestFoldRecountsAgainAfterRunningOutOfTries(t *testing.T) {
	var h *hookUpdate
	f := newContentFix(t, func(db kv.KV) kv.KV { h = &hookUpdate{KV: db}; return h })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	dh, dir := mkdir(t, f, id, root, "d")
	mkdir(t, f, id, dh, "s")
	f.foldAll()
	// A corrupt delta taking away three subdirectories, d's only delta.
	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		u := nextUnique()
		v := nextFileVersion(tx, f.get(dir).Version)
		if err := tx.Set(deltaFloorKey(f.share, dir, v, u), encodeEmpty()); err != nil {
			return err
		}
		return tx.Set(deltaKey(f.share, dir, u), encodeDelta(delta{Version: v, Subdirs: -3}))
	}); err != nil {
		t.Fatal(err)
	}
	f.s.remember(dh)

	changes := 0
	var change func()
	change = func() {
		changes++
		mode := uint32(0o755)
		if changes%2 == 1 {
			mode = 0o750
		}
		if _, err := f.s.Files().SetAttrs(ctx, id, dh, entity.Attrs{}.WithMode(mode), nil, nil, nil); err != nil {
			t.Error(err)
		}
		if changes < recountTries {
			h.arm(1, false, change) // the next count's write, as this one is already under way
		}
	}
	// Update 1 is d's fold, 2 the first count's write.
	h.arm(2, false, change)
	fd, err := f.s.Nodes().FoldDeltas(ctx)
	if err != nil || len(fd.Failed) != 0 {
		t.Fatalf("FoldDeltas: failed %+v, %v", fd.Failed, err)
	}
	if changes != recountTries || fd.Recounted != 0 {
		t.Errorf("recount changed under each of its counts: got %d changes and %d recounted, want %d and 0", changes, fd.Recounted, recountTries)
	}
	if !f.remembered(dir) {
		t.Fatal("d remembered after its recount ran out of tries: got false, want true")
	}
	if fd, err = f.s.Nodes().FoldDeltas(ctx); err != nil || fd.Recounted != 1 {
		t.Errorf("the next fold of d: got %d recounted, %v; want 1", fd.Recounted, err)
	}
	if got := f.get(dir); got.Subdirs != 1 {
		t.Errorf("d's Subdirs after the next fold: got %d, want 1", got.Subdirs)
	}
}

// Every call that writes a time delta remembers its directory: one only
// unlinked from since the last fold, and both directories of a rename
// between two untouched since it, are folded empty and forgotten.
func TestFoldFindsEveryWrittenDirectory(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	dirs := map[string]entity.FileID{}
	hs := map[string]entity.Handle{}
	for _, name := range []string{"unlinked", "from", "to"} {
		hs[name], dirs[name] = mkdir(t, f, id, root, name)
	}
	for _, name := range []string{"unlinked", "from"} {
		if _, _, err := ns.Create(ctx, id, hs[name], []byte("x"), Regular(0o644)); err != nil {
			t.Fatal(err)
		}
	}
	f.foldAll()

	if _, err := ns.Unlink(ctx, id, hs["unlinked"], []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.Rename(ctx, id, hs["from"], []byte("x"), hs["to"], []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	for name, dir := range dirs {
		if f.rows(deltasPrefix(f.share, dir)) == 0 {
			t.Fatalf("%s: no time delta written", name)
		}
	}
	f.foldAll()
	for name, dir := range dirs {
		if n := f.rows(deltasPrefix(f.share, dir)); n != 0 {
			t.Errorf("%s's time deltas after the fold: got %d, want none", name, n)
		}
		if f.remembered(dir) {
			t.Errorf("%s remembered after its deltas folded: got true, want false", name)
		}
	}
}

// A directory written again once its fold committed, before the fold
// forgets it, stays remembered, and the next fold folds the new delta.
func TestFoldKeepsADirectoryWrittenDuringItsFold(t *testing.T) {
	var h *hookUpdate
	f := newContentFix(t, func(db kv.KV) kv.KV { h = &hookUpdate{KV: db}; return h })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	dh, dir := mkdir(t, f, id, root, "d")
	f.foldAll()
	if _, _, err := f.s.Namespace().Create(ctx, id, dh, []byte("x"), Regular(0o644)); err != nil {
		t.Fatal(err)
	}
	// Update 1 is d's fold.
	h.arm(1, true, func() {
		if _, _, err := f.s.Namespace().Create(ctx, id, dh, []byte("y"), Regular(0o644)); err != nil {
			t.Error(err)
		}
	})
	if _, err := f.s.Nodes().FoldDeltas(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.remembered(dir) {
		t.Fatal("d remembered after a create into it during its fold: got false, want true")
	}
	f.foldAll()
	if n := f.rows(deltasPrefix(f.share, dir)); n != 0 {
		t.Errorf("d's time deltas after the next fold: got %d, want none", n)
	}
}

// A directory released before its fold is forgotten, not reported failed.
func TestFoldForgetsAReleasedDirectory(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	gone, dir := mkdir(t, f, id, root, "gone")
	f.foldAll()
	if _, _, err := ns.Create(ctx, id, gone, []byte("x"), Regular(0o644)); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.Unlink(ctx, id, gone, []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.Unlink(ctx, id, root, []byte("gone"), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Existence().Remove(ctx, f.share, dir, 0, release(2), nil, nil); err != nil {
		t.Fatalf("release gone: %v", err)
	}
	if !f.remembered(dir) {
		t.Fatal("gone remembered before the fold: got false, want true")
	}
	fd, err := f.s.Nodes().FoldDeltas(ctx)
	if err != nil || len(fd.Failed) != 0 {
		t.Errorf("FoldDeltas over a removed directory: failed %+v, %v; want none", fd.Failed, err)
	}
	if f.remembered(dir) {
		t.Error("gone remembered after the fold: got true, want false")
	}
}

// A directory whose fold fails is reported and stays remembered, and the
// fold goes on: the other directory's time deltas and the share's usage
// deltas still fold.
func TestFoldGoesOnPastAFailingDirectory(t *testing.T) {
	injected := errors.New("injected read failure")
	fg := &failGets{}
	f := newContentFix(t, func(db kv.KV) kv.KV { fg.KV = db; return fg })
	ctx := context.Background()
	id, root := foldAdmin(t, f)
	ns := f.s.Namespace()
	bad, badDir := mkdir(t, f, id, root, "bad")
	good, goodDir := mkdir(t, f, id, root, "good")
	f.foldAll()
	for _, h := range []entity.Handle{bad, good} {
		if _, _, err := ns.Create(ctx, id, h, []byte("x"), Regular(0o644)); err != nil {
			t.Fatal(err)
		}
	}
	usagePrefix := shareKey(f.share, keys.SUd)
	if f.rows(usagePrefix) == 0 {
		t.Fatal("no usage deltas written before the fold")
	}

	fg.key, fg.err, fg.n = fileKey(f.share, badDir), injected, -1
	var fd Folded
	for calls := 0; calls == 0 || fd.More; calls++ {
		if calls == 1000 {
			t.Fatal("FoldDeltas still answers More after 1000 calls")
		}
		var err error
		if fd, err = f.s.Nodes().FoldDeltas(ctx); err != nil {
			t.Fatalf("FoldDeltas with one directory failing: %v", err)
		}
	}
	if len(fd.Failed) != 1 || fd.Failed[0].Dir != badDir || !errors.Is(fd.Failed[0].Err, injected) {
		t.Errorf("directories reported failed: got %+v, want bad with the injected error", fd.Failed)
	}
	if !f.remembered(badDir) {
		t.Error("bad remembered after its fold failed: got false, want true")
	}
	if n := f.rows(deltasPrefix(f.share, goodDir)); n != 0 {
		t.Errorf("good's time deltas: got %d, want none", n)
	}
	if n := f.rows(usagePrefix); n != 0 {
		t.Errorf("the share's usage deltas: got %d, want none", n)
	}
}

// BenchmarkGetDirectory is a directory's Get after creates in it, with its
// time deltas unfolded and then folded: the read the fold keeps short.
func BenchmarkGetDirectory(b *testing.B) {
	const creates = 10_000
	f := newContentFix(b, nil)
	ctx := context.Background()
	id, root := foldAdmin(b, f)
	for i := range creates {
		if _, _, err := f.s.Namespace().Create(ctx, id, root, fmt.Appendf(nil, "f%d", i), Regular(0o644)); err != nil {
			b.Fatal(err)
		}
	}
	get := func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := f.s.Files().Get(ctx, id, root); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("unfolded", get)
	for more := true; more; {
		fd, err := f.s.Nodes().FoldDeltas(ctx)
		if err != nil {
			b.Fatal(err)
		}
		more = fd.More
	}
	b.Run("folded", get)
}
