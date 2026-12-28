package badgerkv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/metadata/kv"

	badger "github.com/dgraph-io/badger/v4"
)

// syncer is the store's group commit. Badger runs with its own sync off, and
// every commit that has finished writing waits here for the next sync, which
// covers all of them at once: concurrent Updates share one sync, and none is
// acknowledged before it. A View waits for none: it reads the newest snapshot
// a sync has covered, which holds every commit acknowledged before the View
// began and none that a power loss could still take back.
//
// A sync covers what Badger writes between two syncs, which is not only its
// active files: when a memtable or a value log fills, Badger starts a new file
// and leaves the old one's tail unsynced, and db.Sync covers only the active
// ones. So a sync fsyncs every memtable WAL and value-log file at or after the
// newest each previous sync covered, and the directory whenever a file was
// created since, which is what makes a new file's entry durable. A value-log
// file, which no commit writes, is synced only in the first sync that sees it.
//
// A failed sync stops the store from acknowledging anything more: the
// operating system may already have dropped the dirty pages it could not
// write and marked them clean, so a later sync can succeed without writing
// them. The failed round's waiters and every later one get the failure, and
// synced never rises past it, until the store is reopened. A failed open or
// listing drops no page, so it fails only its own round.
//
// decision: the store fails stop rather than re-writing what it lost, since
// Badger keeps no copy of a written commit it could write again. Nothing
// above the store reopens it: every write transaction then fails, and so
// does every read, since the last synced snapshot would hide the failed
// round's commits, whose outcome is unknown, and the engine's self-fence
// raises node_fenced once none has committed for its bound. A reopen in the
// same boot may still read back, from the page cache, pages the device never
// got, which only a host restart clears. Revisit if the node gains a path
// that reopens a failed store.
//
// ponytail: this reads Badger's file names (%05d.mem, %06d.vlog) and relies on
// fsync of a file writing back the pages Badger dirtied through its mapping,
// which holds on Linux. Replace it with Badger's own grouping if a release
// shares one WAL sync among the transactions of a batch.
type syncer struct {
	db       *badger.DB
	dir      string
	syncFile func(path string, dataOnly bool) error

	// synced is a version every commit at or below which is durable.
	synced atomic.Uint64
	syncs  atomic.Int64 // syncs run, for tests

	// snap is the newest synced snapshot, which every View shares; nil from a
	// failed round to the next that succeeds. snapMu also guards the refs of
	// every snapshot.
	snapMu sync.Mutex
	snap   *snapshot

	mu      sync.Mutex
	waiting []waiter
	kick    chan struct{}
	stop    chan struct{}
	done    chan struct{}

	// failed is the first failed sync, which every later waiter gets. Only
	// the loop reads or sets it.
	failed error

	// from is, per file kind, the newest file the last sync covered; a sync
	// covers it and every newer one, except a value-log file an earlier sync
	// already covered.
	from map[string]int
	// vlogSynced is set once a sync has covered the value-log files open
	// then. Only the loop reads or sets it.
	vlogSynced bool
}

// waiter is one call waiting for a sync that covers version ts.
type waiter struct {
	ts uint64
	ch chan error
}

// snapshot is a read-only transaction that its readers share, with the syncer
// while it is the newest synced one. The last to leave discards it, which lets
// Badger's compaction drop the versions only it could read.
//
// decision: Badger documents a transaction as not safe for concurrent use, yet
// Views share this one. In v4.9.6 a read-only transaction's Get writes nothing
// to it, NewIterator only counts its open iterators atomically and allows many
// at once, and Discard runs here only once no reader is left. Recheck Txn.Get,
// Txn.NewIterator, Iterator.Close and Txn.Discard on every Badger upgrade; if
// one of them writes unguarded state, give each View a transaction of its own
// opened at this version, which needs Badger's managed mode.
type snapshot struct {
	txn  *badger.Txn
	refs int
}

// acquire returns the newest synced snapshot, nil when there is none. The
// caller drops it when done.
func (y *syncer) acquire() *snapshot {
	y.snapMu.Lock()
	defer y.snapMu.Unlock()

	if y.snap != nil {
		y.snap.refs++
	}

	return y.snap
}

func (y *syncer) drop(p *snapshot) {
	y.snapMu.Lock()
	defer y.snapMu.Unlock()

	p.unref()
}

// unref runs under snapMu.
func (p *snapshot) unref() {
	p.refs--
	if p.refs == 0 {
		p.txn.Discard()
	}
}

// publish makes t, which a sync has covered, the snapshot Views read, or
// leaves them none when t is nil. synced rises in the same critical section:
// a call it lets return is so never followed by a View of an older snapshot.
func (y *syncer) publish(t *badger.Txn) {
	y.snapMu.Lock()
	defer y.snapMu.Unlock()

	old := y.snap
	y.snap = nil

	if t != nil {
		y.snap = &snapshot{txn: t, refs: 1}
		y.synced.Store(t.ReadTs())
	}

	if old != nil {
		old.unref()
	}
}

var fileKinds = []string{".mem", ".vlog"}

func newSyncer(db *badger.DB, dir string, syncFile func(string, bool) error) (*syncer, error) {
	if syncFile == nil {
		syncFile = syncFileOS
	}
	y := &syncer{
		db:       db,
		dir:      dir,
		syncFile: syncFile,
		kick:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		from:     map[string]int{},
	}
	newest, err := y.newest()
	if err != nil {
		return nil, err
	}
	y.from = newest
	go y.loop()
	return y, nil
}

