package engine

import (
	"encoding/binary"
	"math"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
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
		if got := rt.touch(f, s.off, s.n, 0, entity.ShareID{}); got.continues != s.continues || got.scan != wantScan {
			t.Errorf("touch(%d, %d) = %v, %d; want %v, %d", s.off, s.n, got.continues, got.scan, s.continues, wantScan)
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
			rt.touch(fileIn(sh, i), 0, 1, 0, entity.ShareID{})
		}
	}
	rt.touch(fileIn(0, 0), 1, 1, 0, entity.ShareID{}) // file 0 of shard 0 read again, so file 1 is its oldest
	for sh := range readShards {
		rt.touch(fileIn(sh, readShardFiles), 0, 1, 0, entity.ShareID{})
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
	if !rt.touch(fileIn(0, 0), 2, 1, 0, entity.ShareID{}).continues {
		t.Error("the file read again lost its state")
	}
}

// windowStep is one read of a replay over the read table, in blocks, and
// what the table answers: the window after it, the blocks it reads ahead,
// and whether it cancels queued hints.
type windowStep struct {
	off, n    int64    // in the replay's unit
	window    int64    // in blocks
	ahead     [2]int64 // [from, to) in the replay's unit; equal for none
	cancelled bool
}

// replayReads runs steps over a fresh table for one file, their offsets and
// hints counted in unit bytes, the cap in capBlocks read-ahead blocks, and
// checks each answer.
func replayReads(t *testing.T, name string, unit, capBlocks int64, steps []windowStep) {
	t.Helper()
	var rt readTable
	f := fileIn(0, 0)
	for _, s := range steps {
		got := rt.touch(f, s.off*unit, s.n*unit, capBlocks*readaheadBlock, entity.ShareID{})
		want := entity.Extent{Offset: s.ahead[0] * unit, Length: (s.ahead[1] - s.ahead[0]) * unit}
		if s.ahead[0] == s.ahead[1] {
			want = entity.Extent{}
		}
		st := rt.shards[0].m[f].Value.(*readState)
		if got.ahead != want || got.cancel != s.cancelled || st.window != s.window {
			t.Errorf("%s: read of units [%d, %d): ahead %+v, cancel %v, window %d; want ahead %+v, cancel %v, window %d",
				name, s.off, s.off+s.n, got.ahead, got.cancel, st.window, want, s.cancelled, s.window)
		}
	}
}

