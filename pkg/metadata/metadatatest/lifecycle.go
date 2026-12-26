package metadatatest

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

func wantLimits(t *testing.T, s *metadata.Store, want map[entity.ShareID]entity.JournalVersion) {
	t.Helper()
	shares := make([]entity.ShareID, 0, len(want))

	for id := range want {
		shares = append(shares, id)
	}

	got, err := s.Lifecycle().VersionLimits(ctx, shares)
	if err != nil {
		t.Fatalf("VersionLimits: %v", err)
	}

	for id, v := range want {
		if got[id] != v {
			t.Errorf("share %v: limit %d, want %d", id, got[id].Counter(), v.Counter())
		}
	}
}

// RFC 8 §2.7: every write of a share's version limit writes the larger of
// the value it reads and its own, so a raise to a lower value leaves the
// stored one. A share with no limit written reads zero.
func testRaiseVersionLimitsNeverLowers(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	a, b := share("a", "/a"), share("b", "/b")
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), a)))
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), b)))
	l := s.Lifecycle()

	for _, n := range []uint64{100, 50} {
		err := l.RaiseVersionLimits(
			ctx,
			map[entity.ShareID]entity.JournalVersion{a.ID: entity.VersionOf(n)},
		)
		must(t, err)
	}

	wantLimits(t, s, map[entity.ShareID]entity.JournalVersion{
		a.ID: entity.VersionOf(100),
		b.ID: {},
	})
}

// RFC 8 §2.7: the read a limit's raise compares against is tracked, so a
// lower raise that read the limit before a higher one committed conflicts
// and reads again, never writing over the higher.
func testRaiseVersionLimitsRace(t *testing.T, kvo Opener) {
	s, h := heldStore(t, kvo.backends()[0])
	a := share("a", "/a")
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), a)))
	l := s.Lifecycle()
	raise := func(n uint64) func() error {
		return func() error {
			return l.RaiseVersionLimits(
				ctx,
				map[entity.ShareID]entity.JournalVersion{a.ID: entity.VersionOf(n)},
			)
		}
	}

	outer, inner := race(h, raise(10), raise(20))
	must(t, inner)
	must(t, outer)

	wantLimits(t, s, map[entity.ShareID]entity.JournalVersion{a.ID: entity.VersionOf(20)})
}

// RFC 16 §3.2: a journal's identity is recorded under its node and device,
// so each node's device answers its own, a device with no record answers the
// zero identity, and the same directory under another node is another
// device.
func testJournalIDPerNodeAndDevice(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	l := s.Lifecycle()
	n1, n2 := entity.NodeID{1}, entity.NodeID{2}
	da, db := entity.JournalDir("/j/a"), entity.JournalDir("/j/b")
	idA, idB, idC := [16]byte{0xA}, [16]byte{0xB}, [16]byte{0xC}

	if got, err := l.JournalID(ctx, n1, da); err != nil || got != ([16]byte{}) {
		t.Fatalf("JournalID with nothing recorded: %x, %v; want the zero identity", got, err)
	}

	must(t, s.RecordJournal(ctx, idA, n1, da))
	must(t, s.RecordJournal(ctx, idB, n1, db))
	must(t, s.RecordJournal(ctx, idC, n2, da))

	for _, c := range []struct {
		node   entity.NodeID
		device entity.JournalDir
		want   [16]byte
	}{
		{n1, da, idA},
		{n1, db, idB},
		{n2, da, idC},
		{n2, db, [16]byte{}},
	} {
		if got, err := l.JournalID(ctx, c.node, c.device); err != nil || got != c.want {
			t.Errorf("JournalID(%x, %s): %x, %v; want %x", c.node[:1], c.device, got, err, c.want)
		}
	}
}

// RFC 16 §3.2: recording a device again, as its re-initialisation does,
// leaves the device's lookup answering the newer identity.
func testRecordJournalAgain(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	node, dir := entity.NodeID{1}, entity.JournalDir("/j")
	first, second := [16]byte{1}, [16]byte{2}

	must(t, s.RecordJournal(ctx, first, node, dir))
	must(t, s.RecordJournal(ctx, second, node, dir))

	if got, err := s.Lifecycle().JournalID(ctx, node, dir); err != nil || got != second {
		t.Errorf("JournalID after a re-initialisation: %x, %v; want %x", got, err, second)
	}
}

// shardOf is share id's shard, as the store minted it.
func shardOf(t *testing.T, s *metadata.Store, id entity.ShareID) entity.ShardID {
	t.Helper()
	sh, _, err := s.ControlPlane().Share(ctx, id)
	must(t, err)
	return sh.Shard
}

