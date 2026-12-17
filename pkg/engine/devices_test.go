package engine_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// deviceBound is the bound of each call of a two-device row.
const deviceBound = 30 * time.Second

// twoDevices is the fixture over two devices, its second share bound on the
// second, with a file written in each share; it answers the second device
// and the two files.
func twoDevices(t *testing.T) (f *enginetest.Fixture, second string, a, b entity.FileID) {
	t.Helper()
	f = enginetest.New(t, enginetest.WithDevices(2))
	second = f.DeviceOf(f.Second.ID)
	if second == f.Dir {
		t.Fatalf("the second share's device is %q, the first's", second)
	}
	bindNow(t, f, f.Second)
	_, fa := f.FS.Create(t, f.FS.Admin, f.FS.Root, "a", metadata.Regular(0o644))
	_, fb := f.FS.Create(t, f.FS.Admin, f.SecondRoot, "b", metadata.Regular(0o644))
	put(t, f, f.Share.ID, fa.ID, []byte("first device"))
	put(t, f, f.Second.ID, fb.ID, []byte("second device"))
	return f, second, fa.ID, fb.ID
}

func bindNow(t *testing.T, f *enginetest.Fixture, s engine.Share) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), deviceBound)
	defer cancel()
	if err := f.E.Bind(ctx, s); err != nil {
		t.Fatalf("Bind share %v: %v", s.ID, err)
	}
}

func put(t *testing.T, f *enginetest.Fixture, s entity.ShareID, id entity.FileID, p []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), deviceBound)
	defer cancel()
	if _, err := f.E.Write(ctx, s, id, 0, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write to share %v: %v", s, err)
	}
}

func readBack(t *testing.T, f *enginetest.Fixture, s entity.ShareID, id entity.FileID, want []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), deviceBound)
	defer cancel()
	got := make([]byte, len(want))
	if n, err := f.E.Read(ctx, s, id, 0, got); err != nil || !bytes.Equal(got[:n], want) {
		t.Errorf("share %v reads %q, %v; want %q", s, got[:n], err, want)
	}
}

// tags is the tags device dir's journal holds, as Stats reads its journal.
func tags(t *testing.T, f *enginetest.Fixture, dir string) map[journal.ShareTag]bool {
	t.Helper()
	js := f.E.Stats().Journals[dir]
	if js.Stats == nil {
		t.Fatalf("Stats has no figures for device %s", dir)
	}
	out := map[journal.ShareTag]bool{}
	for tag := range js.Stats.Shares {
		out[tag] = true
	}
	return out
}

// RFC 8 §2.1, §2.5 step 1: over two devices each share attaches on the
// journal its shard names, its writes read back after a restart from there,
// each journal's Stats names its own share's tag and no other, and a share's
// Drop forgets its tag in its own journal.
func TestEachShareLivesOnItsDevicesJournal(t *testing.T) {
	f, second, a, b := twoDevices(t)

	f.Restart()
	bindNow(t, f, f.Second)

	readBack(t, f, f.Share.ID, a, []byte("first device"))
	readBack(t, f, f.Second.ID, b, []byte("second device"))

	for dir, c := range map[string]struct{ mine, other engine.Share }{
		f.Dir:  {f.Share, f.Second},
		second: {f.Second, f.Share},
	} {
		held := tags(t, f, dir)
		if !held[c.mine.Tag] || held[c.other.Tag] {
			t.Errorf("device %s's journal holds tags %v, want %d and not %d", dir, held, c.mine.Tag, c.other.Tag)
		}
		ts := f.E.Stats().Journals[dir].TagShares
		if ts[c.mine.Tag] != c.mine.ID || len(ts) != 1 {
			t.Errorf("device %s's journal serves %v, want only tag %d as share %v", dir, ts, c.mine.Tag, c.mine.ID)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), deviceBound)
	defer cancel()
	if err := f.E.Unbind(ctx, f.Second.ID, false); err != nil {
		t.Fatalf("Unbind the second share: %v", err)
	}
	if err := f.E.Drop(ctx, f.Second.ID, f.Second.Tag); err != nil {
		t.Fatalf("Drop the second share: %v", err)
	}
	if tags(t, f, second)[f.Second.Tag] {
		t.Errorf("device %s's journal still holds the dropped share's tag %d", second, f.Second.Tag)
	}
	if !tags(t, f, f.Dir)[f.Share.Tag] {
		t.Errorf("the first device's journal lost tag %d to the other share's Drop", f.Share.Tag)
	}
}

