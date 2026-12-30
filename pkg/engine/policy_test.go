package engine

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

const (
	testTarget  = 4 << 20 // a block target, in bytes
	testWorkers = 8       // the pass bound, in block targets
	testMaxAge  = time.Minute
)

// testNow is the clock reading every offloadDue test decides at.
var testNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// view is one share's view holding files.
func view(files ...dirtyFile) shareView {
	return shareView{Share: entity.NewShareID(), MaxAge: testMaxAge, Target: testTarget, Files: files}
}

// dueIDs is every file the passes name, in pass order.
func dueIDs(passes []offloadPass) []entity.FileID {
	var ids []entity.FileID
	for _, p := range passes {
		for _, f := range p.Files {
			ids = append(ids, f.ID)
		}
	}
	return ids
}

// Each trigger alone makes a file due, and each near miss does not: a file
// one byte short of the target, one a second short of the maximum age, and
// one a client asked to make durable: offloadDue has no input for that, so
// the row is a fresh small file, due by nothing.
// Pressure makes every dirty file due.
func TestOffloadDueTriggers(t *testing.T) {
	fresh := testNow.Add(-time.Second) // well inside the maximum age

	for _, c := range []struct {
		name     string
		pressure bool
		file     dirtyFile
		due      bool
	}{
		{name: "dirty bytes at the block target", file: dirtyFile{Dirty: testTarget, Oldest: fresh}, due: true},
		{name: "oldest write at the maximum age", file: dirtyFile{Dirty: 1, Oldest: testNow.Add(-testMaxAge)}, due: true},
		{name: "pressure", pressure: true, file: dirtyFile{Dirty: 1, Oldest: fresh}, due: true},
		{name: "zero oldest write, as after a rebuild", file: dirtyFile{Oldest: time.Time{}}, due: true},
		{name: "one byte short of the target", file: dirtyFile{Dirty: testTarget - 1, Oldest: fresh}},
		{name: "one second short of the maximum age", file: dirtyFile{Dirty: 1, Oldest: testNow.Add(-testMaxAge + time.Second)}},
		{name: "a fresh small file, as a durability request leaves it", file: dirtyFile{Dirty: 1, Oldest: fresh}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.file.ID = entity.NewFileID()
			passes := offloadDue(testNow, journalStats{Workers: testWorkers, Pressure: c.pressure}, []shareView{view(c.file)})
			if got := len(dueIDs(passes)) == 1; got != c.due {
				t.Errorf("offloadDue: file due = %v, want %v (passes %+v)", got, c.due, passes)
			}
		})
	}
}

// Under pressure every dirty file is due, whatever its bytes and age.
func TestOffloadDueUnderPressureTakesEveryFile(t *testing.T) {
	var files []dirtyFile
	for i := range 10 {
		files = append(files, dirtyFile{ID: entity.NewFileID(), Dirty: int64(i + 1), Oldest: testNow.Add(-time.Duration(i) * time.Second)})
	}

	got := dueIDs(offloadDue(testNow, journalStats{Workers: testWorkers, Pressure: true}, []shareView{view(files...)}))
	var want []entity.FileID
	for _, f := range slices.Backward(files) { // oldest first
		want = append(want, f.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("offloadDue under pressure: due %v, want every file, oldest first, %v", got, want)
	}
}

// A thousand small due files are gathered into passes, each offering at most
// Workers block targets of dirty bytes through its limit and filled to
// exactly that, and every file is in exactly one pass, oldest first.
func TestOffloadDueGathersSmallFilesWithinTheBound(t *testing.T) {
	const (
		files = 1024
		size  = 256 << 10 // a small file's dirty bytes: a whole fraction of the bound
	)
	stale := testNow.Add(-2 * testMaxAge)

	// Handed newest first, so the passes' order is offloadDue's own.
	var in []dirtyFile
	for i := range files {
		in = append(in, dirtyFile{ID: entity.NewFileID(), Dirty: size, Oldest: stale.Add(time.Duration(files-i) * time.Millisecond)})
	}
	sv := view(in...)
	bound := int64(testWorkers) * testTarget

	passes := offloadDue(testNow, journalStats{Workers: testWorkers}, []shareView{sv})

	// Each pass holds as many whole files as fit in the bound: the fewest
	// passes greedy packing in age order makes.
	perPass := int(bound / size)
	if want := (files + perPass - 1) / perPass; len(passes) != want {
		t.Errorf("offloadDue: %d passes, want %d (%d files of %d bytes, %d per pass)", len(passes), want, files, size, perPass)
	}

	for i, p := range passes {
		if p.Share != sv.Share {
			t.Errorf("pass %d: share %v, want %v", i, p.Share, sv.Share)
		}
		if p.Limit != bound || p.Widen != testTarget {
			t.Errorf("pass %d: limit %d, widen %d; want %d, %d", i, p.Limit, p.Widen, bound, testTarget)
		}
		if n := int64(len(p.Files)) * size; n > bound {
			t.Errorf("pass %d: %d dirty bytes, above the bound %d", i, n, bound)
		}
	}

	var want []entity.FileID
	for _, f := range slices.Backward(in) {
		want = append(want, f.ID)
	}
	if got := dueIDs(passes); !slices.Equal(got, want) {
		t.Errorf("offloadDue: the %d files in passes are not the %d due, oldest first", len(got), len(want))
	}
}

// A file whose last pass failed is alone in its pass from its first failure,
// beside healthy files gathered into one, so its failing block never carries
// their bytes; two failing files have a pass each.
func TestOffloadDuePutsAFailingFileAlone(t *testing.T) {
	stale := testNow.Add(-2 * testMaxAge)

	failing := dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: stale.Add(time.Second), Failures: 1}
	older := dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: stale}
	healthy := dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: stale.Add(2 * time.Second)}
	alsoFailing := dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: stale.Add(3 * time.Second), Failures: 1}

	sv := view(alsoFailing, healthy, failing, older)
	passes := offloadDue(testNow, journalStats{Workers: testWorkers}, []shareView{sv})

	var got []string
	for _, p := range passes {
		got = append(got, fmt.Sprint(p.Files))
	}
	for i, p := range passes {
		if p.Share != sv.Share || p.Limit != testWorkers*testTarget || p.Widen != testTarget {
			t.Errorf("pass %d: share %v, limit %d, widen %d; want %v, %d, %d", i, p.Share, p.Limit, p.Widen, sv.Share, testWorkers*testTarget, testTarget)
		}
	}
	gathered := fmt.Sprint([]passFile{{ID: older.ID, Oldest: older.Oldest}, {ID: healthy.ID, Oldest: healthy.Oldest}})
	alone := fmt.Sprint([]passFile{{ID: failing.ID, Oldest: failing.Oldest}})
	alsoAlone := fmt.Sprint([]passFile{{ID: alsoFailing.ID, Oldest: alsoFailing.Oldest}})
	if want := []string{gathered, alone, alsoAlone}; !slices.Equal(got, want) {
		t.Errorf("offloadDue: passes %v, want the healthy files together %v and each file failing once alone, %v and %v", got, gathered, alone, alsoAlone)
	}
}

