package v4

import (
	"sync"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// entry is the Gen of the node's entry in a client's record that an ending first
// read; seen is false until it has.
type entry struct {
	gen  uint64
	seen bool
}

// endings numbers the end of each client's last session the retrier is still
// repeating, so a repeat knows it was overtaken by a newer one of the same
// client and stops. Its zero value is ready.
type endings struct {
	mu   sync.Mutex
	last uint64
	cur  map[vfs.ClientID]uint64
}

// begin makes a new ending of cl, the one the retrier's repeats follow, and
// answers its token.
func (e *endings) begin(cl vfs.ClientID) uint64 {
	e.mu.Lock()

	defer e.mu.Unlock()

	if e.cur == nil {
		e.cur = make(map[vfs.ClientID]uint64)
	}

	e.last++
	e.cur[cl] = e.last

	return e.last
}

// current reports whether tok is still cl's latest ending.
func (e *endings) current(cl vfs.ClientID, tok uint64) bool {
	e.mu.Lock()

	defer e.mu.Unlock()

	return e.cur[cl] == tok
}

// end forgets tok, if it is still cl's latest ending.
func (e *endings) end(cl vfs.ClientID, tok uint64) {
	e.mu.Lock()

	defer e.mu.Unlock()

	if e.cur[cl] == tok {
		delete(e.cur, cl)
	}
}