// The window opens at one block on the first read that continues the last,
// doubles on each further one up to its cap, and reads ahead to its end past
// the read, each block once; a read that does not continue resets it and
// cancels the hints it queued, and a read continuing that one opens it again.
// A random or strided replay never opens it, and has nothing to cancel.
func TestReadTableWindow(t *testing.T) {
	replayReads(t, "sequential", readaheadBlock, 8, []windowStep{
		{off: 0, n: 1},
		{off: 1, n: 1, window: 1, ahead: [2]int64{2, 3}},
		{off: 2, n: 1, window: 2, ahead: [2]int64{3, 5}},
		{off: 3, n: 1, window: 4, ahead: [2]int64{5, 8}},
		{off: 4, n: 1, window: 8}, // the scan's cap ends at block 8: nothing past it
		{off: 5, n: 1, window: 8}, // capped: the window stays at 8
		{off: 900, n: 1, cancelled: true},
		{off: 901, n: 1, window: 1, ahead: [2]int64{902, 903}},
	})
	replayReads(t, "random", readaheadBlock, 8, []windowStep{
		{off: 5, n: 1}, {off: 1, n: 1}, {off: 7, n: 1}, {off: 3, n: 1},
	})
	replayReads(t, "strided", readaheadBlock, 8, []windowStep{
		{off: 0, n: 1}, {off: 2, n: 1}, {off: 4, n: 1}, {off: 6, n: 1},
	})
	replayReads(t, "a scan past the cap", readaheadBlock, 3, []windowStep{
		{off: 0, n: 1},
		{off: 1, n: 1, window: 1, ahead: [2]int64{2, 3}}, // the cap's 3 blocks end the scan's hints
		{off: 2, n: 1, window: 2},
		{off: 3, n: 1, window: 3}, // the scan is 4 blocks, past the cap's 3: nothing more read ahead
	})
	replayReads(t, "a cap below one block", readaheadBlock, 0, []windowStep{
		{off: 0, n: 1}, {off: 1, n: 1}, {off: 2, n: 1},
	})
	const hugeCap = 1 << 20 // blocks: a share's cap far past the window's maximum
	replayReads(t, "a cap past the window's maximum", readaheadBlock, hugeCap, []windowStep{
		{off: 0, n: 1},
		{off: 1, n: 1, window: 1, ahead: [2]int64{2, 3}},
		{off: 2, n: 1, window: 2, ahead: [2]int64{3, 5}},
		{off: 3, n: 1, window: 4, ahead: [2]int64{5, 8}},
		{off: 4, n: 1, window: 8, ahead: [2]int64{8, 13}},
		{off: 5, n: 1, window: 16, ahead: [2]int64{13, 22}},
		{off: 6, n: 1, window: 32, ahead: [2]int64{22, 39}},
		{off: 7, n: 1, window: maxWindowBlocks, ahead: [2]int64{39, 8 + maxWindowBlocks}}, // 33 hints, the most a one-block read queues
		{off: 8, n: 1, window: maxWindowBlocks, ahead: [2]int64{8 + maxWindowBlocks, 9 + maxWindowBlocks}},
	})
	// RFC 8 section 7.4's example, read for read: 1 MiB reads at the default
	// cap of 8 blocks hint [2, 4), [4, 8) and [8, 20) MiB.
	const mib = 1 << 20
	replayReads(t, "RFC 8's example", mib, 8, []windowStep{
		{off: 0, n: 1},
		{off: 1, n: 1, window: 1, ahead: [2]int64{2, 4}},
		{off: 2, n: 1, window: 2, ahead: [2]int64{4, 8}},
		{off: 3, n: 1, window: 4, ahead: [2]int64{8, 20}},
		{off: 900, n: 1, cancelled: true},
		{off: 901, n: 1, window: 1, ahead: [2]int64{902, 904}},
	})
}

// A reset moves the file's generation on only while the hint asking it is
// of the current one, so a stale hint of an older window resets nothing; a
// file dropped from the table and read again never takes back a generation.
func TestReadTableResetAndWanted(t *testing.T) {
	var rt readTable
	f := fileIn(0, 0)
	rt.touch(f, 0, readaheadBlock, 8*readaheadBlock, entity.ShareID{})
	s := rt.touch(f, readaheadBlock, readaheadBlock, 8*readaheadBlock, entity.ShareID{})
	if !rt.wantedAny(f, s.gen) {
		t.Fatal("the hint of the open window is not wanted")
	}
	rt.reset(f, s.gen)
	if rt.wantedAny(f, s.gen) {
		t.Fatal("after a reset the old generation is still wanted")
	}
	fresh := rt.shards[0].m[f].Value.(*readState).gen
	rt.reset(f, s.gen)
	if !rt.wantedAny(f, fresh) {
		t.Error("a reset under the old generation moved the new one on, so it is not wanted")
	}
	if st := rt.shards[0].m[f].Value.(*readState); st.window != 0 || st.frontier != 0 {
		t.Errorf("after a reset: window %d, frontier %d; want 0, 0", st.window, st.frontier)
	}
	if again := rt.touch(f, 2*readaheadBlock, readaheadBlock, 8*readaheadBlock, entity.ShareID{}); !again.continues || again.ahead.Length == 0 {
		t.Errorf("a read continuing after a reset = %+v, want it to read ahead again", again)
	}
	g := fileIn(1, 0)
	rt.touch(g, 0, 1, 0, entity.ShareID{})
	old := rt.shards[1].m[g].Value.(*readState).gen
	delete(rt.shards[1].m, g)
	rt.shards[1].lru.Init()
	rt.touch(g, 0, 1, 0, entity.ShareID{})
	if rt.wantedAny(g, old) {
		t.Error("a file dropped and read again took back an old generation")
	}
}

