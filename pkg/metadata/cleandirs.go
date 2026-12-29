package metadata

import (
	"sync"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// dirStatesMax bounds the directories dirStates holds. Past it, every entry
// with no write in flight is dropped, which costs each of them one scan.
const dirStatesMax = 1 << 16

// dirStates is, per directory, whether a write that may add a time delta
// under it is in flight and whether the store knows it holds none, so a
// directory's Get skips the scan of its deltas when it is known clean.
//
// decision: a directory is clean only when no write that may add a delta is
// in flight and a scan of its deltas, in a snapshot taken after the last
// such write returned and with no write begun since, found none. Each
// writer, every caller of touchDir, begins before its transaction starts
// and ends after it returns, and a begin clears clean and takes a new
// sequence number. A reader takes a token before its snapshot and checks it
// is unchanged after the snapshot is fixed (after the first read): no write
// began in between, and every write begun before had returned before the
// clean scan, so its delta, if any, was visible to that scan and was folded.
// Only touchDir writes a delta; a fold or SetAttrs only deletes them. This
// breaks if a delta is ever written by a path that does not begin and end
// here (a restore, an import), by another Store over the same records
// (several nodes over one FoundationDB cluster: each must then scan, or
// share this state), or if a transaction could commit after its Update
// returned; each needs the writer to begin here, or every Get to scan.
// RenameLanded, which learns that a rename did so, begins and ends for it.
//
// Only Get skips. The other readers of a directory's deltas (the folds,
// RecountSubdirs, SetAttrs' and SetProject's fold, a release's prune, the
// consistency check) run inside writes or off the hot path, and scan.
//
// Nothing survives a restart, so every directory is scanned until a scan or
// a fold finds it clean again; deltas written before the restart are read.
//
// ponytail: one mutex over one map, and past dirStatesMax every idle entry
// is dropped at once. Shard the map by directory, or drop the least recently
// read, if the lock or the refills show in a profile.
type dirStates struct {
	mu    sync.Mutex
	seq   uint64 // the last sequence number a begin took
	epoch uint64 // bumped whenever idle entries are dropped
	dirs  map[dirRef]dirState
}

type dirState struct {
	gen      uint64 // the sequence number of the last begin on the directory
	inflight int
	clean    bool
}

// dirToken is what a reader saw of a directory before its snapshot.
type dirToken struct {
	ref        dirRef
	gen, epoch uint64
	idle       bool // no write was in flight
	clean      bool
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
		st.gen, st.clean = d.seq, false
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
			st.inflight--
			d.dirs[ref] = st
		}
	}
	d.mu.Unlock()
	s.remember(hs...)
}

// token is what the store knows of a directory now, taken before a read's
// snapshot.
func (d *dirStates) token(share entity.ShareID, dir entity.FileID) dirToken {
	d.mu.Lock()
	defer d.mu.Unlock()
	ref := dirRef{share, dir}
	st := d.dirs[ref]
	return dirToken{ref: ref, gen: st.gen, epoch: d.epoch, idle: st.inflight == 0, clean: st.clean}
}

// unchanged reports that no write began on t's directory and no entry was
// dropped since t was taken.
func (d *dirStates) unchanged(t dirToken) bool {
	return d.epoch == t.epoch && d.dirs[t.ref].gen == t.gen
}

// skip reports that a read whose snapshot was fixed after t was taken, and
// before this call, may skip t's directory's deltas.
func (d *dirStates) skip(t dirToken) bool {
	if !t.clean {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.unchanged(t)
}

// markClean records that a scan in a snapshot fixed after t was taken found
// t's directory without deltas, so it is clean if no write was in flight
// when t was taken and none began since.
func (d *dirStates) markClean(t dirToken) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !t.idle || !d.unchanged(t) {
		return
	}
	st := d.dirs[t.ref]
	d.room()
	st.clean = true
	d.dirs[t.ref] = st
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
	d.epoch++
}
