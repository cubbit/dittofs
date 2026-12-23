package segment_test

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// writebackPayload is the payload of every record these tests append, and
// writebackRecord the bytes one takes in its segment.
const writebackPayload = 1 << 10

var writebackRecord = format.RecordSize(format.KindWrite, writebackPayload)

// writebackFS wraps a filesystem so its files take the writeback hint. Each
// hint and each file sync is recorded by the file's name. With gates set, a
// hint on a file named there reports on entered and waits for its gate to
// close before it returns fail.
type writebackFS struct {
	storage.FS
	fail     error
	syncFail error
	// writeFail, when set, fails the next write alone.
	writeFail error
	entered   chan string

	mu     sync.Mutex
	gates  map[string]chan struct{}
	hints  []string
	syncs  []string
	inCall map[string]int
	most   int      // the most hints one file had in flight at once
	early  []string // files closed while a hint on them was in flight
}

func newWritebackFS() *writebackFS {
	return &writebackFS{
		entered: make(chan string, 64),
		gates:   map[string]chan struct{}{},
		inCall:  map[string]int{},
	}
}

type writebackFile struct {
	storage.File
	fs *writebackFS
}

func (f *writebackFile) StartWriteback() error {
	name := f.Name()
	f.fs.mu.Lock()
	f.fs.hints = append(f.fs.hints, name)
	f.fs.inCall[name]++
	f.fs.most = max(f.fs.most, f.fs.inCall[name])
	gate := f.fs.gates[name]
	f.fs.mu.Unlock()

	if gate != nil {
		f.fs.entered <- name

		<-gate
	}

	f.fs.mu.Lock()
	f.fs.inCall[name]--
	f.fs.mu.Unlock()

	return f.fs.fail
}

func (f *writebackFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	fail := f.fs.writeFail
	f.fs.writeFail = nil
	f.fs.mu.Unlock()

	if fail != nil {
		return 0, fail
	}

	return f.File.WriteAt(p, off)
}

func (f *writebackFile) Sync() error {
	f.fs.mu.Lock()
	f.fs.syncs = append(f.fs.syncs, f.Name())
	fail := f.fs.syncFail
	f.fs.mu.Unlock()

	if fail != nil {
		return fail
	}

	return f.File.Sync()
}

func (f *writebackFile) Close() error {
	f.fs.mu.Lock()
	if f.fs.inCall[f.Name()] > 0 {
		f.fs.early = append(f.fs.early, f.Name())
	}
	f.fs.mu.Unlock()

	return f.File.Close()
}

func (fs *writebackFS) Open(name string) (storage.File, error) {
	f, err := fs.FS.Open(name)
	if err != nil {
		return nil, err
	}

	return &writebackFile{File: f, fs: fs}, nil
}

// hold makes every later hint on the segment's file wait, and returns the
// call that lets them go, safe to call twice and called when the test ends.
func (fs *writebackFS) hold(t *testing.T, id core.SegmentID) func() {
	t.Helper()

	gate := make(chan struct{})

	fs.mu.Lock()
	fs.gates[format.SegmentName(id)] = gate
	fs.mu.Unlock()

	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)

	return release
}

// hinted returns how many hints each segment's file has taken, in the order
// ids names them.
func (fs *writebackFS) hinted(ids ...core.SegmentID) []int {
	return fs.count(&fs.hints, ids)
}

// synced returns how many syncs each segment's file has taken.
func (fs *writebackFS) synced(ids ...core.SegmentID) []int {
	return fs.count(&fs.syncs, ids)
}

func (fs *writebackFS) count(names *[]string, ids []core.SegmentID) []int {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	out := make([]int, len(ids))
	for i, id := range ids {
		for _, n := range *names {
			if n == format.SegmentName(id) {
				out[i]++
			}
		}
	}

	return out
}

// writebackEnv is a set of streams over a filesystem, with the writeback
// workers installed and started. Its cleanups stop the workers before the
// cache's Shutdown, the order the journal's close keeps, so a hint holding a
// reference past the stop hangs the Shutdown.
type writebackEnv struct {
	fs *writebackFS
	e  streamEnv
	ss *segment.Streams
	w  *segment.Writeback
}

func writebackBuild(
	t *testing.T,
	fs *writebackFS,
	streams int,
	step int64,
	sinkFor func(uint32) segment.Sink,
) writebackEnv {
	t.Helper()

	fs.FS = newSeam(t).FS()

	return writebackOver(t, fs, fs, streams, step, sinkFor)
}

