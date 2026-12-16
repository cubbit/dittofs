package vfs

import (
	"context"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	// accessDelay is how long a moved access time may wait in memory before
	// it is stored, so what a crash can lose, give or take one store: 5 s,
	// the interval Linux's writeback wakes at.
	accessDelay = 5 * time.Second
	// maxAccessMoves bounds the moves held in memory, a few MiB of them. A
	// read past it stores its own; only a refused set goes past it (drop).
	maxAccessMoves = 64 << 10
	// accessBatch is how many files' times are stored at once: many enough
	// that a sync is shared, few enough that a change setting an access time,
	// which waits for the batch being stored, does not wait long. MoveAccess
	// keeps to the backend's transaction limits itself.
	accessBatch = 512
	// accessStopWait bounds the last store of the moves, at Stop.
	accessStopWait = 10 * time.Second
)

// accessMoves holds the access times reads moved and the store does not hold
// yet. Every answer of a file's attributes joins them (file, joinAll), so a
// client sees a move at once; a crash loses at most the last accessDelay of
// them, and nothing else.
type accessMoves struct {
	storing sync.Mutex // held over each batch's transaction, taken before mu
	mu      sync.Mutex
	to      map[accessKey]time.Time

	running bool          // storeAccess runs, or is about to
	start   func()        // runs storeAccess
	full    chan struct{} // the moves reached half their bound
}

type accessKey struct {
	share entity.ShareID
	file  entity.FileID
}

func newAccessMoves(start func()) *accessMoves {
	return &accessMoves{to: map[accessKey]time.Time{}, start: start, full: make(chan struct{}, 1)}
}

// at is the access time held for k, zero when none is.
func (m *accessMoves) at(k accessKey) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.to[k]
}

// move holds to as k's access time for a read that saw seen, and answers the
// time k then has: of several reads that saw one time, the first moves it and
// the rest answer what it moved it to. held is false when the bound is
// reached.
func (m *accessMoves) move(k accessKey, seen, to time.Time) (at time.Time, held bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	was, ok := m.to[k]
	if was.After(seen) {
		return was, true
	}
	if !ok && len(m.to) >= maxAccessMoves {
		return seen, false
	}
	m.hold(k, to)
	return to, true
}

// hold holds to as k's access time and sees that it is stored later. The
// caller holds mu.
func (m *accessMoves) hold(k accessKey, to time.Time) {
	m.to[k] = to
	if !m.running {
		m.running = true
		m.start()
	}
	if len(m.to) >= maxAccessMoves/2 {
		select {
		case m.full <- struct{}{}:
		default:
		}
	}
}

// idle reports that no move is held, after which the next one starts
// storeAccess again.
func (m *accessMoves) idle() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = len(m.to) > 0
	return !m.running
}

// drop forgets k's move, for a change setting its access time, once no batch
// holding it is being stored, so none lands over the time set. undo holds it
// again, for a change that failed, even past the bound: other reads may have
// taken its place, and nothing else stores it. The caller holds the file's admission
// lock, so no read moves it meanwhile.
func (m *accessMoves) drop(k accessKey) (undo func()) {
	m.storing.Lock()
	defer m.storing.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	was, ok := m.to[k]
	delete(m.to, k)
	return func() {
		if ok {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.hold(k, was)
		}
	}
}

func (m *accessMoves) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.to)
}

// store stores the moves held when it is called, a batch at a time, and stops
// at the first batch the store refuses, whose moves stay held.
func (m *accessMoves) store(ctx context.Context, files metadata.Files) error {
	for left := m.len(); left > 0; left -= accessBatch {
		if err := m.storeBatch(ctx, files); err != nil {
			return err
		}
	}
	return nil
}

func (m *accessMoves) storeBatch(ctx context.Context, files metadata.Files) error {
	m.storing.Lock()
	defer m.storing.Unlock()
	m.mu.Lock()
	keys := make([]accessKey, 0, min(len(m.to), accessBatch))
	moves := make([]metadata.AccessMove, 0, cap(keys))
	for k, to := range m.to {
		if len(keys) == accessBatch {
			break
		}
		keys = append(keys, k)
		moves = append(moves, metadata.AccessMove{File: entity.NewHandle(k.share, k.file), To: to})
	}
	m.mu.Unlock()
	if len(moves) == 0 {
		return nil
	}
	if err := files.MoveAccess(ctx, moves); err != nil {
		return err
	}
	// Only once the store holds them: a join reads the moves before the
	// record, so it finds each in one or the other.
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, k := range keys {
		if m.to[k].Equal(moves[i].To) { // not moved again meanwhile
			delete(m.to, k)
		}
	}
	return nil
}

// storeAccess stores the held moves accessDelay after the first of them, or
// sooner once half their bound is held, and ends once none is left or the
// filesystem stops.
func (fs *Filesystem) storeAccess() {
	for {
		select {
		case <-fs.stop.Done():
			return
		case <-fs.clock.After(accessDelay):
		case <-fs.atimes.full:
		}
		if err := fs.atimes.store(fs.stop, fs.meta.Files()); err != nil {
			fs.log.Debug("vfs: access times not stored yet", "held", fs.atimes.len(), "error", err)
		}
		if fs.atimes.idle() {
			return
		}
	}
}

// moveAccess moves the access time of the file h names, which a read saw as
// seen, to the server's, and answers the one it then has.
func (fs *Filesystem) moveAccess(ctx context.Context, h vfs.Handle, seen time.Time) (time.Time, error) {
	share, id, err := h.Parse()
	if err != nil {
		return seen, err
	}
	to := entity.ServerTime(fs.clock.Now(), seen)
	at, held := fs.atimes.move(accessKey{share, id}, seen, to)
	if held {
		return at, nil
	}
	if err := fs.meta.Files().MoveAccess(ctx, []metadata.AccessMove{{File: h, To: to}}); err != nil {
		return seen, err
	}
	return to, nil
}
