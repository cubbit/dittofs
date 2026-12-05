package datapath

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/lockorder"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// withRecorder is the newTestCore option that installs the lock-order recorder
// on every lock the core wires.
func withRecorder(rec *lockorder.Recorder) func(*coreOptions) {
	return func(o *coreOptions) { o.recorder = rec }
}

// recFS is a pass-through wrapper over a real storage.FS: it tells the
// recorder about every call before delegating it, answering nothing itself
// nor standing in the real filesystem's place. The core holds no file index
// lock across its I/O, so the calls the recorder sees here are what reports
// that order broke, end to end.
type recFS struct {
	rec *lockorder.Recorder
	fs  storage.FS
}

// Create wraps the file the real FS returns, so the calls on it are told too.
func (r recFS) Create(name string) (storage.File, error) {
	r.rec.IO("create")
	f, err := r.fs.Create(name)
	if err != nil {
		return nil, err
	}
	return recFile{rec: r.rec, f: f}, nil
}

// Open wraps the file the real FS returns, so the calls on it are told too.
func (r recFS) Open(name string) (storage.File, error) {
	r.rec.IO("open")
	f, err := r.fs.Open(name)
	if err != nil {
		return nil, err
	}
	return recFile{rec: r.rec, f: f}, nil
}

func (r recFS) Rename(oldName, newName string) error {
	r.rec.IO("rename")
	return r.fs.Rename(oldName, newName)
}

func (r recFS) Remove(name string) error {
	r.rec.IO("remove")
	return r.fs.Remove(name)
}

func (r recFS) List() ([]string, error) {
	r.rec.IO("list")
	return r.fs.List()
}

func (r recFS) SyncDir() error {
	r.rec.IO("syncdir")
	return r.fs.SyncDir()
}

// recFile is recFS's pass-through over one open file.
type recFile struct {
	rec *lockorder.Recorder
	f   storage.File
}

func (f recFile) ReadAt(p []byte, off int64) (n int, err error) {
	f.rec.IO("readat")
	return f.f.ReadAt(p, off)
}

func (f recFile) ReadAtDirect(p []byte, off int64) (n int, err error) {
	f.rec.IO("readatdirect")
	return f.f.ReadAtDirect(p, off)
}

func (f recFile) WriteAt(p []byte, off int64) (n int, err error) {
	f.rec.IO("writeat")
	return f.f.WriteAt(p, off)
}

func (f recFile) Allocate(off, n int64) error {
	f.rec.IO("allocate")
	return f.f.Allocate(off, n)
}

func (f recFile) Sync() error {
	f.rec.IO("sync")
	return f.f.Sync()
}

func (f recFile) Truncate(size int64) error {
	f.rec.IO("truncate")
	return f.f.Truncate(size)
}

func (f recFile) Size() (int64, error) {
	f.rec.IO("size")
	return f.f.Size()
}

func (f recFile) Close() error {
	f.rec.IO("close")
	return f.f.Close()
}

// Name is the file's own metadata; the FS hands it out with no disk call.
func (f recFile) Name() string { return f.f.Name() }

// newRecordedCore builds a core over a real temp directory with the recorder
// installed on its index, segments, admission and file append locks, two
// streams and two shares, and publishes one file through each share so the
// helper's files sit on both streams before the test starts. Every file call
// the core makes passes the recorder through recFS.
//
// The counts are the fixture's own: a core that comes back with another
// shape of streams or shares fails here, not in whatever test built on it.
func newRecordedCore(t *testing.T) (*Core, *lockorder.Recorder, []*Share) {
	t.Helper()
	return newRecordedCoreOpts(t)
}

