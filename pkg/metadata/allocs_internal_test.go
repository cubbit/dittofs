package metadata

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

var (
	fileSink  entity.File
	deltaSink delta
)

// TestAllocsDecodeHotRecords holds the records every Get reads, a file's and
// each of a directory's unfolded deltas, to decoding without an allocation:
// the codec's Reader stays on the decoder's stack only while NewReader
// inlines and the decoder keeps the Reader to itself.
func TestAllocsDecodeHotRecords(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own")
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	file := encodeFile(entity.File{Type: entity.Regular, Mode: 0o644, Nlink: 1, Modify: now, Change: now})
	d := encodeDelta(delta{Modify: now, Change: now, Cut: 1, Subdirs: 1})
	for _, c := range []struct {
		name   string
		decode func() error
	}{
		{"decodeFile", func() (err error) { fileSink, err = decodeFile(entity.ShareID{}, entity.FileID{}, file); return err }},
		{"decodeDelta", func() (err error) { deltaSink, err = decodeDelta(d); return err }},
	} {
		if err := c.decode(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := testing.AllocsPerRun(100, func() { _ = c.decode() }); got != 0 {
			t.Errorf("%s allocates %.0f times per call, want 0", c.name, got)
		}
	}
}
