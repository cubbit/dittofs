package badgerkv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	badger "github.com/dgraph-io/badger/v4"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// viewHas is whether a View sees key k. It fails the test if the View waits
// in the syncer's queue, which a held round would never answer.
func viewHas(t *testing.T, s *Store, k string) bool {
	t.Helper()

	type result struct {
		has bool
		err error
	}

	res := make(chan result, 1)

	go func() {
		var r result

		r.err = s.View(context.Background(), func(rd kv.Reader) error {
			_, err := rd.Get([]byte(k))
			r.has = err == nil

			if errors.Is(err, kv.ErrNotFound) {
				return nil
			}

			return err
		})
		res <- r
	}()

	for {
		select {
		case r := <-res:
			if r.err != nil {
				t.Fatalf("view of %s = %v, want nil", k, r.err)
			}

			return r.has
		default:
		}

		s.sync.mu.Lock()
		waiting := len(s.sync.waiting)
		s.sync.mu.Unlock()

		if waiting != 0 {
			t.Fatalf("view of %s waits for a sync round, want none", k)
		}

		runtime.Gosched()
	}
}

// A View beside a sync in flight returns while it runs, and sees the commits
// synced before it and none the sync has yet to cover.
func TestViewBesideRoundReadsLastSynced(t *testing.T) {
	h := newHoldRounds()
	s := openQuiet(t, h)

	if err := setKey(s, "old"); err != nil {
		t.Fatal(err)
	}

	h.hold()

	upd := make(chan error, 1)
	go func() {
		upd <- setKey(s, "new")
	}()

	<-h.entered

	before := s.sync.syncs.Load()

	if !viewHas(t, s, "old") {
		t.Error("view beside a held round misses a commit synced before it")
	}

	if viewHas(t, s, "new") {
		t.Error("view beside a held round sees the commit the round has not synced")
	}

	if n := s.sync.syncs.Load() - before; n != 0 {
		t.Errorf("rounds ended during the views = %d, want 0", n)
	}

	h.release()

	if err := <-upd; err != nil {
		t.Fatalf("update = %v, want nil", err)
	}

	if !viewHas(t, s, "new") {
		t.Error("view misses a commit whose update returned")
	}
}

// By the time a round answers its first waiter, Views read its commits. The
// unbuffered channels hold the syncer between its two answers.
func TestRoundPublishesBeforeItAnswers(t *testing.T) {
	s := openQuiet(t, newHoldRounds())

	if err := s.db.Update(func(b *badger.Txn) error {
		return b.Set([]byte("a"), []byte("v"))
	}); err != nil {
		t.Fatal(err)
	}

	first, second := make(chan error), make(chan error)

	s.sync.mu.Lock()
	s.sync.waiting = []waiter{{ts: math.MaxUint64, ch: first}, {ts: math.MaxUint64, ch: second}}
	s.sync.mu.Unlock()

	s.sync.kick <- struct{}{}

	if err := <-first; err != nil {
		t.Fatal(err)
	}

	has := viewHas(t, s, "a")

	if err := <-second; err != nil {
		t.Fatal(err)
	}

	if !has {
		t.Error("view after the round's first answer misses the commit the answer covers")
	}
}

// A round answers the calls it covers that joined after it began, and by then
// Views read what the answer covers. The syncer sends its two answers on
// unbuffered channels, so the View runs between them, with the round's own
// caller not answered yet.
func TestRoundPublishesBeforeItReleasesLateCalls(t *testing.T) {
	h := newHoldRounds()
	s := openQuiet(t, h)

	h.hold()

	upd := make(chan error, 1)
	go func() {
		upd <- setKey(s, "a")
	}()

	<-h.entered

	ts, err := version(s, "a")
	if err != nil {
		t.Fatal(err)
	}

	first, second := make(chan error), make(chan error)

	s.sync.mu.Lock()
	s.sync.waiting = append(s.sync.waiting, waiter{ts: ts, ch: first}, waiter{ts: ts, ch: second})
	s.sync.mu.Unlock()

	h.release()

	select {
	case err := <-first:
		if err != nil {
			t.Errorf("first late call = %v, want nil", err)
		}
	case err := <-upd:
		// Both still wait, so the store's last round has to answer them.
		go func() {
			_, _ = <-first, <-second
		}()

		t.Fatalf("round answered its own caller (%v) and not the late calls it covers", err)
	}

	// Not viewHas: it takes the queue's lock, which the syncer holds here.
	viewErr := s.View(context.Background(), func(r kv.Reader) error {
		_, err := r.Get([]byte("a"))

		return err
	})

	// Received before any failure ends the test, so Close finds the syncer free.
	if err := <-second; err != nil {
		t.Errorf("second late call = %v, want nil", err)
	}

	if err := <-upd; err != nil {
		t.Errorf("update = %v, want nil", err)
	}

	if viewErr != nil {
		t.Errorf("view after a late call's answer = %v, want the commit it covers", viewErr)
	}
}

