//go:build journal_conformance

package conformance

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestRFC1C_ACrashForgetsTheFailedWindow holds the registry's half of a
// failed window: a reopen in the same process spares the segment, while a
// crash that drops the process's registry leaves the next open to judge its
// torn tail from the bytes, cutting and sealing it.
func TestRFC1C_ACrashForgetsTheFailedWindow(t *testing.T) {
	f := journaltest.New(t)
	tt := journaltest.Tag(3)
	th, err := f.J.Share(tt, 0, f.Floor())
	stub(t, "Share", err)
	if err != nil {
		t.Fatalf("attach T: %v", err)
	}
	id := journaltest.File(0)
	const keptAt = 1 << 20
	write(t, th, id, keptAt, distinct(0, 64<<10))
	syncFile(t, th, id)
	write(t, th, id, 0, distinct(1, 64<<10))
	seg := segmentOf(t, f, id, 0)
	if got := segmentOf(t, f, id, keptAt); got != seg {
		t.Fatalf("the synced record is in segment %d and the window's in %d, want one", got, seg)
	}
	name := segmentName(seg)

	f.FailNext(kit.OpSync, name, 1)
	_, err = th.Sync(t.Context(), id)
	stub(t, "Sync", err)
	if err != nil {
		t.Fatalf("the Sync over the failed window returned %v, want the re-append", err)
	}
	if err := th.Close(); err != nil {
		t.Fatalf("close T's handle: %v", err)
	}

	// The same process: the reopen spares the failed window's segment, and
	// the registry names it.
	f.Reopen()
	if !listed(t, f, name) {
		t.Fatalf("the failed segment %s is gone after the reopen, want it standing: a synced record holds it", name)
	}
	if got, err := f.FailedWindows(); err != nil || !slices.Contains(got, seg) {
		t.Fatalf("FailedWindows = %v, %v, want segment %d named", got, err, seg)
	}

	// A real crash drops the registry with the process, and the next open
	// judges the bytes alone: the torn tail is cut and sealed.
	f.Crash(kit.ForgettingRegistry())
	if got, err := f.FailedWindows(); err != nil || len(got) != 0 {
		t.Fatalf("FailedWindows after the crash = %v, %v, want none", got, err)
	}
	if !listed(t, f, name) {
		t.Fatalf("the failed segment %s is gone after the crash, want it standing: a synced record holds it", name)
	}
	if b := durable(t, f, name); !endsInTrailer(b) {
		t.Fatalf("the failed segment ends in no trailer, want the new process's open to have cut and sealed its torn tail")
	}
}

// TestRFC1C_SparedFailedWindowIsUnlinkedOnceNothingHoldsIt covers a failed
// window's segment a reopen spared while a synced record held it: it stands
// across the reopen, and when the tag's forget takes the last holder away the
// running journal unlinks it with no further reopen.
func TestRFC1C_SparedFailedWindowIsUnlinkedOnceNothingHoldsIt(t *testing.T) {
	f := journaltest.New(t)
	tt := journaltest.Tag(3)
	th, err := f.J.Share(tt, 0, f.Floor())
	stub(t, "Share", err)
	if err != nil {
		t.Fatalf("attach T: %v", err)
	}
	id := journaltest.File(0)
	const keptAt = 1 << 20
	write(t, th, id, keptAt, distinct(0, 64<<10))
	syncFile(t, th, id)
	write(t, th, id, 0, distinct(1, 64<<10))
	seg := segmentOf(t, f, id, 0)
	if got := segmentOf(t, f, id, keptAt); got != seg {
		t.Fatalf("the synced record is in segment %d and the window's in %d, want one", got, seg)
	}
	name := segmentName(seg)

	f.FailNext(kit.OpSync, name, 1)
	_, err = th.Sync(t.Context(), id)
	stub(t, "Sync", err)
	if err != nil {
		t.Fatalf("the Sync over the failed window returned %v, want the re-append", err)
	}
	if err := th.Close(); err != nil {
		t.Fatalf("close T's handle: %v", err)
	}
	f.Reopen()
	if !listed(t, f, name) {
		t.Fatalf("the failed segment %s is gone after the reopen, want it standing: a synced record holds it", name)
	}

	if err := f.J.Forget(t.Context(), tt); err != nil {
		t.Fatalf("forget: %v", err)
	}
	eventually(t, "the spared segment to be unlinked once nothing holds it", func() bool { return !listed(t, f, name) })
}
