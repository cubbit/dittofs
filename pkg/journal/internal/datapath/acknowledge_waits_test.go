package datapath

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// A close landing between an acknowledgement's registration of its wait and
// one of its cancel paths leaves the cancel a no-op, never a write into the
// map the close emptied: every path that stops waiting cancels, whichever
// side of the close it runs on. A waiter that registers after the close
// answers the close at once.
func TestRetiredWaitsCancelAfterTheClose(t *testing.T) {
	var w retiredWaits
	const seg = core.SegmentID(2)
	ch := w.wait(seg)
	w.closeAll()
	if got := <-ch; got != retiredClosed {
		t.Fatalf("the waiter registered before the close received %v, want retiredClosed", got)
	}
	w.cancel(seg, ch)
	if late := w.wait(seg); <-late != retiredClosed {
		t.Fatalf("a waiter registered after the close did not answer the close at once")
	}
}

// parked runs waitRetired for seg on its own goroutine and returns what it
// answers. The backstop only bounds a wait that never ends, no time the code
// under test waits on; the context ends the goroutine a failed test leaves.
func parked(t *testing.T, c *Core, seg core.SegmentID, gone chan retiredAnswer) error {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := c.waitRetired(ctx, seg, gone)
		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		t.Fatalf("waitRetired did not answer within a minute") // a backstop bound
		return nil
	}
}

// A wait on a retirement answers the refusal once the journal is read-only,
// whatever the context: no retirement runs in a read-only journal, so none
// would answer it. The error names the segment, the sentinel and the cause,
// and the wait is dropped from the segment's waiters.
func TestWaitRetiredAnswersReadOnlyNamingTheSegment(t *testing.T) {
	c, _ := newTestCore(t)

	const seg = core.SegmentID(7)

	cause := errors.New("the device failed")
	gone := c.ackWaits.wait(seg)
	c.Durability().Enter(cause)

	err := parked(t, c, seg, gone)
	if !errors.Is(err, core.ErrJournalReadOnly) {
		t.Fatalf("waitRetired = %v, want it to wrap ErrJournalReadOnly", err)
	}

	if !errors.Is(err, cause) {
		t.Fatalf("waitRetired = %v, want it to wrap the cause the journal went read-only with", err)
	}

	if !strings.Contains(err.Error(), "segment 7") {
		t.Fatalf("waitRetired = %q, want it to name segment 7", err)
	}

	c.ackWaits.mu.Lock()
	left := len(c.ackWaits.waits[seg])
	c.ackWaits.mu.Unlock()

	if left != 0 {
		t.Fatalf("segment 7 keeps %d waiters after the read-only answer, want 0", left)
	}
}

// A retirement's answer that was already delivered when the journal turned
// read-only is the call's answer: the retirement happened, so the call says
// what it did, not that the journal is read-only.
func TestWaitRetiredPrefersAnAnswerAlreadyDelivered(t *testing.T) {
	const seg = core.SegmentID(7)

	for _, tc := range []struct {
		name    string
		answer  retiredAnswer
		wantErr string
	}{
		{name: "durable", answer: retiredDurable},
		{name: "not durable", answer: retiredNotDurable, wantErr: "directory sync failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestCore(t)
			c.Durability().Enter(errors.New("the device failed"))
			// Both the answer and the switch are ready on every call, and a
			// select picks one of two ready cases at random, so one call
			// could pass by luck; sixty-four cannot.
			for range 64 {
				gone := c.ackWaits.wait(seg)
				c.ackWaits.done(seg, tc.answer)

				err := parked(t, c, seg, gone)
				if errors.Is(err, core.ErrJournalReadOnly) {
					t.Fatalf("waitRetired = %v, want the delivered answer, not the refusal", err)
				}

				switch {
				case tc.wantErr == "" && err != nil:
					t.Fatalf("waitRetired = %v, want nil for a durable retirement", err)
				case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
					t.Fatalf("waitRetired = %v, want %q", err, tc.wantErr)
				}
			}
		})
	}
}
