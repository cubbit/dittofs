package metadata

import (
	"sync"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// dirStatesMax bounds the directories dirStates holds. Past it, every entry
// with no write in flight is dropped, which costs each of them one scan.
const dirStatesMax = 1 << 16

// dirStates is, per directory, whether a write that may add a time delta
// under it is in flight and whether the store knows it holds none, so a read
// of a directory skips the scan of its deltas when it is known clean.
//
// decision: a directory is clean only when no write that may add a delta is
// in flight and a scan of its deltas, in a snapshot taken after the last
// such write returned and with no write begun since, found none. Each
// writer, every caller of touchDir, begins before its transaction starts
// and ends after it returns, and a begin clears clean. A begin, an end and a
// scan that finds the directory clean each take the next sequence number. A
// reader takes the last number as its mark before its snapshot, so it needs
// no directory's name yet: a lookup learns its child from the snapshot. Once
// the snapshot is fixed (after the first read), a directory clean since
// before the mark had no write begin since, and every write before had
// returned before the clean scan, so its delta, if any, was visible to that
// scan and was folded. One marked clean after the mark is scanned: the fold
// that cleaned it may be later than the snapshot.
// Only touchDir writes a delta; a fold, SetAttrs or SetProject only deletes them. This
// breaks if a delta is ever written by a path that does not begin and end
// here (a restore, an import), by another Store over the same records
// (several nodes over one FoundationDB cluster: each must then scan, or
// share this state), or if a transaction could commit after its Update
// returned; each needs the writer to begin here, or every read to scan.
// RenameLanded, which learns that a rename did so, begins and ends for it.
//
// Only the reads that answer a file's attributes skip (Store.current). The
// other readers of a directory's deltas (the folds, RecountSubdirs, SetAttrs' and
// SetProject's fold, a release's prune, the consistency check) run inside writes
// or off the hot path, and scan.
//
// Nothing survives a restart, so every directory is scanned until a scan or
// a fold finds it clean again; deltas written before the restart are read.
//
// ponytail: one mutex over one map, and past dirStatesMax every idle entry
// is dropped at once. Shard the map by directory, or drop the least recently
// read, if the lock or the refills show in a profile.
type dirStates struct {
	mu      sync.Mutex
	seq     dirMark // the last number taken
	dropped dirMark // the number taken when idle entries were last dropped
	dirs    map[dirRef]dirState
}

// dirMark is a moment in the order of the changes dirStates records.
type dirMark uint64

type dirState struct {
	changed  dirMark // the directory's last begin, end or clean scan
	inflight int
	clean    bool
}

// beginDirWrite marks each directory of hs as written: a delta may be
// committing under it until endDirWrite.
func (s *Store) beginDirWrite(hs ...entity.Handle) {
	d := &s.dirStates
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, h := range hs {
		share, dir, err := h.Parse()
		if err != nil {
			continue
		}
		d.room()
		d.seq++
		ref := dirRef{share, dir}
		st := d.dirs[ref]
		st.changed, st.clean = d.seq, false
		st.inflight++
		d.dirs[ref] = st
	}
}

// endDirWrite ends what beginDirWrite began, once the transaction returned,
// and remembers the directories for the fold.
func (s *Store) endDirWrite(hs ...entity.Handle) {
	d := &s.dirStates
	d.mu.Lock()
	for _, h := range hs {
		share, dir, err := h.Parse()
		if err != nil {
			continue
		}
		ref := dirRef{share, dir}
		if st, ok := d.dirs[ref]; ok {
			d.seq++
			st.changed = d.seq
			st.inflight--
			d.dirs[ref] = st
		}
	}
	d.mu.Unlock()
	s.remember(hs...)
}

// mark is now, taken before a read's snapshot.
func (d *dirStates) mark() dirMark {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seq
}

// skip reports that a read whose snapshot was fixed after m was taken, and
// before this call, may skip ref's deltas.
func (d *dirStates) skip(m dirMark, ref dirRef) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.dirs[ref]
	return st.clean && st.changed <= m
}

// markClean records that a scan in a snapshot fixed after m was taken found
// ref without deltas, so it is clean if no write was in flight when m was
// taken and none began since. A directory with no entry may have been written
// until the last drop.
func (d *dirStates) markClean(m dirMark, ref dirRef) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.dirs[ref]
	if !ok {
		st.changed = d.dropped
	}
	if st.clean || st.inflight > 0 || st.changed > m {
		return
	}
	d.room()
	d.seq++
	st.changed, st.clean = d.seq, true
	d.dirs[ref] = st
}

// room makes the map ready for one more entry, dropping every idle entry
// once it holds dirStatesMax.
func (d *dirStates) room() {
	if d.dirs == nil {
		d.dirs = map[dirRef]dirState{}
	}
	if len(d.dirs) < dirStatesMax {
		return
	}
	for ref, st := range d.dirs {
		if st.inflight == 0 {
			delete(d.dirs, ref)
		}
	}
	d.seq++
	d.dropped = d.seq
}

// current is f, a record read in r, as its attributes are answered: a
// directory's with the time deltas not yet folded into it applied, the scan
// of them skipped while the store knows the directory holds none. m was taken
// before r's snapshot. What it learns holds for any attempt of r's View, so a
// retried one does no harm.
//
// ponytail: a listing scans each child directory not known clean, one after
// the other: every one the first time after a restart, one being written on
// every read until a fold empties it, and more once a tree holds over
// dirStatesMax. A Lookup of a directory with 10,000 deltas waiting takes over
// a millisecond. Scan a page's directories together if READDIRPLUS of many
// subdirectories shows it in a profile.
func (s *Store) current(r kv.Reader, m dirMark, f entity.File) (entity.File, error) {
	ref := dirRef{f.Share, f.ID}
	if !f.IsDir() || s.dirStates.skip(m, ref) {
		return f, nil
	}
	f, empty, err := withDeltas(r, f)
	if err == nil && empty {
		s.dirStates.markClean(m, ref)
	}
	return f, err
}