// newRecordedCoreOpts is newRecordedCore with further test options applied,
// so a test can park a call at one of the core's seams and still have the
// recorder and its FS wrapper wired. An option that hooks an operation the
// fixture's own publishes run — the afterAppend seam among them — must arm
// itself for the test's own call alone, for the fixture writes before the
// test starts.
func newRecordedCoreOpts(t *testing.T, opts ...func(*coreOptions)) (*Core, *lockorder.Recorder, []*Share) {
	t.Helper()
	rec := lockorder.NewRecorder()
	c, _ := newTestCore(t, append([]func(*coreOptions){
		withRecorder(rec),
		func(o *coreOptions) { o.wrapFS = func(fs storage.FS) storage.FS { return recFS{rec: rec, fs: fs} } },
	}, opts...)...)
	shares := []*Share{mustShare(t, c, 1), mustShare(t, c, 2)}
	if got := c.Streams().Len(); got != testStreams {
		t.Fatalf("the fixture's streams = %d, want %d", got, testStreams)
	}
	f := fid(1)
	files := []core.FileID{f, fileOnOtherStream(c, f)}
	if c.streams.IndexFor(files[0]) == c.streams.IndexFor(files[1]) {
		t.Fatalf("the fixture's files sit on one stream = %d, want streams 0 and 1",
			c.streams.IndexFor(files[0]))
	}
	for i, s := range shares {
		if _, err := c.WriteAt(context.Background(), s, files[i], 0, []byte("fixture"), 1); err != nil {
			t.Fatalf("WriteAt on the fixture's file %d through share %d: %v", i+1, s.Tag, err)
		}
	}
	return c, rec, shares
}

// fileOnOtherStream picks a file id the core's streams place on a stream
// other than f's. The answer is seeded, not searched for: a file's first
// interest takes the stream the room gives it, takes no room, and two
// interests with no appends between them read the same room, so every
// candidate a search looks at lands on one stream. Behind its records, the
// way the open names a recovered file's stream, the second fixture file
// takes the other one.
func fileOnOtherStream(c *Core, f core.FileID) core.FileID {
	c.streams.IndexFor(f)
	id := fid(2)
	c.streams.SeedStream(id, 1)
	return id
}

// streamFileID picks a fresh file id the core's streams place on stream n,
// beyond the ids the fixture published: it searches from a base no fixture
// file uses, so the id names a file no entry holds yet. The id names its
// stream the way the open names a recovered file's: a file's first interest
// takes the stream the room gives it without taking room, so a search reads
// one room for every candidate it looks at and finds them all on one stream.
func streamFileID(c *Core, n int) core.FileID {
	id := fid(1000 + streamFileSeq.Add(1))
	c.streams.SeedStream(id, uint32(n))
	return id
}

// streamFileSeq hands each streamFileID call a rank no earlier call used.
var streamFileSeq atomic.Uint64

