package metadata

import (
	"context"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// checkFloor asserts RFC 6 §8.3's index over the fixture's share: every
// File has exactly one entry, at its stored Version and in its bucket; every
// unfolded delta has one at its version; a released file not yet pruned has
// one at the File's last Version, which its removal carries; and there is no
// other entry.
func (f *cfix) checkFloor() {
	f.t.Helper()
	if err := f.s.Check(context.Background()); err != nil {
		f.t.Error(err)
	}
}

// The floor is the highest Version any file or delta of the share stores,
// whichever bucket it is in; it follows a removal and a release.
func TestVersionFloor(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	floor := func() entity.JournalVersion {
		v, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	var files []entity.FileID
	for range 40 { // enough to reach most buckets
		files = append(files, f.file(0))
	}
	for i, file := range files {
		f.exist(file, write(uint64(i+1), 0, mib))
	}
	f.checkFloor()
	highest := func() (top entity.JournalVersion) {
		for _, file := range files {
			top = entity.MaxVersion(top, f.get(file).Version)
		}
		return top
	}
	if got, want := floor(), highest(); got.Less(want) {
		t.Errorf("floor %d below the highest Version %d", got.Counter(), want.Counter())
	}
	f.remove(files[3], truncate(100, 0))
	f.checkFloor()
	if got, want := floor(), f.get(files[3]).Version; got.Less(want) {
		t.Errorf("floor %d below a truncate's Version %d", got.Counter(), want.Counter())
	}
	f.unlinked(files[5])
	f.remove(files[5], release(101))
	f.checkFloor()
	f.resume(files[5])
	if err := f.s.Content().PruneRemovals(ctx, f.share, files[5], entity.VersionOf(200)); err != nil {
		t.Fatal(err)
	}
	f.checkFloor()
	if other, err := f.s.VersionFloor(ctx, []entity.ShareID{entity.NewShareID()}); err != nil || !other.IsZero() {
		t.Errorf("an empty share's floor %v %v", other, err)
	}
}

// The floor reads every bucket: with one file in each, the newest version
// is put in each bucket in turn, and the floor must follow it there.
func TestVersionFloorReadsEveryBucket(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	inBucket := map[uint64]entity.FileID{}
	for len(inBucket) < floorBuckets { // a file's bucket comes from its random ID
		id := f.file(0)
		if _, ok := inBucket[floorBucket(id)]; !ok {
			inBucket[floorBucket(id)] = id
		}
	}
	prev, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share})
	if err != nil {
		t.Fatal(err)
	}
	for b := range uint64(floorBuckets) {
		f.exist(inBucket[b], write(uint64(b)+1, 0, mib))
		want := f.get(inBucket[b]).Version // the store stamps the commit's own version
		if !prev.Less(want) {
			t.Fatalf("bucket %d: the file's Version %d is not above the floor before it, %d", b, want.Counter(), prev.Counter())
		}
		got, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share})
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("with the newest Version %d in bucket %d, the floor is %d, want it", want.Counter(), b, got.Counter())
		}
		prev = got
	}
}

// A share's version limit is only ever raised, and a raise for a share with
// no record changes nothing.
func TestVersionLimitsAreOnlyRaised(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	gone := entity.NewShareID()
	for _, c := range []struct{ raise, want uint64 }{{1 << 20, 1 << 20}, {1 << 10, 1 << 20}, {1 << 21, 1 << 21}} {
		if err := f.s.Lifecycle().RaiseVersionLimits(ctx, map[entity.ShareID]entity.JournalVersion{
			f.share: entity.VersionOf(c.raise),
			gone:    entity.VersionOf(1),
		}); err != nil {
			t.Fatal(err)
		}
		got, err := f.s.Lifecycle().VersionLimits(ctx, []entity.ShareID{f.share, gone})
		if err != nil {
			t.Fatal(err)
		}
		if got[f.share] != entity.VersionOf(c.want) {
			t.Errorf("after raising to %d: limit %d, want %d", c.raise, got[f.share].Counter(), entity.VersionOf(c.want).Counter())
		}
		if !got[gone].IsZero() {
			t.Errorf("a share with no record has limit %d, want zero", got[gone].Counter())
		}
	}
}

