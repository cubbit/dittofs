package protocol

import (
	"errors"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// openOf is an open of tree as the service names it, by OpenID on shard 7.
func openOf(tree uint32, id vfs.OpenID) Open {
	return Open{Tree: tree, Ref: vfs.OpenRef{Kind: vfs.RefOpened, State: vfs.StateRef{Shard: 7}, Open: id}}
}

// newFileIDs is a table that holds trees.
func newFileIDs(trees ...uint32) *FileIDs {
	f := &FileIDs{}
	for _, tree := range trees {
		f.AddTree(tree)
	}
	return f
}

// mustOpen enters an open that has to be taken.
func mustOpen(t *testing.T, f *FileIDs, o Open) wire.FileID {
	t.Helper()
	id, err := f.Add(o)
	if err != nil {
		t.Fatalf("Add(%+v): %v", o, err)
	}
	return id
}

// The persistent half names the open's shard and OpenID to any node, whatever
// else its State holds, and the entry keeps the reference whole.
func TestAPersistentHalfNamesTheServicesOpen(t *testing.T) {
	f := newFileIDs(1)
	o := openOf(1, 1<<40-1)
	o.Ref.State = vfs.StateRef{Type: vfs.StateOpen, Shard: 7, Instance: 3, Token: 9, Seq: 2}
	o.Ref.Handle = vfs.Handle("a file")
	o.WriteThrough = true
	id := mustOpen(t, f, o)
	want := vfs.OpenRef{Kind: vfs.RefOpened, State: vfs.StateRef{Shard: 7}, Open: 1<<40 - 1}
	if got, err := vfs.DecodeFileID(id.Persistent); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the persistent half %#x decodes to %+v, %v; want %+v", id.Persistent, got, err, want)
	}
	got, ok := f.Get(1, id)
	o.ID, o.Locks = id, got.Locks // the entry's own
	if !ok || !reflect.DeepEqual(got, o) {
		t.Errorf("Get = %+v, %t; want the open as it was added, under its FileId, %+v", got, ok, o)
	}
}

// An open no FileId can name is refused with the codec's error and enters
// nothing.
func TestAnOpenNoFileIDCanNameIsRefused(t *testing.T) {
	f := newFileIDs(1)
	for name, o := range map[string]Open{"no service open": {Tree: 1}, "an OpenID past 40 bits": openOf(1, 1<<40)} {
		if id, err := f.Add(o); !errors.Is(err, vfs.ErrInvalid) || id != (wire.FileID{}) {
			t.Errorf("%s: Add = %+v, %v; want no FileId and vfs.ErrInvalid", name, id, err)
		}
	}
	if left := f.RemoveTree(1); len(left) != 0 {
		t.Errorf("the refused opens left %+v in the table, want nothing", left)
	}
}

// A FileId names an open by both its halves and on its own tree alone. Any
// other finds nothing, changes nothing and removes nothing; only the source of
// a copy is found from another tree.
func TestAWrongFileIDNamesNothing(t *testing.T) {
	f := newFileIDs(1, 2)
	a, b, other := mustOpen(t, f, openOf(1, 10)), mustOpen(t, f, openOf(1, 11)), mustOpen(t, f, openOf(2, 12))
	for _, c := range []struct {
		name   string
		id     wire.FileID
		across bool
	}{
		{"another persistent half", wire.FileID{Persistent: a.Persistent + 1, Volatile: a.Volatile}, false},
		{"another open's volatile half", wire.FileID{Persistent: a.Persistent, Volatile: b.Volatile}, false},
		{"a volatile half never issued", wire.FileID{Persistent: a.Persistent, Volatile: other.Volatile + 1}, false},
		{"zero", wire.FileID{}, false},
		{"all ones", wire.FileID{Persistent: math.MaxUint64, Volatile: math.MaxUint64}, false},
		{"another tree's", other, true},
	} {
		if o, ok := f.Get(1, c.id); ok {
			t.Errorf("%s: Get answers %+v, want nothing", c.name, o)
		}
		if f.Change(1, c.id, func(o *Open) { o.WriteThrough = true }) {
			t.Errorf("%s: Change reports it changed an open, want none", c.name)
		}
		if o, ok := f.GetAcrossTrees(c.id); ok != c.across || (ok && o.ID != c.id) {
			t.Errorf("%s: GetAcrossTrees = %+v, %t; want found %t", c.name, o, ok, c.across)
		}
		if !c.across { // Remove takes no tree
			f.Remove(c.id)
		}
	}
	for tree, ids := range map[uint32][]wire.FileID{1: {a, b}, 2: {other}} {
		for _, id := range ids {
			if o, ok := f.Get(tree, id); !ok || o.WriteThrough {
				t.Errorf("after the wrong FileIds, Get(%d, %+v) = %+v, %t; want the open unchanged", tree, id, o, ok)
			}
		}
	}
}

