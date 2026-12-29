package metadata

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// census is a put's census of two transforms, every field set apart from its
// zero value, so a field the record drops reads back different.
func census() []entity.Encoding {
	return []entity.Encoding{
		{Transform: 2, Version: 1, Applied: true, Material: []entity.MaterialRef{
			{Kind: "data-key", ID: "k1", Fingerprint: [32]byte{0: 0xF1, 31: 0x01}},
			{Kind: "data-key", ID: "k2", Fingerprint: [32]byte{0: 0xF2, 31: 0x02}},
		}},
		{Transform: 1, Version: 3, Applied: false},
	}
}

// A committed block's record reads back with its commit's encodings, every
// field, and keeps them when a later commit's count change rewrites it.
func TestCommitRecordsEncodings(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(mib)
	a := chunk(1)
	name := f.name()
	f.recordKeys(census(), "current")
	if _, err := f.tryCommitEncoded(name, file, census(), carry(a), ref(0, mib, a, 1, 1)); err != nil {
		t.Fatal(err)
	}
	blk, ok := f.block(name)
	if !ok {
		t.Fatalf("block %s: no record", name)
	}
	if !reflect.DeepEqual(blk.Encodings, census()) {
		t.Errorf("block %s encodings:\n got %+v\nwant %+v", name, blk.Encodings, census())
	}

	// Newer content replaces the only ref, so the first block retires: its
	// record is read and written again with its live count at zero.
	f.commit(file, carry(chunk(2)), ref(0, mib, chunk(2), 2, 2))
	blk, _ = f.block(name)
	if blk.State != entity.BlockRetired {
		t.Fatalf("block %s state %v, want retired", name, blk.State)
	}
	if !reflect.DeepEqual(blk.Encodings, census()) {
		t.Errorf("retired block %s encodings:\n got %+v\nwant %+v", name, blk.Encodings, census())
	}

	// Its move to deleted writes the record a third time.
	f.due(name)
	if errs := f.s.Blocks(f.ns).MarkDeleted(context.Background(), []entity.BlockName{name}); errs[0] != nil {
		t.Fatalf("MarkDeleted(%s): %v", name, errs[0])
	}
	blk, _ = f.block(name)
	if blk.State != entity.BlockDeleted || !reflect.DeepEqual(blk.Encodings, census()) {
		t.Errorf("deleted block %s: state %v, encodings %+v, want deleted with %+v", name, blk.State, blk.Encodings, census())
	}
	f.checkCounts()
}

// A commit naming more materials than the floor counts, over all its
// encodings, is refused and writes nothing; one naming as many commits.
func TestCommitRefusesTooManyMaterials(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(mib)
	a := chunk(1)
	name := f.name()
	over := []entity.Encoding{{Transform: 2, Material: make([]entity.MaterialRef, maxBlockMaterials-1)},
		{Transform: 3, Material: make([]entity.MaterialRef, 2)}}
	if _, err := f.tryCommitEncoded(name, file, over, carry(a), ref(0, mib, a, 1, 1)); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("commit naming %d materials: err %v, want ErrInconsistent", maxBlockMaterials+1, err)
	}
	if _, ok := f.block(name); ok {
		t.Errorf("refused commit wrote block %s", name)
	}
	if _, ok := f.chunkRec(a); ok {
		t.Errorf("refused commit wrote chunk %s", a)
	}
	at := []entity.Encoding{{Transform: 2, Material: make([]entity.MaterialRef, maxBlockMaterials)}}
	for i := range at[0].Material {
		at[0].Material[i] = entity.MaterialRef{Kind: "data-key", ID: fmt.Sprintf("k%d", i)}
	}
	f.recordKeys(at, "current")
	if _, err := f.tryCommitEncoded(name, file, at, carry(a), ref(0, mib, a, 1, 1)); err != nil {
		t.Fatalf("commit naming %d materials after the refusal: %v", maxBlockMaterials, err)
	}
	f.checkCounts()
}

// A version 2 block record with no encodings is refused, since version 1
// is that block's one encoded form.
func TestBlockRecordV2NeedsEncodings(t *testing.T) {
	v1rec := encodeBlock(entity.Block{Size: 1})
	v2rec := append([]byte{blockV2}, v1rec[1:]...)
	v2rec = append(v2rec, 0) // an encodings count of zero
	if _, err := decodeBlock(bname, v2rec); !errors.Is(err, errMalformed) {
		t.Errorf("version 2 block record with no encodings: err %v, want errMalformed", err)
	}
}