// A directory's fold replaces its deltas' version-index entries with the
// directory's own, leaving no stray entry behind.
func TestFoldDirectoryIndex(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	cp := f.s.ControlPlane()
	admin := entity.User{Principal: entity.Principal{Kind: entity.PrincipalUser, ID: entity.NewPrincipalID()}, Name: "admin"}
	if _, err := cp.PutUser(ctx, admin, 0, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.SetGrant(ctx, entity.ShareGrant{Share: f.share, Principal: admin.Principal, Access: entity.AccessAdmin}, 0); err != nil {
		t.Fatal(err)
	}
	id := entity.Identity{Principal: admin.Principal, Privileged: true}
	root, rf, err := f.s.Files().Root(ctx, id, f.share)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "c"} {
		if _, _, err := f.s.Namespace().Create(ctx, id, root, []byte(name), NewFile{Type: entity.Regular, Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
	}
	f.checkFloor()
	if _, _, err := f.s.Namespace().FoldDirectory(ctx, f.share, rf.ID); err != nil {
		t.Fatal(err)
	}
	f.checkFloor()
}

// seekBudget fails a View's attempt with a conflict once its function has
// sought more than limit times, as FoundationDB fails a read transaction that
// outlives its 5 s window with transaction_too_old: every retry of a read
// longer than the window fails the same way.
type seekBudget struct {
	kv.KV
	limit int
}

func (b *seekBudget) View(ctx context.Context, fn func(kv.Reader) error) error {
	return b.KV.View(ctx, func(r kv.Reader) error {
		return fn(&budgetReader{Reader: r, left: b.limit})
	})
}

type budgetReader struct {
	kv.Reader
	left int
}

func (r *budgetReader) Before(prefix, key []byte) (kv.KeyValue, bool, error) {
	if r.left == 0 {
		return kv.KeyValue{}, false, kv.ErrConflict
	}
	r.left--
	return r.Reader.Before(prefix, key)
}

// The floor of many shares is read within a read transaction's window
// however many shares there are: each share's buckets are read in a
// transaction of their own, so a read that would outlive the window with
// every share in one never runs.
func TestVersionFloorOfManySharesFitsOneReadWindow(t *testing.T) {
	// One share's buckets fit the budget, two shares' do not.
	b := &seekBudget{limit: floorBuckets + floorBuckets/2}
	f := newContentFix(t, func(db kv.KV) kv.KV { b.KV = db; return b })
	a := chunk(1)
	f.commit(f.file(mib), carry(a), ref(0, mib, a, 1, 1))
	empty := entity.NewShareID() // a share with no file still costs its buckets' seeks

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // backstop: a read that outlives its transaction retries until ctx ends
	defer cancel()

	one, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share})
	if err != nil || one.IsZero() {
		t.Fatalf("VersionFloor of one share = %v, %v, want a non-zero floor", one, err)
	}
	both, err := f.s.VersionFloor(ctx, []entity.ShareID{f.share, empty})
	if err != nil {
		t.Fatalf("VersionFloor of two shares = %v, want the floor: each share read in its own transaction", err)
	}
	if both != one {
		t.Errorf("VersionFloor of two shares = %v, want %v, the floor of the one holding a file", both, one)
	}

	// A share whose read fails fails the floor: one that skipped it could open
	// the journal below that share's versions.
	b.limit = floorBuckets - 1
	short, cancelShort := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancelShort()
	if got, err := f.s.VersionFloor(short, []entity.ShareID{f.share, empty}); err == nil {
		t.Errorf("VersionFloor with no share readable in one transaction = %v, nil, want the read's error", got)
	}
}
