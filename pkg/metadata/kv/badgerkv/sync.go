package badgerkv

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"

	badger "github.com/dgraph-io/badger/v4"
)

// syncer is the store's group commit. Badger runs with its own sync off, and
// every commit that has finished writing waits here for the next sync, which
// covers all of them at once: concurrent Updates share one sync, and none is
// acknowledged before it.
//
// A sync covers what Badger writes between two syncs, which is not only its
// active files: when a memtable or a value log fills, Badger starts a new file
// and leaves the old one's tail unsynced, and db.Sync covers only the active
// ones. So a sync fsyncs every memtable WAL and value-log file at or after the
// newest each previous sync covered, and the directory whenever a file was
// created since, which is what makes a new file's entry durable. It keeps
// each file open from one sync to the next, and skips a file nothing has
// written since its last sync (see syncedFile), as the value log is when every
// value stays in the memtable.
//
// ponytail: this reads Badger's file names (%05d.mem, %06d.vlog) and relies on
// fsync of a file writing back the pages Badger dirtied through its mapping,
// which holds on Linux. Replace it with Badger's own grouping if a release
// shares one WAL sync among the transactions of a batch.
type syncer struct {
	db  *badger.DB
	dir string

	// synced is a version every commit at or below which is durable.
	synced atomic.Uint64
	syncs  atomic.Int64 // syncs run, for tests

	mu      sync.Mutex
	waiting []chan error
	kick    chan struct{}
	stop    chan struct{}
	done    chan struct{}

	// The fields below are the loop's alone.

	// from is, per file kind, the newest file the last sync covered; a sync
	// covers it and every newer one.
	from map[string]int
	// files is each file at or after from, by name, as the last sync left it.
	files map[string]*syncedFile
	// skip is whether a file whose stamp is unchanged may be skipped.
	skip   bool
	series syncSeries
	// reached, when set, is told each file name, or "." for the directory,
	// before it is synced; for tests.
	reached func(name string)
}

// syncedFile is one file a sync covers.
//
// A sync takes the filesystem's time first, then the file's stamp, then syncs
// it. A write that sync did not cover reached the file after the sync began
// cleaning its pages, so after that time, and the filesystem stamped it no
// earlier than that time. So when the stamp the sync read is older than the
// time it took, a write it missed has changed the stamp, and the next sync
// that finds the stamp unchanged has nothing to sync.
//
// decision: this holds while the filesystem's clock only moves forward. A
// clock stepped back between two syncs could stamp a write the first missed
// with exactly the stamp the first read, at the filesystem's granularity,
// and the second would skip it. A filesystem whose stamps are a nanosecond
// makes that a coincidence of one nanosecond; withdraw the skip if a store
// lives on one with a coarse granularity whose clock is stepped.
type syncedFile struct {
	f     *os.File
	at    stamp // read before its last sync
	clean bool  // at is older than that sync's time, so a later write changes it
}

// stamp is what an fstat says of a file: when it was last written, in
// nanoseconds, and its size.
type stamp struct{ mtime, size int64 }

// fileKinds are the files a sync covers, by suffix.
var fileKinds = []string{".mem", ".vlog"}

func newSyncer(db *badger.DB, dir string, series syncSeries, reached func(string)) (*syncer, error) {
	skip, err := skipsUnchanged(dir)
	if err != nil {
		return nil, err
	}
	y := &syncer{
		db:      db,
		dir:     dir,
		kick:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		files:   map[string]*syncedFile{},
		skip:    skip,
		series:  series,
		reached: reached,
	}
	newest, err := y.newest()
	if err != nil {
		return nil, err
	}
	y.from = newest
	go y.loop()
	return y, nil
}

// wait returns once a sync that started after the call has completed.
func (y *syncer) wait() error {
	ch := make(chan error, 1)
	y.mu.Lock()
	y.waiting = append(y.waiting, ch)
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
	defer y.closeFiles()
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

func (y *syncer) closeFiles() {
	for name, sf := range y.files {
		_ = sf.f.Close() // only opened to sync; a close writes nothing
		delete(y.files, name)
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
	// A snapshot opened now waits until every commit at or below its version
	// has been written, so the sync below covers them all, and among them every
	// waiter, which joined only once its own commit was written.
	r := y.db.NewTransaction(false)
	ts := r.ReadTs()
	r.Discard()
	began := time.Now()
	err := y.syncFiles()
	y.series.seconds.Observe(time.Since(began).Seconds())
	y.syncs.Add(1)
	if err == nil {
		y.synced.Store(ts)
	}
	for _, ch := range batch {
		ch <- err
	}
}

func (y *syncer) syncFiles() error {
	ents, err := os.ReadDir(y.dir)
	if err != nil {
		return err
	}
	var now int64
	if y.skip {
		if now, err = nowStamp(y.dir); err != nil {
			return err
		}
	}
	newest := map[string]int{}
	listed := make(map[string]bool, len(y.files))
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
		listed[e.Name()] = true
		// A file created since the last sync gets a full fsync, which covers
		// the size Badger gave it; an older one only needs its data.
		isNew := fid > y.from[kind]
		created = created || isNew
		if err := y.syncFile(e.Name(), kind, !isNew, now); err != nil {
			return err
		}
	}
	// A file no longer listed, or older than every file this sync covered,
	// needs no further sync.
	for name, sf := range y.files {
		if !listed[name] {
			_ = sf.f.Close() // only opened to sync; a close writes nothing
			delete(y.files, name)
		}
	}
	if created {
		if y.reached != nil {
			y.reached(".")
		}
		if err := syncDir(y.dir); err != nil {
			return err
		}
		y.series.dir.Inc()
	}
	for _, kind := range fileKinds {
		y.from[kind] = max(y.from[kind], newest[kind])
	}
	return nil
}

// syncFile syncs the file name of kind, only its data when dataOnly, unless
// its stamp shows nothing has written it since its last sync. now is the
// filesystem's time, taken before this sync synced any file.
//
// A file gone since the listing was a memtable WAL Badger deleted once its
// memtable reached a synced table, so it has nothing left to sync. The file
// is opened for writing, which Windows needs to flush it; nothing writes it.
//
// decision: a file kept open is the one its name named when it was opened,
// so a name Badger reused for a new file would be synced through the old
// one's descriptor. Badger numbers its memtable WALs and value-log files
// upwards from the newest at open, and reuses no number while the store is
// open; an unlinked file (no links left) is closed and its name opened anew.
func (y *syncer) syncFile(name, kind string, dataOnly bool, now int64) error {
	sf := y.files[name]
	if sf == nil {
		f, err := os.OpenFile(filepath.Join(y.dir, name), os.O_RDWR, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		sf = &syncedFile{f: f}
		if keepOpen {
			y.files[name] = sf
		} else {
			// The sync below is what says whether the data is durable; a
			// close after it changes nothing on disk.
			defer func() { _ = f.Close() }()
		}
	}
	at, gone, err := fileStamp(sf.f)
	if err != nil {
		return err
	}
	if gone {
		_ = sf.f.Close() // only opened to sync; a close writes nothing
		delete(y.files, name)
		return y.syncFile(name, kind, dataOnly, now)
	}
	if y.skip && sf.clean && at == sf.at {
		return nil
	}
	sf.clean = false
	if y.reached != nil {
		y.reached(name)
	}
	if dataOnly {
		err = datasync(sf.f)
	} else {
		err = sf.f.Sync()
	}
	if err != nil {
		return err
	}
	sf.at, sf.clean = at, at.mtime < now
	y.series.file(kind).Inc()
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
