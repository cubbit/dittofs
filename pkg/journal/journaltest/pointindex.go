package journaltest

import (
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// PointIndex is a placement index with no journal or storage behind it, built
// for the point-lookup benchmark: the requested number of files, each holding
// the requested number of extents, one record per extent.
type PointIndex struct {
	ix  *index.Index
	ids []core.FileID
}

// NewPointIndex builds the index through the admission and commit a write's
// publish runs, claiming every file under one share tag. Each extent gets its
// own record, version and sequence number.
func NewPointIndex(files, perFile int, extent, stride int64) *PointIndex {
	if files <= 0 || perFile <= 0 || extent <= 0 || stride < extent {
		panic("journaltest: NewPointIndex needs positive files, perFile and extent, and stride at least extent")
	}
	ix := index.New(int64(files * perFile))
	ids := make([]core.FileID, files)
	for f := range ids {
		ids[f] = core.NewFileID(File(f).Bytes())
	}
	const tag core.ShareTag = 1
	var count int64
	for _, id := range ids {
		for e := range perFile {
			off := int64(e) * stride
			recordOff := count * stride
			p := index.Placed{
				Extent: core.Extent{Off: off, Len: extent},
				Record: index.RecordAt{
					Segment: core.SegmentID(1 + recordOff/core.SegmentCap),
					Offset:  uint32(recordOff % core.SegmentCap),
				},
				Version: core.Version{Counter: uint64(count + 1)},
			}
			if _, err := ix.WriteRetain(tag, id, p, core.Seq(count+1)); err != nil {
				panic(err)
			}
			count++
		}
	}
	return &PointIndex{ix: ix, ids: ids}
}

// Lookup runs the index half of a point read of file at off for length bytes:
// the placement Span of (off, length) together with the file's change version
// from the same view, returning the file's change version and the pieces and
// gaps the span names.
func (p *PointIndex) Lookup(file int, off, length int64) (asOf journal.Version, placed, missing int) {
	id := p.ids[file]
	ps, ms, asOf := p.ix.SpanAsOf(id, core.Extent{Off: off, Len: length})
	return asOf, len(ps), len(ms)
}
