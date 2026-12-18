package kit

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// loseUndo marks every pending change lost, after a Sync that failed.
//
// decision: a later success does not stand in for a Sync that failed. A
// filesystem may drop the dirty pages a failed sync could not write and mark
// them clean, so a retried sync succeeds with the data gone; the seam does
// the same, so code that retries a failed sync and trusts the retry is caught.
// The pages stay readable, as the page cache keeps serving them.
//
// decision: a lost change is still unsynced, so a crash may find it: the
// failed sync may have written some pages before it failed. A plain Crash
// loses it, and Torn and Reordered may keep it, as any other unsynced write.
// A dropped write never reached the device, so no crash keeps it.
//
// ponytail: a later successful Sync of the file clears the undo log, so from
// then on no crash finds the lost change, though a device might still hold
// it. The journal takes no further append on a failed segment, not even a
// seal, so it has no reason to sync it again, and the check that a bad copy
// does not mask a good one can be built without it. Keep lost changes past
// that Sync, landing each under any newer synced bytes, if a check needs a
// crash to find them after one.
func (n *node) loseUndo() {
	for i := range n.undo {
		n.undo[i].lost = true
	}
}

// sync makes every pending change of the file that is not lost durable, and
// counts the write bytes it covered as made durable on the node.
//
// While no change was ever lost, the durable image is the file with its
// pending changes undone, so clearing them is enough. Once one is lost, the
// file holds bytes that must never become durable, so the durable image is
// kept by setSnap and each Sync replays onto it the changes it covers, in
// the order they were made.
//
// ponytail: every later Sync of a file a Lose-class fault touched still
// reads its whole durable image and writes it back whole — up to the
// format's 256 MiB segment cap — and the durability an image carries lives
// in one flat byte run, so a diff-shaped kept image needs the image to say
// which parts are settled. The spill keeps the bytes off the heap between
// syncs, so the cost is file I/O, not live memory; replace the whole-image
// round trip with a snapshot cap or a diff-shaped image when a nightly soak
// cell's wall time or a kit profile shows a Lose-touched segment's syncs
// dominating the run.
func (sf *seamFile) sync() error {
	n := sf.node
	if !n.hasSnap() && !slices.ContainsFunc(n.undo, func(c change) bool { return c.lost }) {
		for _, c := range n.undo {
			if c.kind == changeWrite {
				n.madeDurable += int64(len(c.data))
			}
		}
		n.undo = nil
		return nil
	}

	img, err := sf.durableImage()
	if err != nil {
		return err
	}

	for _, c := range n.undo {
		if c.lost {
			continue
		}

		switch c.kind {
		case changeWrite:
			img = writeInto(img, c.off, c.data)
			n.madeDurable += int64(len(c.data))
		case changeResize:
			img = resize(img, c.newSize)
		}
	}

	if err := sf.seam.setSnap(n, img); err != nil {
		return err
	}
	n.undo = nil
	return nil
}

// seamFile is one open file of a Seam.
type seamFile struct {
	seam   *Seam
	f      *os.File
	node   *node
	name   string
	closed bool
}

var (
	_ storage.File         = (*seamFile)(nil)
	_ storage.VectorWriter = (*seamFile)(nil)
)

// enter is Seam.enter for a call on the file. A call on a closed file fails
// with ErrClosed before it is held or the fault is consulted, and again after
// both: a Crash may have closed the file while the call was held or delayed,
// and the call must not then act on the node a new handle is using.
func (sf *seamFile) enter(op string) (action, error) {
	s := sf.seam

	s.mu.Lock()
	key := sf.key()
	s.count(op, key)
	closed := sf.closed
	s.mu.Unlock()

	if closed {
		return action{}, sf.closedErr(op)
	}

	s.hold(op, key)
	a := s.consult(op, key)

	s.mu.Lock()
	if sf.closed {
		s.mu.Unlock()
		return action{}, sf.closedErr(op)
	}

	if a.err != nil && a.tearAfter == 0 {
		if op == OpSync {
			sf.node.loseUndo()
		}

		s.mu.Unlock()
		return a, &fs.PathError{Op: op, Path: sf.name, Err: a.err}
	}

	return a, nil
}

