package kit

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// HoldFS is the platform's storage over a directory that can hold one segment
// write in flight, and passes every call through otherwise, but for the
// read-ahead and writeback hints, which its files do not take. Once armed, the
// first WriteAt whose bytes carry the armed marker parks before it acts until
// the hold is released. A journal appends each record with one WriteAt, so a
// marker in one record's payload holds that record alone, while the other
// files' records go on around it. The format file is never held, so Init and
// Open are never stalled.
//
// Over it, the journal sees a storage that is not the platform's own, so it
// does not condition its spare segments: a run over it is compared with a run
// over the same HoldFS never armed, never with one over the plain directory.
// It does not reuse Seam.Hold, whose undo log of every write would skew the
// figures of a benchmark.
type HoldFS struct {
	storage.FS
	sizer storage.DeviceSizer

	mu    sync.Mutex
	armed *WriteHold
}

var (
	_ storage.FS   = (*HoldFS)(nil)
	_ storage.File = holdFile{}
)

// NewHoldFS returns a HoldFS over the existing directory dir.
func NewHoldFS(dir string) *HoldFS {
	os := platform.NewOS(dir)
	return &HoldFS{FS: os, sizer: os}
}

// WriteHold is one armed hold of a HoldFS.
type WriteHold struct {
	marker   []byte
	reached  chan struct{}
	released chan struct{}
	reach    sync.Once
	release  sync.Once

	// taken and name are guarded by the HoldFS's mu.
	taken bool
	name  string

	passed atomic.Int64
}

// Arm arms a new hold for the first WriteAt carrying marker, replacing any
// earlier one. The hold is released when tb ends, so a write still parked
// then never blocks the journal's Close. Each call adds one cleanup to tb, and
// a caller that arms again and again releases each hold itself when its write
// returns, as it cannot rely on the cleanup until tb ends.
func (h *HoldFS) Arm(tb testing.TB, marker []byte) *WriteHold {
	w := &WriteHold{
		marker:   bytes.Clone(marker),
		reached:  make(chan struct{}),
		released: make(chan struct{}),
	}
	tb.Cleanup(w.Release)

	h.mu.Lock()
	h.armed = w
	h.mu.Unlock()

	return w
}

// DeviceSize returns the device's total size from the storage HoldFS wraps.
func (h *HoldFS) DeviceSize() (int64, error) {
	return h.sizer.DeviceSize()
}

// Reached is closed once the held write has parked: it has done nothing yet.
func (w *WriteHold) Reached() <-chan struct{} {
	return w.reached
}

// Release lets the held write go on, or lets the first marked write pass if
// none has parked yet. Releasing twice is a no-op.
func (w *WriteHold) Release() {
	w.release.Do(func() {
		close(w.released)
	})
}

// Passed returns how many writes to the held write's file went through while
// it was parked: every WriteAt to that segment file, a header or a seal write
// included, so the records of the files that share its segment and more.
func (w *WriteHold) Passed() int64 {
	return w.passed.Load()
}

// take returns the hold a write of p to name must park on, or nil, and
// counts a write that passes the file of a parked hold.
func (h *HoldFS) take(name string, p []byte) *WriteHold {
	h.mu.Lock()
	defer h.mu.Unlock()

	w := h.armed
	if w == nil {
		return nil
	}

	if !w.taken {
		if !bytes.Contains(p, w.marker) {
			return nil
		}

		w.taken, w.name = true, name

		return w
	}

	if w.name == name && !w.isReleased() {
		w.passed.Add(1)
	}

	return nil
}

func (w *WriteHold) isReleased() bool {
	select {
	case <-w.released:
		return true
	default:
		return false
	}
}

func (h *HoldFS) wrap(f storage.File, err error) (storage.File, error) {
	if err != nil || f.Name() == format.FormatFileName || f.Name() == format.FormatTmpName {
		return f, err
	}

	return holdFile{File: f, fs: h}, nil
}

// Create creates name as the platform does; a segment file's writes can be held.
func (h *HoldFS) Create(name string) (storage.File, error) {
	return h.wrap(h.FS.Create(name))
}

// Open opens name as the platform does; a segment file's writes can be held.
func (h *HoldFS) Open(name string) (storage.File, error) {
	return h.wrap(h.FS.Open(name))
}

// holdFile is one segment file of a HoldFS. Embedding storage.File hides
// the platform file's ReadAhead and StartWriteback, so the journal gives it
// neither hint.
type holdFile struct {
	storage.File
	fs *HoldFS
}

func (f holdFile) WriteAt(p []byte, off int64) (int, error) {
	if w := f.fs.take(f.Name(), p); w != nil {
		w.reach.Do(func() {
			close(w.reached)
		})
		<-w.released
	}

	return f.File.WriteAt(p, off)
}
