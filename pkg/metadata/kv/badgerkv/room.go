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
// memtable's size and its value log at twice a value-log file's size, both
// sparse, so a write into a page the filesystem cannot back raises SIGBUS
// instead of answering an error: the floor keeps room for the log's whole
// mapping, one value-log file's worth of values, and a margin.
//
// ponytail: the floor counts a whole value-log file, about 1 GiB of its
// 1.2 GiB on Badger's defaults, though only a value past ValueThreshold
// reaches the value log, and it does not count what a compaction writes,
// through mapped tables too. Size the value-log term by the largest value the
// store admits when a small disk needs the room, and bound compaction's
// output when a store is seen to fault during one.
func floor(memTable, valueLogFile int64) int64 {
	return 2*memTable + valueLogFile + floorMargin
}

// refused reports whether a commit is refused with free bytes free under a
// store whose floor is floor: one that writes a key, below the floor. A
// commit that only removes keys passes, so space can still be freed.
func refused(free, floor int64, writes bool) bool {
	return writes && free < floor
}

// room reads the free space under the store's directory, at most once per
// roomEvery, so a commit costs an atomic load rather than a statfs.
type room struct {
	dir   string
	read  func(dir string) (int64, error)
	floor int64
	start time.Time
	next  atomic.Int64 // when, as time since start, the free space is read again
	free  atomic.Int64
}

// newRoom reads the free space under dir once, failing when it cannot.
func newRoom(dir string, read func(dir string) (int64, error), floor int64) (*room, error) {
	n, err := read(dir)
	if err != nil {
		return nil, fmt.Errorf("badgerkv: free space under %s: %w", dir, err)
	}
	r := &room{dir: dir, read: read, floor: floor, start: time.Now()}
	r.free.Store(n)
	r.next.Store(int64(roomEvery))
	return r, nil
}

// check refuses a commit that writes a key, writes, once the free space
// under the store is below its floor, with an error that is
// syscall.ENOSPC.
//
// decision: a failed read keeps the last figure rather than refuse every
// write, since the directory was readable at Open and a read failing later
// says nothing of the space. Refuse on it if a filesystem is seen to fail
// statfs while full.
func (r *room) check(writes bool) error {
	now := int64(time.Since(r.start))
	if next := r.next.Load(); now >= next && r.next.CompareAndSwap(next, now+int64(roomEvery)) {
		if n, err := r.read(r.dir); err == nil {
			r.free.Store(n)
		}
	}
	if free := r.free.Load(); refused(free, r.floor, writes) {
		return fmt.Errorf("badgerkv: %d bytes free under %s, below the store's floor of %d: %w",
			free, r.dir, r.floor, syscall.ENOSPC)
	}
	return nil
}
