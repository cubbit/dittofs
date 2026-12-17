package index

import (
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// fid returns a test FileID.
func fid(n byte) core.FileID { return core.NewFileID([16]byte{15: n}) }

// sameShard returns a FileID other than id that falls in id's shard.
func sameShard(fs *files, id core.FileID) core.FileID {
	for n := 0; ; n++ {
		other := core.NewFileID([16]byte{0: byte(n), 1: byte(n >> 8), 15: 0xff})
		if other != id && fs.shard(other) == fs.shard(id) {
			return other
		}
	}
}

// TestShardsSpreadOnEveryByte: identifiers that differ in one byte only,
// wherever that byte is, must spread over the shards. A shard picked from a
// few bytes puts time-ordered identifiers, which share their leading bytes,
// behind one lock.
func TestShardsSpreadOnEveryByte(t *testing.T) {
	var fs files
	for pos := range 16 {
		seen := map[*fileShard]bool{}
		for n := range 256 {
			var b [16]byte
			b[pos] = byte(n)
			seen[fs.shard(core.NewFileID(b))] = true
		}
		if len(seen) < fileShards/2 {
			t.Fatalf("256 FileIDs differing only in byte %d reach %d of %d shards", pos, len(seen), fileShards)
		}
	}
}

// present reports whether the map holds an entry for id.
func present(fs *files, id core.FileID) bool {
	return fs.view(id, func(*file) {})
}

// TestTagOutlivesChangeVersion is the two lifetimes of a file entry. Once
// nothing is held, the change-version entry is dropped, but the tag stays
// while a segment still holds a record of the file, and only the segment's
// unlink drops the entry whole. Dropping the whole entry with its held set
// would let another share claim a file whose records are still on disk; never
// dropping it would keep a tag with nothing on disk to rebuild it from.
func TestTagOutlivesChangeVersion(t *testing.T) {
	var fs files
	id, seg := fid(1), core.SegmentID(3)
	_, err := fs.update(id, func(f *file) error {
		if err := f.recorded(seg, ext(0, 16), nums(1, 1), 7, id); err != nil {
			return err
		}
		f.held.fill(write(0, 8, rec(seg, 0), 5))
		f.write(write(8, 8, rec(seg, 64), 6))
		return nil
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	fs.view(id, func(f *file) {
		if v, ok := f.changeVersion(); !ok || v != ver(6) {
			t.Fatalf("change version = %v, %v, want %v, true", v, ok, ver(6))
		}
	})

	_, err = fs.update(id, func(f *file) error {
		f.held.markOffloaded(ext(0, 16), ver(0), ver(6))
		_, err := f.held.release(ext(0, 16), nil)
		return err
	})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if !fs.view(id, func(f *file) {
		if v, ok := f.changeVersion(); ok {
			t.Fatalf("change version = %v with nothing held, want no entry", v)
		}
		if tag, ok := f.owner(); !ok || tag != 7 {
			t.Fatalf("owner = %d, %v, want 7, true", tag, ok)
		}
	}) {
		t.Fatal("entry dropped while a segment holds a record of the file")
	}

	if _, err := fs.update(id, func(f *file) error { f.segmentGone(seg); return nil }); err != nil {
		t.Fatalf("segmentGone: %v", err)
	}
	if present(&fs, id) {
		t.Fatal("entry kept with nothing held and no record on disk")
	}
	if n := fs.len(); n != 0 {
		t.Fatalf("len() = %d, want 0", n)
	}
}

// TestHeldContentKeepsEntryWithoutSegments checks the other order: a file
// whose last segment is gone but which still holds content keeps its entry
// and change version. A drop keyed on segments alone would lose held content.
func TestHeldContentKeepsEntryWithoutSegments(t *testing.T) {
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error {
		_ = f.recorded(2, ext(0, 4), nums(1, 1), 1, id)
		f.write(write(0, 4, rec(2, 0), 9))
		f.segmentGone(2)
		return nil
	})
	if !fs.view(id, func(f *file) {
		if _, ok := f.held.lookup(0); !ok {
			t.Fatal("held content lost")
		}
		if v, ok := f.changeVersion(); !ok || v != ver(9) {
			t.Fatalf("change version = %v, %v, want %v, true", v, ok, ver(9))
		}
	}) {
		t.Fatal("entry dropped while it holds content")
	}
}

// TestRetainedKeepsEntryWithoutHeldOrSegments: a file whose held set is empty
// and whose segments are all gone still keeps its entry while it retains
// content, and loses it once the last retained piece is dropped. Dropping the
// entry with retained content in it would lose the superseded versions an
// offload still has to offer.
func TestRetainedKeepsEntryWithoutHeldOrSegments(t *testing.T) {
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error {
		f.write(write(0, 8, rec(1, 0), 1))
		f.writeRetain(write(0, 8, rec(2, 0), 2))
		f.held.cut(ext(0, 8))
		return nil
	})
	if !fs.view(id, func(f *file) {
		if f.retained.len() != 1 {
			t.Fatalf("retained %d pieces, want 1", f.retained.len())
		}
	}) {
		t.Fatal("entry dropped while it retains content")
	}
	_, _ = fs.update(id, func(f *file) error {
		f.retained.drop(whole, bySuperseder(ver(2)), nil)
		return nil
	})
	if present(&fs, id) {
		t.Fatal("entry kept with nothing held, retained or on disk")
	}
}

// TestSegmentNotedTwiceIsGoneOnce: every record appended notes its segment,
// so one segment is noted many times for a file. If each note were kept, one
// unlink would remove one of them and the entry, tag and all, would outlive
// its last record for good.
func TestSegmentNotedTwiceIsGoneOnce(t *testing.T) {
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error {
		_ = f.recorded(4, ext(0, 4), nums(1, 1), 1, id)
		return f.recorded(4, ext(0, 4), nums(1, 1), 1, id)
	})
	_, _ = fs.update(id, func(f *file) error { f.segmentGone(4); return nil })
	if present(&fs, id) {
		t.Fatal("entry kept after the only segment holding its records was unlinked")
	}
}

