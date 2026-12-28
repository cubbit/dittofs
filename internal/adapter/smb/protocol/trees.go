package protocol

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// maxTrees is the most trees a session holds at once, IPC$ included (RFC 22
// §5.1, RFC 24 §5.1).
//
// decision: a client that maps more shares than this in one session is refused
// the rest, so that no session fills the connection-state pool with trees.
// Raise it if a client is found that needs more.
const maxTrees = 1024

// treeCost is what each tree is charged to the connection-state pool (RFC 24
// §4.5).
//
// ponytail: a proposed figure, not a measured one. Replace it with the heap a
// tree is measured to hold.
const treeCost = 512

// lastTreeID is the highest tree ID issued: all-ones is what a related member
// sends for the tree of the member before it (MS-SMB2 3.2.4.1.4).
const lastTreeID = math.MaxUint32 - 1

// ErrTooManyTrees refuses a tree past the session's bound, one the
// connection-state pool cannot charge, and one no ID is left for.
var ErrTooManyTrees = errors.New("smb: no room for another tree in the session")

// Trees is one session's table of tree connects, by tree ID. Every Session a
// re-authentication publishes carries the same one. It is safe for concurrent
// use, and its lock is held for the lookup only, never across a service call
// (RFC 20 §6.9). The FileId table's lock is taken under it, never the reverse.
type Trees struct {
	pool   *resources.Budget
	client netip.Addr // what its trees are charged for
	files  *FileIDs

	mu    sync.Mutex
	last  uint32               // the ID issued last; 0 before the first
	trees map[uint32]connected // nil once the session ended
}

// connected is a tree of the table and what it is charged.
type connected struct {
	tree *Tree
	cost resources.Reservation
}

// NewTrees is the empty table of a session whose opens files keeps, its trees
// and its opens' paths charged for client, its address, to pool, the node's
// connection-state budget.
func NewTrees(pool *resources.Budget, client netip.Addr, files *FileIDs) *Trees {
	files.pool, files.client = pool, client
	return &Trees{pool: pool, client: client, files: files, trees: map[uint32]connected{}}
}

// Add charges t, gives it the next ID, enters it in the session's FileId table
// and publishes it, under one lock, so no lookup finds a tree whose opens
// would be refused. It answers the tree published, and changes nothing where
// it refuses: ErrTooManyTrees, or core.ErrNoSession once the session ended.
//
// decision: IDs count up from 1 and none is issued twice in a session, so a
// request that arrives after its tree's disconnect never reaches another
// share. 0 is what a request with no tree carries, and is not issued. A
// session that has used every ID connects no more trees until its client signs
// in again. Overturned if a client is found that needs small or reused IDs.
func (t *Trees) Add(tree Tree) (*Tree, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.trees == nil:
		return nil, core.ErrNoSession
	case len(t.trees) >= maxTrees:
		return nil, fmt.Errorf("%w: it holds %d", ErrTooManyTrees, maxTrees)
	case t.last == lastTreeID:
		return nil, fmt.Errorf("%w: it has used every tree ID", ErrTooManyTrees)
	}
	cost, err := t.pool.ReserveFor(t.client, treeCost)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTooManyTrees, err)
	}
	t.last++
	tree.ID = t.last
	t.files.AddTree(tree.ID)
	t.trees[tree.ID] = connected{&tree, cost}
	return &tree, nil
}

// Get finds the connected tree id names.
func (t *Trees) Get(id uint32) (*Tree, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.trees[id]
	return c.tree, ok
}

// Remove ends the tree id names and gives its cost back. It reports whether it
// was connected, so one of two callers alone ends it.
func (t *Trees) Remove(id uint32) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.trees[id]
	if ok {
		delete(t.trees, id)
		c.cost.Release()
	}
	return ok
}

// endShare ends every tree of share, with the FileIds of its opens, which have
// ended at the service, and returns those opens. It ends none, and reconnect is
// true, where the share moved and one of them is continuously available: its client
// has to connect again.
func (t *Trees) endShare(share vfs.ShareID, moved bool) (ended []Open, reconnect bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var of []uint32
	for id, c := range t.trees {
		switch {
		case c.tree.Share != share:
		case moved && c.tree.Available:
			return nil, true
		default:
			of = append(of, id)
		}
	}
	for _, id := range of {
		c := t.trees[id]
		delete(t.trees, id)
		c.cost.Release()
		ended = append(ended, t.files.RemoveTree(id)...)
	}
	return ended, false
}

// RemoveAll ends every tree with its session, giving each one's cost back; Add
// refuses from then on. A second call does nothing.
//
// It leaves the opens in the FileId table, which goes with the session, for the
// requests still running, gives back what they are charged and lets the session's
// connections go idle: the service's Disconnect ends the session's opens, and keeps
// the durable ones a client may reconnect (RFC 22 section 4.3).
func (t *Trees) RemoveAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.trees {
		c.cost.Release()
	}
	t.trees = nil
	t.files.end()
}
