package protocol

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// costOfATree is what RFC 24 section 4.5 charges a tree, written from there.
const costOfATree = 512

// newTrees is a session's table over a pool with room for n trees.
func newTrees(n int64) (*Trees, *resources.Budget) {
	pool := resources.NewBudget("connection", n*costOfATree)
	return NewTrees(pool, netip.Addr{}, &FileIDs{}), pool
}

// mustAdd adds a tree that has to fit.
func mustAdd(t *testing.T, ts *Trees) *Tree {
	t.Helper()
	tree, err := ts.Add(Tree{})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	return tree
}

// A tree is found under its ID until it is removed, once, takes opens from its
// Add on, and its ID is never issued again.
func TestATreesIDIsNeverIssuedAgain(t *testing.T) {
	ts, _ := newTrees(8)
	first, err := ts.Add(Tree{Pipe: true})
	if err != nil || first.ID != 1 || !first.Pipe {
		t.Fatalf("the first Add = %+v, %v; want the tree given, under ID 1", first, err)
	}
	if got, ok := ts.Get(1); !ok || got != first {
		t.Errorf("Get(1) = %p, %t; want the tree Add answered, %p", got, ok, first)
	}
	mustOpen(t, ts.files, openOf(1, 10))
	if !ts.Remove(1) || ts.Remove(1) {
		t.Error("two Removes of one tree: want the first alone to report it was connected")
	}
	if _, ok := ts.Get(1); ok {
		t.Error("Get finds a removed tree")
	}
	if next := mustAdd(t, ts); next.ID != 2 {
		t.Errorf("the tree after a removed one has ID %d, want 2", next.ID)
	}
}

// A session holds 1,024 trees; the next is refused, charged nothing and in no
// table, and connects once one is gone.
func TestASessionHoldsAtMost1024Trees(t *testing.T) {
	ts, pool := newTrees(2000)
	for range 1024 {
		mustAdd(t, ts)
	}
	if _, err := ts.Add(Tree{}); !errors.Is(err, ErrTooManyTrees) {
		t.Errorf("the 1,025th tree: %v, want ErrTooManyTrees", err)
	}
	if _, err := ts.files.Add(openOf(1025, 10)); !errors.Is(err, core.ErrNoTree) {
		t.Errorf("an open of the refused tree: %v, want core.ErrNoTree", err)
	}
	if got := pool.Reserved(); got != 1024*costOfATree {
		t.Errorf("1,024 trees and a refused one are charged %d bytes, want %d", got, 1024*costOfATree)
	}
	ts.Remove(7)
	if tree := mustAdd(t, ts); tree.ID != 1025 {
		t.Errorf("the tree after a refused one has ID %d, want 1025: a refusal issues none", tree.ID)
	}
}

// A tree the connection-state pool cannot charge is refused, and connects once
// another tree's cost is back: by its disconnect, or with its session.
func TestATreesCostReturnsHoweverItEnds(t *testing.T) {
	ts, pool := newTrees(1)
	other := NewTrees(pool, netip.Addr{}, &FileIDs{})
	first := mustAdd(t, ts)
	if _, err := other.Add(Tree{}); !errors.Is(err, ErrTooManyTrees) {
		t.Fatalf("a tree the pool has no room for: %v, want ErrTooManyTrees", err)
	}
	ts.Remove(first.ID)
	mustAdd(t, other)
	other.RemoveAll()
	other.RemoveAll()
	if got := pool.Reserved(); got != 0 {
		t.Errorf("the pool holds %d bytes once every tree has ended, want 0", got)
	}
	mustAdd(t, ts)
}