// TestWriteNeverLowersChangeVersion: the change version is the highest
// version of any change, so an older write held after a newer one keeps it.
// Assigning instead of raising would let a stale fill through.
func TestWriteNeverLowersChangeVersion(t *testing.T) {
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error {
		f.write(write(0, 4, rec(1, 0), 6))
		f.write(write(8, 4, rec(1, 64), 5))
		return nil
	})
	fs.view(id, func(f *file) {
		if v, _ := f.changeVersion(); v != ver(6) {
			t.Fatalf("change version = %v, want %v", v, ver(6))
		}
	})
}

// TestRecordedReportsOtherTagAndKeepsTheRecord: a record is noted after its
// I/O, so one noted through a tag that does not own the file is already on
// disk. It is reported, and its segment still counts: one
// left unnoted would let the owner's last segment end the tag while that
// record remains, and a later claim by a third tag would succeed.
func TestRecordedReportsOtherTagAndKeepsTheRecord(t *testing.T) {
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error { return f.recorded(1, ext(0, 4), nums(1, 1), 4, id) })
	_, err := fs.update(id, func(f *file) error { return f.recorded(2, ext(0, 4), nums(1, 1), 5, id) })
	if !errors.Is(err, core.ErrOtherShare) {
		t.Fatalf("recorded through another tag = %v, want ErrOtherShare", err)
	}
	_, _ = fs.update(id, func(f *file) error { f.segmentGone(1); return nil })
	if !present(&fs, id) {
		t.Fatal("entry dropped while segment 2 holds a record of the file")
	}
}

// TestFileOfTwoTagsRefusesBoth: a file with records under two tags refuses
// every call through either, naming the other, as recovery from those
// records does. Going on serving the first owner would let the running
// journal and the recovered one disagree.
func TestFileOfTwoTagsRefusesBoth(t *testing.T) {
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error { return f.recorded(1, ext(0, 4), nums(1, 1), 4, id) })
	_, _ = fs.update(id, func(f *file) error { return f.recorded(2, ext(0, 4), nums(1, 1), 5, id) })
	for _, c := range []struct{ tag, other core.ShareTag }{{4, 5}, {5, 4}} {
		fs.view(id, func(f *file) {
			var refusal *core.OtherShareError
			if err := f.check(c.tag, id); !errors.As(err, &refusal) || refusal.Owner != c.other {
				t.Fatalf("check through tag %d = %v, want refused naming %d", c.tag, err, c.other)
			}
		})
		_, err := fs.update(id, func(f *file) error { return f.claim(c.tag, id) })
		if !errors.Is(err, core.ErrOtherShare) {
			t.Fatalf("claim through tag %d = %v, want ErrOtherShare", c.tag, err)
		}
	}
}

// TestPanicLeavesFileUsable: a panic inside an update, recovered by its
// caller, must still release the file's lock, or every later call on the
// file waits forever.
func TestPanicLeavesFileUsable(t *testing.T) {
	var fs files
	id := fid(1)
	func() {
		defer func() { _ = recover() }()
		_, _ = fs.update(id, func(f *file) error { f.write(write(0, 4, rec(1, 0), 1)); panic("fn") })
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fs.view(id, func(*file) {})
		_, _ = fs.update(id, func(*file) error { return nil })
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a panic in an update left the file locked")
	}
}