// RFC 16 §3.2: re-initialising a device rewrites every shard record naming
// the identity it replaces to name the new one, and leaves a shard naming
// another journal, or none, as it was. The zero identity, which every shard
// placed nowhere names, is refused.
//
// decision: a shard with replicas, which RFC 16 §3.2 leaves as it was, is not
// covered, since no shard record carries replicas yet. Add that leg when the
// shard record gains them.
func testRecordJournalRewritesItsShards(t *testing.T, kvo Opener) {
	s, db := newStore(t, kvo)
	node := entity.NodeID{1}
	old, other, fresh := [16]byte{1}, [16]byte{2}, [16]byte{3}
	must(t, s.RecordJournal(ctx, old, node, "/a"))
	must(t, s.RecordJournal(ctx, other, node, "/b"))

	placed := map[string][16]byte{"a1": old, "a2": old, "b": other, "none": {}}
	shards := map[string]entity.ShardID{}
	for name, j := range placed {
		sh := share(name, "/"+name)
		must(t, errOf(CreateShare(ctx, s.ControlPlane(), sh)))
		shards[name] = shardOf(t, s, sh.ID)
		if j != ([16]byte{}) {
			must(t, PlaceShard(ctx, db, s, sh.ID, shards[name], j))
		}
	}

	must(t, s.RecordJournalMovingShards(ctx, fresh, node, "/a"))

	if err := s.RecordJournalMovingShards(ctx, [16]byte{}, node, "/c"); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("RecordJournalMovingShards of the zero identity: %v, want an invalid argument", err)
	}

	want := map[string][16]byte{"a1": fresh, "a2": fresh, "b": other, "none": {}}
	for name, w := range want {
		if got, err := s.Shard(ctx, shards[name]); err != nil || got.Journal != w {
			t.Errorf("shard of %s after the re-initialisation names %x (%v), want %x", name, got.Journal, err, w)
		}
	}
}

// RFC 16 §3.2, RFC 6 §5.2: over a store whose limits leave a batch room for
// few keys, re-initialising a device that holds more shards than one batch
// rewrites every one, and no transaction writes past the limit. A run cut off
// between two batches leaves the device naming the replaced identity, and the
// next run rewrites the rest.
func testRecordJournalRewritesInBatches(t *testing.T, kvo Opener) {
	var faults *kvtest.FaultKV
	s, c := newStore(t, func(tb testing.TB) kv.KV {
		faults = kvtest.NewFaultKV(oneRowBatches{kvo(tb)})
		return faults
	})
	node, dir := entity.NodeID{1}, entity.JournalDir("/a")
	old, fresh := [16]byte{1}, [16]byte{2}
	must(t, s.RecordJournal(ctx, old, node, dir))

	sh := share("many", "/many")
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), sh)))
	const (
		first  = entity.ShardID(1 << 20) // past every shard number a share was given
		shards = 40                      // more than one batch of oneRowBatches holds
	)
	for i := range entity.ShardID(shards) {
		must(t, PlaceShard(ctx, c, s, sh.ID, first+i, old))
	}
	naming := func(j [16]byte) int {
		n := 0
		for i := range entity.ShardID(shards) {
			got, err := s.Shard(ctx, first+i)
			must(t, err)
			if got.Journal == j {
				n++
			}
		}
		return n
	}

	cut := errors.New("the second batch failed")
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpUpdate, Key: "*", From: 2, Count: 1, Action: sim.FaultAction{Err: cut}})
	must(t, err)
	faults.SetFault(sched)
	if err := s.RecordJournalMovingShards(ctx, fresh, node, dir); !errors.Is(err, cut) {
		t.Fatalf("RecordJournalMovingShards with its second batch failed: %v, want %v", err, cut)
	}
	faults.SetFault(nil)
	if got, err := s.Lifecycle().JournalID(ctx, node, dir); err != nil || got != old {
		t.Errorf("JournalID after a cut-off rewrite: %x, %v; want the replaced %x", got, err, old)
	}
	if n := naming(fresh); n == 0 || n == shards {
		t.Errorf("shards naming the new identity after a cut-off rewrite: %d, want some of %d", n, shards)
	}

	c.TakeUpdates()
	must(t, s.RecordJournalMovingShards(ctx, fresh, node, dir))
	u := c.TakeUpdates()
	if n := naming(fresh); n != shards {
		t.Errorf("shards naming the new identity after the next run: %d, want %d", n, shards)
	}
	if limit := FloorEntries; u.Updates < 2 || u.MostWrites > limit {
		t.Errorf("the rewrite ran %d transactions writing at most %d keys, want several of at most %d", u.Updates, u.MostWrites, limit)
	}
	if got, err := s.Lifecycle().JournalID(ctx, node, dir); err != nil || got != fresh {
		t.Errorf("JournalID after the rewrite: %x, %v; want %x", got, err, fresh)
	}
}

