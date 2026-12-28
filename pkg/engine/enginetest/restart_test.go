package enginetest

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// Each restart that hands Start every bound share hands it the second share
// exactly when the stopped process had it bound, the first share always, and
// the plain restart after it hands only the first again.
func TestRestartsHandStartEveryBoundShare(t *testing.T) {
	controls := []struct {
		name    string
		restart func(t *testing.T, f *Fixture)
	}{
		{"CrashAll", func(t *testing.T, f *Fixture) { f.CrashAll() }},
		{"CrashAllAfter", func(t *testing.T, f *Fixture) { f.CrashAllAfter(func() {}) }},
		{"RestartAllAnsweringStart", func(t *testing.T, f *Fixture) {
			if err := f.RestartAllAnsweringStart(func() {}); err != nil {
				t.Fatalf("RestartAllAnsweringStart: %v", err)
			}
		}},
	}
	for _, c := range controls {
		for _, bound := range []bool{true, false} {
			name := c.name + "/only the first bound"
			if bound {
				name = c.name + "/both bound"
			}
			t.Run(name, func(t *testing.T) {
				f := New(t)
				if bound {
					if err := f.E.Bind(t.Context(), f.Second); err != nil {
						t.Fatalf("Bind the second share: %v", err)
					}
				}
				first, second := f.ShareOpens(f.Share.Tag), f.ShareOpens(f.Second.Tag)
				c.restart(t, f)
				if got := f.ShareOpens(f.Share.Tag) - first; got != 1 {
					t.Errorf("opens of the first share's tag in the restart = %d, want 1", got)
				}
				want := int64(0)
				if bound {
					want = 1
				}
				if got := f.ShareOpens(f.Second.Tag) - second; got != want {
					t.Errorf("opens of the second share's tag in the restart, bound %v = %d, want %d", bound, got, want)
				}
				second = f.ShareOpens(f.Second.Tag)
				f.Restart()
				if got := f.ShareOpens(f.Second.Tag) - second; got != 0 {
					t.Errorf("opens of the second share's tag in the plain restart after %s = %d, want 0", c.name, got)
				}
			})
		}
	}
}

// RestartAllAnsweringStart answers a Start whose start transaction fails on
// the second share, the write of its version limit, as its error: the write
// is made only for a share Start was handed.
func TestRestartAllAnsweringStartAnswersStartsError(t *testing.T) {
	f := New(t)
	if err := f.E.Bind(t.Context(), f.Second); err != nil {
		t.Fatalf("Bind the second share: %v", err)
	}
	err := f.RestartAllAnsweringStart(func() {
		limit := append(keys.ID([]byte{keys.KindS}, f.Second.ID[:]), keys.SVl)
		f.FailUpdatesSetting(func(key []byte) bool { return bytes.Equal(key, limit) })
	})
	if !errors.Is(err, ErrMatchedUpdate) {
		t.Fatalf("RestartAllAnsweringStart with the second share's version-limit write failing = %v, want the injected %v", err, ErrMatchedUpdate)
	}
	if f.E != nil {
		t.Errorf("f.E after the failed Start = %v, want nil", f.E)
	}
}

// resumeBackstop bounds the wait for a resumed clone to finish; resumePoll is
// the pause between polls of its destination, each advancing the clock a
// second so a retry the resumption waits on comes due.
const (
	resumeBackstop = 10 * time.Second
	resumePoll     = 10 * time.Millisecond
)

// A clone inside the second share, crashed before its phase 1, finishes after
// CrashAll: its phase 2 holds the source open, which needs the second share's
// shard served, as a node serves the shard of every share it starts.
func TestCrashAllFinishesACloneOfTheSecondShare(t *testing.T) {
	f := New(t)
	ctx := t.Context()
	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind the second share: %v", err)
	}
	_, src := f.FS.Create(t, f.FS.Admin, f.SecondRoot, "src", metadata.Regular(0o644))
	_, dst := f.FS.Create(t, f.FS.Admin, f.SecondRoot, "dst", metadata.Regular(0o644))
	const size = 4096
	p := bytes.Repeat([]byte{'s'}, size)
	if _, err := f.E.Write(ctx, f.Second.ID, src.ID, 0, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write the source: %v", err)
	}
	if _, err := f.HandleOf(f.Second.Tag).Sync(ctx, journal.NewFileID(src.ID)); err != nil {
		t.Fatalf("Sync the source: %v", err)
	}
	const cloneSpares = (size+SegmentCap-1)/SegmentCap + 1 // what the clone's reservation holds at once
	f.AwaitSpares(cloneSpares)
	entered, release := f.HoldNextClone()
	e, cloned := f.E, make(chan error, 1)
	go func() {
		cloned <- e.Clone(ctx, f.Second.ID, src.ID, f.Second.ID, dst.ID, vfserr.Extent{Len: size})
	}()
	select {
	case <-entered:
	case err := <-cloned:
		t.Fatalf("Clone answered %v before its phase 1, want it held there", err)
	}
	f.CrashAll()
	release()
	if err := <-cloned; err != nil {
		t.Logf("the crashed process's clone answered %v, the crash's answer, of no matter", err)
	}

	// The resumption runs on the engine's own goroutine, so the wait polls
	// the destination's read, the real condition.
	got := make([]byte, size)
	var err error
	for end := time.Now().Add(resumeBackstop); time.Now().Before(end); time.Sleep(resumePoll) {
		if _, err = f.E.Read(ctx, f.Second.ID, dst.ID, 0, got); err == nil {
			break
		}
		f.Clock.Advance(time.Second)
	}
	if err != nil {
		t.Fatalf("the resumed clone's destination read = %v, want nil within %v", err, resumeBackstop)
	}
	if !bytes.Equal(got, p) {
		t.Errorf("the resumed clone's destination = %q..., want the source's %d bytes of %q", got[:1], size, p[:1])
	}
}