// TestReadClaimsNothing: a read appends nothing and claims nothing, so a view
// of an unknown file must not create an entry, and an update that leaves
// nothing behind, a refused one included, must not leave one either.
func TestReadClaimsNothing(t *testing.T) {
	var fs files
	id := fid(1)
	if fs.view(id, func(*file) { t.Fatal("view ran on a file with no entry") }) {
		t.Fatal("view reported an entry for an unknown file")
	}
	refused := errors.New("refused")
	if _, err := fs.update(id, func(*file) error { return refused }); err != refused {
		t.Fatalf("update = %v, want %v", err, refused)
	}
	if present(&fs, id) || fs.len() != 0 {
		t.Fatal("an update that left nothing kept an entry")
	}
}

// TestClaimRefusesOtherTag: a file's tag is checked per file, and a call
// through another share's tag is refused naming both, leaving the owner in
// place. A claim that overwrote the tag would hand one share's file to another.
func TestClaimRefusesOtherTag(t *testing.T) {
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error {
		return f.recorded(1, ext(0, 1), nums(1, 1), 4, id)
	})
	_, err := fs.update(id, func(f *file) error { return f.claim(5, id) })
	var other *core.OtherShareError
	if !errors.As(err, &other) || !errors.Is(err, core.ErrOtherShare) {
		t.Fatalf("claim by another tag = %v, want an OtherShareError", err)
	}
	if other.File != id || other.Tag != 5 || other.Owner != 4 {
		t.Fatalf("refusal = %+v, want file %v, tag 5, owner 4", other, id)
	}
	if _, err := fs.update(id, func(f *file) error { return f.claim(4, id) }); err != nil {
		t.Fatalf("claim by the owner = %v, want nil", err)
	}
	fs.view(id, func(f *file) {
		if tag, ok := f.owner(); !ok || tag != 4 {
			t.Fatalf("owner = %d, %v, want 4, true", tag, ok)
		}
	})
}

// TestReadOtherFileWhileWriting: while one file's update is stopped inside
// its lock, a read of another file must complete, and so must a write to it.
// A store-wide index lock blocks both. Both files fall in one shard, so a
// shard lock held across fn would block them too.
func TestReadOtherFileWhileWriting(t *testing.T) {
	var fs files
	a := fid(1)
	b := sameShard(&fs, a)
	_, _ = fs.update(a, func(f *file) error { f.write(write(0, 4, rec(1, 0), 1)); return nil })

	inside, release := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = fs.update(b, func(f *file) error {
			f.write(write(0, 4, rec(1, 64), 2))
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	defer close(release)

	done := make(chan struct{})
	go func() {
		defer close(done)
		fs.view(a, func(f *file) { f.held.lookup(0) })
		_, _ = fs.update(a, func(f *file) error { f.write(write(4, 4, rec(1, 128), 3)); return nil })
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a read and a write of one file waited on a write to another")
	}
}

// TestWaiterHoldsNoShardLock: a writer waiting for a file's lock must not hold
// the shard's lock, because the holder's drop takes that lock and deadlocks.
func TestWaiterHoldsNoShardLock(t *testing.T) {
	var fs files
	id := fid(1)
	inside, release := make(chan struct{}), make(chan struct{})
	go func() { _, _ = fs.update(id, func(*file) error { close(inside); <-release; return nil }) }()
	<-inside
	waiting := make(chan struct{}, 1)
	fs.SetBeforeFileLock(func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	})
	waiter := make(chan struct{})
	go func() { defer close(waiter); _, _ = fs.update(id, func(*file) error { return nil }) }()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never reached the file's lock")
	}
	close(release)
	select {
	case <-waiter:
	case <-time.After(5 * time.Second):
		t.Fatal("a writer waiting for a file's lock held its shard lock across the holder's drop")
	}
}

