package badgerkv

import (
	"fmt"
	"sync/atomic"
	"syscall"
	"time"
)

// floorMargin is the room the floor keeps past Badger's mapped files, for
// what the store still writes below it: removals, and the tables a memtable
// flush writes.
const floorMargin = 64 << 20

// roomEvery is how long one reading of the free space is trusted: a statfs
// costs a system call, so a commit reads a figure at most this old instead.
const roomEvery = 100 * time.Millisecond

// floor is the free space, in bytes, below which the store refuses a commit
// that writes a key. Badger maps its memtable's write-ahead log at twice the
// memtable's size and its value log ahead of the values it holds, both
// sparse, so a write into a page the filesystem cannot back raises SIGBUS
// instead of answering an error: the floor keeps room for the log's whole
// mapping, the largest value one commit can write to the value log, and a
// margin. The rest of a value-log file's mapping is never touched by that
// commit.
//
// ponytail: the floor does not count what a compaction writes, through mapped
// tables too. Bound compaction's output when a store is seen to fault during
// one.
func floor(memTable, value int64) int64 {
	return 2*memTable + value + floorMargin
}

// freeingFloor is the free space, in bytes, below which the store refuses even
// a commit marked as freeing space (Txn.Freeing): the floor less the room it
// keeps for the largest value. What is left is the log's whole mapping and the
// margin, so a memtable that fills and rotates still finds its new log and
// the table its flush writes backed.
func freeingFloor(memTable int64) int64 {
	return floor(memTable, 0)
}

// refused reports whether a commit is refused with free bytes free under a
// store whose floors are floor and freeing: one that writes a key, below the
// floor, or below freeing when it is marked as freeing space. A commit that
// only removes keys passes.
func refused(free, floor, freeing int64, writes, marked bool) bool {
	switch {
	case !writes:
		return false
	case marked:
		return free < freeing
	default:
		return free < floor
	}
}

// room reads the free space under the store's directory, at most once per
// roomEvery, so a commit costs an atomic load rather than a statfs.
type room struct {
	dir     string
	read    func(dir string) (int64, error)
	floor   int64
	freeing int64 // the floor of a commit marked as freeing space
	start   time.Time
	next    atomic.Int64 // when, as time since start, the free space is read again
	free    atomic.Int64

	// The commits check refused: those not marked as freeing space, and those
	// marked.
	refusedWrite, refusedFreeing atomic.Uint64
}

// newRoom reads the free space under dir once, failing when it cannot.
func newRoom(dir string, read func(dir string) (int64, error), floor, freeing int64) (*room, error) {
	n, err := read(dir)
	if err != nil {
		return nil, fmt.Errorf("badgerkv: free space under %s: %w", dir, err)
	}
	r := &room{dir: dir, read: read, floor: floor, freeing: freeing, start: time.Now()}
	r.free.Store(n)
	r.next.Store(int64(roomEvery))
	return r, nil
}

// check refuses a commit that writes a key, writes, once the free space
// under the store is below its floor, or below its freeing floor when the
// commit is marked as freeing space, with an error that is syscall.ENOSPC.
//
// decision: a failed read keeps the last figure rather than refuse every
// write, since the directory was readable at Open and a read failing later
// says nothing of the space. Refuse on it if a filesystem is seen to fail
// statfs while full.
func (r *room) check(writes, marked bool) error {
	if free := r.current(); refused(free, r.floor, r.freeing, writes, marked) {
		if marked {
			r.refusedFreeing.Add(1)
		} else {
			r.refusedWrite.Add(1)
		}
		return fmt.Errorf("badgerkv: %d bytes free under %s, below the store's floor of %d (%d for a commit freeing space): %w",
			free, r.dir, r.floor, r.freeing, syscall.ENOSPC)
	}
	return nil
}

// current is the free space under the store, read again once the last
// reading is roomEvery old.
func (r *room) current() int64 {
	now := int64(time.Since(r.start))
	if next := r.next.Load(); now >= next && r.next.CompareAndSwap(next, now+int64(roomEvery)) {
		if n, err := r.read(r.dir); err == nil {
			r.free.Store(n)
		}
	}
	return r.free.Load()
}