// RFC 8 §2.5: one device refused at its open leaves the other device's share
// served, a Bind of it answered at once while the refused device's shares
// wait; the retry on the clock attaches the refused device's shares alone and
// leaves the other device's journal the one it served.
func TestARefusedDeviceLeavesTheOtherServing(t *testing.T) {
	f, second, a, b := twoDevices(t)
	f.RestartAfter(func() { f.RefuseOpens(true) })
	t.Cleanup(func() { f.RefuseOpens(false) })

	// A share no start was handed, placed on the served device: its Bind is
	// answered, not ErrDelay, as only the refused device's shares wait.
	third := enginetest.AddShare(t, f.FS.Store, "third", 0)
	f.Place(third, journal.JournalID(f.E.Stats().Journals[second].ID))
	bindNow(t, f, third)
	if got := f.E.Stats().Journals[second].TagShares[third.Tag]; got != third.ID {
		t.Errorf("device %s's journal serves tag %d as share %v, want the third share %v", second, third.Tag, got, third.ID)
	}
	readBack(t, f, f.Second.ID, b, []byte("second device"))

	if err := f.E.Bind(t.Context(), f.Share); !errors.Is(err, vfserr.ErrDelay) {
		t.Errorf("Bind of the refused device's share = %v, want ErrDelay", err)
	}
	if got := f.E.Stats().Shares[f.Share.ID]; got.Device != f.Dir || !errors.Is(got.Refused, journal.ErrUnsuitableStorage) {
		t.Errorf("the refused share's stats are %+v, want device %s refused as unsuitable", got, f.Dir)
	}
	if got := f.E.Stats().Shares[f.Second.ID]; got.Device != second || got.Refused != nil {
		t.Errorf("the served share's stats are %+v, want device %s and no refusal", got, second)
	}

	// A retried open refused again leaves the served device's share alone.
	// The retries run one after another, so once a second one opens the
	// first has published its refusal.
	tries := len(f.JournalOpenTimes())
	for deadline := time.Now().Add(deviceBound); len(f.JournalOpenTimes()) < tries+2; {
		if time.Now().After(deadline) {
			t.Fatal("the refused device's open was not retried twice")
		}
		f.Clock.Advance(retryEvery)
		time.Sleep(10 * time.Millisecond) // a polling loop's pause: the retry runs on its own goroutine
	}
	if got := f.E.Stats().Shares[f.Second.ID]; got.Device != second || got.Refused != nil {
		t.Errorf("after a refused retry the served share's stats are %+v, want device %s and no refusal", got, second)
	}

	opens := f.ShareOpens(f.Second.Tag)
	before := f.HandleOf(f.Second.Tag)
	f.RefuseOpens(false)
	deadline := time.Now().Add(deviceBound)
	for js := f.E.Stats().Journals[f.Dir]; js.Stats == nil || js.TagShares[f.Share.Tag] != f.Share.ID; js = f.E.Stats().Journals[f.Dir] {
		if time.Now().After(deadline) {
			t.Fatal("the refused device's share did not attach on the retry")
		}
		f.Clock.Advance(retryEvery)
		time.Sleep(10 * time.Millisecond) // a polling loop's pause: the retry runs on its own goroutine
	}
	bindNow(t, f, f.Share)
	if got := f.E.Stats().Shares[f.Share.ID]; got.Device != f.Dir || got.Refused != nil {
		t.Errorf("the late-attached share's stats are %+v, want device %s and no refusal", got, f.Dir)
	}

	readBack(t, f, f.Share.ID, a, []byte("first device"))
	readBack(t, f, f.Second.ID, b, []byte("second device"))
	if got := f.ShareOpens(f.Second.Tag); got != opens || f.HandleOf(f.Second.Tag) != before {
		t.Errorf("the retry of device %s opened the other device's share again: %d opens, was %d", f.Dir, got, opens)
	}
	if !tags(t, f, second)[f.Second.Tag] {
		t.Errorf("device %s's journal is no longer the one serving its share after the retry", second)
	}
}

