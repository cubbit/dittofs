package segment

import (
	"fmt"
	"log/slog"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// WritebackStep is how many record bytes a stream writes between two hints
// that ask the platform to start writing its segment back.
//
// decision: 256 KiB keeps the bytes a sync finds unwritten small, so a small
// sync beside a steady background load pays for its own record and little of
// the load's. It is a count of bytes with no age beside it: a stream that
// writes less than one step leaves its next sync less than one step to write.
// It has a measured cost where many writers share one stream and none syncs: 16
// writers lost 6 to 22% of their throughput at 4 and 64 KiB blocks, and their
// p99 write rose about 3 to 4 times at 64 and 256 KiB. One writer streaming 30
// GiB lost none. The step stays because the writers of different files spread
// over 16 streams by default, where that cost is not measured. Lower it if a
// measurement shows a smaller step clearly better at a low rate, and raise it if
// the hints are shown to cost throughput at the default streams, or if a
// deployment runs many writers on one stream, as many writers of one file do.
const WritebackStep = int64(256 << 10)

// Writeback starts the writeback of each stream's active segment while the
// stream appends, so a sync finds little left to write. It runs one goroutine
// per stream: a stream counts the record bytes it wrote under its own append
// lock and wakes its goroutine once a step of them is owed, and the goroutine
// makes the call outside every lock. The platform's call can block for
// seconds while the device's queue is full, so no append, sync or roll waits
// on it, and one stream's slow call holds up no other stream's.
//
// decision: the hint is advisory. It never counts as a sync (RFC 1 §5.2), its
// failure is logged at Debug and dropped, and the next sync makes its own call
// and reports its own error. An EROFS alone also turns the journal read-only
// (RFC 1 §5.4), which the durability package's file wrapper does. Only a
// platform file that implements storage.WritebackStarter acts on the hint.
type Writeback struct {
	streams *Streams
	log     *slog.Logger

	// mu is a leaf lock over the lifecycle flags, as the read-ahead worker's.
	mu      sync.Mutex // guards started, stopped
	started bool
	stopped bool

	done chan struct{}
	stop sync.Once
	wg   sync.WaitGroup
}

// NewWriteback returns the writeback workers over streams, asking for a hint
// each time a stream wrote step more record bytes, and installs them on every
// stream. A nil streams or a step below one is a caller bug and panics; a nil
// log discards. It starts no goroutine: Start does, and Stop joins them.
func NewWriteback(streams *Streams, step int64, log *slog.Logger) *Writeback {
	if streams == nil {
		panic("segment: the writeback workers need their streams")
	}

	if step < 1 {
		panic(fmt.Sprintf("segment: the writeback step %d is below 1", step))
	}

	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	for i := range streams.Len() {
		s := streams.Stream(i)
		s.appendMu.Lock()
		s.writebackWake, s.writebackStep = make(chan struct{}, 1), step
		s.appendMu.Unlock()
	}

	return &Writeback{streams: streams, log: log, done: make(chan struct{})}
}

// Start launches the goroutines. It is idempotent, and a no-op after Stop.
func (w *Writeback) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.started || w.stopped {
		return
	}
	// Registered under mu, so a Stop racing Start cannot return from its Wait
	// before the goroutines it must join exist.
	w.started = true
	for i := range w.streams.Len() {
		s := w.streams.Stream(i)
		s.appendMu.Lock()
		wake := s.writebackWake
		s.appendMu.Unlock()
		w.wg.Go(func() { w.run(s, wake) })
	}
}

// Stop starts no new hint and joins the goroutines: each hint in flight
// finishes, however long the platform holds it, and releases its descriptor
// reference before Stop returns. It returns at once before Start, and a second
// Stop only waits.
func (w *Writeback) Stop() {
	w.stop.Do(func() {
		w.mu.Lock()
		w.stopped = true
		w.mu.Unlock()
		close(w.done)
	})
	w.wg.Wait()
}

// run hints one stream's segment once per wake, until Stop closes done. The
// second look at done keeps a wake that was already pending from starting a
// hint after the stop.
func (w *Writeback) run(s *Stream, wake <-chan struct{}) {
	for {
		select {
		case <-w.done:
			return
		case <-wake:
		}

		select {
		case <-w.done:
			return
		default:
		}

		w.hint(s)
	}
}

// hint takes the stream's owed bytes and asks for their writeback. The
// reference it holds keeps the segment's file open under the call, however the
// stream moves meanwhile.
func (w *Writeback) hint(s *Stream) {
	id, ref, ok := s.takeWriteback()
	if !ok {
		return
	}

	err := ref.StartWriteback()
	ref.Release()

	if err != nil {
		w.log.Debug("segment: writeback hint refused", "segment", id, "err", err)
	}
}

// oweWritebackLocked counts n record bytes written to the active segment and
// wakes the stream's writeback goroutine once a step of them is owed. The
// bytes stay owed until the goroutine takes them, so a step of them written
// while a hint is in flight is asked for when it returns. The caller holds
// appendMu; the send never blocks.
func (s *Stream) oweWritebackLocked(n int64) {
	if s.writebackWake == nil {
		return
	}

	s.writebackOwed += n
	if s.writebackOwed < s.writebackStep {
		return
	}

	select {
	case s.writebackWake <- struct{}{}:
	default:
	}
}

// takeWriteback marks the owed bytes taken and returns the active segment with
// a reference on its descriptor, which the caller releases. ok is false when
// less than a step is owed, or when the stream holds no segment: a close or a
// seal that succeeded took it, and that seal synced what it held. A segment
// whose sync failed may still be hinted, which claims nothing about its bytes.
//
// decision: the reference is a second one on the stream's own, never one asked
// of the cache, so a hint opens no file and waits on no descriptor slot.
func (s *Stream) takeWriteback() (id core.SegmentID, ref Ref, ok bool) {
	s.appendMu.Lock()
	defer s.appendMu.Unlock()

	if s.writebackOwed < s.writebackStep || s.ref == (Ref{}) {
		return 0, Ref{}, false
	}

	s.writebackOwed = 0

	return s.id, s.ref.again(), true
}
