package datapath

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestVerifyWaitsForAnAppendBeforeComparing pins Verify against a writer
// parked between appending a record and publishing its index entry.
func TestVerifyWaitsForAnAppendBeforeComparing(t *testing.T) {
	parked := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var parkedOnce sync.Once
	c, _ := newTestCore(t, func(o *coreOptions) {
		o.beforeWrote = func() {
			parkedOnce.Do(func() {
				close(parked)
				<-release
			})
		}
	})
	t.Cleanup(unblock)

	compared := make(chan struct{})
	var comparedOnce sync.Once
	c.beforeVerifyUnindexed = func() {
		comparedOnce.Do(func() { close(compared) })
	}
	t.Cleanup(func() { c.beforeVerifyUnindexed = nil })

	s := mustShare(t, c, 1)
	f := testFile(1)
	wrote := make(chan error, 1)
	go func() {
		_, err := c.WriteAt(context.Background(), s, f, 0, make([]byte, 4096), 1)
		wrote <- err
	}()
	<-parked

	type result struct {
		report VerifyReport
		err    error
	}
	done := make(chan result, 1)
	go func() {
		r, err := c.Verify(context.Background())
		done <- result{report: r, err: err}
	}()
	<-compared

	select {
	case got := <-done:
		t.Fatalf("Verify returned while the append was unpublished: %+v", got)
	case <-time.After(100 * time.Millisecond): // bounded wait is the assertion: nothing signals that Verify stays blocked on the append domain
	}

	unblock()
	if err := <-wrote; err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("Verify: %v", got.err)
		}
		if len(got.report.Unindexed) != 0 || got.report.UnindexedWithheld {
			t.Fatalf("Verify after the append published reported unindexed=%+v withheld=%v, want clean",
				got.report.Unindexed, got.report.UnindexedWithheld)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Verify did not return after the append published")
	}
}
