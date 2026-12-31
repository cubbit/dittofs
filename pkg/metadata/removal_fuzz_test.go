package metadata

import (
	"bytes"
	"errors"
	"math"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// The records the removal source's rebuild reads, a removal and a ref, as
// the seeds' valid entries.
var (
	fuzzVersion = entity.JournalVersion{15: 7}
	fuzzFile    = entity.FileID{1, 2, 3}
	fuzzRef     = entity.ChunkRef{
		Chunk: entity.ChunkHash{0xc0, 31: 0xde}, NSGen: 3, Skip: 4096, Length: 1 << 20,
		Oldest: entity.JournalVersion{15: 2}, Newest: entity.JournalVersion{15: 9}, Born: 11,
	}
)

// fuzzRemovals is one valid removal of each kind.
func fuzzRemovals() []entity.Removal {
	base := entity.Removal{
		Version: fuzzVersion, Extent: entity.ExtentOf(4096, entity.EndOfFile), Cut: 5, Cursor: 8192,
		OvSpan: 1 << 20, HoleCredit: true, Charge: -4096, Shard: 3,
	}
	truncate, deallocate, release, clone := base, base, base, base
	truncate.Kind = entity.RemoveTruncate
	deallocate.Kind, deallocate.Extent, deallocate.Done = entity.RemoveDeallocate, entity.ExtentOf(0, 512), true
	deallocate.Cursor = 512
	release.Kind, release.FileVersion = entity.RemoveRelease, entity.JournalVersion{15: 4}
	clone.Kind, clone.Extent = entity.RemoveClone, entity.ExtentOf(0, 1<<20)
	clone.Clone = &entity.CloneSpec{
		SrcShare: entity.ShareID{9}, Src: entity.FileID{8}, SrcOff: 512, DstOff: 0, Len: 1 << 20,
		AsOf: entity.JournalVersion{15: 6},
	}
	return []entity.Removal{truncate, deallocate, release, clone}
}

// damagedRemoval is a removal no writer records.
type damagedRemoval struct {
	name    string
	removal entity.Removal
}

// damagedRemovals is a valid clone, truncate or punch damaged in one way each:
// a clone's spec that is not its extent's or reads outside any file, and a
// cursor outside the extent.
func damagedRemovals() []damagedRemoval {
	clone := func(damage func(m *entity.Removal)) entity.Removal {
		m := fuzzRemovals()[3]
		m.Extent = entity.ExtentOf(2*mib, 3*mib)
		m.Cursor = 2 * mib
		m.Clone.DstOff = 2 * mib
		damage(&m)

		return m
	}
	truncate := fuzzRemovals()[0]
	truncate.Cursor = truncate.Extent.Offset - 1
	punch := fuzzRemovals()[1]
	punch.Cursor = punch.Extent.End() + 1

	return []damagedRemoval{
		{"source below zero", clone(func(m *entity.Removal) {
			m.Clone.SrcOff = -1
		})},
		{"source end past the largest offset", clone(func(m *entity.Removal) {
			m.Clone.SrcOff = entity.EndOfFile - mib + 1
		})},
		{"destination below zero", clone(func(m *entity.Removal) {
			m.Clone.DstOff = -1
		})},
		{"destination end past the largest offset", clone(func(m *entity.Removal) {
			m.Clone.DstOff = entity.EndOfFile
		})},
		{"destination not the extent's start", clone(func(m *entity.Removal) {
			m.Clone.DstOff = mib
		})},
		{"length below zero", clone(func(m *entity.Removal) {
			m.Clone.Len = -1
		})},
		{"length shorter than the extent", clone(func(m *entity.Removal) {
			m.Clone.Len = mib / 2
		})},
		{"length longer than the extent", clone(func(m *entity.Removal) {
			m.Clone.Len = 2 * mib
		})},
		{"length zero over an empty extent", clone(func(m *entity.Removal) {
			m.Extent.Length, m.Clone.Len = 0, 0
		})},
		{"clone's cursor below the extent", clone(func(m *entity.Removal) {
			m.Cursor = 2*mib - 1
		})},
		{"clone's cursor past the extent", clone(func(m *entity.Removal) {
			m.Cursor = 3*mib + 1
		})},
		{"truncate's cursor below the extent", truncate},
		{"punch's cursor past the extent", punch},
	}
}

// undecodableRecord is a record refused as the decoders' callers expect: one
// of a file's own records that does not decode, so the removal that reads it
// wedges that file alone.
func undecodableRecord(err error) bool {
	return Undecodable(err) && merrs.FileRecordUndecodable(err)
}

// FuzzRemovalIndexKey reads any bytes as what follows a shard's prefix in
// the unfinished-removal index. Nothing panics; a refusal is a key error;
// what it accepts is the file and version the key's own bytes hold, read
// apart from the decoder, and the key written back from them is the bytes it
// read. Bytes past the version are not compared (readRemovalIndexEntry).
func FuzzRemovalIndexKey(f *testing.F) {
	share, shard := entity.ShareID{4}, uint64(3)
	prefix := keys.Uint64(shareKey(share, keys.SRr), shard)
	valid := removalIndexKey(share, shard, fuzzFile, fuzzVersion)[len(prefix):]
	f.Add(valid)
	f.Add(valid[:len(valid)-1])
	f.Add([]byte{})
	epoch := entity.JournalVersion{0: 1}
	f.Add(removalIndexKey(share, shard, fuzzFile, epoch)[len(prefix):])

	f.Fuzz(func(t *testing.T, suffix []byte) {
		file, v, err := readRemovalIndexEntry(suffix)
		if err != nil {
			if !errors.Is(err, keys.ErrMalformed) && !errors.Is(err, keys.ErrEpoch) {
				t.Fatalf("key %x: unnamed error %v", suffix, err)
			}
			return
		}
		read := keys.IDLen + len(entity.JournalVersion{}) // the file, then the version
		if len(suffix) < read {
			t.Fatalf("key %x of %d bytes accepted as file %x version %x, want %d bytes at least", suffix, len(suffix), file, v, read)
		}
		if !bytes.Equal(file[:], suffix[:keys.IDLen]) || !bytes.Equal(v[:], suffix[keys.IDLen:read]) {
			t.Fatalf("key %x: file %x version %x, want the key's bytes %x and %x", suffix, file, v, suffix[:keys.IDLen], suffix[keys.IDLen:read])
		}
		if v.Epoch() != 0 {
			t.Fatalf("key %x: accepted version %x with an epoch, want it refused", suffix, v)
		}
		again := removalIndexKey(share, shard, file, v)
		if want := append(bytes.Clone(prefix), suffix[:read]...); !bytes.Equal(again, want) {
			t.Fatalf("file %x version %x written back as %x, want %x", file, v, again, want)
		}
	})
}

// FuzzRemovalRecord decodes any bytes as a removal record's value. Nothing
// panics; a refusal is an undecodable file record; what it accepts holds an
// extent no lower than zero that ends no earlier than it starts, a cursor
// inside it or at its end, a named kind, a clone's spec exactly when it is a
// clone, the key's version, and versions with no epoch. A clone's spec copies
// some bytes, onto the extent and nothing else, from a source range no lower
// than zero that ends no later than EndOfFile. It is written back as the very
// bytes it read, so no field was read past the value or left unread. The
// decoder reads nothing else, so those bytes decode to the same removal.
func FuzzRemovalRecord(f *testing.F) {
	for _, m := range fuzzRemovals() {
		f.Add(fuzzVersion[:], encodeRemoval(m))
	}
	valid := encodeRemoval(fuzzRemovals()[0])
	f.Add(fuzzVersion[:], valid[:len(valid)-1])
	f.Add(fuzzVersion[:], append(bytes.Clone(valid), 0))
	f.Add(fuzzVersion[:], []byte{0xff})
	epoch := entity.JournalVersion{0: 1}
	f.Add(epoch[:], valid)
	backwards := fuzzRemovals()[1]
	backwards.Extent = entity.Extent{Offset: 8, Length: -4}
	f.Add(fuzzVersion[:], encodeRemoval(backwards))
	epochRelease := fuzzRemovals()[2]
	epochRelease.FileVersion = epoch
	f.Add(fuzzVersion[:], encodeRemoval(epochRelease))
	epochClone := fuzzRemovals()[3]
	epochClone.Clone.AsOf = epoch
	f.Add(fuzzVersion[:], encodeRemoval(epochClone))
	negative := fuzzRemovals()[0]
	negative.Extent = entity.ExtentOf(-1, 0)
	f.Add(fuzzVersion[:], encodeRemoval(negative))
	unknown := fuzzRemovals()[0]
	unknown.Kind = entity.RemoveClone + 1
	f.Add(fuzzVersion[:], encodeRemoval(unknown))
	specOnTruncate := fuzzRemovals()[0]
	specOnTruncate.Clone = fuzzRemovals()[3].Clone
	f.Add(fuzzVersion[:], encodeRemoval(specOnTruncate))
	cloneWithoutSpec := fuzzRemovals()[3]
	cloneWithoutSpec.Clone = nil
	f.Add(fuzzVersion[:], encodeRemoval(cloneWithoutSpec))

	for _, c := range damagedRemovals() {
		f.Add(fuzzVersion[:], encodeRemoval(c.removal))
	}

	f.Fuzz(func(t *testing.T, version, value []byte) {
		var v entity.JournalVersion
		copy(v[:], version) // a key holds sixteen bytes; any other count is padded or cut
		m, err := decodeRemoval(v, value)
		if err != nil {
			if !undecodableRecord(err) {
				t.Fatalf("value %x: error %v, want an undecodable file record", value, err)
			}
			return
		}
		if m.Extent.Offset < 0 || m.Extent.Length < 0 {
			t.Fatalf("value %x: accepted extent %+v, want offset and length no lower than zero", value, m.Extent)
		}
		if m.Kind < entity.RemoveTruncate || m.Kind > entity.RemoveClone {
			t.Fatalf("value %x: accepted kind %d, want one of truncate to clone", value, m.Kind)
		}
		if (m.Kind == entity.RemoveClone) != (m.Clone != nil) {
			t.Fatalf("value %x: accepted kind %v with clone spec %t, want a spec exactly on a clone", value, m.Kind, m.Clone != nil)
		}

		if m.Version != v {
			t.Fatalf("value %x: version %x, want the key's %x", value, m.Version, v)
		}

		if m.Cursor < m.Extent.Offset || m.Cursor > m.Extent.End() {
			t.Fatalf(
				"value %x: accepted cursor %d outside extent %+v",
				value,
				m.Cursor,
				m.Extent,
			)
		}

		if c := m.Clone; c != nil {
			if c.Len <= 0 || c.DstOff != m.Extent.Offset || c.Len != m.Extent.Length {
				t.Fatalf(
					"value %x: accepted a clone of %d bytes at %d over extent %+v",
					value,
					c.Len,
					c.DstOff,
					m.Extent,
				)
			}

			if c.SrcOff < 0 || c.SrcOff > entity.EndOfFile-c.Len {
				t.Fatalf("value %x: accepted a clone of %d bytes from %d", value, c.Len, c.SrcOff)
			}
		}
		vs := []entity.JournalVersion{v, m.FileVersion}
		if m.Clone != nil {
			vs = append(vs, m.Clone.AsOf)
		}
		for _, x := range vs {
			if x.Epoch() != 0 {
				t.Fatalf("value %x decoded as %+v: accepted version %x with an epoch, want it refused", value, m, x)
			}
		}
		if again := encodeRemoval(m); !bytes.Equal(again, value) {
			t.Fatalf("value %x decoded as %+v, written back as %x, want %x", value, m, again, value)
		}
	})
}

// FuzzRef decodes any bytes as a ref record's value. Nothing panics; a
// refusal is an undecodable file record; what it accepts is a live ref with
// the file and offset its key named, a skip of zero or more, a length above
// zero that runs past the largest offset neither from the offset nor from the
// skip, and versions with no epoch, written back as the very bytes it read, so
// those bytes decode to the same ref.
func FuzzRef(f *testing.F) {
	valid := encodeRef(fuzzRef)
	f.Add(int64(0), valid)
	f.Add(int64(1<<20), valid[:len(valid)-1])
	f.Add(int64(0), append(bytes.Clone(valid), 0))
	// The byte the engine's removal wedge test plants as a ref record, refused
	// at its version; then a ref's fields under that byte.
	f.Add(int64(0), []byte{0xff})
	f.Add(int64(0), append([]byte{0xff}, valid[1:]...))
	epochRef := fuzzRef
	epochRef.Oldest = entity.JournalVersion{0: 1}
	f.Add(int64(0), encodeRef(epochRef))
	epochRef.Oldest, epochRef.Newest = fuzzRef.Oldest, entity.JournalVersion{0: 1}
	f.Add(int64(0), encodeRef(epochRef))
	for _, length := range []int64{0, -1, math.MaxInt64} {
		damaged := fuzzRef
		damaged.Length = length
		f.Add(int64(1<<20), encodeRef(damaged))
	}
	for _, skip := range []int64{-1, math.MaxInt64} {
		damaged := fuzzRef
		damaged.Skip = skip
		f.Add(int64(0), encodeRef(damaged))
	}

	f.Fuzz(func(t *testing.T, offset int64, value []byte) {
		c, err := decodeRef(fuzzFile, offset, value)
		if err != nil {
			if !undecodableRecord(err) {
				t.Fatalf("value %x: error %v, want an undecodable file record", value, err)
			}
			return
		}
		if c.File != fuzzFile || c.Offset != offset || !c.IsLive() {
			t.Fatalf("value %x: file %x offset %d died %d, want file %x offset %d and live", value, c.File, c.Offset, c.Died, fuzzFile, offset)
		}
		if c.Oldest.Epoch() != 0 || c.Newest.Epoch() != 0 {
			t.Fatalf("value %x: accepted versions %x and %x, want any with an epoch refused", value, c.Oldest, c.Newest)
		}
		if c.Skip < 0 || c.Length <= 0 || c.Offset < 0 || c.Length > math.MaxInt64-c.Offset || c.Skip > math.MaxInt64-c.Length {
			t.Fatalf("value %x: accepted skip %d and length %d at %d", value, c.Skip, c.Length, c.Offset)
		}
		if again := encodeRef(c); !bytes.Equal(again, value) {
			t.Fatalf("value %x decoded as %+v, written back as %x, want %x", value, c, again, value)
		}
	})
}

// FuzzDecodeHole decodes any bytes as a hole record's value at any start its
// key could hold. Nothing panics; a refusal is an undecodable file record;
// what it accepts starts where its key said, holds an extent no lower than
// zero that ends no earlier than it starts and no later than EndOfFile, and
// a version with no epoch. It is written back as the bytes it read (a v1
// hole as v2 with its lost byte unset), so no field was read past the value
// or left unread, and those bytes decode to the same hole.
func FuzzDecodeHole(f *testing.F) {
	for _, c := range contentCodecCases() {
		if h, ok := c.value.(hole); ok {
			f.Add(h.Offset, c.enc)
		}
	}
	valid := hole{entity.ExtentOf(4096, 8192), fuzzVersion, 3, true}
	enc := encodeHole(valid)
	f.Add(valid.Offset, enc[:len(enc)-1])
	f.Add(valid.Offset, append(bytes.Clone(enc), 0))
	f.Add(int64(0), []byte{0xff})
	epoch := valid
	epoch.Version = entity.JournalVersion{0: 1}
	f.Add(valid.Offset, encodeHole(epoch))
	// The largest extent and an empty one, then the valid value at a start
	// below zero and at one past its end.
	f.Add(int64(4096), encodeHole(hole{entity.ExtentOf(4096, entity.EndOfFile), fuzzVersion, 3, false}))
	f.Add(int64(4096), encodeHole(hole{entity.ExtentOf(4096, 4096), fuzzVersion, 3, true}))
	f.Add(int64(-1), enc)
	f.Add(int64(8193), enc)

	f.Fuzz(func(t *testing.T, start int64, value []byte) {
		h, err := decodeHole(start, value)
		if err != nil {
			if !undecodableRecord(err) {
				t.Fatalf("value %x: error %v, want an undecodable file record", value, err)
			}
			return
		}
		if h.Offset != start {
			t.Fatalf("value %x at %d: offset %d, want the key's start", value, start, h.Offset)
		}
		// The last clause catches an end before the start whose difference
		// overflowed to a positive length: End would clamp it at EndOfFile.
		if h.Offset < 0 || h.Length < 0 || h.Length > entity.EndOfFile-h.Offset {
			t.Fatalf("value %x at %d: accepted extent %+v, want offset and length no lower than zero and an end no later than EndOfFile", value, start, h.Extent)
		}
		if h.Version.Epoch() != 0 {
			t.Fatalf("value %x: accepted version %x with an epoch, want it refused", value, h.Version)
		}
		want := value
		if value[0] == v1 { // the hole's version byte; a v1 hole has no lost byte
			want = append(append([]byte{holeV2}, value[1:]...), 0)
		}
		again := encodeHole(h)
		if !bytes.Equal(again, want) {
			t.Fatalf("value %x decoded as %+v, written back as %x, want %x", value, h, again, want)
		}
		// A v1 hole was written back as other bytes, so decode them again.
		if back, err := decodeHole(start, again); err != nil || back != h {
			t.Fatalf("hole %+v written as %x decoded as %+v, %v, want the same hole", h, again, back, err)
		}
	})
}

// FuzzDecodeOverwrite decodes any bytes as an overwrite record's value at
// any start its key could hold. Nothing panics; a refusal is an undecodable
// file record; what it accepts starts where its key said, holds an extent no
// lower than zero that ends no earlier than it starts and no later than
// EndOfFile, and a version with no epoch. It is written back as the bytes it
// read, so no field was read past the value or left unread; the decoder reads
// nothing else, so those bytes decode to the same overwrite.
func FuzzDecodeOverwrite(f *testing.F) {
	for _, c := range contentCodecCases() {
		if o, ok := c.value.(overwrite); ok {
			f.Add(o.Offset, c.enc)
		}
	}
	valid := overwrite{Extent: entity.ExtentOf(4096, 8192), Version: fuzzVersion, Born: 3}
	enc := encodeOverwrite(valid)
	f.Add(valid.Offset, enc[:len(enc)-1])
	f.Add(valid.Offset, append(bytes.Clone(enc), 0))
	f.Add(int64(0), []byte{0xff})
	epoch := valid
	epoch.Version = entity.JournalVersion{0: 1}
	f.Add(valid.Offset, encodeOverwrite(epoch))
	// The largest extent and an empty one, then the valid value at a start
	// below zero and at one past its end.
	f.Add(int64(4096), encodeOverwrite(overwrite{Extent: entity.ExtentOf(4096, entity.EndOfFile), Version: fuzzVersion, Born: 3}))
	f.Add(int64(4096), encodeOverwrite(overwrite{Extent: entity.ExtentOf(4096, 4096), Version: fuzzVersion, Born: 3}))
	f.Add(int64(-1), enc)
	f.Add(int64(8193), enc)

	f.Fuzz(func(t *testing.T, start int64, value []byte) {
		o, err := decodeOverwrite(start, value)
		if err != nil {
			if !undecodableRecord(err) {
				t.Fatalf("value %x: error %v, want an undecodable file record", value, err)
			}
			return
		}
		if o.Offset != start {
			t.Fatalf("value %x at %d: offset %d, want the key's start", value, start, o.Offset)
		}
		// The last clause catches an end before the start whose difference
		// overflowed to a positive length: End would clamp it at EndOfFile.
		if o.Offset < 0 || o.Length < 0 || o.Length > entity.EndOfFile-o.Offset {
			t.Fatalf("value %x at %d: accepted extent %+v, want offset and length no lower than zero and an end no later than EndOfFile", value, start, o.Extent)
		}
		if o.Version.Epoch() != 0 {
			t.Fatalf("value %x: accepted version %x with an epoch, want it refused", value, o.Version)
		}
		if again := encodeOverwrite(o); !bytes.Equal(again, value) {
			t.Fatalf("value %x decoded as %+v, written back as %x, want %x", value, o, again, value)
		}
	})
}
