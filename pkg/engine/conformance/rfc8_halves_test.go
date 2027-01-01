//go:build engine_offload

package conformance

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The remote halves of TestRFC8A_CloneResumedAtAFullLimit and
// TestRFC8A_RetryLaterAtTheShareLimit, each a test of its own beside them,
// whose known failures stay theirs: a red subtest of either would excuse any
// failure of its body.

// journalMax is the running journal's configured capacity, read from the
// engine's Stats; the row fails if the journal reports none.
func journalMax(t *testing.T, f *enginetest.Fixture) int64 {
	t.Helper()
	m := f.E.Stats().Journals[f.Dir].Stats.MaxBytes
	if m == 0 {
		t.Fatal("the journal reports a capacity of 0 bytes, so no fill is bounded")
	}
	return m
}

// remoteDown fails every put and every probe of the remote store as
// unreachable until the returned func is called.
func remoteDown(t *testing.T, r *memory.Wrapper) (up func()) {
	t.Helper()
	puts := r.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrTransient))
	probes := r.Inject(memory.Rule{Op: "health"}, memory.Fail(remote.ErrTransient))
	up = func() { puts(); probes() }
	t.Cleanup(up)
	return up
}

// boundedWrite writes p at off of file id of share s under a real-time bound, so
// a write that waits on a clock nothing moves answers the bound's error
// rather than hanging.
func boundedWrite(t *testing.T, f *enginetest.Fixture, s entity.ShareID, id entity.FileID, off int64, p []byte) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), backstop)
	defer cancel()
	_, err := f.E.Write(ctx, s, id, off, p, engine.WriteOpts{Done: func() {}})
	return err
}

// fillCap is the most a fill writes: twice the row journal's maximum, so a
// row on the fixture's default journal, whose maximum no fill reaches, fails
// by name rather than writing until the suite's timeout.
const fillCap = 2 * rowJournalMax

// fillUntilRefused writes file id of share s a page at a time from off until a
// write is refused, and answers that refusal and the offset it was refused
// at; the row fails if nothing refuses within twice the journal's maximum,
// capped at fillCap.
func fillUntilRefused(t *testing.T, f *enginetest.Fixture, s entity.ShareID, id entity.FileID, off int64) (int64, error) {
	t.Helper()
	p := pattern(pageSize, 80)
	limit := min(2*journalMax(t, f), fillCap)
	for ; off < limit; off += pageSize {
		if err := boundedWrite(t, f, s, id, off, p); err != nil {
			return off, err
		}
	}
	t.Fatalf("no write was refused within %d bytes", limit)
	return 0, nil
}

// secondOf creates a regular file in the second share's root.
func secondOf(t *testing.T, f *enginetest.Fixture, name string) entity.FileID {
	t.Helper()
	_, file := f.FS.Create(t, f.FS.Admin, f.SecondRoot, name, metadata.Regular(0o644))
	return file.ID
}

// limitSecond binds the second share with a journal limit of limit bytes.
func limitSecond(t *testing.T, f *enginetest.Fixture, limit int64) {
	t.Helper()
	f.Second.Limit = limit
	if err := f.E.Bind(t.Context(), f.Second); err != nil {
		t.Fatalf("Bind the second share at a limit of %d: %v", limit, err)
	}
}

