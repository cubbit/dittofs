package badgerkv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// noRaise is a ceiling period, and reach, longer than any test runs.
const noRaise = 24 * time.Hour

// After a sync fails, no commit is acknowledged until the store is reopened,
// though the syncs after it succeed: the failed one may have dropped pages a
// later sync does not write, so a commit acknowledged then could be lost.
func TestFailedSyncStopsAcknowledging(t *testing.T) {
	dir := t.TempDir()
	var failNext, openFails atomic.Bool
	faulty := func(path string, dataOnly bool) error {
		if openFails.CompareAndSwap(true, false) {
			return syscall.EMFILE
		}
		if failNext.CompareAndSwap(true, false) {
			return synced(syscall.EIO)
		}
		return syncFileOS(path, dataOnly)
	}
	ctx := context.Background()
	set := func(s *Store, k string) error {
		return s.Update(ctx, func(tx kv.Txn) error { return tx.Set([]byte(k), []byte("v")) })
	}

	// The clock's ceiling raises commit in the background; one landing
	// between reading synced and arming the fault would move synced past it.
	// Raising never in the test's length keeps every commit the test's own.
	s := open(t, Options{Dir: dir, SyncFile: faulty, CeilingPeriod: noRaise, CeilingAhead: noRaise})
	if err := set(s, "before"); err != nil {
		t.Fatalf("commit before the fault: %v", err)
	}
	// A failed open drops no page: it fails its round only. Commit until one
	// round has taken it.
	openFails.Store(true)
	for openFails.Load() {
		_ = set(s, "unopened")
	}
	if err := set(s, "before"); err != nil {
		t.Fatalf("commit after a failed open = %v, want nil", err)
	}
	was := s.sync.synced.Load()

	failNext.Store(true)
	if err := set(s, "failed"); !errors.Is(err, syscall.EIO) || !errors.Is(err, kv.ErrInDoubt) {
		t.Errorf("commit whose sync failed = %v, want EIO and in doubt: it is written, and may be read after a reopen", err)
	}
	if err := set(s, "after"); !errors.Is(err, syscall.EIO) {
		t.Errorf("commit after the failed sync = %v, want EIO: it was acknowledged though its sync could not cover the lost pages", err)
	}
	if err := s.View(ctx, func(kv.Reader) error { return nil }); !errors.Is(err, syscall.EIO) {
		t.Errorf("read of a snapshot holding unsynced commits = %v, want EIO", err)
	}
	if got := s.sync.synced.Load(); got != was {
		t.Errorf("synced = %d after the failed sync, want %d", got, was)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s = open(t, Options{Dir: dir, SyncFile: faulty})
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := set(s, "reopened"); err != nil {
		t.Errorf("commit after a reopen = %v, want nil", err)
	}
	if err := s.View(ctx, func(r kv.Reader) error {
		_, err := r.Get([]byte("before"))
		return err
	}); err != nil {
		t.Errorf("read of the commit synced before the fault = %v, want nil", err)
	}
}

// holdRounds wraps the real file sync so a test can hold a round inside its
// first file sync, and make the held round fail once released.
type holdRounds struct {
	mu      sync.Mutex
	gate    chan struct{}
	fail    error
	entered chan struct{}
}

func newHoldRounds() *holdRounds {
	return &holdRounds{entered: make(chan struct{}, 1)}
}

func (h *holdRounds) syncFile(path string, dataOnly bool) error {
	h.mu.Lock()
	g := h.gate
	h.mu.Unlock()

	if g != nil {
		select {
		case h.entered <- struct{}{}:
		default:
		}

		<-g
	}

	h.mu.Lock()
	fail := h.fail
	h.fail = nil
	h.mu.Unlock()

	if fail != nil {
		return fail
	}

	return syncFileOS(path, dataOnly)
}

// hold makes the next round stop in its first file sync until release.
func (h *holdRounds) hold() {
	h.mu.Lock()
	h.gate = make(chan struct{})
	h.mu.Unlock()
}

func (h *holdRounds) release() {
	h.mu.Lock()
	close(h.gate)
	h.gate = nil
	h.mu.Unlock()
}

// openQuiet opens a store syncing through h and stops its clock-ceiling
// writer, whose commit once a second would otherwise land in a held round.
// Close still works: the store gets fresh stop and done channels.
func openQuiet(t *testing.T, h *holdRounds) *Store {
	t.Helper()
	s := open(t, Options{Dir: t.TempDir(), SyncFile: h.syncFile})
	close(s.stop)
	<-s.done
	s.stop = make(chan struct{})
	done := make(chan struct{})
	close(done)
	s.done = done

	t.Cleanup(func() {
		// Close waits for the calls in flight: after a failure one may never
		// return, and the test must end with its own message, not hang.
		if t.Failed() {
			return
		}

		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	return s
}

// waitJoined returns once n calls wait in the syncer's queue, and fails the
// test if they never do.
func waitJoined(t *testing.T, s *Store, n int) {
	t.Helper()

	deadline := time.Now().Add(time.Minute)

	for {
		s.sync.mu.Lock()
		got := len(s.sync.waiting)
		s.sync.mu.Unlock()

		if got == n {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("calls waiting in the syncer queue = %d, want %d", got, n)
		}

		runtime.Gosched()
	}
}

func noRead(kv.Reader) error {
	return nil
}

func setKey(s *Store, k string) error {
	return s.Update(context.Background(), func(tx kv.Txn) error {
		return tx.Set([]byte(k), []byte("v"))
	})
}

// version is the commit version of key k.
func version(s *Store, k string) (uint64, error) {
	var v uint64

	err := s.db.View(func(txn *badger.Txn) error {
		it, err := txn.Get([]byte(k))
		if err != nil {
			return err
		}

		v = it.Version()

		return nil
	})

	return v, err
}

// A read the round in flight covers returns when that round ends, not after
// one more round.
func TestViewCoveredByRoundInFlightWaitsOneRound(t *testing.T) {
	h := newHoldRounds()
	s := openQuiet(t, h)
	s.sync.publish(nil) // as a failed round leaves it: a View then waits for a sync
	before := s.sync.syncs.Load()

	h.hold()

	upd := make(chan error, 1)
	go func() {
		upd <- setKey(s, "a")
	}()

	<-h.entered

	view := make(chan int64, 1)

	go func() {
		err := s.View(context.Background(), noRead)
		if err != nil {
			t.Errorf("view = %v, want nil", err)
		}

		view <- s.sync.syncs.Load() - before
	}()

	waitJoined(t, s, 1)
	h.release()

	if err := <-upd; err != nil {
		t.Fatalf("update = %v, want nil", err)
	}
	// Backstop only: a covered read that is removed but never answered hangs.
	select {
	case n := <-view:
		if n != 1 {
			t.Errorf("view covered by the round in flight returned after %d rounds, want 1", n)
		}
	case <-time.After(time.Minute):
		t.Fatal("view covered by the round in flight never returned")
	}

	// A read answered but left queued would cost a round of its own later.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if n := s.sync.syncs.Load() - before; n != 1 {
		t.Errorf("rounds run by close = %d, want 1: a covered read stayed queued", n)
	}
}

// A read whose snapshot a completed sync covers starts no round.
func TestSyncedReadStartsNoRound(t *testing.T) {
	h := newHoldRounds()
	s := openQuiet(t, h)
	ctx := context.Background()

	if err := setKey(s, "k"); err != nil {
		t.Fatal(err)
	}

	errFn := errors.New("fn failed")

	calls := []struct {
		name string
		call func() error
		want error
	}{
		{"view", func() error {
			return s.View(ctx, func(r kv.Reader) error {
				_, err := r.Get([]byte("k"))

				return err
			})
		}, nil},
		{"read-only update", func() error {
			return s.Update(ctx, func(tx kv.Txn) error {
				_, err := tx.Get([]byte("k"))

				return err
			})
		}, nil},
		{"update whose fn fails", func() error {
			return s.Update(ctx, func(kv.Txn) error {
				return errFn
			})
		}, errFn},
	}
	for _, c := range calls {
		before := s.sync.syncs.Load()

		h.hold()

		res := make(chan error, 1)
		go func() {
			res <- c.call()
		}()

		select {
		case err := <-res:
			if !errors.Is(err, c.want) {
				t.Errorf("%s = %v, want %v", c.name, err, c.want)
			}

			h.release()
		case <-h.entered:
			t.Errorf("%s started a sync round, want none: its snapshot was already synced", c.name)
			h.release()
			if err := <-res; !errors.Is(err, c.want) {
				t.Errorf("%s = %v, want %v", c.name, err, c.want)
			}
		}

		if n := s.sync.syncs.Load() - before; n != 0 {
			t.Errorf("%s: %d rounds ran, want 0", c.name, n)
		}
	}
}

// A call the round in flight does not cover waits for the next round: an
// Update for its own commit, a View for a snapshot newer than the round.
func TestCallNotCoveredWaitsForNextRound(t *testing.T) {
	h := newHoldRounds()
	s := openQuiet(t, h)
	s.sync.publish(nil) // as a failed round leaves it: a View then waits for a sync
	before := s.sync.syncs.Load()

	h.hold()

	upd := make(chan error, 1)
	go func() {
		upd <- setKey(s, "a")
	}()

	<-h.entered

	type result struct {
		rounds int64
		synced uint64
		err    error
	}

	b := make(chan result, 1)

	go func() {
		err := setKey(s, "b")
		b <- result{s.sync.syncs.Load() - before, s.sync.synced.Load(), err}
	}()

	waitJoined(t, s, 1)

	c := make(chan result, 1)

	var readTs uint64

	go func() {
		var r result

		r.err = s.View(context.Background(), func(rd kv.Reader) error {
			readTs = rd.(*reader).snap.ReadTs()
			r.rounds = s.sync.syncs.Load() - before
			r.synced = s.sync.synced.Load()

			return nil
		})
		c <- r
	}()

	waitJoined(t, s, 2)

	h.release()

	if err := <-upd; err != nil {
		t.Fatalf("update a = %v, want nil", err)
	}

	rb, rc := <-b, <-c
	if rb.err != nil || rc.err != nil {
		t.Fatalf("update b = %v, view = %v, want nil", rb.err, rc.err)
	}

	if rb.rounds != 2 {
		t.Errorf("update b returned after %d rounds, want 2: the held round predates it", rb.rounds)
	}

	if v, err := version(s, "b"); err != nil || rb.synced < v {
		t.Errorf("update b returned with synced %d, its commit %d (%v)", rb.synced, v, err)
	}

	if rc.rounds != 2 {
		t.Errorf("view returned after %d rounds, want 2: the held round predates it", rc.rounds)
	}

	if rc.synced < readTs {
		t.Errorf("view ran with synced %d, below its snapshot %d", rc.synced, readTs)
	}
}

// A failed round releases no read early, even one its version covers.
func TestFailedRoundReleasesNoCoveredRead(t *testing.T) {
	h := newHoldRounds()
	s := openQuiet(t, h)
	s.sync.publish(nil) // as a failed round leaves it: a View then waits for a sync
	was := s.sync.synced.Load()

	h.hold()
	h.mu.Lock()
	h.fail = synced(syscall.EIO)
	h.mu.Unlock()

	upd := make(chan error, 1)
	go func() {
		upd <- setKey(s, "a")
	}()

	<-h.entered

	view := make(chan error, 1)
	go func() {
		view <- s.View(context.Background(), noRead)
	}()

	waitJoined(t, s, 1)

	h.release()

	if err := <-upd; !errors.Is(err, syscall.EIO) {
		t.Errorf("update whose round failed = %v, want EIO", err)
	}

	if err := <-view; !errors.Is(err, syscall.EIO) {
		t.Errorf("view covered by the failed round = %v, want EIO", err)
	}

	if got := s.sync.synced.Load(); got != was {
		t.Errorf("synced = %d after the failed round, want %d", got, was)
	}
}

// Under concurrent calls every View runs on a synced snapshot and every
// Update returns with its commit synced.
func TestConcurrentCallsSeeOnlyDurableCommits(t *testing.T) {
	s := openQuiet(t, newHoldRounds())
	ctx := context.Background()

	// Each call waits for a round that syncs to disk, so the calls run in
	// sequence per worker are few: a busy disk makes one round take seconds.
	const workers, calls = 16, 20

	// Workers report here rather than through t, since after the backstop
	// below fails the test they may still be running. Each sends at most once.
	errs := make(chan error, 2*workers)

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(2)
		go func() {
			defer wg.Done()

			for i := range calls {
				k := fmt.Sprintf("w%d-%d", w, i)
				if err := setKey(s, k); err != nil {
					errs <- fmt.Errorf("update %s = %w, want nil", k, err)

					return
				}

				got := s.sync.synced.Load()
				if v, err := version(s, k); err != nil || got < v {
					errs <- fmt.Errorf("update %s: synced %d, commit %d (%v)", k, got, v, err)

					return
				}
			}
		}()
		go func() {
			defer wg.Done()

			for range calls {
				err := s.View(ctx, func(r kv.Reader) error {
					ts := r.(*reader).snap.ReadTs()
					if got := s.sync.synced.Load(); got < ts {
						return fmt.Errorf("view ran with synced %d, below its snapshot %d", got, ts)
					}

					return nil
				})
				if err != nil {
					errs <- fmt.Errorf("view = %w, want nil", err)

					return
				}
			}
		}()
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()
	// The syncer's wait takes no context, so a waiter never answered would
	// hang to the package timeout; this backstop names it instead, generous
	// because every call here really syncs.
	select {
	case <-done:
	case <-time.After(5 * time.Minute):
		t.Fatal("calls still waiting after 5 minutes: a waiter was never answered")
	}

	close(errs)

	for err := range errs {
		t.Error(err)
	}
}

// A round syncs the memtable WAL every time but a value-log file only in the
// first round that sees it: no commit writes one, so its header, which Badger
// writes when it creates the file, is all a sync has to cover.
func TestRoundSyncsAValueLogOnce(t *testing.T) {
	dir := t.TempDir()
	create := func(name string) {
		t.Helper()

		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	create("00001.mem")
	create("000001.vlog")

	var got []string

	// A failed open is a plain error, which fails only its own round.
	openErr := errors.New("open failed")
	failVlog := true
	y := &syncer{
		dir:  dir,
		from: map[string]int{".mem": 1, ".vlog": 1},
		syncFile: func(path string, dataOnly bool) error {
			got = append(got, fmt.Sprintf("%s dataOnly=%t", filepath.Base(path), dataOnly))
			if failVlog && filepath.Ext(path) == ".vlog" {
				return openErr
			}

			return syncFileOS(path, dataOnly)
		},
	}
	round := func(want ...string) {
		t.Helper()

		got = nil

		if err := y.syncFiles(); err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(got, want) {
			t.Errorf("round synced %q, want %q", got, want)
		}
	}

	if err := y.syncFiles(); !errors.Is(err, openErr) {
		t.Fatalf("round with a failed value-log open returned %v, want %v", err, openErr)
	}

	failVlog = false
	// The failed round synced no value-log file, so the next one syncs it.
	round("000001.vlog dataOnly=true", "00001.mem dataOnly=true")
	round("00001.mem dataOnly=true")
	create("000002.vlog")
	round("000002.vlog dataOnly=false", "00001.mem dataOnly=true")
	round("00001.mem dataOnly=true")
}

// The first round after Open syncs the value-log file Open created, since no
// earlier sync covered its header.
func TestFirstRoundAfterOpenSyncsValueLog(t *testing.T) {
	var (
		mu   sync.Mutex
		vlog int
	)

	s := open(t, Options{Dir: t.TempDir(), SyncFile: func(path string, dataOnly bool) error {
		if filepath.Ext(path) == ".vlog" {
			mu.Lock()
			vlog++
			mu.Unlock()
		}

		return syncFileOS(path, dataOnly)
	}})
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	if err := setKey(s, "a"); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()

	if vlog == 0 {
		t.Error("first round after Open synced no value-log file, want the one Open created")
	}
}