// An open's path is charged with the connection's state from before it is made
// until it leaves the table, its tree is disconnected, its session ends or its
// maker releases it, and a path the pool has no room for makes no open. An ended session's opens are still found, for
// the requests that run on them.
func TestAPathsCostReturnsHoweverItsOpenEnds(t *testing.T) {
	ts, pool := newTrees(3)
	files := ts.files
	first, second := mustAdd(t, ts), mustAdd(t, ts)
	on := func(tree *Tree, n int) Open {
		t.Helper()
		o, err := files.Reserve(strings.Repeat("p", n))
		if err != nil {
			t.Fatalf("Reserve of a path of %d bytes: %v", n, err)
		}
		made := openOf(tree.ID, 10)
		o.Tree, o.Ref = made.Tree, made.Ref
		return o
	}
	charged := func(when string, want int64) {
		t.Helper()
		if got := pool.Reserved(); got != want {
			t.Errorf("%s the pool holds %d bytes, want %d", when, got, want)
		}
	}
	closed := mustOpen(t, files, on(first, 100))
	mustOpen(t, files, on(first, 30))
	last := mustOpen(t, files, on(second, 7))
	charged("with three opens", 2*costOfATree+137)
	var delay *vfs.Delay
	if _, err := files.Reserve(strings.Repeat("p", costOfATree)); !errors.As(err, &delay) || delay.Cause != vfs.DelayResources {
		t.Errorf("a path the pool has no room for: %v, want a delay for resources", err)
	}
	refused := on(second, 50)
	refused.Tree = 99
	if _, err := files.Add(refused); !errors.Is(err, core.ErrNoTree) {
		t.Errorf("an open of no tree: %v, want core.ErrNoTree", err)
	}
	charged("with a refused open not released", 2*costOfATree+187)
	refused.Release()
	refused.Release()
	charged("with it released twice", 2*costOfATree+137)
	files.Remove(closed)
	files.Remove(closed)
	charged("after a close", 2*costOfATree+37)
	ts.Remove(first.ID)
	files.RemoveTree(first.ID)
	charged("after a tree's disconnect", costOfATree+7)
	ts.RemoveAll()
	ts.RemoveAll()
	charged("after the session's end", 0)
	if o, ok := files.Get(second.ID, last); !ok || len(o.Path) != 7 {
		t.Errorf("an open of the ended session: %+v, %t; want it found", o, ok)
	}
	files.Remove(last)
	charged("after a close past the end", 0)
}

// The trees and the opens' paths of one address hold at most a quarter of the
// connection-state pool, whatever sessions they are of, and another address still
// connects one. Catches one client that keeps every other from its shares.
func TestAnAddressStopsAtAQuarterOfThePool(t *testing.T) {
	pool := resources.NewBudget("connection", 8*costOfATree) // two for each address
	greedy, other := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	first, second := NewTrees(pool, greedy, &FileIDs{}), NewTrees(pool, greedy, &FileIDs{})
	mustAdd(t, first)
	mustAdd(t, second)
	if tree, err := first.Add(Tree{}); !errors.Is(err, ErrTooManyTrees) {
		t.Errorf("a third tree of the address: %+v, %v; want ErrTooManyTrees", tree, err)
	}
	if _, err := first.files.Reserve("a"); !errors.Is(err, &vfs.Delay{Cause: vfs.DelayResources}) {
		t.Errorf("an open's path past the quarter: %v, want a delay for want of resources", err)
	}
	mustAdd(t, NewTrees(pool, other, &FileIDs{}))
}

