package datapath

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

const (
	testSegmentCap = int64(64 << 10)
	// testStreams is the number of append streams a test core has.
	testStreams = 2
	// testHeadroomSpares is the headroom spares a test core that names
	// headroom records keeps: one per stream, its few records filling less.
	testHeadroomSpares = testStreams
	// testOpeningSpares is the opening spare a test core's pool keeps beside
	// its content target until its first stream takes a first segment.
	testOpeningSpares = 1
)

var testIdentity = core.JournalID{0xd, 0xa, 0x7, 0xa}

// limitCount is the generous version limit newTestCore sets on a core built
// over a fresh State, so the other tests keep writing without naming a limit
// themselves.
const limitCount = uint64(1) << 40

// newTestCore builds a Core over a real directory through the seam, with two
// streams and small segments, and closes it when the test ends. opts adjust
// the unexported options before the layers are built.
//
// A core built over a fresh State gets a generous version limit, so tests keep
// writing without naming one; a State that carries its own Counters gets none,
// and the noLimit option keeps the fresh core limitless too, so a test can hold
// a core that issues nothing until it sets a limit itself.
func newTestCore(t testing.TB, opts ...func(*coreOptions)) (*Core, *kit.Seam) {
	t.Helper()
	var o coreOptions
	for _, f := range opts {
		f(&o)
	}
	c, seam := buildCore(t, o)
	// The test files say the stream each appends on the way an open names
	// a recovered file's: a file's first interest takes the stream the room
	// gives it, so walks that search for a file of one stream or another
	// would place every candidate on the same one and never end. Seeded
	// round-robin over the streams instead, the same-distance bounds the
	// search patterns always had.
	for b := 1; b < 256; b++ {
		c.Streams().SeedStream(testFile(byte(b)), uint32(b%int(c.Streams().Len())))
	}
	if o.state.Counters == nil && !o.noLimit {
		// A fresh core issues no version until a limit is set, so a test that
		// writes through one without naming a limit gets a generous one here.
		if err := c.SetVersionLimit(core.Version{Counter: limitCount}); err != nil {
			t.Fatalf("SetVersionLimit: %v", err)
		}
	}
	return c, seam
}

// buildCore is newTestCore before the limit is set: the core and the seam it
// is built over, closed when the test ends, with its spares awaited.
func buildCore(t testing.TB, o coreOptions) (*Core, *kit.Seam) {
	t.Helper()
	dir := t.TempDir()
	if o.dir != "" {
		dir = o.dir
	}
	seam, err := kit.NewSeam(dir)
	if err != nil {
		t.Fatalf("the seam could not be made: %v", err)
	}

	targets := segment.Targets{Content: 2 * testStreams}
	if o.targets != (segment.Targets{}) {
		targets = o.targets
	}
	segCap := testSegmentCap
	if o.segmentCap != 0 {
		segCap = o.segmentCap
	}
	clock := o.clock
	if clock == nil {
		clock = kit.NewStopwatchClock()
	}
	fs := seam.FS()
	if o.wrapFS != nil {
		fs = o.wrapFS(fs)
	}
	c, err := newCore(Deps{
		FS:            fs,
		Clock:         clock,
		Dir:           dir,
		Identity:      testIdentity,
		Streams:       testStreams,
		SegmentCap:    segCap,
		ExtentLimit:   1 << 20,
		Descriptors:   core.NewDescriptorBudget(64),
		Tracer:        o.tracer,
		FormatVersion: o.formatVersion,
		Targets:       targets,
		Check:         o.check,
		IdleSealBytes: o.idleSealBytes,
	}, o.state, o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		// A core a recorded run abandoned is left unclosed: its cleanup
		// would wait on the very blocked call the run's watchdog already
		// failed the test for, hanging the binary until the suite's
		// timeout, the same reason the public concurrency test abandons
		// its journal rather than closing it.
		if _, abandoned := abandonedCores.Load(c); abandoned {
			return
		}
		err := c.Close()
		// Only a seam that was crashed closed every descriptor under the core,
		// so only then may a close error be fs.ErrClosed; any other error
		// joined with it still fails the test.
		if _, crashed := crashedSeams.Load(seam); crashed {
			err = withoutErrClosed(err)
		}
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	awaitSpares(t, c, o.maxBytes)
	return c, seam
}

// awaitSpares waits until the pool has readied its content spares to its
// target. The pool makes spares one at a time and stops once the target is
// met, so after it returns no spare is being made, and none lands later
// unless something takes one.
//
// A core whose journal maximum caps the footprint below the pool's target
// (maxBytes, from Deps or the options, zero meaning unbounded) can never
// ready the usual two spares a stream: the wait then asks for the spares the
// maximum leaves it.
func awaitSpares(t testing.TB, c *Core, maxBytes int64) {
	t.Helper()
	want := int64(2 * testStreams)
	if n := c.contentTarget; n > 0 {
		want = int64(n)
	}
	if maxBytes > 0 && maxBytes < want*testSegmentCap {
		want = max(maxBytes/testSegmentCap, 1)
	}
	for deadline := time.Now().Add(5 * time.Second); c.pool.Counters().Spares < want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the pool never readied its spares: %+v", c.pool.Counters())
		}
	}
	// The pool settles, its opening spare made or refused at the maximum, so
	// no make is in flight when the test starts; a pool the maximum leaves
	// short answers its idle shortage.
	if err := c.pool.WaitSpares(t.Context()); err != nil && !errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("WaitSpares once the spares were ready: %v", err)
	}
}