// RFC 8 §2.5 step 1: a share whose shard names a journal no device
// holds, and one whose two shards name the two devices' journals, are each
// refused by name, at the start and at a Bind, while the other share serves,
// and its Drop forgets its tag in every device's journal.
func TestAShareNamingNoOrTwoJournalsIsRefused(t *testing.T) {
	for _, c := range []struct {
		name  string
		place func(f *enginetest.Fixture, second journal.JournalID)
		want  string
	}{
		{"a third identity", func(f *enginetest.Fixture, _ journal.JournalID) {
			f.Place(f.Share, journal.JournalID{0xee})
		}, "name no journal of this node's devices"},
		{"two devices' journals", func(f *enginetest.Fixture, second journal.JournalID) {
			other := f.Share
			other.Shard = entity.ShardLimit - 1 // a shard number no share was given
			f.Place(other, second)
		}, "name more than one journal"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, second, _, b := twoDevices(t)
			id, err := f.FS.Store.Lifecycle().JournalID(t.Context(), f.Node, entity.JournalDir(second))
			if err != nil {
				t.Fatalf("JournalID of device %s: %v", second, err)
			}
			f.RestartAfter(func() { c.place(f, id) })

			refused := f.E.Stats().Shares[f.Share.ID].Refused
			if refused == nil || !strings.Contains(refused.Error(), c.want) || !strings.Contains(refused.Error(), f.Share.ID.String()) {
				t.Errorf("the share's refusal at start is %v, want it naming share %v and %q", refused, f.Share.ID, c.want)
			}
			if err := f.E.Bind(t.Context(), f.Share); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Bind of the share = %v, want a refusal naming %q", err, c.want)
			}

			bindNow(t, f, f.Second)
			readBack(t, f, f.Second.ID, b, []byte("second device"))

			// Its Drop forgets its tag in every journal: none is known to
			// hold it, and the first device's does from before the restart.
			if !tags(t, f, f.Dir)[f.Share.Tag] {
				t.Fatalf("device %s's journal does not hold tag %d before the Drop", f.Dir, f.Share.Tag)
			}
			ctx, cancel := context.WithTimeout(t.Context(), deviceBound)
			defer cancel()
			if err := f.E.Drop(ctx, f.Share.ID, f.Share.Tag); err != nil {
				t.Errorf("Drop of the refused share = %v, want nil", err)
			}
			if tags(t, f, f.Dir)[f.Share.Tag] {
				t.Errorf("device %s's journal still holds the refused share's tag %d after its Drop", f.Dir, f.Share.Tag)
			}
			if !tags(t, f, second)[f.Second.Tag] {
				t.Errorf("the refused share's Drop took tag %d from device %s", f.Second.Tag, second)
			}
		})
	}
}

// RFC 8 §9.1: a clone between shares on two devices' journals is refused as
// across shards, as a start rebuilds a clone from its destination's journal
// alone.
func TestACloneAcrossDevicesIsRefused(t *testing.T) {
	f, _, a, b := twoDevices(t)
	ctx, cancel := context.WithTimeout(t.Context(), deviceBound)
	defer cancel()
	err := f.E.Clone(ctx, f.Share.ID, a, f.Second.ID, b, vfserr.Extent{Len: int64(len("first device"))})
	var cross *vfserr.CrossError
	if !errors.As(err, &cross) || cross.Kind != vfserr.OtherShard {
		t.Errorf("Clone across devices = %v, want a CrossError of kind OtherShard", err)
	}
}