// missingIn cuts what the journal holds out of the wanted extent, whatever
// the held extents' overlap with it and with each other.
func TestMissingIn(t *testing.T) {
	want := entity.Extent{Offset: 10, Length: 20} // [10, 30)
	ext := func(off, n int64) journal.Extent { return journal.Extent{Off: off, Len: n} }
	for _, c := range []struct {
		name string
		held []journal.Extent
		out  []journal.Extent
	}{
		{"nothing held", nil, []journal.Extent{ext(10, 20)}},
		{"all held", []journal.Extent{ext(0, 40)}, nil},
		{"before and after only", []journal.Extent{ext(0, 10), ext(30, 5)}, []journal.Extent{ext(10, 20)}},
		{"straddling the start", []journal.Extent{ext(5, 10)}, []journal.Extent{ext(15, 15)}},
		{"straddling the end", []journal.Extent{ext(25, 10)}, []journal.Extent{ext(10, 15)}},
		{"inside", []journal.Extent{ext(15, 5)}, []journal.Extent{ext(10, 5), ext(20, 10)}},
		{"overlapping each other", []journal.Extent{ext(12, 8), ext(14, 2), ext(22, 2)}, []journal.Extent{ext(10, 2), ext(20, 2), ext(24, 6)}},
	} {
		if got := missingIn(c.held, want); !slices.Equal(got, c.out) {
			t.Errorf("%s: missingIn(%v, [10, 30)) = %v, want %v", c.name, c.held, got, c.out)
		}
	}
}

// aheadBlocks cuts the bytes read ahead at the file's block multiples.
func TestAheadBlocks(t *testing.T) {
	const b = readaheadBlock
	x := func(off, n int64) entity.Extent { return entity.Extent{Offset: off, Length: n} }
	for _, c := range []struct {
		in  entity.Extent
		out []entity.Extent
	}{
		{x(0, 0), nil},
		{x(0, b), []entity.Extent{x(0, b)}},
		{x(b/2, b), []entity.Extent{x(b/2, b/2), x(b, b/2)}},
		{x(b-1, 2*b+2), []entity.Extent{x(b-1, 1), x(b, b), x(2*b, b), x(3*b, 1)}},
	} {
		if got := aheadBlocks(c.in); !slices.Equal(got, c.out) {
			t.Errorf("aheadBlocks(%+v) = %+v, want %+v", c.in, got, c.out)
		}
	}
}

// cancel discards a file's hints of the generation it names and older ones,
// and keeps a newer generation's and other files'.
func TestHintsCancelKeepsNewerGenerations(t *testing.T) {
	f, g := fileIn(0, 0), fileIn(0, 1)
	q := hints{q: []hint{{f: f, gen: 1}, {f: f, gen: 2}, {f: f, gen: 3}, {f: g, gen: 1}}}
	q.cancel(f, 2)
	want := []hint{{f: f, gen: 3}, {f: g, gen: 1}}
	if !slices.Equal(q.q, want) {
		t.Errorf("queue after cancel(f, 2) = %+v, want %+v", q.q, want)
	}
}

// Reads smaller than a block move the frontier in whole blocks: every hint
// ends on a block's edge, none past where the scan crosses the cap, and a
// read whose window reaches no new block plans none.
func TestReadTableFrontierMovesInBlocks(t *testing.T) {
	const b, half = readaheadBlock, readaheadBlock / 2
	var rt readTable
	f := fileIn(0, 0)
	for i, want := range [][2]int64{
		{}, {b, 2 * b}, {2 * b, 3 * b}, {3 * b, 6 * b}, {6 * b, 8 * b}, {}, {}, // the cap ends the scan's hints at 8 blocks
	} {
		s := rt.touch(f, int64(i)*half, half, 8*b, entity.ShareID{})
		if got := [2]int64{s.ahead.Offset, s.ahead.End()}; s.ahead.Length == 0 && want != ([2]int64{}) || s.ahead.Length > 0 && got != want {
			t.Errorf("read %d at %d: ahead %+v, want [%d, %d)", i, int64(i)*half, s.ahead, want[0], want[1])
		}
	}
}

