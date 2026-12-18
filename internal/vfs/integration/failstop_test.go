package integration

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// TestALostRemovalRecordRefusesTheShares holds the fail-stop a silently lost
// or torn metadata record asks for: the journal cannot name the effect of a
// removal whose bytes did not all reach the device, so it keeps the journal
// open, serves none of its shares and raises journal_unreconciled until a
// metadata reconcile exists. The fault is aimed at the removal's own write
// through its call site, so no data write or background seal can take it.
func TestALostRemovalRecordRefusesTheShares(t *testing.T) {
	// The journal's segment cap: far above what this test writes, and small
	// enough that the fault seam's snapshot at each sync and the scan at the
	// reopen stay cheap under the race detector, well inside the context.
	const segCap = 1 << 20

	for _, tc := range []struct {
		name   string
		action sim.FaultAction
	}{
		{"torn", sim.FaultAction{TearAfter: 16}},
		{"lost", sim.FaultAction{TearAfter: sim.Lose}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := compose(t, enginetest.WithSegmentCap(segCap))
			h, _ := c.File("f")

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			if _, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), 0, []byte("hello"), vfs.FileSync); err != nil {
				t.Fatalf("the write before the fault: %v", err)
			}

			sched, err := sim.NewSchedule(1, c.Clock, sim.Rule{
				Op:     kit.OpWrite,
				Key:    "*.seg",
				Caller: "*appendRemoval*",
				Action: tc.action,
			})
			if err != nil {
				t.Fatalf("the fault schedule: %v", err)
			}
			c.Seam.SetFault(sched)
			t.Cleanup(func() { c.Seam.SetFault(nil) })

			if _, err := c.fs.SetAttr(ctx, c.admin, vfs.Target{H: h}, vfs.AttrChange{
				Attrs: entity.Attrs{}.WithSize(1),
			}); err != nil {
				t.Fatalf("the truncate whose record is faulted: %v", err)
			}
			if !sched.Fired() {
				t.Fatal("the truncate wrote no journal record the schedule could fault")
			}

			// The journal's sync covers the record, so the mark proves it
			// and the next open finds a removal that does not verify.
			if _, err := c.fs.Commit(ctx, c.admin, vfs.Anonymous(h), 0, 0); err != nil {
				t.Fatalf("the commit over the faulted record: %v", err)
			}

			c.Crash()

			st := c.E.Stats()
			if got := st.Shares[c.Share.ID].Refused; got == nil {
				t.Fatalf("the share is served after a %s removal record, want it refused: %+v",
					tc.name, st.Shares[c.Share.ID])
			}

			owed := false
			for _, js := range st.Journals {
				for _, cond := range js.Conditions {
					if cond.Name == "journal_unreconciled" {
						owed = true
					}
				}
			}
			if !owed {
				t.Fatalf("no journal_unreconciled condition after a %s removal record: %+v",
					tc.name, st.Journals)
			}

			caller := c.smb(t, "after", c.FS.Admin.Principal)
			octx, ocancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer ocancel()
			_, err = c.fs.Open(octx, caller, vfs.OpenRequest{
				Dir: c.FS.Root, Name: []byte("f"), Disposition: vfs.OpenExisting,
				Access: entity.ReadData | entity.WriteData, Timeout: time.Minute,
			})
			if !errors.Is(err, vfs.ErrDelay) {
				t.Fatalf("an open of a refused share = %v, want the frozen delay", err)
			}
		})
	}
}

// TestAStableWriteLostByTheDevice tears the journal record of a stable write
// on a device that reports it whole, then crashes. Until the write's
// existence is committed nothing names it, so the file reads as it did
// before: RFC 28 §3.3 accepts that. Once it is committed the loss must show,
// and the share is refused.
func TestAStableWriteLostByTheDevice(t *testing.T) {
	const (
		off = 4096
		n   = 512
		// The journal's segment cap: far above what this test writes, and
		// small enough to keep each open and sync cheap under the race detector.
		segCap = 1 << 20
	)
	for _, tc := range []struct {
		name   string
		under  byte // a stable write under the torn one, not committed; 0 leaves the hole
		commit bool // the torn write's existence is committed before the crash
	}{
		{name: "over a hole"},
		{name: "over a hole, committed", commit: true},
		{name: "over uncommitted content", under: 'o'},
		{name: "over uncommitted content, committed", under: 'o', commit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := compose(t, enginetest.WithSegmentCap(segCap))
			h, id := c.File("f")
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			write := func(off int64, b byte) {
				t.Helper()
				if _, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), off, bytes.Repeat([]byte{b}, n), vfs.FileSync); err != nil {
					t.Fatalf("the stable write of %q at %d: %v", b, off, err)
				}
			}
			commit := func() {
				t.Helper()
				if err := c.E.CommitExistence(ctx, c.Share.ID, id); err != nil {
					t.Fatalf("the existence commit: %v", err)
				}
			}

			write(2*off, 'e') // past the torn write, so that one fills a hole
			commit()
			if tc.under != 0 {
				write(off, tc.under)
			}
			sched, err := sim.NewSchedule(1, c.Clock, sim.Rule{
				Op: kit.OpWrite, Key: "*.seg", From: 1, Count: 1, Action: sim.FaultAction{TearAfter: 16},
			})
			if err != nil {
				t.Fatalf("the fault schedule: %v", err)
			}
			c.Seam.SetFault(sched)
			write(off, 'n')
			c.Seam.SetFault(nil)
			if !sched.Fired() {
				t.Fatal("the stable write wrote no journal record the schedule could tear")
			}
			if tc.commit {
				commit()
			}
			c.Crash()

			refused := c.E.Stats().Shares[c.Share.ID].Refused
			if tc.commit {
				if refused == nil {
					t.Error("the share is served after a committed write's record was lost, want it refused")
				}
				return
			}
			if refused != nil {
				t.Fatalf("the share is refused, want the file as before the write: %v", refused)
			}
			got := make([]byte, n)
			if _, err := c.fs.Read(ctx, c.admin, vfs.Anonymous(h), off, got); err != nil || !bytes.Equal(got, bytes.Repeat([]byte{tc.under}, n)) {
				t.Errorf("the read after the crash: %q..., %v; want %q as before the write", got[:4], err, tc.under)
			}
		})
	}
}

// TestATornCrashLandsOnAnUnsyncedWrite holds the crash choice's other half:
// with an unsynced write in a file, CrashOrPlain tears it rather than
// falling back to a plain crash.
func TestATornCrashLandsOnAnUnsyncedWrite(t *testing.T) {
	c := compose(t)
	h, _ := c.File("f")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	if _, err := c.fs.Write(ctx, c.admin, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable); err != nil {
		t.Fatalf("the unsynced write: %v", err)
	}
	if refusal := c.CrashOrPlain(kit.Torn(1)); refusal != nil {
		t.Fatalf("CrashOrPlain tore nothing with an unsynced write: %+v", refusal)
	}
}