// A large file due is offered in a pass bounded by the limit; it is not
// gathered into the pass of an older small file, which it would take past
// the bound.
func TestOffloadDueBoundsALargeFile(t *testing.T) {
	bound := int64(testWorkers) * testTarget
	large := dirtyFile{ID: entity.NewFileID(), Dirty: 3 * bound, Oldest: testNow}
	small := dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: testNow.Add(-2 * testMaxAge)}

	passes := offloadDue(testNow, journalStats{Workers: testWorkers}, []shareView{view(large, small)})
	if len(passes) != 2 {
		t.Fatalf("offloadDue: %d passes, want 2: %+v", len(passes), passes)
	}
	for i, want := range []dirtyFile{small, large} {
		p := passes[i]
		if len(p.Files) != 1 || p.Files[0].ID != want.ID || p.Limit != bound {
			t.Errorf("pass %d: files %v, limit %d; want only %v, limit %d", i, p.Files, p.Limit, want.ID, bound)
		}
	}
}

// Files of unknown size, as every file after a restart, are packed as a block
// target each, so they spread over passes of Workers files rather than all
// landing in one.
func TestOffloadDuePacksUnknownSizesAsATarget(t *testing.T) {
	const files = 3 * testWorkers
	var in []dirtyFile
	for range files {
		in = append(in, dirtyFile{ID: entity.NewFileID()})
	}

	passes := offloadDue(testNow, journalStats{Workers: testWorkers}, []shareView{view(in...)})
	if len(passes) != files/testWorkers {
		t.Fatalf("offloadDue: %d passes for %d files of unknown size, want %d", len(passes), files, files/testWorkers)
	}
	for i, p := range passes {
		if len(p.Files) != testWorkers {
			t.Errorf("pass %d: %d files, want %d", i, len(p.Files), testWorkers)
		}
	}
}

// Each share's files go into passes of their own, named for the share and
// bounded by its own block target.
func TestOffloadDueKeepsSharesApart(t *testing.T) {
	a := view(dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: testNow.Add(-2 * testMaxAge)})
	b := view(dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: testNow.Add(-2 * testMaxAge)})
	b.Target = 2 * testTarget

	passes := offloadDue(testNow, journalStats{Workers: testWorkers}, []shareView{a, b})
	if len(passes) != 2 {
		t.Fatalf("offloadDue: %d passes over two shares, want 2: %+v", len(passes), passes)
	}
	for i, sv := range []shareView{a, b} {
		p := passes[i]
		if p.Share != sv.Share || len(p.Files) != 1 || p.Files[0].ID != sv.Files[0].ID {
			t.Errorf("pass %d: share %v files %v, want share %v file %v", i, p.Share, p.Files, sv.Share, sv.Files[0].ID)
		}
		if want := int64(testWorkers) * sv.Target; p.Limit != want || p.Widen != sv.Target {
			t.Errorf("pass %d: limit %d, widen %d; want %d, %d", i, p.Limit, p.Widen, want, sv.Target)
		}
	}
}

