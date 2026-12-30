package journal

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// An acknowledgement whose segment is held again by a class-mate's sweep, while
// the retirement worker holds the segment's claim, waits for that claim: a
// repack pass the claim shuts out moves nothing, so it must not count as one
// that left the segment held.
func TestAcknowledgeWaitsOutTheWorkersClaimOfAHeldSegment(t *testing.T) {
	p := classTestPlant(t)
	j, h := p.open(t)
	if err := j.core.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}

	mateReached := make(chan struct{})
	releaseMate := make(chan struct{})
	claimed := make(chan struct{})
	releaseClaim := make(chan struct{})
	var mateOnce, freeMateOnce, claimOnce, freeClaimOnce sync.Once
	freeMate := func() { freeMateOnce.Do(func() { close(releaseMate) }) }
	freeClaim := func() { freeClaimOnce.Do(func() { close(releaseClaim) }) }
	t.Cleanup(freeMate) // a failed assertion still frees both paths before the journal closes
	t.Cleanup(freeClaim)

	parked := make(chan core.SegmentID, 16)
	j.core.SetAckParked(func(id core.SegmentID) { parked <- id })
	var armed atomic.Bool
	j.core.SetRetirementAfterClaim(func(id core.SegmentID) {
		if id == 2 && armed.Load() {
			claimOnce.Do(func() {
				close(claimed)
				<-releaseClaim
			})
		}
	})
	j.core.Retirer().SetRetireHook(func(id core.SegmentID, _ segment.Reason) {
		if id == 1 {
			mateOnce.Do(func() { close(mateReached) })
			<-releaseMate
		}
	})
	releaseKeep(t, h)
	j.core.PromptRetirement(1)
	select {
	case <-mateReached:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the retirement of segment 1 never reached its hook")
	}

	acked := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(t.Context(), segmentTwo)
		acked <- err
	}()
	waitParked := func(want core.SegmentID, on string) {
		t.Helper()
		select {
		case id := <-parked:
			if id != want {
				t.Fatalf("the acknowledgement parked on segment %d, want %d, %s", id, want, on)
			}
		case err := <-acked:
			t.Fatalf("Acknowledge = %v before it parked on segment %d, %s", err, want, on)
		case <-time.After(time.Minute): // backstop only
			t.Fatalf("the acknowledgement neither returned nor parked on segment %d, %s", want, on)
		}
	}
	waitParked(1, "the in-flight class-mate")

	// The worker takes segment 2's claim and stops there; only then does the
	// class-mate's sweep hold the segment again.
	armed.Store(true)
	j.core.PromptRetirement(2)
	select {
	case <-claimed:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the retirement worker never claimed segment 2")
	}
	freeMate()
	waitParked(2, "whose claim the retirement worker holds")
	freeClaim()

	select {
	case err := <-acked:
		if err != nil {
			t.Fatalf("Acknowledge once the worker gave its claim back: %v", err)
		}
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the acknowledgement never looked again after the worker gave its claim back")
	}
	p.segmentTwoGone(t)

	if err := p.fixture.seam.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	_ = j.Close()
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h = p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); bytes.Contains(got, []byte{0x11}) {
		t.Fatalf("file 1's [0,16) after the crash read %x missing %v, want no byte of the deleted write", got, missing)
	}
}