// crashedSeams holds the seams a test crashed.
var crashedSeams sync.Map

// abandonedCores holds the cores a recorded run abandoned on its watchdog: a
// core in it is left unclosed by the cleanup, for its Close would wait on
// the blocked call the run already failed the test on.
var abandonedCores sync.Map

// withoutErrClosed returns the leaves of err that are not fs.ErrClosed, joined,
// or nil when there are none.
func withoutErrClosed(err error) error {
	switch e := err.(type) {
	case nil:
		return nil
	case interface{ Unwrap() []error }:
		var rest []error
		for _, c := range e.Unwrap() {
			rest = append(rest, withoutErrClosed(c))
		}
		return errors.Join(rest...)
	default:
		if errors.Is(err, fs.ErrClosed) {
			return nil
		}
		return err
	}
}

// testFile returns a file id distinguished by b.
func testFile(b byte) core.FileID { return core.NewFileID([16]byte{b}) }

// publish appends a write of payload at off to f and publishes it through the
// core's index and accounts its delta, under the file's append domain, as a
// writer does. It returns the write's version.
func publish(t *testing.T, c *Core, f core.FileID, off int64, payload string) core.Version {
	t.Helper()
	unlock := c.domains.Lock(f)
	defer unlock()
	v, err := c.counters.Draw()
	if err != nil {
		t.Fatalf("Draw: %v", err)
	}
	seq, err := c.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	x := core.Extent{Off: off, Len: int64(len(payload))}
	p, err := c.Streams().For(f).Append(format.RecordHeader{
		Kind: format.KindWrite, File: f, Extent: x, Seq: seq, Version: v, Tag: 1,
	}, format.RecordBody{Payload: []byte(payload), MTime: 1})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	placed := index.Placed{Extent: x, Record: index.RecordAt{Segment: p.Loc.Segment, Offset: uint32(p.Loc.Off)}, Version: v}
	hd, err := c.Index().WriteRetain(1, f, placed, seq)
	if err != nil {
		t.Fatalf("WriteRetain: %v", err)
	}
	c.Account(hd)
	return v
}

// mustShare attaches a handle for tag with no limit and no floor, failing the
// test when the core refuses it. It is for the test goroutine only.
func mustShare(t *testing.T, c *Core, tag core.ShareTag) *Share {
	t.Helper()
	s, err := c.Share(tag, 0, core.Version{})
	if err != nil {
		t.Fatalf("Share(%d): %v", tag, err)
	}
	return s
}

func syncFiles(t *testing.T, c *Core, ids ...core.FileID) {
	t.Helper()
	if _, err := c.Durability().Sync(context.Background(), ids...); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}
