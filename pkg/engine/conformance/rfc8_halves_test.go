//go:build engine_offload

package conformance

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The remote halves of two first-part rows, each a test of its own beside
// the first part's, whose known failures stay theirs: a red subtest of
// either would excuse any failure of its body.

// journalMax is the fixture journal's maximum, as the fixture sets it.
const journalMax = 64 * mebi

// capacityDelay reports whether err is the retry-later of capacity.
func capacityDelay(err error) bool {
	var d *vfserr.Delay
	return errors.As(err, &d) && d.Cause == vfserr.DelayCapacity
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

// tryWrite writes p at off of file id of share s under a real-time bound, so
// a write that waits on a clock nothing moves answers the bound's error
// rather than hanging.
func tryWrite(t *testing.T, f *enginetest.Fixture, s entity.ShareID, id entity.FileID, off int64, p []byte) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), backstop)
	defer cancel()
	_, err := f.E.Write(ctx, s, id, off, p, engine.WriteOpts{Done: func() {}})
	return err
}

// fillUntilRefused writes file id of share s a page at a time from off until a
// write is refused, and answers that refusal and the offset it was refused
// at; the row fails if nothing refuses within twice the journal's maximum.
func fillUntilRefused(t *testing.T, f *enginetest.Fixture, s entity.ShareID, id entity.FileID, off int64) (int64, error) {
	t.Helper()
	p := pattern(pageSize, 80)
	for ; off < 2*journalMax; off += pageSize {
		if err := tryWrite(t, f, s, id, off, p); err != nil {
			return off, err
		}
	}
	t.Fatalf("no write was refused within %d bytes", 2*journalMax)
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
		if err := tryWrite(t, f, f.Second.ID, w.id, 0, w.p); err != nil {
			t.Fatalf("write %d bytes: %v", len(w.p), err)
		}
	}
	up := remoteDown(t, f.Remote())

	entered, release := f.HoldNextClone()
	cloned := make(chan error, 1)
	go func() { cloned <- f.E.Clone(ctx, f.Second.ID, src, f.Second.ID, dst, vfserr.Extent{Len: n}) }()
	recv(t, entered, "the clone's phase 1")
	if _, err := fillUntilRefused(t, f, f.Second.ID, filler, 0); !capacityDelay(err) {
		t.Fatalf("filling the share with the remote down: %v, want only the capacity delay", err)
	}
	// The crash drops what is not durable: the files read after it are
	// committed first, so the share stays at its limit through the restart.
	for _, id := range []entity.FileID{src, other, filler} {
		if _, _, err := f.E.Commit(ctx, f.Second.ID, id, 0, 2*journalMax); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	}
	used := f.E.Stats().Journals[f.Dir].Stats.Shares[f.Second.Tag].UsedBytes
	f.CrashAll()
	release()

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
		if err := tryWrite(t, f, f.Second.ID, w.id, 0, o); !capacityDelay(err) {
			t.Errorf("%s while the resumed clone waits = %v, want ErrDelay(DelayCapacity), never DelayClone", w.what, err)
		}
	}

	up()
	for deadline := time.Now().Add(backstop); ; time.Sleep(10 * time.Millisecond) {
		f.Clock.Advance(time.Second)
		p := make([]byte, n)
		if _, err := f.E.Read(ctx, f.Second.ID, dst, 0, p); err == nil && bytes.Equal(p, s) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the resumed clone did not finish within %v of the remote's return", backstop)
		}
	}
	if err := tryWrite(t, f, f.Second.ID, src, 0, o); err != nil {
		t.Errorf("a write into the source after the clone finished: %v, want it served", err)
	}
}

// §10.2 retry later, the store legs. Each leg is a subtest over a fixture of
// its own.
func TestRFC8A_RetryLaterAtTheStore(t *testing.T) {
	// The journal full of dirty bytes with the remote reachable: ErrDelay,
	// never ErrNoSpace, and success once offload and repack free space.
	t.Run("reachable", func(t *testing.T) {
		f := offloadFixture(t)
		_, id := f.File("a")
		at, err := fillUntilRefused(t, f, f.Share.ID, id, 0)
		if !capacityDelay(err) || errors.Is(err, vfserr.ErrNoSpace) {
			t.Fatalf("the write into a journal full of dirty bytes = %v, want ErrDelay(DelayCapacity), never ErrNoSpace", err)
		}
		ageOut(f)
		offPass(t, f)
		if err := tryWrite(t, f, f.Share.ID, id, at, pattern(pageSize, 83)); err != nil {
			t.Errorf("the write after offload and repack = %v, want success", err)
		}
	})

	// The remote unreachable past the caller's deadline: ErrDelay throughout,
	// never ErrNoSpace, and success once it returns.
	t.Run("unreachable", func(t *testing.T) {
		f := offloadFixture(t)
		up := remoteDown(t, f.Remote())
		_, id := f.File("a")
		at, err := fillUntilRefused(t, f, f.Share.ID, id, 0)
		if !capacityDelay(err) || errors.Is(err, vfserr.ErrNoSpace) {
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
		if err := recv(t, answered, "the write past its deadline"); !capacityDelay(err) || errors.Is(err, vfserr.ErrNoSpace) {
			t.Errorf("the write past its deadline with the remote down = %v, want ErrDelay(DelayCapacity), never ErrNoSpace", err)
		}
		up()
		ageOut(f)
		offPass(t, f)
		if err := tryWrite(t, f, f.Share.ID, id, at, pattern(pageSize, 85)); err != nil {
			t.Errorf("the write once the remote returned = %v, want success", err)
		}
	})

	// A put refused for quota, for its size (413) or for the credential
	// (403): the pass meets the store's ErrDenied, never ErrInvalid, and a
	// write into the full journal answers ErrNoSpace at once: a write that
	// waited would end at tryWrite's bound. Once the size limit is lifted or
	// the credential restored, the write succeeds.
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
			f := offloadFixture(t)
			lift := f.Remote().Inject(memory.Rule{Op: "put"}, memory.Fail(&remote.DeniedError{Cause: leg.cause, Code: leg.code}))
			t.Cleanup(lift)
			_, id := f.File("a")
			offWrite(t, f, id, 0, pattern(mebi, 86))
			ageOut(f)
			if err := f.RunPass(t.Context(), f.Share.ID); !errors.Is(err, remote.ErrDenied) || errors.Is(err, remote.ErrInvalid) {
				t.Errorf("the pass whose puts the store refused for %s = %v, want ErrDenied, not ErrInvalid", leg.cause, err)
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
			if err := tryWrite(t, f, f.Share.ID, id, at, pattern(pageSize, 87)); err != nil {
				t.Errorf("the write once puts are accepted again after %s = %v, want success", leg.cause, err)
			}
		})
	}
}
