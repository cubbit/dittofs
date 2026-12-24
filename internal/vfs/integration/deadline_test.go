package integration

import (
	"bytes"
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// endable is a context whose deadline passes when the test closes done, so
// it passes at a point of the call rather than at a time.
type endable struct {
	context.Context
	done chan struct{}
}

func (c endable) Done() <-chan struct{} { return c.done }

func (c endable) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A stable write and a commit whose deadline passes while the device syncs
// answer ErrDelay with DelayCommit, which a client asks again, never
// ErrUnavailable, which an NFSv3 client reports to its application as a
// failed write. The write asked again succeeds.
func TestADeadlineMetInTheJournalsSyncIsADelay(t *testing.T) {
	const (
		n        = 4096
		backstop = 30 * time.Second
	)
	c := compose(t)
	h, _ := c.File("f")
	ref, data := vfs.Anonymous(h), bytes.Repeat([]byte("a"), n)
	stable := func(ctx context.Context) error {
		_, err := c.fs.Write(ctx, c.admin, ref, 0, data, vfs.FileSync)
		return err
	}
	if err := stable(t.Context()); err != nil {
		t.Fatalf("the first write: %v", err)
	}

	for _, call := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"a stable write", stable},
		{"a commit", func(ctx context.Context) error {
			if _, err := c.fs.Write(ctx, c.admin, ref, 0, data, vfs.Unstable); err != nil {
				return err
			}
			_, err := c.fs.Commit(ctx, c.admin, ref, 0, 0)
			return err
		}},
	} {
		hold := c.Seam.Hold(t, kit.OpSync, "*.seg")
		ctx := endable{t.Context(), make(chan struct{})}
		answered := make(chan error, 1)
		go func() { answered <- call.run(ctx) }()
		select {
		case <-hold.Reached():
		case err := <-answered:
			t.Fatalf("%s answered %v before it reached the device's sync", call.name, err)
		case <-time.After(backstop):
			t.Fatalf("%s reached no device sync in %v", call.name, backstop)
		}
		close(ctx.done)
		select {
		case err := <-answered:
			if !errors.Is(err, &vfs.Delay{Cause: vfs.DelayCommit}) {
				t.Errorf("%s whose deadline passed in the sync: %v, want ErrDelay(DelayCommit)", call.name, err)
			}
		case <-time.After(backstop):
			t.Fatalf("%s did not answer in %v of its deadline", call.name, backstop)
		}
		hold.Release()
	}
	if err := stable(t.Context()); err != nil {
		t.Errorf("the write asked again: %v", err)
	}
}

// The engine's write, commit and allocation read, called past the deadline,
// each answer ErrDelay with DelayCommit; cancelled, the context's own error.
func TestAnEngineCallPastItsDeadlineIsADelay(t *testing.T) {
	c := compose(t)
	_, f := c.File("f")
	if _, err := c.E.Write(t.Context(), c.Share.ID, f, 0, []byte("four"), engine.WriteOpts{}); err != nil {
		t.Fatalf("the first write: %v", err)
	}
	past, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	gone, leave := context.WithCancel(t.Context())
	leave()
	for _, call := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"Write", func(ctx context.Context) error {
			_, err := c.E.Write(ctx, c.Share.ID, f, 0, []byte("more"), engine.WriteOpts{})
			return err
		}},
		{"Commit", func(ctx context.Context) error {
			_, _, err := c.E.Commit(ctx, c.Share.ID, f, 0, 0)
			return err
		}},
		{"Allocation", func(ctx context.Context) error {
			_, err := c.E.Allocation(ctx, c.Share.ID, f, 0, 0)
			return err
		}},
	} {
		if err := call.run(past); !errors.Is(err, &vfs.Delay{Cause: vfs.DelayCommit}) {
			t.Errorf("%s past its deadline: %v, want ErrDelay(DelayCommit)", call.name, err)
		}
		if err := call.run(gone); !errors.Is(err, context.Canceled) {
			t.Errorf("%s once cancelled: %v, want the context's own error", call.name, err)
		}
	}
}

// A write and an allocation read wait on no metadata commit, so past their
// deadline they answer ErrDelay on a full metadata store too, where a commit of
// the same file answers no space.
func TestALateWriteOnAFullStoreIsADelay(t *testing.T) {
	c := compose(t)
	_, f := c.File("f")
	write := func(ctx context.Context) error {
		_, err := c.E.Write(ctx, c.Share.ID, f, 0, []byte("four"), engine.WriteOpts{})
		return err
	}
	if err := errors.Join(write(t.Context()), c.E.CommitExistence(t.Context(), c.Share.ID, f)); err != nil {
		t.Fatal(err)
	}
	full, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpSet, Key: "*", Action: sim.FaultAction{Err: syscall.ENOSPC}})
	if err != nil {
		t.Fatal(err)
	}
	c.FaultStore(full)
	if err := write(t.Context()); err != nil {
		t.Fatalf("a write in time on a full store: %v", err)
	}
	// A commit answers no space only once the store has refused one, so ask
	// until it does.
	for backstop := time.Now().Add(time.Minute); ; {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond) // one ask's length, not a wait for the refusal
		_, _, err := c.E.Commit(ctx, c.Share.ID, f, 0, 4)
		cancel()
		if errors.Is(err, vfs.ErrNoSpace) {
			break
		}
		if !errors.Is(err, vfs.ErrDelay) || time.Now().After(backstop) {
			t.Fatalf("the overwrite's commit on a full store: %v, want ErrNoSpace", err)
		}
	}
	ctx := endable{Context: t.Context(), done: make(chan struct{})}
	close(ctx.done)
	if err := write(ctx); !errors.Is(err, vfs.ErrDelay) {
		t.Errorf("a write past its deadline: %v, want ErrDelay", err)
	}
	if _, err := c.E.Allocation(ctx, c.Share.ID, f, 0, 4); !errors.Is(err, vfs.ErrDelay) {
		t.Errorf("an allocation read past its deadline: %v, want ErrDelay", err)
	}
}