// key returns the name the file has in the directory now, which its calls are
// counted, held and faulted under, so a file renamed while open, as a spare
// becoming a segment is, answers to its new name. A file removed or replaced
// since answers to the name it was opened under. The caller holds mu.
func (sf *seamFile) key() string {
	if filepath.Dir(sf.node.path) == sf.seam.dir {
		return filepath.Base(sf.node.path)
	}
	return sf.name
}

func (sf *seamFile) closedErr(op string) error {
	return &fs.PathError{Op: op, Path: sf.name, Err: fs.ErrClosed}
}

func (sf *seamFile) Name() string { return sf.name }

func (sf *seamFile) ReadAt(p []byte, off int64) (int, error) {
	defer sf.seam.call()()
	if _, err := sf.enter(OpRead); err != nil {
		return 0, err
	}
	defer sf.seam.mu.Unlock()
	var n int
	var err error
	if sf.node.stale {
		n, err = sf.readDurable(p, off)
	} else {
		n, err = sf.f.ReadAt(p, off)
	}
	sf.seam.readBytes += int64(n)
	return n, err
}

// ReadAtDirect serves the file's durable image.
//
// decision: reading past the page cache observes what reached the device, and
// what is known to have reached it is what a Sync covered. A device may hold
// more, but a test cannot rely on that, so the seam returns the durable image.
func (sf *seamFile) ReadAtDirect(p []byte, off int64) (int, error) {
	defer sf.seam.call()()
	if _, err := sf.enter(OpReadDirect); err != nil {
		return 0, err
	}
	defer sf.seam.mu.Unlock()
	n, err := sf.readDurable(p, off)
	sf.seam.readBytes += int64(n)
	return n, err
}

// durableImage is node.durableImage read through the open file rather than
// by path, so a file removed or replaced while open, whose path may no longer
// exist, still has one.
func (sf *seamFile) durableImage() ([]byte, error) {
	if sf.node.hasSnap() {
		return sf.node.snapImage()
	}

	size, err := sf.size()
	if err != nil {
		return nil, err
	}

	img := make([]byte, size)
	if _, err := sf.f.ReadAt(img, 0); err != nil {
		return nil, err
	}
	return sf.node.undone(img), nil
}

// readDurable reads through the open file rather than by path, so a file
// removed or replaced while open still serves its durable image.
func (sf *seamFile) readDurable(p []byte, off int64) (int, error) {
	// The error os.File.ReadAt returns for a negative offset.
	if off < 0 {
		return 0, &fs.PathError{Op: "readat", Path: sf.name, Err: errors.New("negative offset")}
	}

	img, err := sf.durableImage()
	if err != nil {
		return 0, err
	}

	if off >= int64(len(img)) {
		return 0, io.EOF
	}

	n := copy(p, img[off:])
	if n < len(p) {
		return n, io.EOF
	}

	return n, nil
}

// WritevAt is WriteAt of the buffers' concatenation: the seam records,
// tears, drops and fails it as that one write, the single write the kernel
// makes of a vectored one, so a journal over the seam takes its vectored path
// under every fault a WriteAt takes. The concatenation is joined in a pooled
// buffer, which WriteAt keeps no slice of (it records copies), so a counted
// allocation measured over the seam is the journal's own.
func (sf *seamFile) WritevAt(bufs [][]byte, off int64) (int, error) {
	joined := joinedBufs.Get().(*[]byte)
	for _, b := range bufs {
		*joined = append(*joined, b...)
	}
	n, err := sf.WriteAt(*joined, off)
	*joined = (*joined)[:0]
	joinedBufs.Put(joined)
	return n, err
}

// joinedBufs holds the buffers WritevAt joins a vectored write's buffers in.
var joinedBufs = sync.Pool{New: func() any { return new([]byte) }}

