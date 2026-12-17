package metadata

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// ErrLimits is a backend whose limits cannot hold a record this store
// writes at its worst case, or a batch of one item.
var ErrLimits = errors.New("metadata: backend limits too small")

// maxCarried is the most chunks one block may carry, the block format's cap.
const maxCarried = 1024

// decision: the floor counts maxBlockMaterials key-record reads, the most
// materials one block's encodings may name, since the store cannot ask the
// chain how many it pins. A chain pins one data key per encrypting stage and
// none for compression, so 4 covers every chain the transforms define with
// room. Raise it, and the floor with it, when a transform pins more.
const maxBlockMaterials = 4

// maxKeyRecordID is the longest key-record ID the floor counts: an export
// key's, an 8-byte generation and a 16-byte minted ID.
//
// decision: the key-record view stores an ID of any length, so a longer one
// read by a commit would pass the bytes the floor counts. Every ID the key
// provider mints is at most this long; raise it when one is longer.
const maxKeyRecordID = 8 + 16

// Budget is K and the keys an offload commit writes per item at their worst
// case, so a caller packing a commit can keep it within K. A zero ref takes
// NewRef as its bound, and a ref a pending removal splits counts once per
// piece it writes.
type Budget struct {
	K int // the most keys one commit may write
	// NewRef is a ref the commit writes: the ref, its reverse key, and its
	// chunk record written twice, repointed to the block and then counted,
	// or once and the record of the live block it is adopted from.
	NewRef int
	// Replaced is each existing ref the commit replaces, at worst split: its
	// delete and its reverse key's, the two pieces and their reverse keys,
	// the chunk and block records its count reaches, and the block's GC
	// index key deleted and written.
	Replaced int
	// Block is a block commit's own: the intent's delete, the block record,
	// and its GC index key when it is born retired.
	Block int
	File  int // each file in the commit: its offload fence
}

// The per-item keys of Budget, as commitBlock writes them.
const (
	budgetNewRef   = 4
	budgetReplaced = 10
	budgetBlock    = 3
	budgetFile     = 1
	// floorKeys is the most keys the commit of one 1-byte chunk in a block of
	// its own writes: one new ref, which lands inside one existing ref and
	// splits it, one block and one file.
	floorKeys = budgetNewRef + budgetReplaced + budgetBlock + budgetFile
)

// Budget is the store's key budget and the per-item counts its offload
// commit writes, from the limits the backend reported at Open.
func (c Content) Budget() Budget {
	return Budget{K: c.s.k, NewRef: budgetNewRef, Replaced: budgetReplaced, Block: budgetBlock, File: budgetFile}
}

// cost is one key's worst case: its encoded key, its value, and the
// conflict range the backend charges for reading or guarding the key, which
// is the key again.
type cost struct{ key, value int }

func (c cost) bytes() int { return 2*c.key + c.value }

func keyCost(key, value []byte) cost { return cost{len(key), len(value)} }