// writebackOver is writebackBuild over an FS that need not be fs itself.
func writebackOver(
	t *testing.T,
	fs *writebackFS,
	over storage.FS,
	streams int,
	step int64,
	sinkFor func(uint32) segment.Sink,
) writebackEnv {
	t.Helper()

	e := streamOverFS(t, streamCap, over, func(streamEnv) {}).built(t)
	ss := segment.NewStreams(streams, streamIdentity, e.set, e.pool, e.cache, sinkFor)

	t.Cleanup(func() { _ = ss.Close() })

	w := segment.NewWriteback(ss, step, nil)
	w.Start()
	t.Cleanup(w.Stop)

	return writebackEnv{fs: fs, e: e, ss: ss, w: w}
}

// append appends n records to one stream and returns the segment the last one
// landed in. Each first waits for the pool's refill, so a roll finds its spare.
func (we writebackEnv) append(t *testing.T, stream, n int) core.SegmentID {
	t.Helper()

	id, err := we.tryAppend(t, stream, n)
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func (we writebackEnv) tryAppend(t *testing.T, stream, n int) (core.SegmentID, error) {
	var id core.SegmentID

	for range n {
		var ns *core.NoSpaceError
		if err := we.e.pool.WaitSpares(t.Context()); err != nil &&
			(!errors.As(err, &ns) || ns.Limit != core.LimitSpare) {
			return 0, err
		}

		h, body := streamWriteHeader(
			streamFileID(1),
			0,
			streamTestBody(writebackPayload, 1),
			7,
			core.Version{Counter: 1},
		)

		p, err := we.ss.Stream(stream).Append(h, body)
		if err != nil {
			return 0, err
		}

		id = p.Loc.Segment
	}

	return id, nil
}

// roll appends records until the stream leaves segment old, and returns the
// segment it moved to, which then holds one whole record. The last record of
// the old segment may be a short one that fills it.
func (we writebackEnv) roll(t *testing.T, stream int, old core.SegmentID) (core.SegmentID, error) {
	for range streamCap / writebackRecord {
		id, err := we.tryAppend(t, stream, 1)
		if err != nil || id != old {
			return id, err
		}
	}

	return 0, fmt.Errorf("the stream still appends to segment %d, want it rolled", old)
}

// TestWritebackHintsOncePerStep checks when a stream asks for a hint: once the
// record bytes written since the last one reach the step, not one byte sooner,
// and then again only after another whole step.
func TestWritebackHintsOncePerStep(t *testing.T) {
	for _, c := range []struct {
		name string
		step int64
		want []int // the hints made after each append
	}{
		{"the step is reached exactly", 2 * writebackRecord, []int{0, 1, 1, 2, 2, 3}},
		{"the step is one byte further", 2*writebackRecord + 1, []int{0, 0, 1, 1, 1, 2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				we := writebackBuild(t, newWritebackFS(), 1, c.step, nopSinkFor)

				var got []int

				for range c.want {
					id := we.append(t, 0, 1)

					synctest.Wait()

					got = append(got, we.fs.hinted(id)...)
				}

				if !slices.Equal(got, c.want) {
					t.Fatalf("hints after each append: got %v, want %v", got, c.want)
				}
			})
		})
	}
}

// TestWritebackKeepsBytesOwedWhileBusy checks that a stream has one hint in
// flight at most, a second Start included, and that the bytes written meanwhile
// are hinted once it returns, with no later append to ask for them.
func TestWritebackKeepsBytesOwedWhileBusy(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		we := writebackBuild(t, newWritebackFS(), 1, 2*writebackRecord, nopSinkFor)
		we.w.Start()

		id := we.append(t, 0, 1)
		release := we.fs.hold(t, id)
		we.append(t, 0, 1)
		synctest.Wait()

		if got := we.fs.hinted(id); got[0] != 1 {
			t.Fatalf("hints at the first step: got %d, want 1", got[0])
		}

		we.append(t, 0, 6)
		synctest.Wait()

		if got := we.fs.hinted(id); got[0] != 1 {
			t.Fatalf("hints made while one was in flight: got %d in all, want 1", got[0])
		}

		release()
		synctest.Wait()

		if got := we.fs.hinted(id); got[0] != 2 {
			t.Fatalf(
				"hints once the slow one returned: got %d, want 2, one more for the owed bytes",
				got[0],
			)
		}

		if we.fs.most != 1 {
			t.Fatalf("hints in flight at once on one file: got %d, want 1", we.fs.most)
		}
	})
}

