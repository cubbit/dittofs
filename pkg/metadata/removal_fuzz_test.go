package metadata

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// versionLen is a journal version's width in a key and a value.
const versionLen = len(entity.JournalVersion{})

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
	release.Kind, release.FileVersion = entity.RemoveRelease, entity.JournalVersion{15: 4}
	clone.Kind, clone.Extent = entity.RemoveClone, entity.ExtentOf(0, 1<<20)
	clone.Clone = &entity.CloneSpec{
		SrcShare: entity.ShareID{9}, Src: entity.FileID{8}, SrcOff: 512, DstOff: 0, Len: 1 << 20,
		AsOf: entity.JournalVersion{15: 6},
	}
	return []entity.Removal{truncate, deallocate, release, clone}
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
// read and decodes to the same pair. Bytes past the version are not
// compared, since the reader leaves them unread.
func FuzzRemovalIndexKey(f *testing.F) {
	share, shard := entity.ShareID{4}, uint64(3)
	prefix := keys.Uint64(shareKey(share, keys.SRr), shard)
	valid := removalIndexKey(share, shard, fuzzFile, fuzzVersion)[len(prefix):]
	f.Add(valid)
	f.Add(valid[:len(valid)-1])
	f.Add(valid[:keys.IDLen])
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
		read := keys.IDLen + versionLen
		if len(suffix) < read {
			t.Fatalf("key %x of %d bytes accepted as file %x version %x, want %d bytes at least", suffix, len(suffix), file, v, read)
		}
		if !bytes.Equal(file[:], suffix[:keys.IDLen]) || !bytes.Equal(v[:], suffix[keys.IDLen:read]) {
			t.Fatalf("key %x: file %x version %x, want the key's bytes %x and %x", suffix, file, v, suffix[:keys.IDLen], suffix[keys.IDLen:read])
		}
		again := removalIndexKey(share, shard, file, v)
		if want := append(bytes.Clone(prefix), suffix[:read]...); !bytes.Equal(again, want) {
			t.Fatalf("file %x version %x written back as %x, want %x", file, v, again, want)
		}
		file2, v2, err := readRemovalIndexEntry(again[len(prefix):])
		if err != nil || file2 != file || v2 != v {
			t.Fatalf("key %x read again as file %x version %x (%v), want %x %x", again, file2, v2, err, file, v)
		}
	})
}

// FuzzRemovalRecord decodes any bytes as a removal record's value. Nothing
// panics; a refusal is an undecodable file record; what it accepts is
// written back as the very bytes it read, so no field was read past the
// value or left unread, and those bytes decode to the same removal.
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

	f.Fuzz(func(t *testing.T, version, value []byte) {
		var v entity.JournalVersion
		copy(v[:], version)
		m, err := decodeRemoval(v, value)
		if err != nil {
			if !undecodableRecord(err) {
				t.Fatalf("value %x: error %v, want an undecodable file record", value, err)
			}
			return
		}
		if m.Version != v {
			t.Fatalf("value %x: version %x, want the key's %x", value, m.Version, v)
		}
		again := encodeRemoval(m)
		if !bytes.Equal(again, value) {
			t.Fatalf("value %x decoded as %+v, written back as %x", value, m, again)
		}
		m2, err := decodeRemoval(v, again)
		if err != nil || !reflect.DeepEqual(m2, m) {
			t.Fatalf("value %x decoded again as %+v (%v), want %+v", again, m2, err, m)
		}
	})
}

// FuzzRef decodes any bytes as a ref record's value. Nothing panics; a
// refusal is an undecodable file record; what it accepts is a live ref with
// the file and offset its key named, written back as the very bytes it
// read, and those bytes decode to the same ref.
func FuzzRef(f *testing.F) {
	valid := encodeRef(fuzzRef)
	f.Add(int64(0), valid)
	f.Add(int64(1<<20), valid[:len(valid)-1])
	f.Add(int64(0), append(bytes.Clone(valid), 0))
	// The ref record the removal wedge plants: one byte where a ref's fields are.
	f.Add(int64(0), []byte{0xff})
	f.Add(int64(0), []byte{v1})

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
		again := encodeRef(c)
		if !bytes.Equal(again, value) {
			t.Fatalf("value %x decoded as %+v, written back as %x", value, c, again)
		}
		c2, err := decodeRef(fuzzFile, offset, again)
		if err != nil || c2 != c {
			t.Fatalf("value %x decoded again as %+v (%v), want %+v", again, c2, err, c)
		}
	})
}