func (sf *seamFile) WriteAt(p []byte, off int64) (int, error) {
	defer sf.seam.call()()
	a, err := sf.enter(OpWrite)
	if err != nil {
		return 0, err
	}
	defer sf.seam.mu.Unlock()

	// A short write, a tear with an error, lands only up to its tear.
	data := p
	if a.err != nil && a.torn(len(p)) {
		data = p[:a.tearAfter]
	}

	size, err := sf.size()
	if err != nil {
		return 0, err
	}

	var old []byte
	if off < size {
		old = make([]byte, min(int64(len(data)), size-off))
		if _, err := sf.f.ReadAt(old, off); err != nil {
			return 0, err
		}
	}

	// decision: a failed write records the part of data the file's size after
	// the call allows, not data[:n]. os.File.WriteAt reports n == 0 when a write
	// fails part-way, even if some of it reached the file, and a byte left
	// unrecorded would survive a crash. Recording a byte that never landed is
	// harmless: its undo restores what old holds, which was there anyway.
	//
	// A dropped write is recorded lost: it reaches the file, as a write the
	// device acknowledged and never stored, so ReadAt sees it and no Sync
	// makes it durable.
	//
	// decision: a silent tear tears the write's durability, not the write. The
	// acknowledged write lands whole in the page cache, so Size and ReadAt see
	// all of it; its first tearAfter bytes are recorded as a write and the rest as a
	// dropped one, so a Sync makes only the head durable and a crash leaves
	// the file at its old size or the head's end, whichever is larger. Like
	// a lost write, it is a device that acknowledges what it never stores, a fault
	// beyond the crash-time losses of the format's crash model.
	n, err := sf.f.WriteAt(data, off)
	landed := int64(len(data))
	if err != nil {
		after, serr := sf.size()
		if serr != nil {
			after = size
		}
		landed = min(landed, max(max(size, after)-off, 0))
	}

	tear := landed
	if a.err == nil && a.tearAfter > 0 {
		tear = min(int64(a.tearAfter), landed)
	}

	if tear > 0 {
		sf.record(change{
			kind:    changeWrite,
			off:     off,
			data:    append([]byte(nil), data[:tear]...),
			old:     old[:min(int64(len(old)), tear)],
			oldSize: size,
			lost:    a.lost(),
			dropped: a.lost(),
			reorder: a.marked,
		})
	}

	if tear < landed {
		tailSize := size // the file's size before the tail landed
		if tear > 0 {
			tailSize = max(size, off+tear)
		}

		sf.record(change{
			kind:    changeWrite,
			off:     off + tear,
			data:    append([]byte(nil), data[tear:landed]...),
			old:     old[min(int64(len(old)), tear):min(int64(len(old)), landed)],
			oldSize: tailSize,
			lost:    true,
			dropped: true,
		})
	}

	if err != nil {
		return n, err
	}

	// A torn write reports itself whole, as a device that acknowledged it
	// and kept only part would, unless it carries an error: then it is a
	// write that failed part-way.
	if a.err != nil && a.torn(len(p)) {
		return n, &fs.PathError{Op: OpWrite, Path: sf.name, Err: a.err}
	}

	return len(p), nil
}

// Allocate extends the file to cover the n bytes at off, as sparse space that
// reads as zeros. It never shrinks the file. A range no file can hold fails
// with errInvalid, and an empty range does nothing, both before the call is
// counted, held or faulted, as the platforms return before any system call.
//
// decision: allocation is a sparse extension, not fallocate, because the
// test components may use the standard library only. A full device is a
// fault the test injects, not something this call reaches.
func (sf *seamFile) Allocate(off, n int64) error {
	if off < 0 || n < 0 || off > math.MaxInt64-n {
		return &fs.PathError{Op: OpAllocate, Path: sf.name, Err: errInvalid}
	}

	if n == 0 {
		return nil
	}

	defer sf.seam.call()()
	if _, err := sf.enter(OpAllocate); err != nil {
		return err
	}
	defer sf.seam.mu.Unlock()

	size, err := sf.size()
	if err != nil {
		return err
	}

	if off+n <= size {
		return nil
	}

	sf.record(change{kind: changeResize, oldSize: size, newSize: off + n})
	return sf.f.Truncate(off + n)
}

// Allocated answers the allocation query the journal's open asks of a spare
// candidate: whole by default, for the seam models crash durability, not
// allocation — a hole it holds reads as zeros exactly as on the device, so
// nothing the seam could read of the file names one. The fault is what names
// one: an error fails the query with its own error, and a loss — NotWhole's
// rule, sim.Lose on the query — is the answer not whole, the shape a
// cap-sized file whose body a punch holed gives.
func (sf *seamFile) Allocated() (bool, error) {
	defer sf.seam.call()()
	a, err := sf.enter(OpAllocated)
	if err != nil {
		return false, err
	}
	defer sf.seam.mu.Unlock()

	if a.lost() {
		return false, nil
	}
	return true, nil
}