// TestWritebackSlowHintBlocksNoOtherWork checks that, with one stream's hint
// stuck in the platform, that stream still appends, syncs and rolls to a new
// segment, and the other stream still gets a hint of its own.
func TestWritebackSlowHintBlocksNoOtherWork(t *testing.T) {
	prof.Watch(t, prof.Options{})

	we := writebackBuild(t, newWritebackFS(), 2, 2*writebackRecord, nopSinkFor)
	first := we.append(t, 0, 1)
	other := we.append(t, 1, 1)
	// Both files report their hints, and only the first stream's is held.
	release := we.fs.hold(t, first)
	we.fs.hold(t, other)()

	await := func(want core.SegmentID, what string) {
		t.Helper()

		select {
		case got := <-we.fs.entered:
			if got != format.SegmentName(want) {
				t.Fatalf("%s: the hint reached %s, want %s", what, got, format.SegmentName(want))
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no hint reached the file", what)
		}
	}

	we.append(t, 0, 1)
	await(first, "the first stream at its step")
	we.append(t, 1, 1)
	await(other, "the second stream while the first one's hint is stuck")

	// The work runs aside, so work that waits on the hint fails the test
	// rather than hanging it.
	done := make(chan error, 1)

	go func() {
		s := we.ss.Stream(0)
		if err := s.Sync(); err != nil {
			done <- err
			return
		}

		if _, err := we.roll(t, 0, first); err != nil {
			done <- err
			return
		}

		done <- s.Sync()
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("append, sync and roll beside a stuck hint: %v", err)
		}
	case <-time.After(10 * time.Second):
		release()

		err := <-done
		t.Fatalf("append, sync and roll finished only once the stuck hint was let go: %v", err)
	}

	if got := we.fs.hinted(first); got[0] != 1 {
		t.Fatalf("hints on the first segment: got %d, want only the stuck one", got[0])
	}
}

// TestWritebackIsNoSync checks that a hint makes no sync and stands for none,
// whether it works, fails or reaches a file that takes none: the stream reports
// nothing durable after it, and the next Sync makes its own call and answers
// with that call's own error.
func TestWritebackIsNoSync(t *testing.T) {
	errSync := errors.New("the sync's own error")
	for _, c := range []struct {
		name  string
		fail  error
		plain bool
		sync  error
		hints int
	}{
		{name: "the hint works", hints: 1},
		{name: "the hint fails", fail: syscall.EIO, hints: 1},
		{name: "the hint fails, then the sync", fail: syscall.EIO, sync: errSync, hints: 1},
		{name: "the hint works, then the sync fails", sync: errSync, hints: 1},
		{name: "the file takes no hint", plain: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				fs := newWritebackFS()
				fs.fail = c.fail
				fs.FS = newSeam(t).FS()

				var over storage.FS = fs
				if c.plain {
					over = plainFS{fs}
				}

				rec := &recordingSink{}
				we := writebackOver(
					t,
					fs,
					over,
					1,
					2*writebackRecord,
					func(uint32) segment.Sink { return rec.sink() },
				)

				id := we.append(t, 0, 1)

				synctest.Wait()

				before := fs.synced(id)[0]

				we.append(t, 0, 2)
				synctest.Wait()

				if got := fs.hinted(id); got[0] != c.hints {
					t.Fatalf("hints after the step: got %d, want %d", got[0], c.hints)
				}

				if got := fs.synced(id)[0] - before; got != 0 {
					t.Fatalf("file syncs made by the hint: got %d, want 0", got)
				}

				if got := rec.syncedOf(); len(got) != 0 {
					t.Fatalf("the stream reported syncs after a hint alone: %v, want none", got)
				}

				fs.mu.Lock()
				fs.syncFail = c.sync
				fs.mu.Unlock()

				if err := we.ss.Stream(0).Sync(); !errors.Is(err, c.sync) {
					t.Fatalf("Sync after the hint: got %v, want %v", err, c.sync)
				}

				if got := fs.synced(id)[0] - before; got != 1 {
					t.Fatalf("file syncs made by the Sync after the hint: got %d, want 1", got)
				}

				fs.mu.Lock()
				fs.syncFail = nil
				fs.mu.Unlock()
			})
		})
	}
}

// plainFS hides everything a writebackFile adds beyond storage.File.
type plainFS struct{ *writebackFS }

func (fs plainFS) Open(name string) (storage.File, error) {
	f, err := fs.writebackFS.Open(name)
	if err != nil {
		return nil, err
	}

	return struct{ storage.File }{f}, nil
}

