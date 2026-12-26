package engine

import (
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// blockShape asks for chunks at a quarter of the block and below, and for
// the block one byte past it, when the read is not sequential; for the block
// whenever it starts the file's run in the block or continues the last read;
// and for chunks in every row once fill declines.
func TestBlockShape(t *testing.T) {
	const (
		big = 4 << 20 // a 4 MiB block
		odd = 17      // a block whose size is no multiple of the quarter
	)
	for _, c := range []struct {
		name              string
		missing, size     int64
		starts, continues bool
		want              shape
	}{
		{"a 4 KiB random read", 4 * 1024, big, false, false, shapeChunks},
		{"a quarter less a byte", big/quarter - 1, big, false, false, shapeChunks},
		{"a quarter", big / quarter, big, false, false, shapeChunks},
		{"a quarter and a byte", big/quarter + 1, big, false, false, shapeBlock},
		{"4 bytes of 17, at most a quarter", 4, odd, false, false, shapeChunks},
		{"5 bytes of 17, past a quarter", 5, odd, false, false, shapeBlock},
		{"starting the block", 4 * 1024, big, true, false, shapeBlock},
		{"continuing the last read", 4 * 1024, big, false, true, shapeBlock},
		{"both", 4 * 1024, big, true, true, shapeBlock},
	} {
		if got := blockShape(c.missing, c.size, c.starts, c.continues, true); got != c.want {
			t.Errorf("%s, filled: blockShape(%d, %d, %v, %v, true) = %s, want %s", c.name, c.missing, c.size, c.starts, c.continues, got, c.want)
		}
		if got := blockShape(c.missing, c.size, c.starts, c.continues, false); got != shapeChunks {
			t.Errorf("%s, fill declined: blockShape(%d, %d, %v, %v, false) = %s, want chunks", c.name, c.missing, c.size, c.starts, c.continues, got)
		}
	}
}

// fileIn is a file the read table keeps in shard sh, the i-th such.
func fileIn(sh, i int) entity.FileID {
	var f entity.FileID
	binary.LittleEndian.PutUint64(f[:8], uint64(i*readShards+sh))
	return f
}

// touch reports a read continuing only at the end of the file's last read,
// with the bytes of the scan it continues, and keeps them, restarting the
// scan otherwise.
func TestReadTableTouch(t *testing.T) {
	var rt readTable
	f := fileIn(0, 0)
	for _, s := range []struct {
		off, n    int64
		continues bool
		scan      int64
	}{
		{0, 4096, false, 4096},
		{4096, 4096, true, 8192},
		{8192, 100, true, 8292},
		{9000, 1, false, 1},
		{0, 4096, false, 4096},
		{4095, 1, false, 1},
	} {
		wantScan := int64(0) // a read that continues nothing reports no scan
		if s.continues {
			wantScan = s.scan
		}
		if got, scan := rt.touch(f, s.off, s.n); got != s.continues || scan != wantScan {
			t.Errorf("touch(%d, %d) = %v, %d; want %v, %d", s.off, s.n, got, scan, s.continues, wantScan)
		}
		st := rt.shards[0].m[f].Value.(*readState)
		if st.end != s.off+s.n || st.scan != s.scan {
			t.Errorf("after touch(%d, %d): end %d, scan %d; want %d, %d", s.off, s.n, st.end, st.scan, s.off+s.n, s.scan)
		}
	}
}

// The table holds at most readStateFiles files: a shard past its share drops
// its least recently read file, and a file read again is kept.
func TestReadTableDropsTheLeastRecentlyRead(t *testing.T) {
	var rt readTable
	for i := range readShardFiles {
		for sh := range readShards {
			rt.touch(fileIn(sh, i), 0, 1)
		}
	}
	rt.touch(fileIn(0, 0), 1, 1) // file 0 of shard 0 read again, so file 1 is its oldest
	for sh := range readShards {
		rt.touch(fileIn(sh, readShardFiles), 0, 1)
	}
	total := 0
	for sh := range readShards {
		total += len(rt.shards[sh].m)
	}
	if total > readStateFiles {
		t.Errorf("the table holds %d files, want at most %d", total, readStateFiles)
	}
	for _, c := range []struct {
		sh, i int
		kept  bool
	}{
		{0, 0, true}, {0, 1, false}, {0, readShardFiles, true},
		{1, 0, false}, {1, 1, true}, {1, readShardFiles, true},
	} {
		if _, ok := rt.shards[c.sh].m[fileIn(c.sh, c.i)]; ok != c.kept {
			t.Errorf("shard %d file %d: kept %v, want %v", c.sh, c.i, ok, c.kept)
		}
	}
	if continues, _ := rt.touch(fileIn(0, 0), 2, 1); !continues {
		t.Error("the file read again lost its state")
	}
}