// wait returns once every commit at or below version ts is durable: when a
// completed sync covers ts, which may be the sync in flight. A ts no sync
// version reaches, math.MaxUint64, waits for a sync that started after the
// call, which is what a commit that has just been written needs.
func (y *syncer) wait(ts uint64) error {
	ch := make(chan error, 1)
	// Checked under mu, which the loop takes after it raises synced, so the
	// loop either finds this waiter or this check finds the raise.
	y.mu.Lock()
	if ts <= y.synced.Load() {
		y.mu.Unlock()
		return nil
	}

	y.waiting = append(y.waiting, waiter{ts: ts, ch: ch})
	y.mu.Unlock()
	select {
	case y.kick <- struct{}{}:
	default:
	}
	select {
	case err := <-ch:
		return err
	case <-y.done:
		// The loop's last sync answers every waiter it found; one that
		// joined after it gets no sync, and is told so rather than left
		// waiting.
		select {
		case err := <-ch:
			return err
		default:
			return kv.ErrClosed
		}
	}
}

func (y *syncer) close() {
	close(y.stop)
	<-y.done
}

func (y *syncer) loop() {
	defer close(y.done)
	defer y.publish(nil)

	for {
		select {
		case <-y.kick:
			y.syncWaiting()
		case <-y.stop:
			y.syncWaiting()
			return
		}
	}
}

func (y *syncer) syncWaiting() {
	y.mu.Lock()
	batch := y.waiting
	y.waiting = nil
	y.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	if y.failed != nil {
		for _, w := range batch {
			w.ch <- y.failed
		}
		return
	}
	// A snapshot opened now waits until every commit at or below its version
	// has been written, so the sync below covers them all, and among them every
	// waiter, which joined only once its own commit was written.
	r := y.db.NewTransaction(false)
	err := y.syncFiles()
	y.syncs.Add(1)

	// Both before any waiter is answered: an acknowledged commit is in the
	// snapshot the next View reads, and a commit whose round failed, which is
	// written and may yet become durable, is not hidden by an older snapshot.
	if err == nil {
		y.publish(r)
		y.release(r.ReadTs())
	} else {
		y.publish(nil)
		r.Discard()
	}

	if errors.Is(err, errSync) {
		err = fmt.Errorf("%w; no commit after it is acknowledged until the store is reopened", err)
		y.failed = err
	}

	for _, w := range batch {
		w.ch <- err
	}
}

// release answers every queued waiter that a sync up to version ts covers:
// they joined after this round took its batch, and need not wait for the next.
func (y *syncer) release(ts uint64) {
	y.mu.Lock()
	defer y.mu.Unlock()

	y.waiting = slices.DeleteFunc(y.waiting, func(w waiter) bool {
		if w.ts > ts {
			return false
		}
		w.ch <- nil
		return true
	})
}

func (y *syncer) syncFiles() error {
	ents, err := os.ReadDir(y.dir)
	if err != nil {
		return err
	}
	newest := map[string]int{}
	created := false
	for _, e := range ents {
		kind, fid, ok := parseFile(e.Name())
		if !ok {
			continue
		}
		newest[kind] = max(newest[kind], fid)
		if fid < y.from[kind] {
			continue
		}
		// A file created since the last sync gets a full fsync, which covers
		// the size Badger gave it; an older one only needs its data.
		isNew := fid > y.from[kind]
		created = created || isNew
		// decision: a value-log file is synced once, in the first sync that
		// sees it, which covers the header Badger writes when it creates the
		// file. No commit writes it after that, since Open caps every value
		// below ValueThreshold, so a later fsync of it would only cost one
		// device flush per round. Overturned by any value reaching the value
		// log: then sync every value-log file at or after from again.
		if kind == ".vlog" && !isNew && y.vlogSynced {
			continue
		}
		if err := y.syncFile(filepath.Join(y.dir, e.Name()), !isNew); err != nil {
			return err
		}
	}
	if created {
		if err := syncDir(y.dir); err != nil {
			return err
		}
	}
	for _, kind := range fileKinds {
		y.from[kind] = max(y.from[kind], newest[kind])
	}

	y.vlogSynced = true
	return nil
}

func (y *syncer) newest() (map[string]int, error) {
	ents, err := os.ReadDir(y.dir)
	if err != nil {
		return nil, err
	}
	newest := map[string]int{}
	for _, e := range ents {
		if kind, fid, ok := parseFile(e.Name()); ok {
			newest[kind] = max(newest[kind], fid)
		}
	}
	return newest, nil
}

func parseFile(name string) (kind string, fid int, ok bool) {
	for _, k := range fileKinds {
		if base, found := strings.CutSuffix(name, k); found {
			n, err := strconv.Atoi(base)
			return k, n, err == nil
		}
	}
	return "", 0, false
}

// syncFileOS syncs path, only its data when dataOnly. A file gone since the
// listing was a memtable WAL Badger deleted once its memtable reached a synced
// table, so it has nothing left to sync. It opens the file for writing, which
// Windows needs to flush it; it writes nothing.
func syncFileOS(path string, dataOnly bool) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// The sync below is what says whether the data is durable; a close
	// after it changes nothing on disk.
	defer func() { _ = f.Close() }()
	if dataOnly {
		err = datasync(f)
	} else {
		err = f.Sync()
	}
	return synced(err)
}

// errSync marks a failed sync call, which may have dropped dirty pages, apart
// from a failed open or listing around it, which drops none.
var errSync = errors.New("badgerkv: sync failed")

// synced marks err, a sync call's, as errSync.
func synced(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errSync, err)
}
