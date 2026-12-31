package metadata

import (
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

func readVersion(r *codec.Reader) (v entity.JournalVersion) {
	copy(v[:], r.Fixed(16))
	return v
}

// errEpoch is a version whose epoch half is set, which this format refuses.
var errEpoch = fmt.Errorf("%w: journal version with a nonzero epoch", errMalformed)

// checkEpochs finishes a decode, refusing any version with an epoch.
func checkEpochs(r *codec.Reader, vs ...entity.JournalVersion) error {
	for _, v := range vs {
		if v.Epoch() != 0 {
			return errEpoch
		}
	}
	return r.Done()
}

// checkExtent refuses the extent [start, end) a record names when it lies
// below zero or ends before it starts: no writer records one, and the bytes
// on disk can hold any.
func checkExtent(record string, start, end int64) error {
	if start < 0 || end < start {
		return fileRecord(fmt.Errorf("%w: %s extent [%d, %d)", errMalformed, record, start, end))
	}
	return nil
}

// A ref's value: the key holds its file and offset, and a live ref's died is
// zero.
func encodeRef(c entity.ChunkRef) []byte {
	return codec.NewWriter(v1).Fixed(c.Chunk[:]).Uint32(c.NSGen).Uint64(uint64(c.Skip)).Uint64(uint64(c.Length)).
		Fixed(c.Oldest[:]).Fixed(c.Newest[:]).Uint64(uint64(c.Born)).Encode()
}

func decodeRef(file entity.FileID, offset int64, b []byte) (entity.ChunkRef, error) {
	r, err := open(b)
	if err != nil {
		return entity.ChunkRef{}, fileRecord(err)
	}
	c := entity.ChunkRef{File: file, Offset: offset}
	copy(c.Chunk[:], r.Fixed(32))
	c.NSGen = r.Uint32()
	c.Skip, c.Length = int64(r.Uint64()), int64(r.Uint64())
	c.Oldest, c.Newest = readVersion(r), readVersion(r)
	c.Born = entity.SnapshotCut(r.Uint64())
	if err := checkEpochs(r, c.Oldest, c.Newest); err != nil {
		return entity.ChunkRef{}, fileRecord(err)
	}
	// A commit refuses an empty ref, a negative skip starts before the chunk,
	// and a skip that wraps past its length would turn negative in a cut. An
	// end past EndOfFile wraps below the start.
	if c.Length == 0 || c.Skip < 0 || c.Skip+c.Length < c.Skip {
		return entity.ChunkRef{}, fileRecord(fmt.Errorf("%w: ref at %d with skip %d and length %d", errMalformed, offset, c.Skip, c.Length))
	}
	if err := checkExtent("ref", offset, c.End()); err != nil {
		return entity.ChunkRef{}, err
	}
	return c, nil
}

// hole is one extent below size never written, or deallocated, the version
// of the operation that made it, which tells a removal not done the holes it
// removes from the ones made after it, and born, the cut the transaction
// that wrote it read, which dates it for snapshots. A piece cut from a hole
// keeps all three.
//
// Lost marks a run a committed write's journal lost (PendingOp.Lost): it
// reads Lost, not zeros, but like a hole holds no content and so is not
// charged (RFC 8 §5.1). It is kept with the holes so every path that
// charges, refunds or drops a hole's bytes does the same for it; the paths
// that read content or join holes skip it (dataHoles), so it reads as the
// uncarved run it was.
type hole struct {
	entity.Extent
	Version entity.JournalVersion
	Born    entity.SnapshotCut
	Lost    bool
}

// holeV2 adds Lost after born. A hole written at v1, before lost runs were
// recorded, has no such byte and decodes as not lost.
const holeV2 = 2

func encodeHole(h hole) []byte {
	return codec.NewWriter(holeV2).Uint64(uint64(h.End())).Fixed(h.Version[:]).Uint64(uint64(h.Born)).Bool(h.Lost).Encode()
}

// dataHoles is hs less its lost runs: the holes that read as zeros.
func dataHoles(hs []hole) []hole {
	return slices.DeleteFunc(hs, func(h hole) bool { return h.Lost })
}

func decodeHole(start int64, b []byte) (hole, error) {
	r, ver, err := codec.NewReader(b, v1, holeV2)
	if err != nil {
		return hole{}, fileRecord(err)
	}
	end := int64(r.Uint64())
	h := hole{Extent: entity.ExtentOf(start, end)}
	h.Version = readVersion(r)
	h.Born = entity.SnapshotCut(r.Uint64())
	if ver >= holeV2 {
		h.Lost = r.Bool()
	}
	if err := checkEpochs(r, h.Version); err != nil {
		return hole{}, fileRecord(err)
	}
	if err := checkExtent("hole", start, end); err != nil {
		return hole{}, err
	}
	return h, nil
}

// overwrite is one extent a committed write replaced committed content over,
// at the newest version that did.
type overwrite struct {
	entity.Extent
	Version entity.JournalVersion
	Born    entity.SnapshotCut
}

func encodeOverwrite(o overwrite) []byte {
	return codec.NewWriter(v1).Uint64(uint64(o.End())).Fixed(o.Version[:]).Uint64(uint64(o.Born)).Encode()
}

func decodeOverwrite(start int64, b []byte) (overwrite, error) {
	r, err := open(b)
	if err != nil {
		return overwrite{}, fileRecord(err)
	}
	end := int64(r.Uint64())
	o := overwrite{Extent: entity.ExtentOf(start, end)}
	o.Version = readVersion(r)
	o.Born = entity.SnapshotCut(r.Uint64())
	if err := checkEpochs(r, o.Version); err != nil {
		return overwrite{}, fileRecord(err)
	}
	if err := checkExtent("overwrite", start, end); err != nil {
		return overwrite{}, err
	}
	return o, nil
}

// A removal's value; its version is in its key.
func encodeRemoval(m entity.Removal) []byte {
	w := codec.NewWriter(v1).Uint64(uint64(m.Extent.Offset)).Uint64(uint64(m.Extent.End())).
		Uint8(uint8(m.Kind)).Uint64(uint64(m.Cut)).Uint64(uint64(m.Cursor)).Bool(m.Done).Uint64(uint64(m.OvSpan)).Bool(m.HoleCredit).Int64(m.Charge)
	if m.Kind == entity.RemoveRelease {
		w.Fixed(m.FileVersion[:])
	}
	w.Uint64(m.Shard).Bool(m.Clone != nil)
	if c := m.Clone; c != nil {
		w.Fixed(c.SrcShare[:]).Fixed(c.Src[:]).Uint64(uint64(c.SrcOff)).Uint64(uint64(c.DstOff)).Uint64(uint64(c.Len)).Fixed(c.AsOf[:])
	}
	return w.Encode()
}

func decodeRemoval(version entity.JournalVersion, b []byte) (entity.Removal, error) {
	r, err := open(b)
	if err != nil {
		return entity.Removal{}, fileRecord(err)
	}
	m := entity.Removal{Version: version}
	start, end := int64(r.Uint64()), int64(r.Uint64())
	m.Extent = entity.ExtentOf(start, end)
	m.Kind = entity.RemovalKind(r.Uint8())
	m.Cut = entity.SnapshotCut(r.Uint64())
	m.Cursor = int64(r.Uint64())
	m.Done = r.Bool()
	m.OvSpan = int64(r.Uint64())
	m.HoleCredit = r.Bool()
	m.Charge = r.Int64()
	if m.Kind == entity.RemoveRelease {
		m.FileVersion = readVersion(r)
	}
	m.Shard = r.Uint64()
	vs := []entity.JournalVersion{version, m.FileVersion}
	if r.Bool() {
		c := &entity.CloneSpec{SrcShare: entity.ShareID(readFileID(r)), Src: readFileID(r)}
		c.SrcOff, c.DstOff, c.Len = int64(r.Uint64()), int64(r.Uint64()), int64(r.Uint64())
		c.AsOf = readVersion(r)
		m.Clone = c
		vs = append(vs, c.AsOf)
	}
	if err := checkEpochs(r, vs...); err != nil {
		return m, fileRecord(err)
	}
	// No writer records an extent below zero or one ending before it starts,
	// a kind it does not name, a clone's spec on any kind but a clone's, a
	// clone without its spec, or a cursor outside the extent. A batch runs from
	// the cursor on, so one below the extent changes bytes outside it, and one
	// past it finishes a removal that removed nothing.
	if err := checkExtent("removal", start, end); err != nil {
		return entity.Removal{}, err
	}
	switch {
	case m.Kind.String() == "":
		return entity.Removal{}, fileRecord(fmt.Errorf("%w: removal kind %d", errMalformed, m.Kind))
	case (m.Kind == entity.RemoveClone) != (m.Clone != nil):
		return entity.Removal{}, fileRecord(fmt.Errorf("%w: removal kind %v with clone spec %t", errMalformed, m.Kind, m.Clone != nil))
	case m.Cursor < start || m.Cursor > end:
		return entity.Removal{}, fileRecord(fmt.Errorf(
			"%w: removal cursor %d outside [%d, %d]", errMalformed, m.Cursor, start, end,
		))
	}

	if m.Clone != nil {
		if err := checkCloneSpec(*m.Clone, m.Extent); err != nil {
			return entity.Removal{}, err
		}
	}
	return m, nil
}

// checkCloneSpec refuses the spec of a clone over ext that copies nothing,
// writes anything but ext, or reads below zero or past EndOfFile: phase 1
// records none of them, and a batch would copy the wrong bytes. ext passed
// checkExtent, so a destination equal to it is in range too.
func checkCloneSpec(c entity.CloneSpec, ext entity.Extent) error {
	if c.Len == 0 || c.DstOff != ext.Offset || c.Len != ext.Length ||
		c.SrcOff < 0 || c.SrcOff > entity.EndOfFile-c.Len {
		return fileRecord(fmt.Errorf(
			"%w: clone of %d bytes from %d to %d over [%d, %d)",
			errMalformed, c.Len, c.SrcOff, c.DstOff, ext.Offset, ext.End(),
		))
	}

	return nil
}

// fence is the (shard, epoch) a file's commits on one path must carry.
type fence struct{ Shard, Epoch uint64 }

func encodeFence(f fence) []byte { return codec.NewWriter(v1).Uint64(f.Shard).Uint64(f.Epoch).Encode() }

func decodeFence(b []byte) (fence, error) {
	r, err := open(b)
	if err != nil {
		return fence{}, err
	}
	f := fence{Shard: r.Uint64(), Epoch: r.Uint64()}
	return f, r.Done()
}

// shareNamespaces is a share's namespaces, each with its generation, and the
// generation new puts carve under.
type shareNamespaces struct {
	Namespaces []entity.NamespaceGen
	Write      uint32
}

func encodeNamespaces(n shareNamespaces) []byte {
	w := codec.NewWriter(v1).Len(len(n.Namespaces))
	for _, g := range n.Namespaces {
		w.Uint32(g.Generation).Fixed(g.Namespace[:])
	}
	return w.Uint32(n.Write).Encode()
}

func decodeNamespaces(b []byte) (shareNamespaces, error) {
	r, err := open(b)
	if err != nil {
		return shareNamespaces{}, err
	}
	var n shareNamespaces
	if c := r.Len(); c > 0 {
		n.Namespaces = make([]entity.NamespaceGen, c)
		for i := range n.Namespaces {
			n.Namespaces[i].Generation = r.Uint32()
			copy(n.Namespaces[i].Namespace[:], r.Fixed(16))
		}
	}
	n.Write = r.Uint32()
	return n, r.Done()
}

// A chunk's value, with its change stamp: replaced by every transaction that
// changes a ref naming the chunk, so the audit can tell it changed.
type chunkRecord struct {
	entity.Chunk
	Stamp uint64
}

func encodeChunk(c chunkRecord) []byte {
	return codec.NewWriter(v1).Fixed(c.Block[:]).Uint64(uint64(c.Position)).Uint64(uint64(c.Length)).
		Uint64(uint64(c.Refcount)).Uint64(c.Stamp).Encode()
}

func decodeChunk(h entity.ChunkHash, b []byte) (chunkRecord, error) {
	r, err := open(b)
	if err != nil {
		return chunkRecord{}, err
	}
	c := chunkRecord{Chunk: entity.Chunk{Hash: h}}
	copy(c.Block[:], r.Fixed(32))
	c.Position, c.Length, c.Refcount = int64(r.Uint64()), int64(r.Uint64()), int64(r.Uint64())
	c.Stamp = r.Uint64()
	return c, r.Done()
}

// blockV2 is the layout of a block record with its encodings after every
// other field; a version 1 record has none, and a block with none is written
// at version 1, byte for byte as before the field.
//
// decision: version 2 is written under store format 1, which is not raised,
// for markedV2's reason: no release has written format 1, so no older reader
// of it can meet version 2.
const blockV2 = 2

// transformIDLen is an encoding's transform ID, a big-endian uint16.
const transformIDLen = 2

func encodeBlock(b entity.Block) []byte {
	ver := byte(v1)
	if len(b.Encodings) > 0 {
		ver = blockV2
	}
	w := codec.NewWriter(ver).Uint8(uint8(b.State))
	putTime(w, b.NotBefore)
	putTime(w, b.MarkedAt)
	w.Uint64(uint64(b.Live)).Uint64(uint64(b.Dead))
	putTime(w, b.DeadAt)
	w.Uint64(uint64(b.Size)).Uint8(b.Generation).Len(len(b.Carried))
	for _, c := range b.Carried {
		w.Fixed(c.Hash[:]).Uint64(uint64(c.Length))
	}
	if ver == v1 {
		return w.Encode()
	}
	w.Len(len(b.Encodings))
	for _, e := range b.Encodings {
		w.Fixed(binary.BigEndian.AppendUint16(nil, e.Transform)).Uint8(e.Version).Bool(e.Applied).Len(len(e.Material))
		for _, m := range e.Material {
			w.String(m.Kind).String(m.ID).Fixed(m.Fingerprint[:])
		}
	}
	return w.Encode()
}

func decodeBlock(name entity.BlockName, v []byte) (entity.Block, error) {
	r, ver, err := codec.NewReader(v, v1, blockV2)
	if err != nil {
		return entity.Block{}, err
	}
	b := entity.Block{Name: name, State: entity.BlockState(r.Uint8()), NotBefore: readTime(r)}
	b.MarkedAt = readTime(r)
	b.Live, b.Dead = int64(r.Uint64()), int64(r.Uint64())
	b.DeadAt = readTime(r)
	b.Size = int64(r.Uint64())
	b.Generation = r.Uint8()
	if n := r.Len(); n > 0 {
		b.Carried = make([]entity.Carried, n)
		for i := range b.Carried {
			copy(b.Carried[i].Hash[:], r.Fixed(32))
			b.Carried[i].Length = int64(r.Uint64())
		}
	}
	if ver == blockV2 {
		b.Encodings = readEncodings(r)
		// None is written at version 1, so each block has one encoded form.
		if r.Done() == nil && len(b.Encodings) == 0 {
			return entity.Block{}, fmt.Errorf("%w: a version %d block record with no encodings", errMalformed, blockV2)
		}
	}
	return b, r.Done()
}

func readEncodings(r *codec.Reader) []entity.Encoding {
	n := r.Len()
	if n == 0 {
		return nil
	}
	es := make([]entity.Encoding, n)
	for i := range es {
		var id uint16
		if b := r.Fixed(transformIDLen); b != nil {
			id = binary.BigEndian.Uint16(b)
		}
		es[i] = entity.Encoding{Transform: id, Version: r.Uint8(), Applied: r.Bool()}
		if m := r.Len(); m > 0 {
			es[i].Material = make([]entity.MaterialRef, m)
			for j := range es[i].Material {
				ref := &es[i].Material[j]
				ref.Kind, ref.ID = r.String(), r.String()
				copy(ref.Fingerprint[:], r.Fixed(len(ref.Fingerprint)))
			}
		}
	}
	return es
}

// IntentDomain is entity.IntentDomain, the metadata contract's.
type IntentDomain = entity.IntentDomain

const (
	DomainShard = entity.DomainShard
	DomainGC    = entity.DomainGC
)

// Intent is entity.Intent, the metadata contract's.
type Intent = entity.Intent

func encodeIntent(i Intent) []byte {
	return codec.NewWriter(v1).Uint8(uint8(i.Domain)).Uint64(i.ID).Uint64(i.Epoch).Fixed(i.Node[:]).Uint64(i.NodeEpoch).Encode()
}

func decodeIntent(b []byte) (Intent, error) {
	r, err := open(b)
	if err != nil {
		return Intent{}, err
	}
	i := Intent{Domain: IntentDomain(r.Uint8()), ID: r.Uint64(), Epoch: r.Uint64()}
	copy(i.Node[:], r.Fixed(16))
	i.NodeEpoch = r.Uint64()
	return i, r.Done()
}

// encodeEmpty is the value of an index key that holds nothing but itself.
func encodeEmpty() []byte { return codec.NewWriter(v1).Encode() }

// encodeDeletedAt is a deleted-block index key's value: when the delete
// succeeded, zero while it has not.
func encodeDeletedAt(t time.Time) []byte { return putTime(codec.NewWriter(v1), t).Encode() }