func (sf *seamFile) Truncate(size int64) error {
	defer sf.seam.call()()
	if _, err := sf.enter(OpTruncate); err != nil {
		return err
	}
	defer sf.seam.mu.Unlock()

	cur, err := sf.size()
	if err != nil {
		return err
	}

	var old []byte
	if size < cur {
		old = make([]byte, cur-size)
		if _, err := sf.f.ReadAt(old, size); err != nil {
			return err
		}
	}

	if err := sf.f.Truncate(size); err != nil {
		return err
	}

	sf.record(change{
		kind:    changeResize,
		old:     old,
		oldSize: cur,
		newSize: size,
	})

	return nil
}

func (sf *seamFile) Sync() error {
	defer sf.seam.call()()

	// What the sync waits for is what is unsynced as it arrives, before a
	// hold or a fault can stop it, and no sync in flight already waits for.
	sf.seam.mu.Lock()
	arrived := sf.node.claimUnsynced()
	sf.seam.mu.Unlock()

	a, err := sf.enter(OpSync)
	if err != nil {
		return err
	}
	defer sf.seam.mu.Unlock()

	if a.lost() {
		return nil
	}

	if err := sf.sync(); err != nil {
		return err
	}
	sf.node.waited += arrived
	return nil
}

// claimUnsynced returns the write bytes the node holds that no Sync has
// covered, a later one still may, and no Sync that arrived before already
// waits for, and marks them waited for: each byte is waited for once, by the
// first sync that arrived while it was pending, however many syncs are in
// flight. The caller holds the seam's mu.
//
// ponytail: a sync the fault loses or fails keeps its claim, so a later
// sync of the same pending bytes does not count them. Release the claim of a
// sync that made nothing durable if a check ever measures waits across one.
func (n *node) claimUnsynced() int64 {
	var total int64
	for i := range n.undo {
		c := &n.undo[i]
		if c.kind == changeWrite && !c.lost && !c.waited {
			total += int64(len(c.data))
			c.waited = true
		}
	}
	return total
}

func (sf *seamFile) Size() (int64, error) {
	defer sf.seam.call()()
	sf.seam.mu.Lock()
	defer sf.seam.mu.Unlock()

	if sf.closed {
		return 0, sf.closedErr("size")
	}

	return sf.size()
}

// Close releases the file, even when the fault fails it.
//
// decision: a failed close still releases the handle, as close(2) on Linux
// frees the descriptor whatever it returns. Keeping the handle would show
// up as a descriptor leak in the code under test that the seam caused.
func (sf *seamFile) Close() error {
	defer sf.seam.call()()
	s := sf.seam
	_, err := sf.enter(OpClose)
	if err == nil {
		// Drop mu before ioMu: a Crash holds ioMu and waits for mu.
		epoch := s.crashes
		s.mu.Unlock()
		s.ioMu.RLock()
		s.mu.Lock()
		if s.crashes != epoch || sf.closed {
			s.mu.Unlock()
			s.ioMu.RUnlock()
			return sf.closedErr(OpClose)
		}
		f := sf.takeLocked()
		s.mu.Unlock()
		s.ioMu.RUnlock()
		if f != nil {
			return f.Close()
		}
		return nil
	}

	s.mu.Lock()
	f := sf.takeLocked()
	s.mu.Unlock()

	// The injected error is the one the caller sees; the real close only
	// releases the handle, as the decision above requires.
	if f != nil {
		_ = f.Close()
	}

	return err
}

// takeLocked marks the file closed and returns its handle, nil if it was
// already closed. The caller holds mu and closes the handle outside it.
func (sf *seamFile) takeLocked() *os.File {
	if sf.closed {
		return nil
	}
	sf.closed = true
	delete(sf.seam.open, sf)
	return sf.f
}

// closeLocked closes the file. The caller holds mu.
func (sf *seamFile) closeLocked() error {
	f := sf.takeLocked()
	if f == nil {
		return nil
	}
	return f.Close()
}

func (sf *seamFile) size() (int64, error) {
	st, err := sf.f.Stat()

	if err != nil {
		return 0, err
	}

	return st.Size(), nil
}

func (sf *seamFile) record(c change) {
	sf.seam.seq++
	c.seq = sf.seam.seq
	sf.node.undo = append(sf.node.undo, c)
}