// A round that fails without stopping the store leaves its commit written,
// and a later round makes it durable. So a View after the failed Update must
// not read the older snapshot, which says the commit never happened.
func TestViewAfterFailedRoundSeesItsCommit(t *testing.T) {
	h := newHoldRounds()
	s := openQuiet(t, h)

	h.mu.Lock()
	h.fail = syscall.EMFILE
	h.mu.Unlock()

	if err := setKey(s, "a"); !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("update whose round failed = %v, want EMFILE", err)
	}

	if err := s.View(context.Background(), func(r kv.Reader) error {
		_, err := r.Get([]byte("a"))

		return err
	}); err != nil {
		t.Errorf("view of the written commit = %v, want nil", err)
	}
}

// A failed round leaves no transaction of its own open. Badger's compaction
// keeps every version newer than the oldest open one, so a leaked one would
// keep all of them until the store is reopened.
func TestFailedRoundLetsOldVersionsGo(t *testing.T) {
	const commits = 5

	h := newHoldRounds()
	s := openQuiet(t, h)

	h.mu.Lock()
	h.fail = syscall.EMFILE
	h.mu.Unlock()

	if err := setKey(s, "failed"); !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("update whose round failed = %v, want EMFILE", err)
	}

	for range commits {
		if err := setKey(s, "k"); err != nil {
			t.Fatal(err)
		}
	}

	// Badger notes an ended transaction in the background, so the first
	// compactions may still keep every version.
	kept := 0

	for range 50 {
		// Dropping a prefix that has a key flushes the memtable and compacts.
		if err := setKey(s, "drop"); err != nil {
			t.Fatal(err)
		}

		if err := s.db.DropPrefix([]byte("drop")); err != nil {
			t.Fatal(err)
		}

		if kept = storedVersions(s, "k"); kept < commits {
			break
		}
	}

	if kept == 0 || kept >= commits {
		t.Errorf("versions of k after compaction = %d, want 1 to %d", kept, commits-1)
	}
}

// storedVersions is how many versions of key k Badger still stores.
func storedVersions(s *Store, k string) int {
	r := s.db.NewTransaction(false)
	defer r.Discard()

	it := r.NewKeyIterator([]byte(k), badger.IteratorOptions{AllVersions: true})
	defer it.Close()

	n := 0
	for it.Rewind(); it.Valid(); it.Next() {
		n++
	}

	return n
}

// Badger can fail a commit it has written, so an Update that returns such an
// error first waits for a round, and a View after it sees the commit. The fn
// writes the commit through Badger, then makes the Update's own commit fail.
func TestCommitErrorWaitsForRound(t *testing.T) {
	s := openQuiet(t, newHoldRounds())
	before := s.sync.syncs.Load()

	err := s.Update(context.Background(), func(tx kv.Txn) error {
		if err := s.db.Update(func(b *badger.Txn) error {
			return b.Set([]byte("a"), []byte("v"))
		}); err != nil {
			return err
		}

		if err := tx.Set([]byte("b"), []byte("v")); err != nil {
			return err
		}

		tx.(*txn).w.Discard()

		return nil
	})
	if err == nil || errors.Is(err, kv.ErrConflict) || !errors.Is(err, kv.ErrInDoubt) {
		t.Fatalf("update = %v, want a commit error that is no conflict and in doubt", err)
	}

	if n := s.sync.syncs.Load() - before; n != 1 {
		t.Errorf("rounds before the commit error returned = %d, want 1", n)
	}

	if !viewHas(t, s, "a") {
		t.Error("view after the commit error misses the written commit")
	}
}