// The path a rename gives an open takes the old one's place in what the pool is
// charged, and is given back with it; an open that is gone, or whose session has
// ended, takes none, and leaves the charge to the caller.
func TestARenamedOpensPathReplacesItsCharge(t *testing.T) {
	ts, pool := newTrees(2)
	files, tree := ts.files, mustAdd(t, ts)
	reserve := func(n int) Open {
		t.Helper()
		o, err := files.Reserve(strings.Repeat("p", n))
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	o, made := reserve(100), openOf(tree.ID, 10)
	o.Tree, o.Ref = made.Tree, made.Ref
	id := mustOpen(t, files, o)
	if !files.Renamed(tree.ID, id, reserve(30)) || pool.Reserved() != costOfATree+30 {
		t.Errorf("a rename to a path of 30 bytes leaves the pool holding %d for paths, want 30", pool.Reserved()-costOfATree)
	}
	if now, ok := files.Get(tree.ID, id); !ok || len(now.Path) != 30 || now.Ref.Open != o.Ref.Open {
		t.Errorf("the open is now %+v, %t; want itself with the path of 30 bytes", now, ok)
	}
	files.Remove(id)
	if pool.Reserved() != costOfATree {
		t.Errorf("a close leaves %d bytes held for paths", pool.Reserved()-costOfATree)
	}
	late := reserve(7)
	if files.Renamed(tree.ID, id, late) {
		t.Error("an open that was closed took a path")
	}
	late.Release()
	if pool.Reserved() != costOfATree {
		t.Errorf("a path no open took leaves %d bytes held", pool.Reserved()-costOfATree)
	}
	id = mustOpen(t, files, o)
	late = reserve(7)
	ts.RemoveAll()
	if files.Renamed(tree.ID, id, late) {
		t.Error("an open of an ended session took a path, which nothing gives back")
	}
	late.Release()
	if pool.Reserved() != 0 {
		t.Errorf("a path the ended session's open didn't take leaves %d bytes held", pool.Reserved())
	}
}

// A session that ended connects no tree, so none outlives it.
func TestAnEndedSessionConnectsNoTree(t *testing.T) {
	ts, pool := newTrees(2)
	first := mustAdd(t, ts)
	ts.RemoveAll()
	if _, err := ts.Add(Tree{}); !errors.Is(err, core.ErrNoSession) || pool.Reserved() != 0 {
		t.Errorf("Add after RemoveAll: %v, %d bytes charged; want core.ErrNoSession and none", err, pool.Reserved())
	}
	if _, ok := ts.Get(first.ID); ok || ts.Remove(first.ID) {
		t.Error("a tree is still connected after RemoveAll")
	}
}

// The highest ID issued is one below all-ones, which names the tree of the
// member before. Past it the session connects no more, and none is numbered 0
// or 1 again.
func TestTreeIDsEndBelowAllOnes(t *testing.T) {
	ts, _ := newTrees(8)
	ts.last = 0xFFFFFFFD
	if tree := mustAdd(t, ts); tree.ID != 0xFFFFFFFE {
		t.Errorf("the last tree has ID %#x, want 0xFFFFFFFE", tree.ID)
	}
	for range 3 {
		if tree, err := ts.Add(Tree{}); !errors.Is(err, ErrTooManyTrees) {
			t.Errorf("a tree past the last ID: %+v, %v; want ErrTooManyTrees", tree, err)
		}
	}
}

// The table of a session that has ended takes no open, and still finds those it has.
// Catches a CREATE answered beside the LOGOFF, whose open would keep the connection for
// good, and a request that loses its open while it runs.
func TestAnEndedSessionTakesNoOpen(t *testing.T) {
	ts, _ := newTrees(1)
	tree := mustAdd(t, ts).ID
	id := mustOpen(t, ts.files, openOf(tree, 10))
	ts.RemoveAll()
	if got, err := ts.files.Add(openOf(tree, 11)); !errors.Is(err, core.ErrNoTree) {
		t.Errorf("an open of the ended session: %+v, %v; want core.ErrNoTree", got, err)
	}
	if _, ok := ts.files.Get(tree, id); !ok {
		t.Error("the ended session's open is not found, want it left for the requests on it")
	}
}

// 32 goroutines connect, look up and disconnect trees of one session while it
// ends, under -race: no ID is given twice, no tree is ended twice, and nothing
// is left charged. A profile run reports the wait for the table's lock (RFC 20
// section 6.9):
//
//	go test -run TestTreesAreSafeForConcurrentUse -mutexprofile m.out \
//	  -blockprofile b.out ./internal/adapter/smb/protocol/
func TestTreesAreSafeForConcurrentUse(t *testing.T) {
	// A worker leaves every other tree connected, 960 in all, so the bound of
	// 1,024 never refuses one however late the session ends.
	const workers, rounds = 32, 60
	ts, pool := newTrees(workers * rounds)
	ids := make([][]uint32, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			for n := range rounds {
				if i == 0 && n == rounds/2 {
					ts.RemoveAll()
				}
				tree, err := ts.Add(Tree{})
				if err != nil {
					if !errors.Is(err, core.ErrNoSession) {
						t.Errorf("Add: %v", err)
					}
					return
				}
				ids[i] = append(ids[i], tree.ID)
				if got, ok := ts.Get(tree.ID); ok && got != tree {
					t.Errorf("Get(%d) answers another tree", tree.ID)
				}
				if n%2 == 0 {
					ts.Remove(tree.ID)
				}
			}
		})
	}
	wg.Wait()
	seen := map[uint32]bool{}
	for _, own := range ids {
		for _, id := range own {
			if seen[id] {
				t.Errorf("ID %d was given twice", id)
			}
			seen[id] = true
		}
	}
	if len(ts.trees) != 0 || pool.Reserved() != 0 {
		t.Errorf("the ended session keeps %d trees and %d bytes charged, want none", len(ts.trees), pool.Reserved())
	}
}

// A TREE_CONNECT's success carries the ID of the tree its request made, where
// the request's is 0, and its refusal keeps the request's. Another command's
// reply keeps its request's too.
func TestATreeConnectsReplyNamesItsTree(t *testing.T) {
	const cmdTreeConnect = 0x0003
	for _, c := range []struct {
		name   string
		cmd    uint16
		status core.Status
		want   uint32
	}{
		{"a TREE_CONNECT", cmdTreeConnect, 0, 9},
		{"a refused TREE_CONNECT", cmdTreeConnect, statusInvalidParameter, 5},
		{"a READ", cmdRead, 0, 5},
	} {
		stages := New(newRouter().table, noSessions()).NewConn(&core.Conn{})
		h, err := stages.Header.Decode(&resources.Buf{B: request(c.cmd, 0, 0, 1, 8, 0)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, req, err := stages.Router.Route(h, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.State.(*State).Tree = &Tree{ID: 9}
		out := &resources.Buf{B: make([]byte, 8)} // the reply lies behind another's bytes
		if err := stages.Header.Encode(h, c.status, out); err != nil {
			t.Fatal(err)
		}
		if got := binary.LittleEndian.Uint32(out.B[8+36:]); got != c.want {
			t.Errorf("%s's reply names tree %d, want %d", c.name, got, c.want)
		}
	}
}
