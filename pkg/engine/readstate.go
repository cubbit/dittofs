package engine

import (
	"container/list"
	"encoding/binary"
	"math"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// readStateFiles is the most files the read table remembers.
const readStateFiles = 10_000

// maxWindowBlocks is the most blocks a file's window reaches, whatever the
// share's read-ahead cap: 256 MiB of readaheadBlock blocks, four times RFC
// 8's proposed 64 MiB cap, so a read of one block queues at most 33 hints:
// the 64-block window less the 32-block one, and the block the read moved on.
//
// decision: the window clamps at maxWindowBlocks rather than Bind refusing a
// larger cap: a cap is a share setting a node without read-ahead binds too,
// and refusing it there would change what a node with no flow serves; fill's
// scan rule still reads the share's whole cap. Withdrawn if a larger cap is
// ruled to be a configuration error.
const maxWindowBlocks = 64

// readShards is the count of shards the read table is split into, as the
// file table is, each remembering at most its share of readStateFiles.
const readShards = fileShards

// readShardFiles is the most files one shard remembers, so the table holds at
// most readStateFiles.
const readShardFiles = readStateFiles / readShards

// readState is one file's reads as the speculator sees them: where the last
// read ended, the bytes of the sequential scan it continued, the read-ahead
// window in blocks, the file offset its hints reach, the generation its
// hints are queued under, which a reset moves on, so a hint of an older one
// is cancelled, and the extents its hints filled that no read has read yet.
type readState struct {
	f        entity.FileID
	share    entity.ShareID // the share the file was last read in, whose queue holds its hints
	end      int64
	scan     int64
	window   int64
	frontier int64
	gen      uint64
	filled   []entity.Extent // disjoint, the newest last
}

// seen is what the read table answers of one read: whether it continues
// where the file's last read ended and the bytes of the scan it continues,
// its own included, zero when it continues none; the bytes it newly reads
// ahead, empty for none, under the file's hint generation gen; cancel, that
// it reset a window whose hints, of generation gen and older, may still be
// queued; the file the table dropped to make room, with its share and its
// last generation, nil when none was dropped; and the bytes of the read that
// speculative fills placed and no read had read yet, which it forgets.
type seen struct {
	continues bool
	scan      int64
	ahead     entity.Extent
	gen       uint64
	cancel    bool
	dropped   *readState
	limit     int64 // where the scan crosses the cap: no byte at or past it is read ahead
	used      int64
}

// readTable is the speculator's per-file read state, kept apart from the file
// table, whose entry exists only while a file holds pending work, so a file
// that is only read keeps its state between reads. A shard's lock is held for
// the update only, never across I/O. Nothing of it is persisted: a restart
// starts it empty, and the next reads relearn it.
//
// ponytail: the state is per file, not per open, since the engine sees no
// open: two readers streaming one file at different offsets each break the
// other's scan, and neither is read sequentially. Each shard drops its least
// recently read file once full, so the table is LRU per shard, not across the
// whole engine, and is engine-wide, so one share's churn of files can drop
// another share's state; a dropped file relearns its scan and window, and its
// queued hints are cancelled with it. A client with several reads of one
// file in flight can deliver them out of order, and each such read resets
// the window too. Keep a few streams per file, each matched by where a read
// continues, or count a read within the window's reach as continuing, if
// concurrent readers of one file or reordered reads show; take the cap from
// RFC 24's memory budget once it sets one.
//
// A read is recorded at the end it asks for, before it answers, so a short
// or failed read records more than it read and the next read from where it
// stopped does not continue it; record the answered end once a broken scan
// costs more than one fetch's shape.
type readTable struct {
	shards [readShards]readShard
	// gens draws every generation, so none repeats: a file dropped and read
	// again never takes back the one its old hints were queued under.
	gens atomic.Uint64
}

type readShard struct {
	mu  sync.Mutex
	m   map[entity.FileID]*list.Element // of *readState
	lru list.List                       // front is the most recently read
}

// touch records a read of n bytes of f at off, of share, the share's read-ahead
// cap being capBytes, and answers what it saw. A read that continues the last
// opens the window at one block, or doubles it, up to capBytes' whole blocks or
// maxWindowBlocks, and reads ahead to the window's end past the read, each
// byte once; a scan past capBytes reads nothing more ahead, as fill would
// decline its bytes. A read that does not continue resets the window and moves the generation on.
func (t *readTable) touch(f entity.FileID, off, n, capBytes int64, share entity.ShareID) seen {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.m[f]
	if !ok {
		var s seen
		if sh.m == nil {
			sh.m = map[entity.FileID]*list.Element{}
		}
		if sh.lru.Len() >= readShardFiles {
			s.dropped = sh.lru.Remove(sh.lru.Back()).(*readState)
			delete(sh.m, s.dropped.f)
		}
		sh.m[f] = sh.lru.PushFront(&readState{f: f, share: share, end: off + n, scan: n, gen: t.gens.Add(1)})
		return s
	}
	sh.lru.MoveToFront(el)
	st := el.Value.(*readState)
	st.share = share
	used := st.read(entity.Extent{Offset: off, Length: n})
	if st.end != off {
		s := seen{cancel: st.frontier > 0, gen: st.gen, used: used}
		st.end, st.scan = off+n, n
		t.restart(st)
		return s
	}
	st.end, st.scan = off+n, st.scan+n
	s := seen{continues: true, scan: st.scan, gen: st.gen, used: used}
	// The window is measured from the read's end, and a frontier keeps each
	// byte hinted once, so a read hints only the blocks its window newly
	// reaches. A cap below one block opens no window: read-ahead is off while
	// fill's scan rule still takes scans up to the cap.
	st.window = min(max(2*st.window, 1), capBytes/readaheadBlock, maxWindowBlocks)
	if st.window == 0 {
		return s
	}
	want := st.end + min(st.window*readaheadBlock, math.MaxInt64-st.end) // the window's end
	if want <= st.frontier {
		return s
	}
	// The frontier moves in whole blocks of the file, so each hint but the
	// first of a scan starts and ends on a block's edge, whatever the reads'
	// size: a chunk is never cut between two hints but at a block's edge.
	// Rounding down keeps it within the window.
	want -= want % readaheadBlock
	// Nothing past where the scan crosses the cap is hinted: fill declines
	// a scan's bytes past it, so a hint would keep what a demand read may not.
	s.limit = math.MaxInt64
	if start := st.end - st.scan; capBytes <= math.MaxInt64-start {
		s.limit = start + capBytes
		want = min(want, s.limit)
	}
	lo := max(st.frontier, st.end)
	if want <= lo {
		return s
	}
	s.ahead = entity.Extent{Offset: lo, Length: want - lo}
	st.frontier = want
	return s
}

// reset resets f's window and moves its generation on, when gen is still
// its generation: a speculative fill refused as stale stops the file being
// read ahead until a read continues it again.
func (t *readTable) reset(f entity.FileID, gen uint64) {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if el, ok := sh.m[f]; ok && el.Value.(*readState).gen == gen {
		t.restart(el.Value.(*readState))
	}
}

// restart shuts st's window and moves its generation on, so the hints queued
// under the old one are not issued, and forgets what they filled.
func (t *readTable) restart(st *readState) {
	st.window, st.frontier = 0, 0
	st.gen = t.gens.Add(1)
	st.filled = st.filled[:0]
}

// read is the bytes of x that st's speculative fills placed, which it
// forgets, so a read of them again counts nothing. An extent x overlaps keeps
// only its part past x, or, when x reaches its end, its part before x: the
// filter runs in place and allocates nothing, so an extent is never split in
// two, and a read inside an extent forgets the bytes before it too, which a
// reader moving forward has skipped.
func (st *readState) read(x entity.Extent) int64 {
	var used int64
	kept := st.filled[:0]
	for _, y := range st.filled {
		lo, hi := max(x.Offset, y.Offset), min(x.End(), y.End())
		switch {
		case lo >= hi:
			kept = append(kept, y)
			continue
		case hi < y.End():
			kept = append(kept, entity.Extent{Offset: hi, Length: y.End() - hi})
		case y.Offset < lo:
			kept = append(kept, entity.Extent{Offset: y.Offset, Length: lo - y.Offset})
		}
		used += hi - lo
	}
	st.filled = kept
	return used
}

// filled records x, which a hint of f queued under gen filled, when gen is
// still f's generation, keeping at most capBytes of such extents, the least
// recently filled dropped first.
//
// ponytail: the used figure is approximate. An extent dropped here or with
// its file's state, or read by a read that then fails, counts neither as used
// nor as wasted, at most capBytes per file of the table's files; one the
// journal evicted or a write replaced before a read reaches it, or held
// already when the fill came, still counts as used when the read answers;
// and a read landing between a fill and this record counts nothing of it.
// Count from the journal's eviction report and the read's own answer if the
// figure must be exact.
func (t *readTable) filled(f entity.FileID, gen uint64, x entity.Extent, capBytes int64) {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.m[f]
	if !ok || el.Value.(*readState).gen != gen {
		return
	}
	// The extents stay disjoint, so a byte two fills placed counts once: x
	// absorbs every extent it overlaps or touches, and goes last as the newest.
	st := el.Value.(*readState)
	lo, hi := x.Offset, x.End()
	kept := st.filled[:0]
	for _, y := range st.filled {
		if y.Offset <= hi && y.End() >= lo {
			lo, hi = min(lo, y.Offset), max(hi, y.End())
			continue
		}
		kept = append(kept, y)
	}
	st.filled = append(kept, entity.Extent{Offset: lo, Length: hi - lo})
	var held int64
	for _, y := range st.filled {
		held += y.Length
	}
	for held > capBytes && len(st.filled) > 0 {
		drop := min(st.filled[0].Length, held-capBytes)
		held -= drop
		if st.filled[0].Length == drop {
			st.filled = st.filled[1:]
			continue
		}
		st.filled[0].Offset += drop
		st.filled[0].Length -= drop
	}
}

// atEnd stops f's window planning hints, when gen is still its generation:
// a hint of it found the end of the file, so every byte past it is past the
// end too. A read that resets the window plans again.
//
// ponytail: a file appended while read sequentially is not read ahead past
// its end as it was when a hint found it, until its window resets. Let a
// continuing read past that end plan again if tailing readers show.
func (t *readTable) atEnd(f entity.FileID, gen uint64) {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if el, ok := sh.m[f]; ok && el.Value.(*readState).gen == gen {
		el.Value.(*readState).frontier = math.MaxInt64
	}
}

// wanted reports whether a hint of f queued under generation gen and
// reaching to end is still wanted: f is remembered under gen, and its reader
// has not already read past end, which demand reads fetched.
func (t *readTable) wanted(f entity.FileID, gen uint64, end int64) bool {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.m[f]
	if !ok {
		return false
	}
	st := el.Value.(*readState)
	return st.gen == gen && st.end < end
}

func (t *readTable) shard(f entity.FileID) *readShard {
	return &t.shards[binary.LittleEndian.Uint64(f[:8])%readShards]
}