// An Update that writes nothing, or whose fn fails, waits for the round that
// syncs what it read.
func TestUpdateWithNoCommitWaitsForWhatItRead(t *testing.T) {
	errFn := errors.New("fn failed")

	for _, want := range []error{nil, errFn} {
		h := newHoldRounds()
		s := openQuiet(t, h)

		h.hold()

		upd := make(chan error, 1)
		go func() {
			upd <- setKey(s, "a")
		}()

		<-h.entered

		read := make(chan error, 1)
		go func() {
			read <- s.Update(context.Background(), func(tx kv.Txn) error {
				if _, err := tx.Get([]byte("a")); err != nil {
					return err
				}

				return want
			})
		}()

		for joined := false; !joined; runtime.Gosched() {
			select {
			case err := <-read:
				t.Fatalf("update that returned %v did not wait for what it read", err)
			default:
			}

			s.sync.mu.Lock()
			joined = len(s.sync.waiting) != 0
			s.sync.mu.Unlock()
		}

		h.release()

		if err := <-read; !errors.Is(err, want) {
			t.Fatalf("update that commits nothing = %v, want %v", err, want)
		}

		if !viewHas(t, s, "a") {
			t.Errorf("view misses what an update that returned %v had read", want)
		}

		if err := <-upd; err != nil {
			t.Fatal(err)
		}
	}
}

