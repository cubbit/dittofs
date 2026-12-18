package metadata

import (
	"context"
	"errors"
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

func (f *cfix) commitEncoded(file entity.FileID, encs []entity.Encoding, chunks []ChunkAt, refs ...entity.ChunkRef) (entity.BlockName, error) {
	f.t.Helper()
	ctx := context.Background()
	name := f.name()
	if err := f.s.Content().Intend(ctx, f.ns, name, Intent{Domain: DomainShard}); err != nil {
		f.t.Fatal(err)
	}
	_, err := f.tryCommitEncoded(name, file, encs, chunks, refs...)
	return name, err
}

// A committed block's record reads back with its commit's encodings, every
// field, and keeps them when a later commit's count change rewrites it.
func TestCommitRecordsEncodings(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(mib)
	a := chunk(1)
	name, err := f.commitEncoded(file, census(), carry(a), ref(0, mib, a, 1, 1))
	if err != nil {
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
	f.checkCounts()
}

// A commit naming more materials than the floor counts is refused, and
// writes nothing: its intent stays.
func TestCommitRefusesTooManyMaterials(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(mib)
	a := chunk(1)
	over := []entity.Encoding{{Transform: 2, Version: 1, Applied: true,
		Material: make([]entity.MaterialRef, maxBlockMaterials-1)}, {Transform: 3, Material: make([]entity.MaterialRef, 2)}}
	name, err := f.commitEncoded(file, over, carry(a), ref(0, mib, a, 1, 1))
	if !errors.Is(err, ErrInconsistent) {
		t.Fatalf("commit naming %d materials: err %v, want ErrInconsistent", maxBlockMaterials+1, err)
	}
	if _, ok := f.block(name); ok {
		t.Errorf("refused commit wrote block %s", name)
	}
	at := over[:1]
	at[0].Material = make([]entity.MaterialRef, maxBlockMaterials)
	if _, err := f.tryCommitEncoded(name, file, at, carry(a), ref(0, mib, a, 1, 1)); err != nil {
		t.Fatalf("commit naming %d materials after the refusal: %v", maxBlockMaterials, err)
	}
}

func (f *cfix) tryCommitEncoded(name entity.BlockName, file entity.FileID, encs []entity.Encoding, chunks []ChunkAt, refs ...entity.ChunkRef) (CommitResult, error) {
	return f.s.Content().Commit(context.Background(), BlockCommit{Namespace: f.ns, Name: name, Size: 4 * mib, Chunks: chunks,
		Files: []FileCommit{{Share: f.share, File: file, Refs: refs}}, Encodings: encs})
}