// RFC 8 §2.5 step 1: on a one-device node, a share added after the start
// whose shard names a journal the device does not hold is refused at its
// Bind, as the start refuses it.
func TestABindOnOneDeviceMatchesItsJournal(t *testing.T) {
	f := enginetest.New(t, enginetest.WithDevices(1))
	foreign := enginetest.AddShare(t, f.FS.Store, "foreign", 0)
	f.Place(foreign, journal.JournalID{0xee})
	const want = "name no journal of this node's devices"
	if err := f.E.Bind(t.Context(), foreign); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Bind of a share naming a foreign journal = %v, want a refusal naming %q", err, want)
	}
}

// A Drop of a share whose shard names no device's journal waits while a
// device has no journal open, as that device may hold the tag, and once every
// device's journal is open forgets the tag where a journal holds it: here
// the second device's.
func TestADropOfAnUnplacedShareForgetsItsTagEverywhere(t *testing.T) {
	f, second, _, _ := twoDevices(t)
	f.RestartAfter(func() {
		f.Place(f.Second, journal.JournalID{0xee})
		f.RefuseOpens(true)
	})
	t.Cleanup(func() { f.RefuseOpens(false) })

	ctx, cancel := context.WithTimeout(t.Context(), deviceBound)
	defer cancel()
	if err := f.E.Drop(ctx, f.Second.ID, f.Second.Tag); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("Drop with device %s refused = %v, want ErrUnavailable", f.Dir, err)
	}
	if !tags(t, f, second)[f.Second.Tag] {
		t.Errorf("the waiting Drop forgot tag %d on device %s", f.Second.Tag, second)
	}

	f.RefuseOpens(false)
	for deadline := time.Now().Add(deviceBound); f.E.Stats().Journals[f.Dir].Stats == nil; {
		if time.Now().After(deadline) {
			t.Fatal("the refused device's journal did not open on the retry")
		}
		f.Clock.Advance(retryEvery)
		time.Sleep(10 * time.Millisecond) // a polling loop's pause: the retry runs on its own goroutine
	}
	if err := f.E.Drop(ctx, f.Second.ID, f.Second.Tag); err != nil {
		t.Fatalf("Drop once every device is open = %v, want nil", err)
	}
	if tags(t, f, second)[f.Second.Tag] {
		t.Errorf("device %s's journal still holds the dropped share's tag %d", second, f.Second.Tag)
	}
	if !tags(t, f, f.Dir)[f.Share.Tag] {
		t.Errorf("the Drop took tag %d from device %s", f.Share.Tag, f.Dir)
	}
}

// forgetRefused is a fault around a journal: every Forget fails, as on a
// read-only or full device.
type forgetRefused struct{ engine.Journal }

var errForgetRefused = errors.New("forget refused")

func (forgetRefused) Forget(context.Context, journal.ShareTag) error { return errForgetRefused }

