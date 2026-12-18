package segment

import (
	"math/bits"
	"sync"
)

// recordOverhead bounds what a content record takes besides its payload: the
// header, a write's modification time, the piece-checksum table when the
// record has more than one piece, and the padding to the slot's grid, rounded
// up. Each class adds it to its power of two, so a power-of-two payload — the
// common write size — lands in its own class, not the next.
const recordOverhead = 256

// The record classes span 4 KiB to 1 MiB payloads; a smaller record takes
// the smallest class, and a larger one is not pooled.
const (
	minRecordClass  = 12
	maxRecordClass  = 20
	maxPooledRecord = 1<<maxRecordClass + recordOverhead
)

// recordBufs holds the encode buffers of content records, one pool per
// class: class k holds buffers of capacity 1<<k + recordOverhead. It is
// shared by every stream, for a buffer never outlives the append that drew
// it, and sync.Pool is already per-P; Close needs no teardown, since it
// waits out every append in flight, and idle buffers go back to the GC.
//
// ponytail: power-of-two classes let an append in flight hold up to about
// twice its record's size, and an idle buffer, up to maxPooledRecord, stays
// in its P's pool until two collections pass. Add half-step classes when a
// heap profile shows the pooled buffers.
var recordBufs [maxRecordClass - minRecordClass + 1]sync.Pool

// recordClass is the index into recordBufs of the smallest class whose
// buffers hold a record of size bytes. It reports false for a record above
// maxPooledRecord, which no class holds, so no size indexes past the table.
func recordClass(size int64) (int, bool) {
	if size > maxPooledRecord {
		return 0, false
	}
	if size <= 1<<minRecordClass+recordOverhead {
		return 0, true
	}
	return bits.Len64(uint64(size-recordOverhead-1)) - minRecordClass, true
}

// getRecordBuf returns an empty buffer of at least size bytes' capacity, to
// be handed back through putRecordBuf, or nil for a record above
// maxPooledRecord, which is not pooled.
func getRecordBuf(size int64) *[]byte {
	c, ok := recordClass(size)
	if !ok {
		return nil
	}
	if p, ok := recordBufs[c].Get().(*[]byte); ok {
		return p
	}
	b := make([]byte, 0, 1<<(c+minRecordClass)+recordOverhead)
	return &b
}

// putRecordBuf hands a buffer from getRecordBuf back to its class, emptied.
// The caller keeps no slice of it. A buffer whose capacity is not exactly its
// class's, one an encode grew for instance, is dropped, so every buffer a class
// hands out holds what the class promises.
func putRecordBuf(p *[]byte) {
	c, ok := recordClass(int64(cap(*p)))
	if !ok || cap(*p) != 1<<(c+minRecordClass)+recordOverhead {
		return
	}
	*p = (*p)[:0]
	recordBufs[c].Put(p)
}

// recordWriteBufs is the buffers of a content record's vectored write: its
// prefix, its payload and its tail (the checksum table, when any, then its
// padding).
const recordWriteBufs = 3

// recordPrefix is a content record's pooled prefix: b holds its header and a
// write's modification time, tail holds its checksum table and padding, and
// bufs the three buffers of its vectored write, kept here so the slices the
// write takes are not allocated per call.
type recordPrefix struct {
	b    []byte
	tail []byte
	bufs [recordWriteBufs][]byte
}

// recordPrefixes holds the prefixes of content records, shared by every
// stream as recordBufs is: a prefix never outlives the append that drew it.
var recordPrefixes = sync.Pool{New: func() any {
	return &recordPrefix{b: make([]byte, 0, recordOverhead), tail: make([]byte, 0, recordOverhead)}
}}

// getRecordPrefix returns an empty prefix, to be handed back through
// putRecordPrefix.
func getRecordPrefix() *recordPrefix {
	return recordPrefixes.Get().(*recordPrefix)
}

// putRecordPrefix hands p back emptied, its buffers cleared so the pool holds
// no caller's payload alive. The caller keeps no slice of it.
func putRecordPrefix(p *recordPrefix) {
	p.b = p.b[:0]
	p.tail = p.tail[:0]
	p.bufs = [recordWriteBufs][]byte{}
	recordPrefixes.Put(p)
}
