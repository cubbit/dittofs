package metadata

import (
	"context"
	"fmt"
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
		if _, err := ns.Unlink(ctx, id, dh, fmt.Appendf(nil, "f%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ns.Unlink(ctx, id, dh, []byte("s0")); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.Rename(ctx, id, dh, []byte("f1"), root, []byte("moved")); err != nil {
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