// The Drop of a share whose shards name no device's journal forgets its tag
// only in a journal that lists it: a device that never held the tag, and
// would refuse the forget, does not hold the Drop up.
func TestADropOfAnUnplacedShareSkipsAJournalWithoutItsTag(t *testing.T) {
	const first, mine = "spare", "unit" // the unit's journal is on the second device
	u := newUnitWith(t, unitConfig{unstarted: true, deps: []func(*engine.Deps){func(d *engine.Deps) {
		d.Devices, d.JournalPerDevice = []string{first, mine}, true
		open := d.Open
		d.Open = func(ctx context.Context, dir string, floor journal.Version, expect journal.JournalID, marks []entity.SyncMark) (engine.Journal, error) {
			if dir == first {
				return forgetRefused{enginetest.NewFakeJournal()}, nil
			}
			return open(ctx, dir, floor, expect, marks)
		}
	}}})
	for dir, id := range map[string][16]byte{first: {1}, mine: {2}} {
		if err := u.fs.Store.RecordJournal(t.Context(), id, entity.NodeID{1}, entity.JournalDir(dir)); err != nil {
			t.Fatalf("RecordJournal of %s: %v", dir, err)
		}
	}
	foreign := [16]byte{3} // no device's journal
	if err := metadatatest.PlaceShard(t.Context(), u.fs.Counts, u.fs.Store, u.share.ID, u.share.Shard, foreign); err != nil {
		t.Fatalf("PlaceShard: %v", err)
	}
	if err := u.e.Start(t.Context(), []engine.Share{u.share}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if u.e.Stats().Shares[u.share.ID].Refused == nil {
		t.Fatal("Start served a share whose shard names no device's journal, want it refused")
	}
	if err := u.e.Drop(t.Context(), u.share.ID, u.share.Tag); err != nil {
		t.Errorf("Drop of an unplaced share with device %s refusing forgets = %v, want nil", first, err)
	}
}

// RFC 8 §2.5 step 1: each device's journal opens at the floor of its own
// shares only, so a version limit raised on one device's share leaves the
// other device's journal below it.
func TestEachDeviceOpensAtItsOwnSharesFloor(t *testing.T) {
	f, second, _, _ := twoDevices(t)
	const raised = 1 << 62 // a counter far above any epoch-0 version the clock issues
	high := entity.VersionOf(raised)
	f.RestartAfter(func() {
		if err := f.FS.Store.Lifecycle().RaiseVersionLimits(t.Context(), map[entity.ShareID]entity.JournalVersion{f.Second.ID: high}); err != nil {
			t.Fatalf("RaiseVersionLimits: %v", err)
		}
	})
	next := func(dir string) entity.JournalVersion {
		js := f.E.Stats().Journals[dir]
		if js.Stats == nil {
			t.Fatalf("Stats has no figures for device %s", dir)
		}
		return entity.JournalVersion(js.Stats.NextVersion.Bytes())
	}
	if v := next(second); v.Less(high) {
		t.Errorf("device %s's journal opened at %x, below its share's raised limit %x", second, v, high)
	}
	if v := next(f.Dir); !v.Less(high) {
		t.Errorf("device %s's journal opened at %x, at or above the other device's share's limit %x", f.Dir, v, high)
	}
}

// Without per-device journals, the default, a Bind ignores a share's
// journals: a share whose shard names a foreign journal binds on the one
// device, as before per-device journals.
func TestADefaultBindIgnoresShardJournals(t *testing.T) {
	u := newUnit(t)
	c := enginetest.AddShare(t, u.fs.Store, "c", 0)
	if err := metadatatest.PlaceShard(t.Context(), u.fs.Counts, u.fs.Store, c.ID, c.Shard, [16]byte{0xee}); err != nil {
		t.Fatalf("PlaceShard: %v", err)
	}
	if err := u.e.Bind(t.Context(), c); err != nil {
		t.Errorf("Bind on a default node of a share naming a foreign journal = %v, want nil", err)
	}
}

// Without per-device journals, the default, Start ignores a share's journals:
// a share whose shard names a foreign journal is served on the one device,
// and Stats names no served share's device, as before per-device journals.
func TestADefaultStartIgnoresShardJournals(t *testing.T) {
	f := enginetest.New(t)
	f.RestartAfter(func() { f.Place(f.Share, journal.JournalID{0xee}) })
	st := f.E.Stats()
	sh := st.Shares[f.Share.ID]
	if sh.Refused != nil {
		t.Errorf("default Start refused a share naming a foreign journal: %v, want it served", sh.Refused)
	}
	if sh.Device != "" {
		t.Errorf("Stats names served share %v's device %q, want none", f.Share.ID, sh.Device)
	}
	if got := st.Journals[f.Dir].TagShares[f.Share.Tag]; got != f.Share.ID {
		t.Errorf("device %s's tag %d is attached to share %v, want %v", f.Dir, f.Share.Tag, got, f.Share.ID)
	}
}
