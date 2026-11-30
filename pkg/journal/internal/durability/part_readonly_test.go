package durability

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestPartReportsAFailedSyncFollowedByAGoodSpareAsWritable covers the two
// refusals rule at the report: a failed sync alone, then a spare whose first
// sync succeeds, leave the report writable.
func TestPartReportsAFailedSyncFollowedByAGoodSpareAsWritable(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRigConfigured(t, 1, func(*Config) {})
	r.d.Start(r.streams)
	f, g := file(1), file(2)
	r.leaveAFailedSegment(t, f, g)
	if got := r.d.Stats().ReadOnly; got.ReadOnly {
		t.Fatalf("Stats().ReadOnly after one failed sync = %+v, want writable", got)
	}
	if err := mustReturn(t, "Sync in the spare", r.syncAsync(context.Background(), g)); err != nil {
		t.Fatalf("Sync in the spare = %v, want nil", err)
	}
	if got := r.d.Stats().ReadOnly; got.ReadOnly || got.Err != nil {
		t.Fatalf("Stats().ReadOnly after a good first sync in the spare = %+v, want writable", got)
	}
}

// TestPartReportsTwoRefusalsAsReadOnlyNamingTheSecond covers the same rule's
// other branch: the failed sync, then a failed first sync in the spare.
func TestPartReportsTwoRefusalsAsReadOnlyNamingTheSecond(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRigConfigured(t, 1, func(*Config) {})
	r.d.Start(r.streams)
	f, g := file(1), file(2)
	_, spare := r.leaveAFailedSegment(t, f, g)
	if got := r.d.Stats().ReadOnly; got.ReadOnly {
		t.Fatalf("Stats().ReadOnly after the first refusal = %+v, want writable", got)
	}
	second := errors.New("second boom")
	r.failSyncOf(t, spare.Segment, second)
	r.settlePool(t)
	_ = mustReturn(t, "Sync in the spare", r.syncAsync(context.Background(), g))
	eventually(t, "the report to turn read-only", func() bool { return r.d.Stats().ReadOnly.ReadOnly })
	got := r.d.Stats().ReadOnly
	if !errors.Is(got.Err, second) || got.SpareMade || got.Check != nil {
		t.Fatalf("Stats().ReadOnly = %+v, want read-only naming the second failure", got)
	}
}

// TestAStopNoEventCarriesStillEntersReadOnly covers a stop that hands the
// consumer no end event: after a failed sync, the spare's header write fails on
// the roll with an error that is not EROFS, and the stream stops. The stream's
// stop notification alone must reach the read-only entry.
func TestAStopNoEventCarriesStillEntersReadOnly(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRigConfigured(t, 1, func(*Config) {})
	r.d.Start(r.streams)
	f, g := file(1), file(2)
	first := r.appendKind(t, f, format.KindDelete, format.RecordBody{})
	if err := mustReturn(t, "Sync", r.syncAsync(context.Background(), f)); err != nil {
		t.Fatalf("Sync = %v, want nil", err)
	}
	r.failSyncOf(t, first.Segment, errors.New("first boom"))
	if _, err := r.streams.For(f).Seal(false); err == nil {
		t.Fatal("the seal was expected to fail")
	}
	eventually(t, "the worker to take the window", func() bool { return r.d.Stats().SyncFailures == 1 })
	r.settlePool(t)
	if err := r.d.Admit(); err != nil {
		t.Fatalf("Admit after one refusal = %v, want nil", err)
	}
	r.failNextWrite(t, first.Segment+1, syscall.EIO)
	r.appendFailing(t, g, 0)
	eventually(t, "Admit to refuse", func() bool { return r.d.Admit() != nil })
	got := r.d.Admit()
	if !errors.Is(got, core.ErrJournalReadOnly) || !errors.Is(got, syscall.EIO) {
		t.Fatalf("Admit = %v, want core.ErrJournalReadOnly wrapping syscall.EIO", got)
	}
	if ro := r.d.Stats().ReadOnly; !errors.Is(ro.Err, syscall.EIO) || ro.SpareMade {
		t.Fatalf("Stats().ReadOnly = %+v, want read-only naming EIO with no spare made", ro)
	}
}

// TestAStopOnTheJournalSOwnClosingEntersNothing covers the consumer's own
// line between deaths: every call a journal makes after its crash simulator
// abandons the seam fails with an error matching fs.ErrClosed, so a stream
// that stops over such a failure — a re-append's roll meeting the closed
// files while the journal dies — names its own journal's closing, never a
// refusal of the device, and must not enter the read-only state the next
// journal over the directory reads. A stop with any other cause still does.
func TestAStopOnTheJournalSOwnClosingEntersNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	r := newRigConfigured(t, 1, func(*Config) {})
	r.d.Start(r.streams)

	r.d.enterStopped(fmt.Errorf("%w: write 00000000000000000005.seg: %w", segment.ErrStreamStopped, fs.ErrClosed))
	if got := r.d.Admit(); got != nil {
		t.Fatalf("Admit() = %v after a stop over the journal's own closed files, want nil", got)
	}

	r.d.enterStopped(fmt.Errorf("%w: write 00000000000000000005.seg: %w", segment.ErrStreamStopped, syscall.EIO))
	got := r.d.Admit()
	if !errors.Is(got, core.ErrJournalReadOnly) || !errors.Is(got, syscall.EIO) {
		t.Fatalf("Admit() = %v after a stop over an EIO write, want ErrJournalReadOnly wrapping EIO", got)
	}
}