// A recording of a device whose index another recording changed after the
// first read it fails its last transaction as a conflict, the index naming
// the other's identity and the shards it renamed keeping its own, which a
// rerun of the other recording does not rename back. The row pins that half of
// the decision: at Store.RecordJournalMovingShards and changes with it.
func testRecordJournalRefusesAChangedDevice(t *testing.T, kvo Opener) {
	clock := sim.NewTestClock(time.Unix(0, 0))
	var faults *kvtest.FaultKV
	s, c := newStore(t, func(tb testing.TB) kv.KV {
		faults = kvtest.NewFaultKV(kvo(tb))
		return faults
	})
	node, dir := entity.NodeID{1}, entity.JournalDir("/a")
	x, y, z := [16]byte{1}, [16]byte{2}, [16]byte{3}
	must(t, s.RecordJournal(ctx, x, node, dir))
	sh := share("held", "/held")
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), sh)))
	shard := shardOf(t, s, sh.ID)
	must(t, PlaceShard(ctx, c, s, sh.ID, shard, x))

	// The run's second Update, its last after one batch of renames, waits on
	// the clock while the other recording lands.
	const hold = time.Hour
	sched, err := sim.NewSchedule(1, clock, sim.Rule{Op: kvtest.OpUpdate, Key: "*", From: 2, Count: 1, Action: sim.FaultAction{Delay: hold}})
	must(t, err)
	held := clock.Armed(hold)
	faults.SetFault(sched)
	done := make(chan error, 1)
	go func() { done <- s.RecordJournalMovingShards(ctx, y, node, dir) }()
	select {
	case <-held:
	case <-time.After(time.Minute):
		t.Fatal("the first recording's last transaction did not wait")
	}
	faults.SetFault(nil)
	must(t, s.RecordJournalMovingShards(ctx, z, node, dir))
	clock.Advance(hold)
	if err := <-done; !isCode(err, merrs.ErrConflict) {
		t.Fatalf("RecordJournalMovingShards over a device recorded since it read it: %v, want a conflict", err)
	}
	if got, err := s.Lifecycle().JournalID(ctx, node, dir); err != nil || got != z {
		t.Errorf("JournalID after the refused run: %x, %v; want %x", got, err, z)
	}
	// The refused run's renames stay: the shard names its identity, which no
	// device's index names. The contract the conflict reports was broken.
	if got, err := s.Shard(ctx, shard); err != nil || got.Journal != y {
		t.Errorf("the shard after the refused run names %x (%v), want %x", got.Journal, err, y)
	}
	must(t, s.RecordJournalMovingShards(ctx, z, node, dir))
	if got, err := s.Shard(ctx, shard); err != nil || got.Journal != y {
		t.Errorf("the shard after a rerun of the first run names %x (%v), want %x still", got.Journal, err, y)
	}
}

// A default node's store writes every shard record at version 1, which a
// store from before the journal identity reads, and its RecordJournal over a
// replaced identity rewrites no shard record, even one placed on a journal.
func testDefaultStoreWritesShardsAtV1(t *testing.T, kvo Opener) {
	s, db := newStore(t, kvo)
	const v1 = 1 // the shard record's version before the journal identity
	sh := share("plain", "/plain")
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), sh)))
	shard := shardOf(t, s, sh.ID)
	var b []byte
	must(t, db.View(ctx, func(r kv.Reader) (err error) {
		b, err = r.Get(keys.Uint64([]byte{keys.KindSH}, uint64(shard)))
		return err
	}))
	if len(b) == 0 || b[0] != v1 {
		t.Errorf("shard %d of a new share written as %x, want version %d", shard, b, v1)
	}

	node, dir := entity.NodeID{1}, entity.JournalDir("/a")
	old, fresh := [16]byte{1}, [16]byte{2}
	must(t, s.RecordJournal(ctx, old, node, dir))
	must(t, PlaceShard(ctx, db, s, sh.ID, shard, old))
	must(t, s.RecordJournal(ctx, fresh, node, dir))
	if got, err := s.Shard(ctx, shard); err != nil || got.Journal != old {
		t.Errorf("RecordJournal rewrote shard %d to %x (%v), want it left naming %x", shard, got.Journal, err, old)
	}
}