// TestRecordedCoreFixture proves the recorder's wiring end to end: the
// fixture's own publishes record no violation, and a probe that holds a rank
// above the ones the core's layers take is reported by each of them, so a
// dropped Init or a dropped wiring fails here rather than everywhere.
func TestRecordedCoreFixture(t *testing.T) {
	c, rec, shares := newRecordedCore(t)

	// A publish to one fresh file from each share.
	for i, s := range shares {
		if _, err := c.WriteAt(context.Background(), s, fid(uint64(40+i)), 0, []byte("fixture"), 1); err != nil {
			t.Fatalf("WriteAt through share %d: %v", s.Tag, err)
		}
	}
	if got := rec.Violations(); len(got) != 0 {
		t.Fatalf("recorder violations after the publishes: %+v", got)
	}
	if got := rec.Checks("removal wait"); got != 0 {
		t.Fatalf("removal wait checks before any removal = %d, want 0", got)
	}

	// One real removal — a file written, then deleted — consults the wait's
	// check exactly once, so the fixture's later tests cannot pass on a
	// dropped assertion. The wait runs with the append domain released, so
	// the removal records no violation.
	doomed := fid(70)
	if _, err := c.WriteAt(context.Background(), shares[0], doomed, 0, []byte("doomed"), 1); err != nil {
		t.Fatalf("WriteAt of the doomed file: %v", err)
	}
	if _, err := c.Delete(context.Background(), shares[0], doomed); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := rec.Checks("removal wait"); got != 1 {
		t.Fatalf("removal wait checks after one deletion = %d, want 1", got)
	}
	if got := rec.Violations(); len(got) != 0 {
		t.Fatalf("recorder violations after the deletion: %+v", got)
	}

	// The probes hold a rank by hand, through the recorder's own entry
	// point, then drive one real entry point of each component; each must
	// report exactly the out-of-order acquisitions the wired lock makes,
	// so a dropped SetRecorder on any of them fails here.
	expectOutOfOrder(t, c, rec, lockorder.SegmentAppend, "pool",
		[]lockorder.Rank{lockorder.Capacity}, func() { c.pool.ReadyContent() })
	expectOutOfOrder(t, c, rec, lockorder.SegmentAppend, "set",
		[]lockorder.Rank{lockorder.Capacity}, func() { c.set.ShareBytes(1) })
	// A view of a written file takes the shard's file map lock, releases
	// it, then the file's index lock: two acquisitions out of order, the
	// map's first.
	expectOutOfOrder(t, c, rec, lockorder.SegmentAppend, "index",
		[]lockorder.Rank{lockorder.FileMap, lockorder.FileIndex}, func() {
			c.index.Span(fid(40), core.Extent{Off: 0, Len: 1024})
		})
	expectOutOfOrder(t, c, rec, lockorder.SegmentAppend, "capacity admission",
		[]lockorder.Rank{lockorder.Capacity}, func() { c.cap.HeldEntries() })
	expectOutOfOrder(t, c, rec, lockorder.SegmentAppend, "headroom",
		[]lockorder.Rank{lockorder.Capacity}, func() { c.headroom.Spent() })
	expectOutOfOrder(t, c, rec, lockorder.Capacity, "file append table",
		[]lockorder.Rank{lockorder.FileAppend}, func() {
			unlock := c.domains.Lock(fid(99))
			unlock()
		})

	// The stream probes hold a plain storage guard — the one rank ordered
	// above the segment append a probe can hold — then ask each stream to
	// seal a segment no stream holds, which takes that stream's append lock
	// alone and is refused under it with no I/O. Room takes no lock: it
	// reads a figure the appends publish. One probe per stream, so a stream
	// whose lock was left unranked fails its own.
	for i := 0; i < c.streams.Len(); i++ {
		expectOutOfOrder(t, c, rec, lockorder.StorageGuard, fmt.Sprintf("stream %d", i),
			[]lockorder.Rank{lockorder.SegmentAppend}, func() {
				if _, err := c.streams.Stream(i).SealOpen(^core.SegmentID(0), false); !errors.Is(err, segment.ErrNotOpenSegment) {
					t.Errorf("stream %d's append lock probe = %v, want ErrNotOpenSegment", i, err)
				}
			})
	}

	// The descriptor cache's guard reference is checked when it is granted:
	// taken under the file index it is reported, so a cache whose recorder
	// was never installed reports nothing and fails the count here.
	placed, _ := c.index.Span(fid(40), core.Extent{Off: 0, Len: 1024})
	if len(placed) == 0 {
		t.Fatalf("the fixture's written file holds no placed record")
	}
	before := len(rec.Violations())
	probe := probeLock{component: "cache"}
	rec.Acquire(lockorder.FileIndex, probe)
	ref, err := c.cache.Acquire(placed[0].Record.Segment)
	rec.Release(probe)
	if err != nil {
		t.Fatalf("Acquire of the fixture's segment: %v", err)
	}
	ref.Release()
	vs := rec.Violations()[before:]
	if len(vs) != 1 || vs[0].Kind != lockorder.GuardUnderIndex || vs[0].Rank != lockorder.StorageGuard {
		t.Fatalf("cache wiring: violations for a reference granted under the file index = %+v, want exactly one guard under index of storage guard", vs)
	}

	// The probe list above is hand-written, so it must cover the whole
	// order: every one of the six domains appears among the violations the
	// probes produced, so a domain a probe never drove — a lock this
	// fixture wired no recorder into, whose acquisitions report nothing —
	// fails here rather than passing unseen with rank 0.
	saw := map[lockorder.Rank]bool{}
	for _, v := range rec.Violations() {
		saw[v.Rank] = true
	}
	for _, rank := range []lockorder.Rank{
		lockorder.FileAppend, lockorder.Capacity, lockorder.FileIndex,
		lockorder.FileMap, lockorder.SegmentAppend, lockorder.StorageGuard,
	} {
		if !saw[rank] {
			t.Errorf("no probe violation ranks %s: the fixture's probes never drove a lock of that domain, so a whole domain can stay unwired; a single lock of one still can, which each probe's exact count is the net for", rank)
		}
	}
}