// A pass bound of zero workers is taken as one, never as no bound or a pass
// per file: two small due files share one pass of one block target.
func TestOffloadDueFloorsWorkersAtOne(t *testing.T) {
	stale := testNow.Add(-2 * testMaxAge)
	sv := view(dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: stale}, dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: stale})

	passes := offloadDue(testNow, journalStats{}, []shareView{sv})
	if len(passes) != 1 || len(passes[0].Files) != 2 || passes[0].Limit != testTarget {
		t.Errorf("offloadDue with zero workers: %+v, want one pass of both files, limit %d", passes, testTarget)
	}
}

// Files of the same oldest write are ordered by ID, whatever order the view
// hands them in, so a pass's files do not depend on the view's order.
func TestOffloadDueBreaksAgeTiesOnID(t *testing.T) {
	stale := testNow.Add(-2 * testMaxAge)
	var in []dirtyFile
	var want []entity.FileID
	for range 16 {
		f := dirtyFile{ID: entity.NewFileID(), Dirty: 1, Oldest: stale}
		in = append(in, f)
		want = append(want, f.ID)
	}
	slices.SortFunc(want, func(a, b entity.FileID) int { return bytes.Compare(a[:], b[:]) })

	if got := dueIDs(offloadDue(testNow, journalStats{Workers: testWorkers}, []shareView{view(in...)})); !slices.Equal(got, want) {
		t.Errorf("offloadDue: files of one age in order %v, want by ID %v", got, want)
	}
}

// fill fills unless the journal's free capacity is below the low-water mark
// or the read's scan is longer than the read-ahead cap, at and either side of
// each edge, the low-water mark checked first.
func TestFillDeclinesBelowTheLowWaterMarkAndPastTheWindow(t *testing.T) {
	const mark, window = 0.25, 64 << 20
	for _, c := range []struct {
		name   string
		free   float64
		scan   int64
		fills  bool
		reason string
	}{
		{"above the mark, no scan", mark + 0.01, 0, true, ""},
		{"at the mark", mark, 0, true, ""},
		{"below the mark", mark - 0.01, 0, false, declinedLowWater},
		{"a scan one byte short of the window", 1, window - 1, true, ""},
		{"a scan as long as the window", 1, window, true, ""},
		{"a scan one byte past the window", 1, window + 1, false, declinedScan},
		{"below the mark in a scan past the window", mark - 0.01, window + 1, false, declinedLowWater},
	} {
		fills, reason := fill(readInfo{Scan: c.scan, Window: window}, journalStats{Free: c.free, FillLowWater: mark})
		if fills != c.fills || reason != c.reason {
			t.Errorf("%s: fill = %v, %q; want %v, %q", c.name, fills, reason, c.fills, c.reason)
		}
	}
}

func TestTheWindowCapIsTheSmallerOfItsTwoCaps(t *testing.T) {
	const block = 4 << 20
	for _, c := range []struct {
		name   string
		blocks int
		bytes  int64
		want   int64
	}{
		{"the block cap smaller", 2, 3 * block, 2 * block},
		{"the caps equal", 3, 3 * block, 3 * block},
		{"the byte cap smaller", 4, 3 * block, 3 * block},
		{"a block cap whose bytes overflow", math.MaxInt, 3 * block, 3 * block},
	} {
		if got := windowCap(c.blocks, c.bytes, block); got != c.want {
			t.Errorf("%s: windowCap(%d, %d, %d) = %d; want %d", c.name, c.blocks, c.bytes, block, got, c.want)
		}
	}
}

// A write dropped while a batch still holds it does not age its file: the
// oldest one is the next that was not dropped, or now when none is left. An
// older truncate is no write.
func TestTheOldestWriteIsNotADroppedOne(t *testing.T) {
	first, second := testNow.Add(-2*time.Minute), testNow.Add(-time.Second)

	fe := &fileEntry{}
	fe.insert(pendingOp{
		version: journal.Version{Counter: 1},
		kind:    opTruncate,
		at:      testNow.Add(-time.Hour),
	})
	fe.insert(pendingOp{
		version: journal.Version{Counter: 2},
		kind:    opWrite,
		at:      first,
		claimed: true,
	})
	fe.insert(pendingOp{
		version: journal.Version{Counter: 3},
		kind:    opWrite,
		at:      second,
		claimed: true,
	})

	for i, want := range []time.Time{first, second, testNow} {
		if i > 0 {
			fe.dropWrite(i) // the truncate is at 0
		}

		if got := fe.oldestWrite(testNow); !got.Equal(want) {
			t.Errorf("%d dropped: the oldest write is at %v, want %v", i, got, want)
		}
	}
}
