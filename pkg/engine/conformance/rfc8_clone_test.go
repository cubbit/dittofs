//go:build engine_conformance

package conformance

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// §9.1 clone, the rows a clone's reservation, journal step, copies and phase
// 1 answer for. A clone keeps the destination's write outside its extent,
// staged before it, and one staged while it runs, held at its phase 1, lands
// without a stall; it never waits, no remote being composed, answering within
// a bound no clock moves, with the destination reading the source's
// journal-held bytes where the source is dirty and zeros where it is a hole,
// over the destination's prior content; and a clone whose reservation the
// destination's journal refuses fails before its journal step, the
// destination reading its prior content and both extents writable again,
// their registrations undone. The half left: the refused reservation is
// checked here for its refusal, retry-later or no space, and for what follows
// it; that it answers retry-later is TestRFC8A_CloneRetryLaterAtTheDestinationLimit's,
// which waits on the offload part, whose put-healthy store behind dirty bytes
// RFC 8 §10.2 asks for.
func TestRFC8A_Clone(t *testing.T) {
	f := enginetest.New(t)
	ctx := t.Context()
	const n = 64 << 10
	_, src := f.File("src")
	_, dst := f.File("dst")
	// The source is dirty in its first and last quarters, a hole between.
	s := make([]byte, n)
	copy(s, bytes.Repeat([]byte{'s'}, n/4))
	copy(s[3*n/4:], bytes.Repeat([]byte{'t'}, n/4))
	write(t, f, src, 0, s[:n/4])
	write(t, f, src, 3*n/4, s[3*n/4:])
	write(t, f, dst, 0, bytes.Repeat([]byte{'d'}, n))
	write(t, f, dst, 1<<20, []byte("outside"))
	// The writes above rolled onto content spares the pool makes back in real
	// time, and the clone's reservation holds its spares at once: one per
	// segment cap its bytes cross, plus one. Reserved before the refill
	// lands, it is refused the spare limit, which answers retry-later at
	// once, so the row waits for the spares its own reservation takes. The
	// copies' charge, the extent's dirty half with each write's records,
	// stays below n, so n sizes the caps it crosses; the count stays within
	// the fixture's content target, or the pool would never hold it.
	const cloneSpares = (n+enginetest.SegmentCap-1)/enginetest.SegmentCap + 1
	f.AwaitSpares(cloneSpares)
	// The test clock never moves, so a clone that waited on it, or on
	// anything else, would answer the bound's deadline.
	bctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	entered, release := f.HoldNextClone()
	cloned := make(chan error, 1)
	go func() { cloned <- f.E.Clone(bctx, f.Share.ID, src, f.Share.ID, dst, vfserr.Extent{Len: n}) }()
	select {
	case <-entered:
	case err := <-cloned:
		t.Fatalf("Clone answered %v before its phase 1", err)
	}
	if _, err := f.E.Write(bctx, f.Share.ID, dst, 2<<20, []byte("during"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a write outside the extent while the clone runs: %v, want it to land without a stall", err)
	}
	release()
	if err := <-cloned; err != nil {
		t.Fatalf("Clone: %v, want an answer without a wait", err)
	}
	if got := read(t, f, dst, 2<<20, 6); string(got) != "during" {
		t.Errorf("the write outside the extent staged during the clone reads %q", got)
	}
	if got := read(t, f, dst, 0, n); !bytes.Equal(got, s) {
		t.Error("the destination extent does not read the source, its data and its hole")
	}
	if got := read(t, f, dst, 1<<20, 7); string(got) != "outside" {
		t.Errorf("the write outside the extent reads %q after the clone", got)
	}

	// The second share's journal limit is below what the copies need.
	second := f.Second
	second.Limit = 16 << 10
	if err := f.E.Bind(ctx, second); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	full := secondFile(t, f, "full")
	prior := []byte("prior content")
	if _, err := f.E.Write(ctx, second.ID, full, 0, prior, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	err := f.E.Clone(ctx, f.Share.ID, src, second.ID, full, vfserr.Extent{Len: n})
	var d *vfserr.Delay

	retryLater := errors.As(err, &d) && d.Cause == vfserr.DelayCapacity
	if !retryLater && !errors.Is(err, vfserr.ErrNoSpace) {
		t.Fatalf("a clone its destination's journal cannot reserve: %v, want it refused", err)
	}
	got := make([]byte, len(prior))
	if _, err := f.E.Read(ctx, second.ID, full, 0, got); err != nil || !bytes.Equal(got, prior) {
		t.Errorf("the refused clone's destination reads %q, %v; want its prior content", got, err)
	}
	if _, err := f.E.Write(bctx, second.ID, full, 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a write into the refused clone's destination extent: %v, want its registration undone", err)
	}
	if _, err := f.E.Write(bctx, f.Share.ID, src, 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a write into the refused clone's source extent: %v, want its registration undone", err)
	}
}

// §9.1 clone, the refused reservation's answer: a clone whose reservation the
// destination's journal refuses at its limit, the destination holding dirty
// bytes, answers retry-later, ErrDelay(DelayCapacity). The row assumes a
// put-healthy store behind the dirty bytes (RFC 8 §10.2), which the
// offload part composes; until then the settled answer is no space and the
// row is listed as failing.
func TestRFC8A_CloneRetryLaterAtTheDestinationLimit(t *testing.T) {
	f := enginetest.New(t)
	ctx := t.Context()

	const n = 64 << 10

	_, src := f.File("src")
	write(t, f, src, 0, bytes.Repeat([]byte{'s'}, n))

	second := f.Second
	second.Limit = 16 << 10

	if err := f.E.Bind(ctx, second); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	full := secondFile(t, f, "full")
	opts := engine.WriteOpts{Done: func() {}}

	if _, err := f.E.Write(ctx, second.ID, full, 0, []byte("prior content"), opts); err != nil {
		t.Fatalf("write: %v", err)
	}

	err := f.E.Clone(ctx, f.Share.ID, src, second.ID, full, vfserr.Extent{Len: n})

	var d *vfserr.Delay

	if !errors.As(err, &d) || d.Cause != vfserr.DelayCapacity {
		t.Fatalf(
			"a clone its destination's journal cannot reserve: %v, want ErrDelay(DelayCapacity)",
			err,
		)
	}
}

// §9.1 removals of a cloning destination, its last assertion: once the
// clone is answered, its last batch has deleted the source's clone-kind
// open. The half left: the hole punch, truncate, second clone and unlink held
// until the clone is done, and the release prune leaving its Removal, are
// checked over the fake journal by the engine's unit tests; they move here
// with a fixture hold between two batches of a clone. Whether Release reports
// an unlinked source an orphan is the unit tests', which unlink one.
func TestRFC8A_RemovalsOfACloningDestination(t *testing.T) {
	f := enginetest.New(t)
	ctx := t.Context()
	const n = 64 << 10
	_, src := f.File("src")
	_, dst := f.File("dst")
	write(t, f, src, 0, bytes.Repeat([]byte{'s'}, n))
	// The write's roll took a spare the pool makes back in real time; the
	// clone's reservation is refused unless it finds all it holds at once.
	const cloneSpares = (n+enginetest.SegmentCap-1)/enginetest.SegmentCap + 1
	f.AwaitSpares(cloneSpares)
	if err := f.E.Clone(ctx, f.Share.ID, src, f.Share.ID, dst, vfserr.Extent{Len: n}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	opens, err := f.FS.Store.Opens().Of(ctx, f.Share.ID, src)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opens {
		if o.Kind == entity.OpenCloneSource {
			t.Errorf("the source's clone-kind open %+v outlived the clone", o)
		}
	}
}