// A shard key at or past the shard limit, which no store call writes, is
// refused as invalid by the reads that decode shard keys, not read past:
// TagsWithJournals over the share's shard rows and RecordJournalMovingShards
// over the shard records.
func testJournalReadsRefuseAShardPastTheLimit(t *testing.T, kvo Opener) {
	s, db := newStore(t, kvo)
	node, dir := entity.NodeID{1}, entity.JournalDir("/a")
	old, fresh := [16]byte{1}, [16]byte{2}
	must(t, s.RecordJournal(ctx, old, node, dir))
	sh := share("past", "/past")
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), sh)))
	past := uint64(entity.ShardLimit)
	record := codec.NewWriter(shardRecordV2).Uint64(0).Uint64(0).Fixed(old[:]).Encode()
	row := keys.Uint64(append(keys.ID([]byte{keys.KindS}, sh.ID[:]), keys.SShs), past)
	must(t, db.Update(ctx, func(tx kv.Txn) error {
		if err := tx.Set(row, codec.NewWriter(emptyV1).Encode()); err != nil {
			return err
		}
		return tx.Set(keys.Uint64([]byte{keys.KindSH}, past), record)
	}))
	if _, err := s.Lifecycle().TagsWithJournals(ctx); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("TagsWithJournals over shard row %d = %v, want ErrInvalidArgument", past, err)
	}
	if err := s.RecordJournalMovingShards(ctx, fresh, node, dir); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("RecordJournalMovingShards over shard record %d = %v, want ErrInvalidArgument", past, err)
	}
}

// RFC 16 §2: TagsWithJournals answers the distinct journal identities every
// shard of a share names, not one shard's: a share created with no placement
// names the zero identity, and one whose two shards name two journals names
// both. Tags, as before per-device journals, reads and answers none.
func testTagsNameEveryShardsJournal(t *testing.T, kvo Opener) {
	s, db := newStore(t, kvo)
	a, b := [16]byte{1}, [16]byte{2}
	unplaced, split := share("unplaced", "/unplaced"), share("split", "/split")
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), unplaced)))
	must(t, errOf(CreateShare(ctx, s.ControlPlane(), split)))
	must(t, PlaceShard(ctx, db, s, split.ID, shardOf(t, s, split.ID), a))
	const second = entity.ShardID(1 << 20) // a shard number no share was given
	must(t, PlaceShard(ctx, db, s, split.ID, second, b))

	db.Take()
	plain, err := s.Lifecycle().Tags(ctx)
	must(t, err)
	plainReads := db.Take()
	for id, r := range plain {
		if r.Journals != nil {
			t.Errorf("Tags read share %v's journals %x, want none: TagsWithJournals reads them", id, r.Journals)
		}
	}
	got, err := s.Lifecycle().TagsWithJournals(ctx)
	must(t, err)
	// Tags, a default node's read at start, reads no shard record and stops
	// at a share's first shard with no rm row; TagsWithJournals reads every
	// shard record and the split share's second rm row as well.
	const (
		shareRecords = 2 // each share's own record
		firstRmRows  = 2 // each share's first shard's rm row, where Tags stops
		shardRecords = 3 // the unplaced share's one shard and the split share's two
		laterRmRows  = 1 // the split share's second shard's rm row
	)
	if plainReads.Gets != shareRecords+firstRmRows {
		t.Errorf("Tags made %d gets, want %d: a share record and its first shard's rm row each", plainReads.Gets, shareRecords+firstRmRows)
	}
	if withReads := db.Take(); withReads.Gets-plainReads.Gets != shardRecords+laterRmRows {
		t.Errorf("Tags made %d gets, TagsWithJournals %d: want Tags to read %d fewer, no shard record",
			plainReads.Gets, withReads.Gets, shardRecords+laterRmRows)
	}
	for _, c := range []struct {
		name string
		id   entity.ShareID
		want [][16]byte
	}{
		{"unplaced", unplaced.ID, [][16]byte{{}}},
		{"split", split.ID, [][16]byte{a, b}},
	} {
		if j := got[c.id].Journals; !slices.Equal(j, c.want) {
			t.Errorf("TagsWithJournals' journals of %s = %x, want %x", c.name, j, c.want)
		}
		if j, err := s.Lifecycle().ShareJournals(ctx, c.id); err != nil || !slices.Equal(j, c.want) {
			t.Errorf("ShareJournals of %s = %x, %v; want %x", c.name, j, err, c.want)
		}
	}
}