// expectOutOfOrder drives one component's probe: it holds the rank held by
// hand on a fresh goroutine — the recorder keeps each goroutine's books
// apart, so a probe there is free of whatever the test goroutine holds — runs drive, one real entry point of the
// component, and asserts the recorder reports exactly one out-of-order
// acquisition for each rank in want, in order, each against the probe's own
// hold. A component whose SetRecorder wiring was dropped keeps its locks
// unranked, records nothing, and fails the count.
func expectOutOfOrder(t *testing.T, c *Core, rec *lockorder.Recorder, held lockorder.Rank, component string, want []lockorder.Rank, drive func()) {
	t.Helper()
	before := len(rec.Violations())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec.Acquire(held, probeLock{component: component})
		drive()
		rec.Release(probeLock{component: component})
	}()
	recordedAwait(t, c, component+" probe", done)
	vs := rec.Violations()
	if len(vs) != before+len(want) {
		t.Fatalf("%s probe: violations = %d, want %d: %+v", component, len(vs), before+len(want), vs[before:])
	}
	for i, v := range vs[before:] {
		if v.Kind != lockorder.OutOfOrder || v.Rank != want[i] {
			t.Fatalf("%s probe: violation %d = %s of %s, want out of order of %s", component, i, v.Kind, v.Rank, want[i])
		}
		if held == lockorder.StorageGuard {
			// What must not appear beside the probe's own guard hold
			// is any rank of another domain.
			for _, r := range v.Held {
				if r != lockorder.StorageGuard {
					t.Fatalf("%s probe: violation %d held = %v, want storage guard holds only", component, i, v.Held)
				}
			}
			continue
		}
		if len(v.Held) != 1 || v.Held[0] != held {
			t.Fatalf("%s probe: violation %d held = %v, want [%s]", component, i, v.Held, held)
		}
	}
}

// probeLock names the probe's hold books: the recorder's entry point takes
// any identity, and one struct per component never collides with a real
// lock's.
type probeLock struct{ component string }

// abandonRecorded leaves the core unclosed when its test already failed on
// the watchdog: the cleanup's Close would wait on the blocked call the run
// failed the test on, so the core is registered as abandoned and the cleanup
// skips it, the same reason the public concurrency test abandons its
// journal rather than closing it.
func abandonRecorded(t *testing.T, c *Core) {
	t.Helper()
	abandonedCores.Store(c, struct{}{})
}

// otherFreshFileOn picks a fresh file id on stream n other than the ones
// named, starting its search past every id the other fresh-picking helpers
// hand out so two picks on one stream cannot collide.
func otherFreshFileOn(c *Core, n int, not ...core.FileID) core.FileID {
outer:
	for k := uint64(1100); ; k++ {
		id := fid(k)
		if c.streams.IndexFor(id) != n {
			continue
		}
		for _, f := range not {
			if f == id {
				continue outer
			}
		}
		return id
	}
}
