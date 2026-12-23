package metadata

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// A lookup and an overwrite of a file whose holes are all filled read no hole
// record; one hole left anywhere brings the read back.
func TestAFilledFileReadsNoHoleRecord(t *testing.T) {
	var c *kv.Counting
	f := newContentFix(t, func(db kv.KV) kv.KV { c = &kv.Counting{KV: db}; return c })
	file := f.file(0)
	seeks := func(step string, do func(), want int64) {
		t.Helper()
		c.Take()
		do()
		if got := int64(c.Take().Befores); got != want {
			t.Errorf("%s: %d seeks, want %d", step, got, want)
		}
	}
	lookup := func() { f.spans(file, 0, mib) }
	const kinds = 3 // holes, refs and overwrites, one seek each

	f.exist(file, write(1, 2*mib, mib)) // [0, 2) MiB is a hole
	seeks("a lookup with a hole left", lookup, kinds)
	f.exist(file, write(2, mib, mib)) // half of it
	seeks("a lookup with half the hole left", lookup, kinds)
	f.exist(file, write(3, 0, mib))
	seeks("a lookup of the filled file", lookup, kinds-1)
	seeks("an overwrite of the filled file", func() { f.exist(file, write(4, 0, mib)) }, 1) // the overwrites
	f.exist(file, grow(5, 4*mib))
	seeks("a lookup of the grown file", lookup, kinds)
	if s := f.spans(file, 3*mib, mib); len(s) != 1 || s[0].Class != entity.Hole {
		t.Errorf("the grown file's end = %+v, want one hole", s)
	}
	f.checkCounts()
}

// Check reports a hole record a file's lookups would skip.
func TestCheckHoleInAChargedFile(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(0)
	f.exist(file, write(1, 0, 2*mib))
	f.checkCounts()
	rows(t, f.s, holeKey(f.share, file, 0), encodeHole(hole{Extent: entity.ExtentOf(0, mib), Version: entity.VersionOf(1)}))
	if err := f.s.Check(t.Context()); err == nil {
		t.Error("Check over a hole record in a file charged all its bytes: no error, want one")
	}
}

// A truncate leaves the holes past the new size as records until its last
// batch: the file is charged all its bytes, and its records are still read.
func TestATruncatedFilesHolesAreReadUntilTheyAreGone(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(0)
	f.exist(file, write(1, 0, mib), write(2, 2*mib, mib)) // [1, 2) MiB is a hole
	if err := f.s.Existence().Remove(t.Context(), f.share, file, 0, truncate(3, mib), nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(file); got.Size != mib || got.Charged != mib {
		t.Fatalf("after the truncate: size %d, charged %d, want %d each", got.Size, got.Charged, mib)
	}
	f.checkCounts()
}