// §2.5 clone resumed at a full limit, the remote half: a clone of a dirty
// extent crashed after its copies synced and before its phase 1, on a share
// at its journal limit with the remote down, is resumed by the restart's
// Start, which re-makes no copy the journal holds and serves every other
// file; an open of the destination and a write into the source extent are
// each held as capacity, ErrDelay(DelayCapacity), never DelayClone, which
// SMB would answer STATUS_FILE_LOCK_CONFLICT; once the remote returns the
// clone finishes and both files serve. The open of the destination reaches
// the engine as a write of its extent.
func TestRFC8A_CloneResumedAtAFullLimitWithTheRemoteDown(t *testing.T) {
	f := enginetest.New(t, enginetest.WithSegmentCap(mebi), enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer())
	ctx := t.Context()
	const n = 64 << 10
	limitSecond(t, f, mebi)
	src, dst := secondOf(t, f, "src"), secondOf(t, f, "dst")
	other, filler := secondOf(t, f, "other"), secondOf(t, f, "filler")
	s, o := pattern(n, 81), pattern(pageSize, 82)
	for _, w := range []struct {
		id entity.FileID
		p  []byte
	}{{src, s}, {other, o}} {
		if err := boundedWrite(t, f, f.Second.ID, w.id, 0, w.p); err != nil {
			t.Fatalf("write %d bytes: %v", len(w.p), err)
		}
	}
	up := remoteDown(t, f.Remote())

	// The clone's reservation holds its spares at once, one per segment cap its
	// bytes cross plus one, and the pool makes back in real time those the
	// writes' rolls took: reserved before they land, it is refused at once.
	const cloneSpares = (n+mebi-1)/mebi + 1
	f.AwaitSpares(cloneSpares)
	entered, release := f.HoldNextClone()
	cloned := make(chan error, 1)
	go func() { cloned <- f.E.Clone(bounded(t), f.Second.ID, src, f.Second.ID, dst, vfserr.Extent{Len: n}) }()
	recv(t, entered, "the clone's phase 1")
	if _, err := fillUntilRefused(t, f, f.Second.ID, filler, 0); !delayed(err, vfserr.DelayCapacity) {
		t.Fatalf("filling the share with the remote down: %v, want only the capacity delay", err)
	}
	// The crash drops what is not durable, so the files the row reads after
	// it are synced first, under the backstop since the clone is held; used
	// is read once the filler is durable, and the share stays at its limit
	// through the restart.
	h := f.HandleOf(f.Second.Tag)
	for _, id := range []entity.FileID{src, other, filler} {
		if _, err := h.Sync(bounded(t), journal.NewFileID(id)); err != nil {
			t.Fatalf("Sync: %v", err)
		}
	}
	used := f.E.Stats().Journals[f.Dir].Stats.Shares[f.Second.Tag].UsedBytes
	if used == 0 {
		t.Fatal("the second share's journal bytes read 0: its stats are missing, so no re-copy could show")
	}
	f.CrashAll()
	release()
	recv(t, cloned, "the dead process's clone") // its answer is the crash's, of no matter

	if got := f.E.Stats().Journals[f.Dir].Stats.Shares[f.Second.Tag].UsedBytes; got != used {
		t.Errorf("the share's journal bytes after the restart: %d, want %d: start re-made a copy the journal holds", got, used)
	}
	got := make([]byte, len(o))
	if _, err := f.E.Read(ctx, f.Second.ID, other, 0, got); err != nil || !bytes.Equal(got, o) {
		t.Errorf("another file of the share after the restart = %v, or other bytes; want it served", err)
	}
	for _, w := range []struct {
		what string
		id   entity.FileID
	}{{"an open of the destination", dst}, {"a write into the source extent", src}} {
		if err := boundedWrite(t, f, f.Second.ID, w.id, 0, o); !delayed(err, vfserr.DelayCapacity) {
			t.Errorf("%s while the resumed clone waits = %v, want ErrDelay(DelayCapacity), never DelayClone", w.what, err)
		}
	}

	up()
	settled(t, "the resumed clone finishing once the remote returned", func() bool {
		f.Clock.Advance(time.Second)
		p := make([]byte, n)
		_, err := f.E.Read(ctx, f.Second.ID, dst, 0, p)
		return err == nil && bytes.Equal(p, s)
	})
	if err := boundedWrite(t, f, f.Second.ID, src, 0, o); err != nil {
		t.Errorf("a write into the source after the clone finished: %v, want it served", err)
	}
}