// worstCosts are the worst cases of every key kind a batch writes, each from
// the real encoders at their largest values, and of the keys an offload
// commit reads with conflict tracking and does not write. A read stores no
// value, so its cost is its key and its conflict range.
//
// decision: only the offload commit's fixed reads are counted here. Its
// per-item reads, the file record, the share's namespaces, a chunk's record
// and the block it names, are each far smaller than b, the worst record, at
// which every key an item writes is charged, while the keys an item writes
// beside them are not.
func worstCosts() (perKey, fixed, reads []cost) {
	var (
		share = entity.ShareID{}
		file  = entity.FileID{}
		ns    = entity.NamespaceID{}
		h     = entity.ChunkHash{}
		name  = entity.BlockName{}
		big   = int64(math.MaxInt64)
		v     = entity.VersionOf(math.MaxUint64)
	)
	carried := make([]entity.Carried, maxCarried)
	block := entity.Block{State: entity.BlockRetired, NotBefore: time.Unix(1<<40, 0), DeadAt: time.Unix(1<<40, 0),
		Live: big, Dead: big, Size: big, Carried: carried}
	ref := entity.ChunkRef{Length: big, Skip: big, Oldest: v, Newest: v, Born: math.MaxUint64, NSGen: math.MaxUint32}
	perKey = []cost{
		keyCost(refKey(share, file, big), encodeRef(ref)),
		keyCost(reverseKey(ns, h, share, file, big, math.MaxUint64), encodeEmpty()),
		keyCost(chunkKey(ns, h), encodeChunk(chunkRecord{Chunk: entity.Chunk{Position: big, Length: big, Refcount: big}, Stamp: math.MaxUint64})),
		keyCost(blockKey(ns, name), encodeBlock(block)),
		keyCost(retiredKey(ns, time.Unix(1<<40, 0), name), encodeEmpty()),
		keyCost(deletedKey(ns, name), encodeDeletedAt(time.Unix(1<<40, 0))),
		keyCost(overwriteKey(share, file, big), encodeOverwrite(overwrite{Extent: entity.Extent{Offset: big}, Version: v, Born: math.MaxUint64})),
		keyCost(holeKey(share, file, big), encodeHole(hole{Extent: entity.Extent{Offset: big}, Version: v, Born: math.MaxUint64})),
	}
	removal := entity.Removal{Version: v, Extent: entity.Extent{Offset: big, Length: 0}, Kind: entity.RemoveClone, Cut: math.MaxUint64,
		Cursor: big, Clone: &entity.CloneSpec{SrcOff: big, DstOff: big, Len: big, AsOf: v}}
	fixed = []cost{
		keyCost(removalKey(share, file, v), encodeRemoval(removal)),
		keyCost(removalIndexKey(share, math.MaxUint64, file, v), encodeEmpty()),
		keyCost(existenceFenceKey(share, file), encodeFence(fence{math.MaxUint64, math.MaxUint64})),
		keyCost(offloadFenceKey(share, file), encodeFence(fence{math.MaxUint64, math.MaxUint64})),
		{key: len(fileKey(share, file)), value: 1 << 10}, // the File record a batch may rewrite
	}
	// The offload fence, the commit's fourth tracked read, is written, so
	// fixed counts it.
	reads = []cost{{key: len(intentKey(ns, name))}, {key: len(nodeKey(entity.NodeID{}))}}
	// Each 0x00 byte of an ID is escaped to two in the key.
	material, _, err := encodeKeyRecord(ns, keyRow{Kind: "data-key", ID: string(make([]byte, maxKeyRecordID)), State: "current"})
	if err != nil {
		panic(err) // a kind and state the view names
	}
	for range maxBlockMaterials {
		reads = append(reads, cost{key: len(material)})
	}
	return perKey, fixed, reads
}

// keyBudget is K: the most keys one batch may write or delete, from the
// limits the backend reports, never configured.
//
//	K = min(⌊(T − F) / b⌋, E − e)
//
// with T and E the transaction's byte and entry limits, b the worst cost of
// one key, F the bytes of a batch's fixed records and of an offload commit's
// tracked reads, and e the entries of the fixed records. It refuses a
// backend whose key or value limit is below a record's worst case, and one
// whose K is below the floor, the keys one chunk's offload commit writes.
func keyBudget(l kv.TxnLimits) (int, error) {
	perKey, fixed, reads := worstCosts()
	b, F := 0, 0
	for _, c := range perKey {
		if c.key > l.Key || c.value > l.Value {
			return 0, fmt.Errorf("%w: a record of %d+%d bytes past the key or value limit", ErrLimits, c.key, c.value)
		}
		b = max(b, c.bytes())
	}
	for _, c := range fixed {
		if c.key > l.Key || c.value > l.Value {
			return 0, fmt.Errorf("%w: a record of %d+%d bytes past the key or value limit", ErrLimits, c.key, c.value)
		}
		F += c.bytes()
	}
	for _, c := range reads {
		F += c.bytes()
	}
	k := (l.TxnBytes - F) / b
	if l.TxnEntries > 0 {
		k = min(k, l.TxnEntries-len(fixed))
	}
	// One chunk's offload commit must fit, or the engine cannot end a block
	// before a chunk that would pass K. It holds the smallest removal item,
	// one ref piece under one overwrite record piece, too.
	if k < floorKeys {
		return 0, fmt.Errorf("%w: K is %d keys, below the floor of %d one chunk's offload commit writes", ErrLimits, k, floorKeys)
	}
	return k, nil
}
