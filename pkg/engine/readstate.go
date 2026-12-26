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

// readShards is the count of shards the read table is split into, as the
// file table is, each remembering at most its share of readStateFiles.
const readShards = fileShards

// readShardFiles is the most files one shard remembers, so the table holds at
// most readStateFiles.
const readShardFiles = readStateFiles / readShards

// readState is one file's reads as the speculator sees them: where the last
// read ended, the bytes of the sequential scan it continued, the read-ahead
// window in blocks, the file offset its hints reach, and the generation its
// hints are queued under, which a reset moves on, so a hint of an older one
// is cancelled.
type readState struct {
	f        entity.FileID
	end      int64
	scan     int64
	window   int64
	frontier int64
	gen      uint64
}

// seen is what the read table answers of one read: whether it continues
// where the file's last read ended and the bytes of the scan it continues,
// its own included, zero when it continues none; the bytes it newly reads
// ahead, empty for none, under the file's hint generation gen; and cancel,
// that it reset a window whose hints may still be queued.
type seen struct {
	continues bool
	scan      int64
	ahead     entity.Extent
	gen       uint64
	cancel    bool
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
// queued hints are cancelled with it, as their generation is no longer found. Keep a few streams
// per file, each matched by where a read continues, if concurrent readers of
// one file show; take the cap from RFC 24's memory budget once it sets one.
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

// touch records a read of n bytes of f at off, the share's window cap being
// capBytes, and answers what it saw. A read that continues the last opens
// the window at one block, or doubles it, up to capBytes' whole blocks, and
// reads ahead to the window's end past the read, each byte once; a scan past
// capBytes reads nothing more ahead, as fill would decline its bytes. A read
// that does not continue resets the window and moves the generation on.
func (t *readTable) touch(f entity.FileID, off, n, capBytes int64) seen {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.m[f]
	if !ok {
		if sh.m == nil {
			sh.m = map[entity.FileID]*list.Element{}
		}
		if sh.lru.Len() >= readShardFiles {
			delete(sh.m, sh.lru.Remove(sh.lru.Back()).(*readState).f)
		}
		sh.m[f] = sh.lru.PushFront(&readState{f: f, end: off + n, scan: n, gen: t.gens.Add(1)})
		return seen{}
	}
	sh.lru.MoveToFront(el)
	st := el.Value.(*readState)
	if st.end != off {
		cancel := st.frontier > 0
		st.end, st.scan = off+n, n
		st.window, st.frontier = 0, 0
		st.gen = t.gens.Add(1)
		return seen{cancel: cancel}
	}
	st.end, st.scan = off+n, st.scan+n
	s := seen{continues: true, scan: st.scan, gen: st.gen}
	st.window = min(max(2*st.window, 1), capBytes/readaheadBlock)
	if st.window == 0 || st.scan > capBytes {
		return s
	}
	want := int64(math.MaxInt64) // the window's end, past which nothing is read
	if ahead := st.window * readaheadBlock; st.end <= want-ahead {
		want = st.end + ahead
	}
	if lo := max(st.frontier, st.end); lo < want {
		s.ahead = entity.Extent{Offset: lo, Length: want - lo}
		st.frontier = want
	}
	return s
}

// reset resets f's window and moves its generation on, when gen is still
// its generation, and reports whether it did: a speculative fill refused as
// stale stops the file being read ahead until a read continues it again.
func (t *readTable) reset(f entity.FileID, gen uint64) bool {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.m[f]
	if !ok || el.Value.(*readState).gen != gen {
		return false
	}
	st := el.Value.(*readState)
	st.window, st.frontier = 0, 0
	st.gen = t.gens.Add(1)
	return true
}

// current reports whether f is still remembered under generation gen, so a
// hint queued under gen is still wanted.
func (t *readTable) current(f entity.FileID, gen uint64) bool {
	sh := t.shard(f)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.m[f]
	return ok && el.Value.(*readState).gen == gen
}

func (t *readTable) shard(f entity.FileID) *readShard {
	return &t.shards[binary.LittleEndian.Uint64(f[:8])%readShards]
}
