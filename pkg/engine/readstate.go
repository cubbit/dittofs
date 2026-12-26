package engine

import (
	"container/list"
	"encoding/binary"
	"sync"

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
// read ended, and the bytes of the sequential scan it continued.
type readState struct {
	f    entity.FileID
	end  int64
	scan int64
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
// another share's state; a dropped file relearns its scan. Keep a few streams
// per file, each matched by where a read continues, if concurrent readers of
// one file show; take the cap from RFC 24's memory budget once it sets one.
// A read is recorded at the end it asks for, before it answers, so a short
// or failed read records more than it read and the next read from where it
// stopped does not continue it; record the answered end once a broken scan
// costs more than one fetch's shape. A dropped file's state is simply
// deleted, which is all it holds until queued hints join it.
type readTable struct {
	shards [readShards]readShard
}

type readShard struct {
	mu  sync.Mutex
	m   map[entity.FileID]*list.Element // of *readState
	lru list.List                       // front is the most recently read
}

// touch records a read of n bytes of f at off and reports whether it
// continues where f's previous read ended, and if so the bytes of the scan it
// continues, its own included.
func (t *readTable) touch(f entity.FileID, off, n int64) (continues bool, scan int64) {
	sh := &t.shards[binary.LittleEndian.Uint64(f[:8])%readShards]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if el, ok := sh.m[f]; ok {
		sh.lru.MoveToFront(el)
		st := el.Value.(*readState)
		continues := st.end == off
		if !continues {
			st.scan = 0
		}
		st.end, st.scan = off+n, st.scan+n
		if !continues {
			return false, 0
		}
		return true, st.scan
	}
	if sh.m == nil {
		sh.m = map[entity.FileID]*list.Element{}
	}
	if sh.lru.Len() >= readShardFiles {
		delete(sh.m, sh.lru.Remove(sh.lru.Back()).(*readState).f)
	}
	sh.m[f] = sh.lru.PushFront(&readState{f: f, end: off + n, scan: n})
	return false, 0
}
