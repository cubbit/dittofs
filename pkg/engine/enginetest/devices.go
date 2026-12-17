package enginetest

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
)

// device is a journal device WithDevices adds: its directory and the
// identity Init gave its journal, which the store records for it.
type device struct {
	dir string
	id  journal.JournalID
}

// WithDevices runs the fixture over n journal devices, one journal each,
// every one recorded in the store. The fixture's own share stays on the first
// device, Dir, which every per-device control (Seam, RefuseOpens, FailReads,
// Reinit) acts on, and the second share is placed on the second device,
// which DeviceOf names, and handed to every start beside the first; each
// share names its device's journal. A count of one is the fixture as it is.
// It turns on the engine's per-device journals.
func WithDevices(n int) Option {
	return func(f *Fixture) { f.others, f.perDevice = make([]device, max(n-1, 0)), true }
}

// WithJournalPerDevice turns on the engine's per-device journals over the
// fixture's one device, so a share is matched to the journal its shards name.
func WithJournalPerDevice() Option {
	return func(f *Fixture) { f.perDevice = true }
}

// devices is every journal device of the fixture, Dir first.
func (f *Fixture) devices() []string {
	dirs := []string{f.Dir}
	for _, d := range f.others {
		dirs = append(dirs, d.dir)
	}

	return dirs
}

// addOthers makes the journal of each device WithDevices added and records
// it, then places the fixture's share on Dir's journal and the second share
// on the second device's.
func (f *Fixture) addOthers() {
	if len(f.others) == 0 {
		return
	}

	ctx := f.t.Context()

	for i := range f.others {
		dir := f.t.TempDir()

		id, err := journal.Init(ctx, dir, fixtureInstall, f.otherOptions()...)
		if err != nil {
			f.t.Fatalf("fixture: journal init on device %s: %v", dir, err)
		}

		if err := f.FS.Store.RecordJournal(ctx, id, f.Node, entity.JournalDir(dir)); err != nil {
			f.t.Fatalf("fixture: record the journal of device %s: %v", dir, err)
		}

		f.others[i] = device{dir: dir, id: id}
	}

	f.Place(f.Share, f.Journal)
	f.Place(f.Second, f.others[0].id)
}

// Place makes every shard of share s name the journal identity id, as a
// placement on that journal's device would, or gives s the shard s.Shard
// if it had another. A restart then attaches s on that device.
func (f *Fixture) Place(s engine.Share, id journal.JournalID) {
	f.t.Helper()

	if err := metadatatest.PlaceShard(f.t.Context(), f.kv, f.FS.Store, s.ID, s.Shard, id); err != nil {
		f.t.Fatalf("fixture: place share %v on journal %x: %v", s.ID, id, err)
	}
}

// otherOptions are the options a device WithDevices added opens its journal
// with: the fixture's own, on the device's own directory rather than through
// the seam, which is Dir's.
func (f *Fixture) otherOptions() []journal.Option {
	return []journal.Option{journaltest.SuitableMount(), journal.WithClock(f.Clock), journal.WithSettings(f.settings)}
}

// openOther opens the journal of a device WithDevices added.
//
// decision: a device other than Dir opens through the journal's Open
// directly, as the composed opener does, rather than through it, because
// the composition takes one option list for every device and the fixture's
// carries the seam, which serves Dir alone. Overturned if the composition
// takes options per device.
func (f *Fixture) openOther(
	ctx context.Context,
	dir string,
	floor journal.Version,
	expect journal.JournalID,
	recorded []entity.SyncMark,
	crashed *atomic.Bool,
) (engine.Journal, error) {
	marks := make([]journal.SyncMark, len(recorded))
	for i, m := range recorded {
		marks[i] = journal.SyncMark(m)
	}

	raw, err := journal.Open(ctx, dir, floor, expect, marks, f.otherOptions()...)
	if err != nil {
		return nil, err
	}

	j := engine.JournalOf(raw)
	if err := awaitSpares(ctx, j, f.settings.SpareTarget); err != nil {
		_ = j.Close()
		return nil, err
	}

	return wrapJournal(j, crashed, f.openedHandle, f.synced), nil
}

// DeviceOf is the directory of the journal device share s lives on: the
// device whose journal its shard names, Dir for a shard that names none.
func (f *Fixture) DeviceOf(s entity.ShareID) string {
	f.t.Helper()

	sh, _, err := f.FS.Store.ControlPlane().Share(f.t.Context(), s)
	if err != nil {
		f.t.Fatalf("fixture: read share %v: %v", s, err)
	}

	shard, err := f.FS.Store.Shard(f.t.Context(), sh.Shard)
	if err != nil {
		f.t.Fatalf("fixture: read the shard of share %v: %v", s, err)
	}

	if i := slices.IndexFunc(f.others, func(d device) bool { return d.id == shard.Journal }); i >= 0 {
		return f.others[i].dir
	}

	return f.Dir
}

// RefuseOpensOn is RefuseOpens for the journal device dir alone, so a row
// over two devices can refuse one and serve the other.
func (f *Fixture) RefuseOpensOn(dir string, on bool) {
	f.refusing.Store(dir, on)
}