// A change is what the next lookup reads. One that races a Remove holds it off
// until it is done, so it never puts a removed open back.
func TestAChangeIsKeptWithItsEntry(t *testing.T) {
	f := newFileIDs(1)
	id := mustOpen(t, f, openOf(1, 10))
	removed := make(chan struct{})
	if !f.Change(1, id, func(o *Open) {
		o.WriteThrough = true
		if f.mu.TryLock() {
			f.mu.Unlock()
			t.Error("the table is not locked while an entry changes")
		}
	}) {
		t.Fatal("Change finds no open under its own FileId")
	}
	if o, _ := f.Get(1, id); !o.WriteThrough {
		t.Error("the next Get does not read the change")
	}
	f.Change(1, id, func(*Open) {
		go func() {
			defer close(removed)
			f.Remove(id)
		}()
	})
	<-removed
	if o, ok := f.Get(1, id); ok {
		t.Errorf("a removed open is back in the table: %+v", o)
	}
	if f.Change(1, id, func(*Open) {}) {
		t.Error("Change finds a removed open")
	}
}

// An open of a tree that never connected, or that has been disconnected, is
// refused, and a disconnect takes its own tree's opens alone.
func TestAnOpenNeedsAConnectedTree(t *testing.T) {
	f := newFileIDs(1, 2)
	gone, kept := mustOpen(t, f, openOf(1, 10)), mustOpen(t, f, openOf(2, 11))
	if opens := f.RemoveTree(1); len(opens) != 1 || opens[0].ID != gone {
		t.Errorf("RemoveTree(1) = %+v, want the tree's one open, %+v", opens, gone)
	}
	for name, tree := range map[string]uint32{"a disconnected tree": 1, "a tree never connected": 3} {
		if id, err := f.Add(openOf(tree, 12)); !errors.Is(err, core.ErrNoTree) {
			t.Errorf("an open of %s: %+v, %v; want core.ErrNoTree", name, id, err)
		}
	}
	if _, ok := f.Get(2, kept); !ok {
		t.Error("the disconnect of tree 1 removed an open of tree 2")
	}
}

// Two disconnects of one tree race the opens being made on it: each open that
// was entered goes to one of them, and none is entered after.
func TestADisconnectsOpensGoToOneCaller(t *testing.T) {
	const workers = 8
	f := newFileIDs(1)
	made := make([][]wire.FileID, workers)
	listed := make(chan struct{})
	var begun, adders, listers sync.WaitGroup
	begun.Add(workers)
	for i := range workers {
		adders.Go(func() {
			for n := 0; ; n++ {
				over := false
				select {
				case <-listed:
					over = true
				default:
				}
				id, err := f.Add(openOf(1, 10))
				if n == 0 {
					begun.Done()
				}
				if err != nil {
					if !errors.Is(err, core.ErrNoTree) {
						t.Errorf("Add: %v, want core.ErrNoTree", err)
					}
					return
				}
				made[i] = append(made[i], id)
				if over {
					t.Error("an open entered the table after its tree's disconnect")
					return
				}
			}
		})
	}
	begun.Wait()
	var given [2][]Open
	for i := range given {
		listers.Go(func() { given[i] = f.RemoveTree(1) })
	}
	listers.Wait()
	close(listed)
	adders.Wait()

	times := map[wire.FileID]int{}
	for _, opens := range given {
		for _, o := range opens {
			times[o.ID]++
		}
	}
	for _, ids := range made {
		for _, id := range ids {
			if times[id] != 1 {
				t.Errorf("open %+v was given to %d callers, want 1", id, times[id])
			}
		}
	}
}

// 32 goroutines open, look up and close files of one session, each on a tree it
// connects, under -race: no volatile half is given twice, though most are free
// again when the next is issued, and each FileId finds its own open. A profile run reports the wait
// for the table's lock (RFC 20 section 6.9):
//
//	go test -run TestFileIDsAreSafeForConcurrentUse -mutexprofile m.out \
//	  -blockprofile b.out ./internal/adapter/smb/protocol/
func TestFileIDsAreSafeForConcurrentUse(t *testing.T) {
	const workers, rounds = 32, 200
	f := newFileIDs()
	ids := make([][]wire.FileID, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			tree := uint32(i + 1)
			f.AddTree(tree)
			for n := range rounds {
				open := vfs.OpenID(i*rounds + n + 1)
				id, err := f.Add(openOf(tree, open))
				if err != nil {
					t.Errorf("Add: %v", err)
					return
				}
				ids[i] = append(ids[i], id)
				if o, ok := f.Get(tree, id); !ok || o.Ref.Open != open {
					t.Errorf("Get(%+v) = %+v, %t; want open %d", id, o, ok, open)
				}
				if o, ok := f.GetAcrossTrees(id); !ok || o.Ref.Open != open {
					t.Errorf("GetAcrossTrees(%+v) = %+v, %t; want open %d", id, o, ok, open)
				}
				f.Remove(id)
				if _, ok := f.Get(tree, id); ok {
					t.Errorf("Get finds %+v after its Remove", id)
				}
			}
		})
	}
	wg.Wait()
	seen := map[uint64]bool{}
	for _, own := range ids {
		for _, id := range own {
			if seen[id.Volatile] {
				t.Errorf("volatile half %d was given twice", id.Volatile)
			}
			seen[id.Volatile] = true
		}
	}
	for i := range workers {
		if left := f.RemoveTree(uint32(i + 1)); len(left) != 0 {
			t.Errorf("%d opens of tree %d are left once each was removed, want none", len(left), i+1)
		}
	}
}