// observe discards the queued hints of the file the table drops to make
// room, on the queue of the share that read it, and keeps other files'.
func TestObserveCancelsADroppedFilesHints(t *testing.T) {
	var a, b binding
	a.share.ID, b.share.ID = entity.ShareID{1}, entity.ShareID{2}
	a.settings.Store(&ShareSettings{})
	b.settings.Store(&ShareSettings{})
	e := &Engine{}
	e.shares.Store(&bindings{a.share.ID: &a, b.share.ID: &b})
	s := speculator{e: e}
	old, kept := fileIn(0, 0), fileIn(0, 1)
	for i := range readShardFiles {
		s.observe(&a, fileIn(0, i), 0, 1)
	}
	st := s.reads.shards[0].m[old].Value.(*readState)
	st.frontier = readaheadBlock // as a file read ahead
	gen := st.gen
	a.hints.q = []hint{{f: old, gen: gen}, {f: kept, gen: gen}}
	b.hints.q = []hint{{f: kept, gen: gen}}
	s.observe(&b, fileIn(0, readShardFiles), 0, 1) // another share's read drops the file
	if want := []hint{{f: kept, gen: gen}}; !slices.Equal(a.hints.q, want) || !slices.Equal(b.hints.q, want) {
		t.Errorf("queues after share %v's read dropped file %v: %v's %+v, %v's %+v; want each %+v", b.share.ID, old, a.share.ID, a.hints.q, b.share.ID, b.hints.q, want)
	}
}

// wantedAny is wanted for a hint reaching the end of the file space.
func (t *readTable) wantedAny(f entity.FileID, gen uint64) bool {
	return t.wanted(f, gen, math.MaxInt64)
}

// A hint whose bytes the file's reader has read past is no longer wanted.
func TestReadTableWantsNoHintTheReaderPassed(t *testing.T) {
	var rt readTable
	f := fileIn(0, 0)
	rt.touch(f, 0, readaheadBlock, 8*readaheadBlock, entity.ShareID{})
	s := rt.touch(f, readaheadBlock, readaheadBlock, 8*readaheadBlock, entity.ShareID{})
	if !rt.wanted(f, s.gen, 3*readaheadBlock) {
		t.Fatal("a hint past the reader's end is not wanted")
	}
	rt.touch(f, 2*readaheadBlock, readaheadBlock, 8*readaheadBlock, entity.ShareID{})
	if rt.wanted(f, s.gen, 3*readaheadBlock) {
		t.Error("a hint ending where the reader's last read ended is still wanted")
	}
}

// A share's cap past the window's maximum is still what ends a scan's
// read-ahead and its fills, never the maximum: a scan between the two is
// read ahead, and its bytes fill.
func TestAScanBetweenTheWindowsMaximumAndTheCapIsReadAhead(t *testing.T) {
	const capBlocks = 4 * maxWindowBlocks // a cap past the window's maximum
	var b binding
	b.share.ID = entity.ShareID{1}
	b.settings.Store(&ShareSettings{ReadaheadBlocks: capBlocks, ReadaheadBytes: capBlocks * readaheadBlock})
	s := speculator{e: &Engine{}}
	var sn seen
	for i := range int64(maxWindowBlocks + 1) {
		sn = s.observe(&b, fileIn(0, 0), i*readaheadBlock, readaheadBlock)
	}
	if sn.ahead.Length == 0 {
		t.Errorf("a read %d blocks into its scan reads nothing ahead, under a cap of %d", maxWindowBlocks+1, capBlocks)
	}
	r := reader{b: &b, scan: sn.scan}
	if why := r.declines(journalStats{Free: 1}); why != "" {
		t.Errorf("its fills are declined as %q, want them taken", why)
	}
}