// TestWritebackHintLeavesTheDescriptorDirty checks that a hint covers no write
// of its descriptor, which stays dirty, and so kept open, until a sync.
func TestWritebackHintLeavesTheDescriptorDirty(t *testing.T) {
	prof.Watch(t, prof.Options{})

	fs := newWritebackFS()
	fs.FS = newSeam(t).FS()
	budget := core.NewDescriptorBudget(1)
	cache := segment.NewDescriptors(fs, format.SegmentName, budget)

	t.Cleanup(func() {
		if err := cache.Shutdown(); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})

	f, err := fs.Create(format.SegmentName(1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ref, err := cache.Acquire(1)
	if err != nil {
		t.Fatalf("Acquire(1): %v", err)
	}

	t.Cleanup(ref.Release)

	if _, err := ref.WriteAt([]byte("x"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}

	if err := ref.StartWriteback(); err != nil {
		t.Fatalf("StartWriteback: %v", err)
	}

	if got := fs.hinted(1); got[0] != 1 {
		t.Fatalf("hints that reached the file: got %d, want 1", got[0])
	}

	if !ref.DirtyForTest() {
		t.Fatalf("the descriptor is clean after a hint, want it dirty until a sync")
	}

	if err := ref.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if ref.DirtyForTest() {
		t.Fatalf("the descriptor is dirty after its sync, want it clean")
	}
}

// TestWritebackStopJoinsTheHintInFlight checks that Stop waits for the hint the
// platform is running and starts none after it, though bytes are owed and
// their wake is pending, and that appends after it ask for nothing. Whether
// the worker sees the stop or the wake first is the scheduler's choice, so the
// scene runs many times.
func TestWritebackStopJoinsTheHintInFlight(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			we := writebackBuild(t, newWritebackFS(), 1, 2*writebackRecord, nopSinkFor)
			id := we.append(t, 0, 1)
			release := we.fs.hold(t, id)
			we.append(t, 0, 5)
			synctest.Wait()

			if got := we.fs.hinted(id); got[0] != 1 {
				t.Fatalf("hints before the stop: got %d, want 1 in flight", got[0])
			}

			stopped := make(chan struct{})

			go func() {
				we.w.Stop()
				close(stopped)
			}()

			synctest.Wait()

			select {
			case <-stopped:
				t.Fatalf("Stop returned while a hint was in flight, want it to wait")
			default:
			}

			release()
			<-stopped
			we.append(t, 0, 4)

			if err := we.ss.Stream(0).Sync(); err != nil {
				t.Fatalf("Sync after Stop: %v", err)
			}

			synctest.Wait()

			if got := we.fs.hinted(id); got[0] != 1 {
				t.Fatalf("hints after the stop: got %d in all, want only the one it joined", got[0])
			}
		})
	}
}

// TestWritebackStopBeforeStart checks that a Stop with no Start returns at
// once, and that a Start after it launches nothing.
func TestWritebackStopBeforeStart(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		we := writebackBuild(t, newWritebackFS(), 1, writebackRecord, nopSinkFor)
		we.w.Stop()
		w := segment.NewWriteback(we.ss, writebackRecord, nil)
		w.Stop()
		w.Start()

		id := we.append(t, 0, 3)

		synctest.Wait()

		if got := we.fs.hinted(id); got[0] != 0 {
			t.Fatalf("hints from a worker stopped before its start: got %d, want 0", got[0])
		}
	})
}

// TestWritebackRollForgetsOwedBytes checks a roll under a hint in flight: the
// bytes the old segment still owed go with it, for its seal syncs them, so the
// new segment is hinted only after a whole step of its own.
func TestWritebackRollForgetsOwedBytes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		we := writebackBuild(t, newWritebackFS(), 1, 3*writebackRecord, nopSinkFor)
		old := we.append(t, 0, 1)
		release := we.fs.hold(t, old)
		// The hint is taken at the third record, and the rest of the segment,
		// more than a step, is owed when the roll comes.
		we.append(t, 0, 2)
		synctest.Wait()

		next, err := we.roll(t, 0, old)
		if err != nil {
			t.Fatal(err)
		}

		release()
		synctest.Wait()

		if got := we.fs.hinted(old, next); !slices.Equal(got, []int{1, 0}) {
			t.Fatalf(
				"hints on the old and new segment, one record in the new: got %v, want [1 0]",
				got,
			)
		}

		we.append(t, 0, 1)
		synctest.Wait()

		if got := we.fs.hinted(next); got[0] != 0 {
			t.Fatalf(
				"hints on the new segment one record short of its step: got %d, want 0",
				got[0],
			)
		}

		we.append(t, 0, 1)
		synctest.Wait()

		if got := we.fs.hinted(old, next); !slices.Equal(got, []int{1, 1}) {
			t.Fatalf(
				"hints on the old and the new segment at the new one's step: got %v, want [1 1]",
				got,
			)
		}
	})
}