// A View keeps its snapshot while rounds replace it, and the snapshot is
// discarded once its last reader returns, so Badger can drop old versions.
func TestReplacedSnapshotLivesUntilItsLastReader(t *testing.T) {
	s := openQuiet(t, newHoldRounds())

	if err := setKey(s, "k"); err != nil {
		t.Fatal(err)
	}

	var snap *badger.Txn

	if err := s.View(context.Background(), func(r kv.Reader) error {
		snap = r.(*reader).snap

		for i := range 3 {
			if err := setKey(s, strconv.Itoa(i)); err != nil {
				return err
			}
		}

		if _, err := r.Get([]byte("k")); err != nil {
			return fmt.Errorf("get after 3 rounds: %w", err)
		}

		if _, err := r.Get([]byte("0")); !errors.Is(err, kv.ErrNotFound) {
			return fmt.Errorf("get of a later commit = %w, want not found", err)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := snap.Get([]byte("k")); !errors.Is(err, badger.ErrDiscardedTxn) {
		t.Errorf("replaced snapshot after its last reader = %v, want it discarded", err)
	}
}

// Close leaves no snapshot open.
func TestCloseDiscardsSnapshot(t *testing.T) {
	s := open(t, Options{Dir: t.TempDir()})

	var snap *badger.Txn

	if err := s.View(context.Background(), func(r kv.Reader) error {
		snap = r.(*reader).snap

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := snap.Get([]byte("k")); !errors.Is(err, badger.ErrDiscardedTxn) {
		t.Errorf("snapshot after Close = %v, want it discarded", err)
	}
}

// A Reader kept past its View fails, though the snapshot it read lives on.
func TestReaderFailsAfterItsView(t *testing.T) {
	s := openQuiet(t, newHoldRounds())
	k := []byte("k")

	if err := setKey(s, "k"); err != nil {
		t.Fatal(err)
	}

	var (
		kept kv.Reader
		scan iter.Seq2[kv.KeyValue, error]
	)

	if err := s.View(context.Background(), func(r kv.Reader) error {
		kept, scan = r, r.Scan(k, nil)

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	calls := map[string]func() error{
		"get": func() error {
			_, err := kept.Get(k)

			return err
		},
		"get many": func() error {
			_, err := kept.GetMany([][]byte{k})

			return err
		},
		"versions": func() error {
			_, err := kept.Versions([][]byte{k})

			return err
		},
		"before": func() error {
			_, _, err := kept.Before(k, []byte("k0"))

			return err
		},
		"scan": func() error {
			for _, err := range scan {
				return err
			}

			return nil
		},
	}
	for name, call := range calls {
		if err := failure(call); !errors.Is(err, badger.ErrDiscardedTxn) {
			t.Errorf("%s after its view = %v, want %v", name, err, badger.ErrDiscardedTxn)
		}
	}

	if !viewHas(t, s, "k") {
		t.Error("a later view misses k")
	}
}

// failure is call's error, or the one it panics with: Badger panics when an
// iterator is opened on an ended transaction.
func failure(call func() error) (err error) {
	defer func() {
		if p, ok := recover().(error); ok {
			err = p
		}
	}()

	return call()
}

// A View that returns with a scan still open fails itself. Badger panics when
// a snapshot is discarded under an open iterator, which would otherwise hit
// whoever drops the shared snapshot last, the syncer included.
func TestViewFailsOnScanLeftOpen(t *testing.T) {
	s := openQuiet(t, newHoldRounds())

	if err := setKey(s, "k"); err != nil {
		t.Fatal(err)
	}

	stop := func() {}
	defer func() {
		stop()
	}()

	err := s.View(context.Background(), func(r kv.Reader) error {
		var next func() (kv.KeyValue, error, bool)

		next, stop = iter.Pull2(r.Scan([]byte("k"), nil))
		_, err, _ := next()

		return err
	})
	if !errors.Is(err, errScanOpen) {
		t.Errorf("view with a scan left open = %v, want %v", err, errScanOpen)
	}

	// The next round replaces the snapshot the scan still reads.
	if err := setKey(s, "after"); err != nil {
		t.Errorf("update after the leaked scan = %v, want nil", err)
	}
}

// Many Views read one snapshot at once, through every Reader method, while
// rounds replace it. Each Update sets every key to one value, so a View must
// find that value everywhere, before and after a round, and never one older
// than an Update that had returned when it began.
func TestConcurrentReadersShareSnapshot(t *testing.T) {
	const (
		readers, views = 8, 10
		rows           = 20
	)

	s := openQuiet(t, newHoldRounds())
	ctx := context.Background()
	keys := make([][]byte, rows)

	for i := range keys {
		keys[i] = fmt.Appendf(nil, "p%02d", i)
	}

	setAll := func(n int64) error {
		return s.Update(ctx, func(tx kv.Txn) error {
			for _, k := range keys {
				if err := tx.Set(k, []byte(strconv.FormatInt(n, 10))); err != nil {
					return err
				}
			}

			return nil
		})
	}

	if err := setAll(0); err != nil {
		t.Fatal(err)
	}

	var (
		acked   atomic.Int64 // the newest value whose Update returned
		stopped atomic.Bool  // no Update follows
	)

	// round returns once an Update that had not returned at the call has.
	round := func() error {
		for was := acked.Load(); acked.Load() == was; runtime.Gosched() {
			if stopped.Load() {
				return errors.New("the writer stopped")
			}
		}

		return nil
	}

	// read is one View's fn; began is the newest acknowledged value before it.
	read := func(r kv.Reader, began int64) error {
		want, err := r.Get(keys[0])
		if err != nil {
			return err
		}

		first, err := strconv.ParseInt(string(want), 10, 64)
		if err != nil {
			return err
		}

		if first < began {
			return fmt.Errorf("view reads %d, older than the acknowledged %d", first, began)
		}

		n := 0

		for row, err := range r.Scan([]byte("p"), nil) {
			if err != nil {
				return err
			}

			// A round ends, and replaces the snapshot, with the scan open.
			if n == 0 {
				if err := round(); err != nil {
					return err
				}
			}

			if !bytes.Equal(row.Key, keys[n]) || !bytes.Equal(row.Value, want) {
				return fmt.Errorf("scan row %d = %s, want %s = %s", n, row, keys[n], want)
			}

			n++
		}

		if n != rows {
			return fmt.Errorf("scan found %d rows, want %d", n, rows)
		}

		values, err := r.GetMany(keys)
		if err != nil {
			return err
		}

		versions, err := r.Versions(keys)
		if err != nil {
			return err
		}

		for i := range keys {
			if !bytes.Equal(values[i], want) || versions[i] != versions[0] {
				return fmt.Errorf("%s = %s at version %d, want %s at %d",
					keys[i], values[i], versions[i], want, versions[0])
			}
		}

		last, ok, err := r.Before([]byte("p"), []byte("p99"))
		if err != nil {
			return err
		}

		if !ok || !bytes.Equal(last.Key, keys[rows-1]) || !bytes.Equal(last.Value, want) {
			return fmt.Errorf("before = %s %t, want %s = %s", last, ok, keys[rows-1], want)
		}

		return nil
	}

	var wg sync.WaitGroup

	for range readers {
		wg.Go(func() {
			for range views {
				began := acked.Load()

				if err := s.View(ctx, func(r kv.Reader) error {
					return read(r, began)
				}); err != nil {
					t.Error(err)

					return
				}
			}
		})
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	for n := int64(1); ; n++ {
		select {
		case <-done:
			return
		default:
		}

		if err := setAll(n); err != nil {
			t.Errorf("update %d = %v, want nil", n, err)
			stopped.Store(true)
			<-done

			return
		}

		acked.Store(n)
	}
}