// §10.2 retry later, the store legs. Each leg is a subtest over a fixture of
// its own.
func TestRFC8A_RetryLaterAtTheStore(t *testing.T) {
	// The journal full of dirty bytes with the remote reachable: ErrDelay,
	// never ErrNoSpace, and success once offload and repack free space.
	t.Run("reachable", func(t *testing.T) {
		f := offloadFixture(t, atRowMax())
		_, id := f.File("a")
		at, err := fillUntilRefused(t, f, f.Share.ID, id, 0)
		if !delayed(err, vfserr.DelayCapacity) || errors.Is(err, vfserr.ErrNoSpace) {
			t.Fatalf("the write into a journal full of dirty bytes = %v, want ErrDelay(DelayCapacity), never ErrNoSpace", err)
		}
		ageOut(f)
		offPass(t, f)
		if err := boundedWrite(t, f, f.Share.ID, id, at, pattern(pageSize, 83)); err != nil {
			t.Errorf("the write after offload and repack = %v, want success", err)
		}
	})

	// The remote unreachable past the caller's deadline: ErrDelay throughout,
	// never ErrNoSpace, and success once it returns.
	t.Run("unreachable", func(t *testing.T) {
		f := offloadFixture(t, atRowMax())
		up := remoteDown(t, f.Remote())
		_, id := f.File("a")
		at, err := fillUntilRefused(t, f, f.Share.ID, id, 0)
		if !delayed(err, vfserr.DelayCapacity) || errors.Is(err, vfserr.ErrNoSpace) {
			t.Fatalf("the write into a full journal with the remote down = %v, want ErrDelay(DelayCapacity), never ErrNoSpace", err)
		}
		// A write whose deadline, on the fixture's clock, passes with the
		// remote still down answers retry-later too.
		const deadline = time.Minute
		ctx := enginetest.ClockDeadline{Context: t.Context(), At: f.Clock.Now().Add(deadline)}
		answered := make(chan error, 1)
		go func() {
			_, err := f.E.Write(ctx, f.Share.ID, id, at, pattern(pageSize, 84), engine.WriteOpts{Done: func() {}})
			answered <- err
		}()
		f.Clock.Advance(deadline)
		if err := recv(t, answered, "the write past its deadline"); !delayed(err, vfserr.DelayCapacity) || errors.Is(err, vfserr.ErrNoSpace) {
			t.Errorf("the write past its deadline with the remote down = %v, want ErrDelay(DelayCapacity), never ErrNoSpace", err)
		}
		up()
		ageOut(f)
		offPass(t, f)
		if err := boundedWrite(t, f, f.Share.ID, id, at, pattern(pageSize, 85)); err != nil {
			t.Errorf("the write once the remote returned = %v, want success", err)
		}
	})

	// A put refused for quota, for its size (413) or for the credential
	// (403): the pass meets the store's ErrDenied with the refusal's own
	// cause, and a write into the full journal answers ErrNoSpace at once: a
	// write that waited would end at boundedWrite's bound. Once the size limit is
	// lifted or the credential restored, the write succeeds.
	//
	// decision: the wrapper answers the put with the DeniedError a store
	// returns, already classified; reading a service's raw reply as ErrDenied
	// rather than ErrInvalid is the S3 store's classifier, which RFC 4's suite
	// holds, and no engine row can reach it. What this row checks is that the
	// engine carries the refusal and its cause through unchanged.
	for _, leg := range []struct {
		name     string
		cause    remote.Cause
		code     string
		recovers bool
	}{
		{"quota", remote.CauseQuota, "QuotaExceeded", false},
		{"size", remote.CauseSize, "EntityTooLarge", true},
		{"access", remote.CauseAccess, "AccessDenied", true},
	} {
		t.Run(leg.name, func(t *testing.T) {
			f := offloadFixture(t, atRowMax())
			lift := f.Remote().Inject(memory.Rule{Op: "put"}, memory.Fail(&remote.DeniedError{Cause: leg.cause, Code: leg.code}))
			t.Cleanup(lift)
			_, id := f.File("a")
			offWrite(t, f, id, 0, pattern(mebi, 86))
			ageOut(f)
			var denied *remote.DeniedError
			if err := f.RunPass(bounded(t), f.Share.ID); !errors.As(err, &denied) || denied.Cause != leg.cause || errors.Is(err, remote.ErrInvalid) {
				t.Errorf("the pass whose puts the store refused for %s = %v, want ErrDenied of cause %s, not ErrInvalid", leg.cause, err, leg.cause)
			}
			at, err := fillUntilRefused(t, f, f.Share.ID, id, mebi)
			if !errors.Is(err, vfserr.ErrNoSpace) {
				t.Fatalf("the write into a full journal with puts refused for %s = %v, want ErrNoSpace at once", leg.cause, err)
			}
			if !leg.recovers {
				return
			}
			lift()
			offPass(t, f)
			if err := boundedWrite(t, f, f.Share.ID, id, at, pattern(pageSize, 87)); err != nil {
				t.Errorf("the write once puts are accepted again after %s = %v, want success", leg.cause, err)
			}
		})
	}
}

// §2.4 settings, the pool half: a namespace Target the carver refuses is
// refused at the share's Bind, which keeps the share's earlier binding; a
// Target the namespace's record changes underneath the engine is refused at
// the next Bind as a migration, and nothing is cut under the new value. Each
// leg writes the bytes a file written under the earlier binding holds, and
// asserts they chunk at that file's boundaries: content-defined chunking
// under the same settings cuts the same bytes the same way, and any other
// Target cuts them elsewhere.
func TestRFC8C_SettingsPoolHalf(t *testing.T) {
	f := offloadFixture(t)
	ctx := bounded(t)
	// refusedTarget is below the carver's smallest Target (RFC 2 §3.7);
	// changedTarget is a valid Target other than the fixture's.
	const refusedTarget, changedTarget = 1, 512 << 10
	const n = 4 * mebi
	p := pattern(n, 460)

	// chunking is the boundaries the binding in force cuts p at, in a new file.
	chunking := func(name string) []entity.Extent {
		_, id := f.File(name)
		offWrite(t, f, id, 0, p)
		ageOut(f)
		offPass(t, f)
		return extentsOf(t, f, id, n)
	}
	earlier := chunking("earlier")

	f.SetNamespaceTarget(f.Share.Namespace, refusedTarget)
	if err := f.E.Bind(ctx, f.Share); err == nil {
		t.Errorf("Bind with a namespace Target of %d succeeded, want the carver's refusal", refusedTarget)
	}
	if got := chunking("after the refusal"); !slices.Equal(got, earlier) {
		t.Errorf("after the refused Bind the same bytes chunk as %v, want the earlier binding's %v", got, earlier)
	}

	f.SetNamespaceTarget(f.Share.Namespace, changedTarget)
	if err := f.E.Bind(ctx, f.Share); err == nil || !strings.Contains(err.Error(), "migration") {
		t.Errorf("Bind with the namespace's Target changed underneath it = %v, want it refused as a migration", err)
	}
	if got := chunking("after the migration"); !slices.Equal(got, earlier) {
		t.Errorf("after the migration's refusal the same bytes chunk as %v, want the earlier binding's %v: something was cut under the new Target", got, earlier)
	}
}