// TestWritebackHoldsItsSegmentOpen checks a segment retired under its hint: the
// close of its descriptor, which comes before its file is unlinked or reused,
// waits for the hint, and the file is never closed under the call.
func TestWritebackHoldsItsSegmentOpen(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		we := writebackBuild(t, newWritebackFS(), 1, 2*writebackRecord, nopSinkFor)
		id := we.append(t, 0, 1)
		release := we.fs.hold(t, id)
		we.append(t, 0, 1)
		synctest.Wait()

		if _, err := we.ss.Stream(0).Seal(false); err != nil {
			t.Fatalf("Seal under a hint: %v", err)
		}

		closed := make(chan error, 1)
		go func() { closed <- we.e.cache.Close(id) }()

		synctest.Wait()

		select {
		case err := <-closed:
			t.Fatalf(
				"the descriptor closed (%v) under a hint in flight, want the close to wait",
				err,
			)
		default:
		}

		release()

		if err := <-closed; err != nil {
			t.Fatalf("Close after the hint: %v", err)
		}

		if len(we.fs.early) != 0 {
			t.Fatalf("files closed under a hint: %v, want none", we.fs.early)
		}
	})
}

// TestWritebackCountsNoFailedWrite checks that a write the file refused adds
// nothing to the bytes owed: the segment it ended is not hinted for it.
func TestWritebackCountsNoFailedWrite(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		we := writebackBuild(t, newWritebackFS(), 1, 2*writebackRecord, nopSinkFor)
		id := we.append(t, 0, 1)

		we.fs.mu.Lock()
		we.fs.writeFail = syscall.EIO
		we.fs.mu.Unlock()

		if _, err := we.tryAppend(t, 0, 1); !errors.Is(err, syscall.EIO) {
			t.Fatalf("append over a failing write: got %v, want EIO", err)
		}

		synctest.Wait()

		if got := we.fs.hinted(id); got[0] != 0 {
			t.Fatalf("hints after one good and one failed record: got %d, want 0", got[0])
		}
	})
}

// TestWritebackKeepsTheReferenceCount checks a hint gives back exactly the
// reference it took: the cache's Shutdown after it still waits for a reader.
func TestWritebackKeepsTheReferenceCount(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		we := writebackBuild(t, newWritebackFS(), 1, writebackRecord, nopSinkFor)
		id := we.append(t, 0, 1)

		synctest.Wait()

		if got := we.fs.hinted(id); got[0] != 1 {
			t.Fatalf("hints at the step: got %d, want 1", got[0])
		}

		reader, err := we.e.cache.Acquire(id)
		if err != nil {
			t.Fatalf("Acquire(%d): %v", id, err)
		}

		we.w.Stop()

		if err := we.ss.Close(); err != nil {
			t.Fatalf("Close of the streams: %v", err)
		}

		shut := make(chan error, 1)
		go func() { shut <- we.e.cache.Shutdown() }()

		synctest.Wait()

		select {
		case err := <-shut:
			reader.Release()
			t.Fatalf("Shutdown returned (%v) with a reader on the segment, want it to wait", err)
		default:
		}

		reader.Release()

		if err := <-shut; err != nil {
			t.Fatalf("Shutdown after the reader: %v", err)
		}
	})
}

// TestWritebackSkipsAStreamWithNoSegment checks that bytes still owed when the
// segment they went to is sealed in place, or its stream closed, ask for
// nothing: the stream holds no segment to hint, and the seal synced them.
func TestWritebackSkipsAStreamWithNoSegment(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(s *segment.Stream) error
	}{
		{"sealed", func(s *segment.Stream) error { _, err := s.Seal(false); return err }},
		{"closed", (*segment.Stream).Close},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				we := writebackBuild(t, newWritebackFS(), 1, 2*writebackRecord, nopSinkFor)
				id := we.append(t, 0, 1)
				release := we.fs.hold(t, id)
				we.append(t, 0, 1)
				synctest.Wait()
				we.append(t, 0, 4)

				if err := c.end(we.ss.Stream(0)); err != nil {
					t.Fatalf("the end of the segment under a hint: %v", err)
				}

				release()
				synctest.Wait()

				if got := we.fs.hinted(id); got[0] != 1 {
					t.Fatalf(
						"hints on a segment its stream left: got %d, want only the one in flight",
						got[0],
					)
				}
			})
		})
	}
}