// TestSameFileReadSeesWholeWrite is the consistent view: a writer replaces
// every piece of the file inside one update, and a reader copying the pieces
// out must see them all at one version. Locking per piece, or copying outside
// the lock, lets a reader see a mix.
func TestSameFileReadSeesWholeWrite(t *testing.T) {
	var fs files
	id := fid(1)
	const pieces, rounds = 4, 2000
	writeAll := func(v uint64) {
		_, _ = fs.update(id, func(f *file) error {
			for i := range int64(pieces) {
				f.write(write(i*8, 4, rec(1, uint32(v*64+uint64(i)*8)), v))
			}
			return nil
		})
	}
	writeAll(1)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf []Piece
			for {
				select {
				case <-stop:
					return
				default:
				}
				fs.view(id, func(f *file) { buf = f.held.pieces(buf[:0]) })
				if len(buf) != pieces {
					errs <- fmt.Errorf("read %d pieces, want %d", len(buf), pieces)
					return
				}
				for _, p := range buf {
					if p.Version != buf[0].Version {
						errs <- fmt.Errorf("one read saw versions %v and %v", buf[0].Version, p.Version)
						return
					}
				}
			}
		}()
	}
	for v := uint64(2); v <= rounds; v++ {
		writeAll(v)
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestConcurrentFiles runs readers and writers on one file every writer
// shares and on one that comes and goes: each writer holds and releases its
// own byte of the churn file, whose entry is dropped whenever all of them
// happen to be released and created again by the next write. So writers
// regularly find an entry another has just dropped, and each checks, after
// its write, that the write is there. A write landing in a dropped entry is
// lost; that check and the final state catch it.
func TestConcurrentFiles(t *testing.T) {
	var fs files
	shared, churn := fid(1), fid(2)
	const workers, rounds = 8, 300
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(2)
		go func() { // writer
			defer wg.Done()
			off := int64(w)
			for r := range rounds {
				seg := core.SegmentID(w*rounds + r + 1)
				_, _ = fs.update(churn, func(f *file) error {
					_ = f.recorded(seg, ext(off, 1), nums(1, uint64(seg)), 1, churn)
					f.held.fill(write(off, 1, rec(seg, 0), 1))
					return nil
				})
				held := false
				fs.view(churn, func(f *file) { _, held = f.held.lookup(off) })
				if !held {
					errs <- fmt.Errorf("writer %d: its write at %d is not held: it landed in a dropped entry", w, off)
					return
				}
				_, _ = fs.update(churn, func(f *file) error {
					_, err := f.held.release(ext(off, 1), nil)
					f.segmentGone(seg)
					return err
				})
				_, _ = fs.update(shared, func(f *file) error {
					f.write(write(int64(w*rounds+r)*4, 4, rec(seg, 0), uint64(r+1)))
					return nil
				})
			}
		}()
		go func() { // reader of both files
			defer wg.Done()
			var buf []Placed
			var gaps []core.Extent
			for range rounds {
				fs.view(shared, func(f *file) { buf, gaps = f.held.span(ext(0, 1<<20), buf[:0], gaps[:0]) })
				fs.view(churn, func(f *file) { f.held.lookup(0) })
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if present(&fs, churn) {
		t.Fatal("churn file kept an entry with nothing held and no record on disk")
	}
	fs.view(shared, func(f *file) {
		if n := f.held.len(); n != workers*rounds {
			t.Fatalf("shared file holds %d pieces, want %d: a write was lost", n, workers*rounds)
		}
	})
	if n := fs.len(); n != 1 {
		t.Fatalf("len() = %d, want 1", n)
	}
}

// TestViewAllocatesNothing: a read of an existing file goes through view on
// every request, so its closure must not escape to the heap.
func TestViewAllocatesNothing(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are not meaningful under -race")
	}
	var fs files
	id := fid(1)
	_, _ = fs.update(id, func(f *file) error { f.write(write(0, 4, rec(1, 0), 1)); return nil })
	var got Placed
	allocs := testing.AllocsPerRun(1000, func() {
		fs.view(id, func(f *file) { got, _ = f.held.lookup(2) })
	})
	if allocs != 0 {
		t.Fatalf("view allocated %v times per call, want 0", allocs)
	}
	_ = got
}

// listSet returns the files list yields for tag, as a set.
func listSet(fs *files, tag core.ShareTag) map[core.FileID]bool {
	out := map[core.FileID]bool{}
	for _, id := range fs.list(tag) {
		out[id] = true
	}
	return out
}

// releaseAll drops every piece id holds, offloaded first as release requires.
func releaseAll(t *testing.T, fs *files, id core.FileID) {
	t.Helper()
	if _, err := fs.update(id, func(f *file) error {
		f.held.markOffloaded(ext(0, 1<<20), ver(0), ver(1<<20))
		_, err := f.held.release(ext(0, 1<<20), nil)
		return err
	}); err != nil {
		t.Fatalf("release: %v", err)
	}
}

// TestListByTag: a file is listed under its owner's tag while it holds a piece,
// an unsettled removal marker or a synced loss marker, and under no other tag;
// a file whose pieces were all released, one holding only a segment record or
// only retained content, and one whose tag was cleared are not listed.
func TestListByTag(t *testing.T) {
	ix := New(1 << 20)
	const other = testTag + 1
	held, marker, loss, released, segOnly, retained, rival := fid(1), fid(2), fid(3), fid(4), fid(5), fid(6), fid(7)

	if _, err := ix.WriteRetain(testTag, held, write(0, 8, rec(1, 0), 1), 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.ApplyRemoval(testTag, marker, core.ChangeDeallocate, ext(0, 8), ver(2), 2, rec(1, 64), nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.WriteRetain(testTag, loss, write(0, 8, rec(1, 128), 3), 3); err != nil {
		t.Fatal(err)
	}
	releaseAll(t, &ix.fs, loss)
	if _, _, err := ix.Lose(loss, ext(0, 8), ver(4)); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.WriteRetain(testTag, released, write(0, 8, rec(1, 192), 5), 5); err != nil {
		t.Fatal(err)
	}
	releaseAll(t, &ix.fs, released)
	if _, err := ix.fs.update(segOnly, func(f *file) error {
		return f.recorded(1, ext(0, 8), nums(6, 6), testTag, segOnly)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.WriteRetain(testTag, retained, write(0, 8, rec(1, 256), 7), 7); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.WriteRetain(testTag, retained, write(0, 8, rec(1, 320), 8), 8); err != nil {
		t.Fatal(err)
	}
	releaseAll(t, &ix.fs, retained)
	if len(ix.Retained(retained)) == 0 {
		t.Fatal("setup: the retained-only file retains nothing")
	}
	if _, err := ix.WriteRetain(testTag, rival, write(0, 8, rec(1, 384), 9), 9); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.fs.update(rival, func(f *file) error { f.rivalled, f.rival = true, other; return nil }); err != nil {
		t.Fatal(err)
	}

	want := map[core.FileID]bool{held: true, marker: true, loss: true, rival: true}
	if got := listSet(&ix.fs, testTag); !maps.Equal(got, want) {
		t.Fatalf("list(%d) = %v, want %v", testTag, got, want)
	}
	if got := ix.Files(other); len(got) != 0 {
		t.Fatalf("list(%d) = %v, want none: the files are tag %d's", other, got, testTag)
	}
	if err := ix.ClearTag(held); err != nil {
		t.Fatal(err)
	}
	if got := listSet(&ix.fs, testTag); got[held] {
		t.Fatalf("list(%d) still names the file whose tag was cleared", testTag)
	}
}

// TestSettleForLeavesOtherShareAlone: a settle made for a share that does not
// own the file, or for either side of a rivalled file, changes nothing, and
// the owner's settle drops the marker.
func TestSettleForLeavesOtherShareAlone(t *testing.T) {
	ix := New(1 << 20)
	const other = testTag + 1
	id := fid(1)
	if _, _, err := ix.ApplyRemoval(testTag, id, core.ChangeDeallocate, ext(0, 8), ver(2), 2, rec(1, 0), nil, 0); err != nil {
		t.Fatal(err)
	}
	ix.SettleFor(other, id, ver(9))
	if n := markerCount(&ix.fs, id); n != 1 {
		t.Fatalf("markers = %d after another share's settle, want 1", n)
	}
	if _, err := ix.fs.update(id, func(f *file) error { f.rivalled, f.rival = true, other; return nil }); err != nil {
		t.Fatal(err)
	}
	ix.SettleFor(testTag, id, ver(9))
	ix.SettleFor(other, id, ver(9))
	if n := markerCount(&ix.fs, id); n != 1 {
		t.Fatalf("markers = %d after a settle of a rivalled file, want 1", n)
	}
	if _, err := ix.fs.update(id, func(f *file) error { f.rivalled, f.rival = false, 0; return nil }); err != nil {
		t.Fatal(err)
	}
	ix.SettleFor(testTag, id, ver(9))
	if n := markerCount(&ix.fs, id); n != 0 {
		t.Fatalf("markers = %d after the owner's settle, want 0", n)
	}
}

// TestListConcurrent: list runs against writers and settlers of the same
// files under the race detector, and afterwards names exactly the files that
// hold something.
func TestListConcurrent(t *testing.T) {
	ix := New(1 << 20)
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				id := fid(byte(w*50+i) + 1)
				if _, _, err := ix.ApplyRemoval(testTag, id, core.ChangeDeallocate, ext(0, 8), ver(2), 2, rec(1, 0), nil, 0); err != nil {
					t.Error(err)
					return
				}
				if i%2 == 0 {
					ix.SettleFor(testTag, id, ver(2))
				}
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = ix.Files(testTag)
			}
		}()
	}
	wg.Wait()
	if got := len(ix.Files(testTag)); got != 100 {
		t.Fatalf("list = %d files, want the 100 whose marker was not settled", got)
	}
}
