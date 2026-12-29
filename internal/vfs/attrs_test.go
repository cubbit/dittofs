package vfs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// attrs is a serving filesystem whose share's one shard is served, with two
// unprivileged users, alice and bob, who may write it.
type attrs struct {
	*shares
	alice, bob entity.User
}

func newAttrs(t *testing.T) *attrs {
	t.Helper()
	s := newShares(t, nil, nil)
	return &attrs{
		shares: s,
		alice:  s.user(t, "alice", "", s.share, entity.AccessReadWrite),
		bob:    s.user(t, "bob", "", s.share, entity.AccessReadWrite),
	}
}

// file makes name in the share's root, owned by owner with mode, as the
// administrator sets them.
func (s *attrs) file(t *testing.T, name string, owner entity.Principal, mode uint32) vfs.Handle {
	t.Helper()
	h, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, name, metadata.Regular(0o644))
	files := s.fs.Store.Files()
	_, err := files.SetAttrs(t.Context(), s.fs.Admin, h, entity.Attrs{}.WithOwner(owner), nil, nil, nil)
	s.must(t, err)
	_, err = files.SetAttrs(t.Context(), s.fs.Admin, h, entity.Attrs{}.WithMode(mode), nil, nil, nil)
	s.must(t, err)
	return h
}

// shown is h as a GETATTR answers it, the size and times of its uncommitted
// writes and truncates joined.
func (s *attrs) shown(t *testing.T, h vfs.Handle) vfs.File {
	t.Helper()
	f, err := s.GetAttr(t.Context(), proven(s.fs.Admin.Principal, inLab), h)
	s.must(t, err)
	return f
}

// record is h's record as the store holds it, no overlay joined.
func (s *attrs) record(t *testing.T, h vfs.Handle) vfs.File {
	t.Helper()
	f, err := s.fs.Store.Files().Get(t.Context(), s.fs.Admin, h)
	s.must(t, err)
	return f
}

// stored is h's whole ACL as the store holds it: both lists and their flags.
func (s *attrs) stored(t *testing.T, h vfs.Handle) vfs.ACL {
	t.Helper()
	id := s.fs.Admin
	id.Admin = true
	acl, err := s.fs.Store.Files().ACL(t.Context(), id, h, entity.ACLAccess|entity.ACLAudit|entity.ACLListFlags, nil)
	s.must(t, err)
	return acl.ACL
}

func size(n int64) vfs.AttrChange { return vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(n)} }

// V22: an unprivileged caller's truncate clears setuid and setgid, the
// owner's included, in a change committed before the engine stages the
// truncate; a privileged caller's, or one naming the mode, keeps the mode it
// leaves.
func TestATruncateClearsSetIDBeforeItIsStaged(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	for _, c := range []struct {
		name string
		who  entity.Principal
		ch   vfs.AttrChange
		want uint32
	}{
		{"bob", s.bob.Principal, size(3), 0o0777},
		{"alice", s.alice.Principal, size(3), 0o0777},
		{"admin", s.fs.Admin.Principal, size(3), 0o6777},
		{"alice naming the mode", s.alice.Principal, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(3).WithMode(0o4755)}, 0o4755},
	} {
		h := s.file(t, c.name, s.alice.Principal, 0o6777)
		staged := -1
		s.on(contenttest.OpTruncate, func(entity.FileID) { staged = int(s.record(t, h).Mode) })
		w, err := s.SetAttr(ctx, proven(c.who, inLab), vfs.Target{H: h}, c.ch)
		s.must(t, err)
		if staged != int(c.want) {
			t.Errorf("%s: the record's mode as the truncate was staged: %o, want %o", c.name, staged, c.want)
		}
		got, err := s.GetAttr(ctx, proven(c.who, inLab), h)
		s.must(t, err)
		if got.Mode != c.want || got.Size != 3 || w.After.Mode != c.want || w.After.Size != 3 {
			t.Errorf("%s: GetAttr mode %o size %d, After mode %o size %d; want %o, 3", c.name, got.Mode, got.Size, w.After.Mode, w.After.Size, c.want)
		}
	}
}

// V22: an unprivileged caller's truncate that sets part of the mode clears the
// setuid and setgid its mask leaves out, before the engine stages it, and sets
// those the mask covers. A bit counts by the group execute the file had or is
// left with, by the access list the change carries, with a mode or with none, or
// the one the file stores, which a mode merges into. Catches one taken for a
// change that names the whole mode, group execute read from the mode a list
// replaces or merges, a clearing judged again by a list that takes its caller's
// write, and a chmod under a mask that clears them with no truncate.
func TestATruncateUnderAModeMaskClearsSetID(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	const setid = entity.ModeSetuid | entity.ModeSetgid
	lets := func(h vfs.Handle, was uint32) { // bob write the ACL and the data of h, of mode was
		entries := []entity.ACE{{Type: entity.ACEAllow, Mask: entity.WriteACL | entity.WriteData, Who: s.bob.Principal}}
		entries = append(entries, entity.ACLFromMode(was&entity.ModeRWX, false).Entries...)
		s.must(t, s.setACL(t, proven(s.fs.Admin.Principal, inLab), h, vfs.ACLAccess, vfs.ACL{Entries: entries}))
	}
	for _, c := range []struct {
		name            string
		who             entity.Principal
		was, mode, mask uint32
		list            uint32 // the mode the change's access list implies; 0 for no list
		stored          uint32 // the mode the list the file stores implies; 0 for no list
		want            uint32
	}{
		{"the owner", s.alice.Principal, 0o4755, 0o700, 0o777, 0, 0, 0},
		{"another who may write the ACL", s.bob.Principal, 0o4777, 0o700, 0o777, 0, 0, 0},
		{"no bit of the mode", s.alice.Principal, 0o6755, 0, 0, 0, 0, 0},
		{"bits named past the mask", s.alice.Principal, 0o6755, 0o6700, 0o777, 0, 0, 0},
		{"setuid", s.alice.Principal, 0o6755, 0o4755, 0o4777, 0, 0, entity.ModeSetuid},
		{"group execute taken", s.alice.Principal, 0o2755, 0o700, 0o777, 0, 0, 0},
		{"group execute given", s.alice.Principal, 0o2644, 0o755, 0o777, 0, 0, 0},
		{"no group execute", s.alice.Principal, 0o2644, 0o600, 0o777, 0, 0, entity.ModeSetgid},
		{"group execute given by a list", s.alice.Principal, 0o2644, 0o600, 0o777, 0o755, 0, 0},
		{"group execute the list does not give", s.alice.Principal, 0o2644, 0o755, 0o777, 0o644, 0, entity.ModeSetgid},
		{"group execute given by the list a file stores", s.alice.Principal, 0o2600, 0o605, 0o777, 0, 0o600, 0},
		{"setuid beside it", s.alice.Principal, 0o2600, 0o4605, 0o4777, 0, 0o600, entity.ModeSetuid},
		{"group execute not given by the list a file stores", s.alice.Principal, 0o2600, 0o604, 0o777, 0, 0o600, entity.ModeSetgid},
		{"group execute taken by a list", s.alice.Principal, 0o2755, 0o755, 0o777, 0o644, 0, 0},
		{"the administrator", s.fs.Admin.Principal, 0o6755, 0o700, 0o777, 0, 0, setid},
	} {
		h := s.file(t, c.name, s.alice.Principal, c.was)
		if c.who == s.bob.Principal {
			lets(h, c.was)
		}
		if c.stored != 0 {
			s.must(t, s.setACL(t, proven(s.fs.Admin.Principal, inLab), h, vfs.ACLAccess, entity.ACLFromMode(c.stored, false)))
		}
		staged := -1
		s.on(contenttest.OpTruncate, func(entity.FileID) { staged = int(s.record(t, h).Mode & setid) })
		ch := vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(3).WithMode(c.mode), ModeMask: &c.mask}
		if c.list != 0 {
			ch.ACL = implying(c.list)
		}
		w, err := s.SetAttr(ctx, proven(c.who, inLab), vfs.Target{H: h}, ch)
		s.must(t, err)
		if staged != int(c.want) || w.After.Mode&setid != c.want || w.After.Size != 3 {
			t.Errorf("%s: a truncate of a %o file, its list %o, with mode %o under mask %o and a list of %o: the bits %o as it was staged, mode %o, size %d; want the bits %o, size 3", c.name, c.was, c.stored, c.mode, c.mask, c.list, staged, w.After.Mode, w.After.Size, c.want)
		}
	}
	for _, c := range []struct {
		who             entity.Principal
		was, list, want uint32
	}{
		{s.alice.Principal, 0o2644, 0o755, 0o755},
		{s.alice.Principal, 0o2755, 0o644, 0o644},
		{s.alice.Principal, 0o2644, 0o600, 0o2600},
		{s.bob.Principal, 0o4777, 0o600, 0o600}, // which takes his own write from him
	} {
		h, staged := s.file(t, fmt.Sprintf("%o listed %o", c.was, c.list), s.alice.Principal, c.was), uint32(0)
		if c.who == s.bob.Principal {
			lets(h, c.was)
		}
		s.on(contenttest.OpTruncate, func(entity.FileID) { staged = s.record(t, h).Mode })
		if w, err := s.SetAttr(ctx, proven(c.who, inLab), vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(3), ACL: implying(c.list)}); err != nil || staged != c.want || w.After.Mode != c.want {
			t.Errorf("a truncate of a %o file with a list of %o and no mode: mode %o as it was staged and %o after it, %v; want %o", c.was, c.list, staged, w.After.Mode, err, c.want)
		}
	}
	h, mask := s.file(t, "f", s.alice.Principal, 0o4755), uint32(0o777)
	w, err := s.SetAttr(ctx, proven(s.alice.Principal, inLab), vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o700), ModeMask: &mask})
	if err != nil || w.After.Mode != 0o4700 {
		t.Errorf("mode 700 under mask 777 of a 4755 file, with no truncate: mode %o, %v; want 4700", w.After.Mode, err)
	}
}

// implying is a set of the access list that implies mode.
func implying(mode uint32) *vfs.ACLSet {
	return &vfs.ACLSet{ACL: entity.ACLFromMode(mode, false), Parts: vfs.ACLAccess}
}

// V22: a truncate of an append-only file is refused ErrPerm before the
// engine stages anything, and clears nothing.
func TestATruncateOfAnAppendOnlyFileClearsNothing(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.on(contenttest.OpTruncate, func(entity.FileID) { t.Error("an append-only file's truncate was staged") })
	for _, mode := range []uint32{0o4777, 0o0666} {
		h := s.file(t, fmt.Sprintf("log%o", mode), s.alice.Principal, mode)
		_, err := s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithFlags(entity.FlagAppendOnly), nil, nil, nil)
		s.must(t, err)
		if _, err := s.SetAttr(ctx, proven(s.bob.Principal, inLab), vfs.Target{H: h}, size(0)); !errors.Is(err, vfs.ErrPerm) {
			t.Errorf("truncate of an append-only %o file: %v, want ErrPerm", mode, err)
		}
		if m := s.record(t, h).Mode; m != mode {
			t.Errorf("a refused truncate left mode %o, want %o", m, mode)
		}
	}
}

// A SetAttr whose truncate fails once the store has applied the rest
// answers a PartialError naming what it applied, the mode left set, and
// unwraps to the truncate's error; one changing only the size applies
// nothing, so its failure is the truncate's error alone.
func TestATruncateFailingAfterTheRestReportsWhatWasApplied(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice := proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	gone := vfs.ErrIO
	s.fail(contenttest.OpTruncate, gone)

	_, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(3).WithMode(0o600)})
	var p *vfs.PartialError
	if !errors.As(err, &p) || p.Applied != entity.AttrMode || !errors.Is(err, gone) {
		t.Errorf("a size and mode whose truncate fails: %v, want a PartialError applying the mode alone over %v", err, gone)
	}
	if m := s.record(t, h).Mode; m != 0o600 {
		t.Errorf("the mode after the truncate failed: %o, want 600 as applied", m)
	}
	if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, size(3)); errors.As(err, &p) || !errors.Is(err, gone) {
		t.Errorf("a size alone whose truncate fails: %v, want %v and no PartialError", err, gone)
	}
}

// GetAttr answers the overlay's size when a truncate is pending, and the
// larger of it and the record's when not; its charge raised by the bytes
// pending writes hold past the record's size, no higher than the size; its
// times never move back from the record's, and its version is the record's
// raised by one per pending operation.
func TestGetAttrJoinsTheOverlay(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	share := entity.NewShareID()
	s.content.Bind(share)
	write := func(end int64) func(entity.FileID) error {
		return func(f entity.FileID) error {
			_, err := s.engine.Write(ctx, share, f, end-1, []byte{1}, WriteOpts{})
			return err
		}
	}
	for _, c := range []struct {
		name  string
		stage func(entity.FileID) error
		want  int64
		used  int64
		ops   uint64
	}{
		{"writes past the record", write(2 << 20), 2 << 20, 1<<20 + 1, 1},
		{"writes within the record", write(512 << 10), 1 << 20, 1 << 20, 1},
		{"two writes past the record", func(f entity.FileID) error {
			if err := write(2 << 20)(f); err != nil {
				return err
			}
			return write(3 << 20)(f)
		}, 3 << 20, 1<<20 + 2, 2},
		{"a truncate", func(f entity.FileID) error { return s.engine.Truncate(ctx, share, f, 512<<10) }, 512 << 10, 512 << 10, 1},
		{"nothing pending", func(entity.FileID) error { return nil }, 1 << 20, 1 << 20, 0},
	} {
		// The record's version and change time are past the overlay's,
		// drawn from the wall clock now.
		f := entity.NewFileID()
		s.must(t, c.stage(f))
		rec := vfs.File{ID: f, Share: share, Type: entity.Regular, Size: 1 << 20, Charged: 1 << 20, Version: entity.VersionOf(1 << 62), Change: time.Now().Add(time.Hour)}
		got, err := s.joined(ctx, rec)
		s.must(t, err)
		if want := entity.VersionOf(rec.Version.Counter() + c.ops); got.Size != c.want || got.Version != want || !got.Change.Equal(rec.Change) {
			t.Errorf("%s: size %d version %v ctime %v; want %d, version %v, the record's ctime", c.name, got.Size, got.Version, got.Change, c.want, want)
		}
		if got.Charged != c.used {
			t.Errorf("%s: charged %d, want %d", c.name, got.Charged, c.used)
		}
	}
}

// A record that has applied the first of two pending writes, as a commit
// leaves it before the engine takes the write out, is raised by the one
// pending write it has not applied, not both: the version answered after the
// write leaves the overlay is the same, so it never moves back.
func TestGetAttrRaisesTheVersionByTheWritesNotApplied(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	share, f := entity.NewShareID(), entity.NewFileID()
	s.content.Bind(share)
	_, err := s.engine.Write(ctx, share, f, 0, []byte{1}, WriteOpts{})
	s.must(t, err)
	applied, err := s.engine.Draw(ctx, share, f)
	s.must(t, err)
	_, err = s.engine.Write(ctx, share, f, 1, []byte{1}, WriteOpts{})
	s.must(t, err)
	rec := vfs.File{ID: f, Share: share, Type: entity.Regular, Size: 1, Charged: 1, Version: entity.VersionOf(1 << 62), Applied: applied}
	got, err := s.joined(ctx, rec)
	s.must(t, err)
	if want := entity.VersionOf(rec.Version.Counter() + 1); got.Version != want {
		t.Errorf("one of two pending writes applied: version %v, want %v, the record's raised by one", got.Version, want)
	}
}

// V31: every mutation's WCC is read in the one hold of the file's accept
// lock that makes the change: a write staged while a change waits for the
// lock is in its Before, and one staged after the change answers is in
// neither side.
func TestEveryChangesWCCIsReadInOneHold(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	x := entity.Xattr{Name: []byte("user.k"), Value: []byte("v")}
	for name, change := range map[string]func(vfs.Target) (vfs.WCC, error){
		"SetAttr": func(t vfs.Target) (vfs.WCC, error) {
			return s.SetAttr(ctx, admin, t, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o600)})
		},
		"SetACL": func(t vfs.Target) (vfs.WCC, error) {
			return s.SetACL(ctx, admin, t, entity.ACLFromMode(0o640, false))
		},
		"SetXattr":    func(t vfs.Target) (vfs.WCC, error) { return s.SetXattr(ctx, admin, t, x, vfs.XattrEither) },
		"RemoveXattr": func(t vfs.Target) (vfs.WCC, error) { return s.RemoveXattr(ctx, admin, t, x.Name) },
		"ChangeXattrs": func(t vfs.Target) (vfs.WCC, error) {
			return s.ChangeXattrs(ctx, admin, t, []vfs.Xattr{x})
		},
	} {
		h := s.file(t, name, s.alice.Principal, 0o644)
		id := fileOf(h)
		share, _, perr := h.Parse()
		s.must(t, perr)
		var w vfs.WCC
		var err error
		if name == "RemoveXattr" {
			_, err := s.SetXattr(ctx, admin, vfs.Target{H: h}, x, vfs.XattrEither)
			s.must(t, err)
		}
		unlock, lerr := s.locks.Take(ctx, lockorder.Set{Accept: []lockorder.Key{lockorder.Key(id)}})
		s.must(t, lerr)
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			w, err = change(vfs.Target{H: h})
		}()
		time.Sleep(20 * time.Millisecond)
		_, _ = s.engine.Write(ctx, share, id, 0, []byte("staged while held"), WriteOpts{})
		unlock()
		<-answered
		s.must(t, err)
		if w.Before == nil || w.Before.Size != 17 || w.After.Size != 17 {
			t.Errorf("%s: WCC %+v, want a Before and an After both after the held write", name, w)
		}
		_, _ = s.engine.Write(ctx, share, id, 17, []byte("later"), WriteOpts{})
		if got, _ := s.GetAttr(ctx, admin, h); got.Size == w.After.Size {
			t.Errorf("%s: a later write did not move GetAttr past the WCC", name)
		}
	}
}

// A directory's Before is returned under every profile whose calls change a
// directory: an adapter whose protocol never reports one drops it.
func TestADirectorysBeforeIsReturnedUnderEveryProfile(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	dir, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "d", metadata.Dir(0o755))
	for _, p := range []vfs.Caps{vfs.NFSv3Caps, vfs.NFSv4Caps, vfs.SMBCaps} {
		c := proven(s.fs.Admin.Principal, inLab)
		c.Caps = p
		w, err := s.SetAttr(ctx, c, vfs.Target{H: dir}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o750)})
		s.must(t, err)
		if w.Before == nil || w.Before.ID != fileOf(dir) {
			t.Errorf("under %q: Before %+v, want the directory's", p, w.Before)
		}
	}
}

// A change another client's lease conflicts with is answered ErrDelay while
// open state breaks the lease, and changes nothing.
func TestAChangeWaitsOutAConflictingGrant(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o644)
	f := s.record(t, h)
	c := openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("c"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}
	id, _, err := s.tab.Clients().Connect(ctx, c, nil)
	s.must(t, err)
	who := openstate.Caller{Client: id, Principal: s.alice.Principal, Caps: vfs.SMBCaps}
	res, err := s.tab.Opens().Open(ctx, who, keyOf(f), openstate.OpenRequest{Access: entity.ReadData | entity.WriteData, Want: openstate.GrantRead | openstate.GrantWrite, Lease: openstate.LeaseKey{1}})
	s.must(t, err)
	if res.Grant == nil {
		t.Fatal("open state offered no lease to recall")
	}
	_, err = s.SetAttr(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o600)})
	var delay *vfs.Delay
	if !errors.As(err, &delay) || delay.Cause != vfs.DelayRecall {
		t.Errorf("a chmod under another client's grant: %v, want ErrDelay DelayRecall", err)
	}
	if m := s.record(t, h).Mode; m != 0o644 {
		t.Errorf("the refused chmod left mode %o", m)
	}
}

// A ctime guard that no longer holds refuses the change ErrGuardFailed, an
// ErrInvalid, and the change then changes nothing; one that holds lets it
// through, and a guarded change refused for another reason is ErrInvalid but
// not ErrGuardFailed, so NFSv3 answers it INVAL, not NOT_SYNC.
func TestAStaleGuardChangesNothing(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	stale := s.record(t, h).Change.Add(-time.Second)
	ch := vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o600), Guard: &stale}
	if _, err := s.SetAttr(ctx, admin, vfs.Target{H: h}, ch); !errors.Is(err, vfs.ErrGuardFailed) || !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("a stale guard: %v, want ErrGuardFailed, an ErrInvalid", err)
	}
	link, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "l", metadata.Symlink("f"))
	held := s.record(t, link).Change
	sized := vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(0), Guard: &held}
	if _, err := s.SetAttr(ctx, admin, vfs.Target{H: link}, sized); !errors.Is(err, vfs.ErrInvalid) || errors.Is(err, vfs.ErrGuardFailed) {
		t.Errorf("a symlink's size under a guard that holds: %v, want ErrInvalid and not ErrGuardFailed", err)
	}
	if m := s.record(t, h).Mode; m != 0o644 {
		t.Errorf("a stale guard's change left mode %o", m)
	}
	now := s.record(t, h).Change
	ch.Guard = &now
	if _, err := s.SetAttr(ctx, admin, vfs.Target{H: h}, ch); err != nil {
		t.Errorf("a guard that holds: %v", err)
	}
}

// DeleteOnClose, Suspend and Resume go to an open, ErrInvalid with none, and
// open state refuses an open it does not hold.
func TestDeleteOnCloseGoesThroughAnOpen(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	yes := true
	ch := vfs.AttrChange{DeleteOnClose: &yes}
	if _, err := s.SetAttr(ctx, admin, vfs.Target{H: h}, ch); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("delete on close with no open: %v, want ErrInvalid", err)
	}
	ref := &openstate.OpenRef{Kind: openstate.RefOpened, Open: 42, Handle: h}
	if _, err := s.SetAttr(ctx, admin, vfs.Target{H: h, Open: ref}, ch); !errors.Is(err, vfs.ErrState) {
		t.Errorf("delete on close through an open nobody holds: %v, want ErrState", err)
	}
}

// XattrCreate refuses a name that exists and XattrReplace one that does not;
// removing one not there is ErrNotFound.
func TestXattrModes(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice := proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	x := entity.Xattr{Name: []byte("user.k"), Value: []byte("v")}
	if _, err := s.SetXattr(ctx, alice, vfs.Target{H: h}, x, vfs.XattrReplace); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("replace of a missing xattr: %v", err)
	}
	if _, err := s.SetXattr(ctx, alice, vfs.Target{H: h}, x, vfs.XattrCreate); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetXattr(ctx, alice, vfs.Target{H: h}, x, vfs.XattrCreate); !errors.Is(err, vfs.ErrExist) {
		t.Errorf("create of an existing xattr: %v", err)
	}
	if xs, err := s.Xattrs(ctx, alice, h); err != nil || len(xs) != 1 || string(xs[0].Value) != "v" {
		t.Errorf("Xattrs: %v, %v", xs, err)
	}
	if _, err := s.RemoveXattr(ctx, alice, vfs.Target{H: h}, []byte("user.none")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("remove of a missing xattr: %v", err)
	}
}

// RFC 17 §4.3: SetXattr answers each of the store's bounds with an error of
// its own, one past the bound and not at it, and a refused set stores
// nothing. Under every mode, a name of 256 bytes is ErrNameTooLong, an empty
// name or one holding a NUL ErrInvalid with cause BadName, and a value of 64 KiB
// and a byte ErrInvalid with cause TooBig, never the mode's answer: Create
// names a held name and Replace an absent one. The 129th xattr is ErrNoSpace
// under Either and Create, while Replace still replaces a held name on the
// full file.
func TestXattrBounds(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice := proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	set := func(name string, size int, m vfs.XattrMode) error {
		_, err := s.SetXattr(ctx, alice, vfs.Target{H: h}, vfs.Xattr{Name: []byte(name), Value: make([]byte, size)}, m)
		return err
	}
	long := strings.Repeat("n", 255)
	if err := set(long, 0, vfs.XattrCreate); err != nil {
		t.Errorf("a name of 255 bytes: %v", err)
	}
	if err := set("64k", 64<<10, vfs.XattrCreate); err != nil {
		t.Errorf("a value of 64 KiB: %v", err)
	}
	invalid := func(err error) bool { return errors.Is(err, &vfs.InvalidError{Cause: vfs.BadName}) }
	modes := []struct {
		m           vfs.XattrMode
		what, named string
	}{
		{vfs.XattrEither, "Either", "64k"},
		{vfs.XattrCreate, "Create", "64k"},
		{vfs.XattrReplace, "Replace", "absent"},
	}
	for _, m := range modes {
		for _, c := range []struct {
			what, name string
			size       int
			want       string
			is         func(error) bool
		}{
			{"a name of 256 bytes", long + "n", 0, "ErrNameTooLong", func(err error) bool { return errors.Is(err, vfs.ErrNameTooLong) }},
			{"an empty name", "", 0, "ErrInvalid with cause BadName", invalid},
			{"a name holding a NUL", "a\x00b", 0, "ErrInvalid with cause BadName", invalid},
			{"a value of 64 KiB and a byte", m.named, 64<<10 + 1, "ErrInvalid with cause TooBig", func(err error) bool {
				return errors.Is(err, &vfs.InvalidError{Cause: vfs.TooBig})
			}},
		} {
			if err := set(c.name, c.size, m.m); !c.is(err) {
				t.Errorf("%s, %s: %v, want %s", m.what, c.what, err, c.want)
			}
		}
	}
	// The two set above, then the rest up to the bound.
	for i := 2; i < xattrsPerFile-1; i++ {
		s.must(t, set(fmt.Sprintf("k%04d", i), 0, vfs.XattrEither))
	}
	if err := set("last", 0, vfs.XattrCreate); err != nil {
		t.Errorf("xattr %d, the last the bound allows: %v", xattrsPerFile, err)
	}
	for _, m := range modes[:2] {
		if err := set("past", 0, m.m); !errors.Is(err, vfs.ErrNoSpace) {
			t.Errorf("%s, xattr %d, past the bound: %v, want ErrNoSpace", m.what, xattrsPerFile+1, err)
		}
	}
	if err := set(long, 1, vfs.XattrReplace); err != nil {
		t.Errorf("replacing a held name on a full file: %v", err)
	}
	xs, err := s.Xattrs(ctx, alice, h)
	s.must(t, err)
	held := map[string]int{}
	for _, x := range xs {
		held[string(x.Name)] = len(x.Value)
	}
	if len(held) != xattrsPerFile || held[long] != 1 || held["64k"] != 64<<10 {
		t.Errorf("the file holds %d xattrs, the 255-byte name's value of %d bytes and 64k's of %d; want %d, 1 and 65536", len(held), held[long], held["64k"], xattrsPerFile)
	}
}

// RFC 7 §2.7: a list of xattrs without their values, and the values of those
// listed, are for whoever may read them, as Xattrs is; a pseudo directory holds
// none, and a file the store does not hold is stale.
func TestXattrsListedWithoutTheirValues(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice, bob := proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o600)
	s.must(t, errOf(s.SetXattr(ctx, alice, vfs.Target{H: h}, vfs.Xattr{Name: []byte("k"), Value: []byte("value")}, vfs.XattrEither)))
	pseudo, _, err := s.Root(ctx, vfs.Call{}, vfs.ShareRef{})
	s.must(t, err)
	for _, c := range []struct {
		name string
		call vfs.Call
		h    vfs.Handle
		held int
		want error
	}{
		{"the owner", alice, h, 1, nil},
		{"one the file grants nothing", bob, h, 0, vfs.ErrAccess},
		{"the pseudo-root", bob, pseudo, 0, nil},
		{"a file that is gone", alice, entity.NewHandle(s.share, entity.NewFileID()), 0, vfs.ErrStale},
	} {
		sizes, more, err := s.XattrSizes(ctx, c.call, c.h, nil, 100)
		if !errors.Is(err, c.want) || more || len(sizes) != c.held || c.held > 0 && (string(sizes[0].Name) != "k" || sizes[0].Size != 5) {
			t.Errorf("%s: XattrSizes answered %v, %v, %v; want %d, %v", c.name, sizes, more, err, c.held, c.want)
		}
		xs, err := s.XattrValues(ctx, c.call, c.h, []vfs.XattrSize{{Name: []byte("k"), Size: 5}})
		if !errors.Is(err, c.want) || len(xs) != c.held || c.held > 0 && string(xs[0].Value) != "value" {
			t.Errorf("%s: XattrValues answered %v, %v; want %d, %v", c.name, xs, err, c.held, c.want)
		}
	}
}

// xattrsPerFile is RFC 13's bound on a file's xattrs.
const xattrsPerFile = 1024

// RFC 17 §4.3: SetXattr and RemoveXattr on a handle whose file the store
// does not hold are ErrStale, never ErrNotFound, which an adapter answers as
// the name's absence.
func TestXattrsOfAGoneFileAreStale(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	gone := entity.NewHandle(s.share, entity.NewFileID())
	x := vfs.Xattr{Name: []byte("user.k"), Value: []byte("v")}
	for name, err := range map[string]error{
		"SetXattr, Replace": errOf(s.SetXattr(ctx, admin, vfs.Target{H: gone}, x, vfs.XattrReplace)),
		"SetXattr, Either":  errOf(s.SetXattr(ctx, admin, vfs.Target{H: gone}, x, vfs.XattrEither)),
		"RemoveXattr":       errOf(s.RemoveXattr(ctx, admin, vfs.Target{H: gone}, x.Name)),
		"ChangeXattrs":      errOf(s.ChangeXattrs(ctx, admin, vfs.Target{H: gone}, []vfs.Xattr{x})),
	} {
		if !errors.Is(err, vfs.ErrStale) || errors.Is(err, vfs.ErrNotFound) {
			t.Errorf("%s on a file the store does not hold: %v, want ErrStale, never ErrNotFound", name, err)
		}
	}
}

// Access is what the caller is granted of what it asks, nothing more; in a
// pseudo directory, reading and traversing it. A pseudo directory refuses
// every change ErrReadOnly, and its ACL reads as the access list mode 0555
// implies, carrying the defaulted flag, and an empty audit list, for an
// admin as for any caller.
func TestAccessAndThePseudoFilesystem(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	bob := proven(s.bob.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	if got, err := s.Access(ctx, bob, h, nil, entity.ReadData|entity.WriteData); err != nil || got != entity.ReadData {
		t.Errorf("bob on alice's 0644 file: %v, %v; want read only", got, err)
	}
	root, _, err := s.Root(ctx, vfs.Call{}, vfs.ShareRef{})
	s.must(t, err)
	if got, err := s.Access(ctx, bob, root, nil, entity.ListDirectory|entity.AddFile); err != nil || got != entity.ListDirectory {
		t.Errorf("Access in the pseudo-root: %v, %v", got, err)
	}
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: root}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o777)}); !errors.Is(err, vfs.ErrReadOnly) {
		t.Errorf("SetAttr in the pseudo-root: %v, want ErrReadOnly", err)
	}
	if acl, err := s.GetACL(ctx, bob, vfs.Target{H: root}, vfs.ACLAccess); err != nil || acl.ACL.Mode(entity.Principal{}) != 0o555 {
		t.Errorf("GetACL in the pseudo-root: %v, %v", acl.ACL, err)
	}
	for name, c := range map[string]vfs.Call{"bob": bob, "an admin": proven(s.fs.Admin.Principal, inLab)} {
		want := entity.ACLFromMode(0o555, true)
		want.Flags = entity.ACLDefaulted
		if acl, err := s.GetACL(ctx, c, vfs.Target{H: root}, vfs.ACLAccess|vfs.ACLAudit|vfs.ACLListFlags); err != nil || !reflect.DeepEqual(acl, vfs.ACLView{ACL: want}) {
			t.Errorf("%s's read of the pseudo-root's whole ACL: %+v, %v; want %+v", name, acl, err, want)
		}
	}
}

// Every Attributes call is admitted to the handle's share before it reaches
// the store: a caller the share's client rules refuse is refused, whatever
// the call.
func TestEveryAttributesCallIsAdmitted(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o644)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Clients: []entity.ClientRule{
		{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("192.168.0.0/16")}, Access: entity.AccessNone}}}, 0)))
	c := proven(s.alice.Principal, outside)
	tg := vfs.Target{H: h}
	calls := map[string]func() error{
		"GetAttr":       func() error { _, err := s.GetAttr(ctx, c, h); return err },
		"DeletePending": func() error { _, err := s.DeletePending(ctx, c, h); return err },
		"SetAttr":       func() error { _, err := s.SetAttr(ctx, c, tg, size(0)); return err },
		"GetACL":        func() error { _, err := s.GetACL(ctx, c, vfs.Target{H: h}, vfs.ACLAccess); return err },
		"SetACL":        func() error { _, err := s.SetACL(ctx, c, tg, entity.ACLFromMode(0o600, false)); return err },
		"Xattrs":        func() error { _, err := s.Xattrs(ctx, c, h); return err },
		"XattrSizes":    func() error { _, _, err := s.XattrSizes(ctx, c, h, nil, 0); return err },
		"XattrValues":   func() error { _, err := s.XattrValues(ctx, c, h, nil); return err },
		"SetXattr":      func() error { _, err := s.SetXattr(ctx, c, tg, entity.Xattr{Name: []byte("a")}, 0); return err },
		"RemoveXattr":   func() error { _, err := s.RemoveXattr(ctx, c, tg, []byte("a")); return err },
		"ChangeXattrs": func() error {
			_, err := s.ChangeXattrs(ctx, c, tg, []vfs.Xattr{{Name: []byte("a"), Value: []byte("v")}})
			return err
		},
		"Streams": func() error { _, err := s.Streams(ctx, c, h); return err },
		"Access":  func() error { _, err := s.Access(ctx, c, h, nil, entity.ReadData); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s from a refused address: %v, want ErrAccess", name, err)
		}
	}
}

// auditedAttrs is newAttrs over a share whose audit policy records every
// refusal, and the sink recording them.
func auditedAttrs(t *testing.T) (*attrs, *recorder) {
	t.Helper()
	rec := &recorder{}
	s := newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditDenials })
	return &attrs{shares: s,
		alice: s.user(t, "alice", "", s.share, entity.AccessReadWrite),
		bob:   s.user(t, "bob", "", s.share, entity.AccessReadWrite)}, rec
}

// refusals is the access events rec saw refused for op.
func refusals(rec *recorder, op vfs.Op) []vfs.AccessEvent {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var out []vfs.AccessEvent
	for _, e := range rec.got {
		if e.Op == op && !e.Allowed {
			out = append(out, e)
		}
	}
	return out
}

// A chmod, an xattr change and an ACL change refused for want of their
// right are each decided through the chokepoint and audited, naming the
// right asked: write the ACL for a chmod.
func TestARefusedChangeIsAudited(t *testing.T) {
	s, rec := auditedAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o644)
	bob := proven(s.bob.Principal, inLab)
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o777)}); !errors.Is(err, vfs.ErrPerm) {
		t.Errorf("bob's chmod of alice's file: %v, want ErrPerm", err)
	}
	if got := refusals(rec, vfs.OpSetAttr); len(got) != 1 || got[0].Want != entity.WriteACL {
		t.Errorf("the refused chmod's events: %+v, want one asking write the ACL", got)
	}
	if _, err := s.SetXattr(ctx, bob, vfs.Target{H: h}, entity.Xattr{Name: []byte("k"), Value: []byte("v")}, vfs.XattrEither); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("bob's xattr on alice's file: %v, want ErrAccess", err)
	}
	if got := refusals(rec, vfs.OpSetXattr); len(got) != 1 {
		t.Errorf("the refused xattr change's events: %+v, want one", got)
	}
	if _, err := s.ChangeXattrs(ctx, bob, vfs.Target{H: h}, []vfs.Xattr{{Name: []byte("k"), Value: []byte("v")}}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("bob's list of xattrs on alice's file: %v, want ErrAccess", err)
	}
	if got := refusals(rec, vfs.OpChangeXattrs); len(got) != 1 || got[0].Want != entity.WriteNamedAttrs {
		t.Errorf("the refused list of xattrs' events: %+v, want one asking write named attributes", got)
	}
}

// An owner whom an owner-rights entry leaves without write attributes is refused the
// server's time beside its own name as owner, or beside a mode, by the chokepoint,
// which audits it. Catches it judged on write data, as a non-owner's is: the store then
// refuses it, unaudited.
func TestAnOwnersRefusedTimeBesideItsOwnNameOrAModeIsAudited(t *testing.T) {
	s, rec := auditedAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o644)
	acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes, Who: entity.OwnerRights}}}
	s.must(t, errOf(s.SetACL(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: h}, acl)))
	for i, set := range []entity.Attrs{entity.Attrs{}.WithOwner(s.alice.Principal), entity.Attrs{}.WithMode(0o600)} {
		if _, err := s.SetAttr(ctx, proven(s.alice.Principal, inLab), vfs.Target{H: h}, vfs.AttrChange{Attrs: set.WithModifyNow()}); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("alice's change %d without write attributes: %v, want ErrAccess", i, err)
		}
		if got := refusals(rec, vfs.OpSetAttr); len(got) != i+1 || got[i].Want&entity.WriteAttributes == 0 {
			t.Errorf("the refused changes' events after change %d: %+v, want one each, asking write attributes", i, got)
		}
	}
}

// Each attribute asks its own right: a caller an entry grants write the ACL
// changes the mode without owning the file or holding write attributes, and
// not the group, which asks change the owner of a non-owner; a group writer
// sets a time it gives through an open holding write attributes, and not on
// no open.
func TestEachAttributeAsksItsOwnRight(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	acl := entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | entity.ReadACL | entity.WriteACL, Who: s.bob.Principal},
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes | entity.WriteAttributes, Who: entity.Owner},
	}}
	_, err := s.SetACL(ctx, admin, vfs.Target{H: h}, acl)
	s.must(t, err)
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o600)}); err != nil {
		t.Errorf("a chmod by a caller granted write the ACL: %v", err)
	}
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: "2000"}, {Scheme: entity.SchemeSID, Value: "sid-staff"}}}
	s.must(t, errOf(s.cp.PutGroup(ctx, staff, 0, entity.Alloc{})))
	s.must(t, s.cp.AddMember(ctx, entity.Membership{Group: staff.Principal, Member: s.bob.Principal}))
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithGroup(staff.Principal)}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a chgrp by a non-owner granted write the ACL, not change the owner: %v, want ErrAccess", err)
	}

	g := s.file(t, "g", s.alice.Principal, 0o664)
	_, err = s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, g, entity.Attrs{}.WithGroup(staff.Principal), nil, nil, nil)
	s.must(t, err)
	at := time.Unix(1_900_000_000, 0)
	touch := vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(at)}
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: g}, touch); err == nil {
		t.Error("a group writer set a time it gave on no open")
	}
	id, _, err := s.tab.Clients().Connect(ctx, openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}, nil)
	s.must(t, err)
	who := openstate.Caller{Client: id, Principal: s.bob.Principal, Caps: vfs.SMBCaps}
	res, err := s.tab.Opens().Open(ctx, who, keyOf(s.record(t, g)), openstate.OpenRequest{Access: entity.ReadData | entity.WriteData | entity.WriteAttributes})
	s.must(t, err)
	viaOpen := bob
	viaOpen = smbCall(viaOpen)
	viaOpen.Client = id
	ref := &openstate.OpenRef{Kind: openstate.RefOpened, State: res.Open.Ref, Open: res.Open.ID, Handle: g}
	if _, err := s.SetAttr(ctx, viaOpen, vfs.Target{H: g, Open: ref}, touch); err != nil {
		t.Errorf("a group writer's time set through its open: %v", err)
	}
	if got := s.record(t, g).Modify; !got.Equal(at) {
		t.Errorf("the time set through the open left Modify %v, want %v", got, at)
	}
	// The open's grant, not the caller's rights on the file, decides: a
	// read-only open of g sets no time, the group writer's or the owner's.
	ro, err := s.tab.Opens().Open(ctx, who, keyOf(s.record(t, g)), openstate.OpenRequest{Access: entity.ReadData})
	s.must(t, err)
	roRef := &openstate.OpenRef{Kind: openstate.RefOpened, State: ro.Open.Ref, Open: ro.Open.ID, Handle: g}
	if _, err := s.SetAttr(ctx, viaOpen, vfs.Target{H: g, Open: roRef}, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(at.Add(time.Hour))}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a group writer's time set through a read-only open: %v, want ErrAccess", err)
	}
	if got := s.record(t, g).Modify; !got.Equal(at) {
		t.Errorf("a refused time set through a read-only open left Modify %v, want %v", got, at)
	}
	aliceWho := openstate.Caller{Client: id, Principal: s.alice.Principal, Caps: vfs.SMBCaps}
	mine, err := s.tab.Opens().Open(ctx, aliceWho, keyOf(s.record(t, g)), openstate.OpenRequest{Access: entity.ReadData})
	s.must(t, err)
	alice := proven(s.alice.Principal, inLab)
	alice = smbCall(alice)
	alice.Client = id
	mineRef := &openstate.OpenRef{Kind: openstate.RefOpened, State: mine.Open.Ref, Open: mine.Open.ID, Handle: g}
	if _, err := s.SetAttr(ctx, alice, vfs.Target{H: g, Open: mineRef}, touch); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("the owner's time set through her read-only open: %v, want ErrAccess", err)
	}
	res, err = s.tab.Opens().Open(ctx, who, keyOf(s.record(t, h)), openstate.OpenRequest{Access: entity.ReadData})
	s.must(t, err)
	ref = &openstate.OpenRef{Kind: openstate.RefOpened, State: res.Open.Ref, Open: res.Open.ID, Handle: h}
	if _, err := s.SetAttr(ctx, viaOpen, vfs.Target{H: h, Open: ref}, touch); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a time set through a read-only open by a caller the file grants no write attributes: %v, want ErrAccess", err)
	}
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(s.bob.Principal)}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a chown by a caller granted no change the owner: %v, want ErrAccess", err)
	}
}

// RFC 7 §7.7: a writer sets a file's times to the server's on write data
// alone, on no open and through an open granting it without write
// attributes, and one an ACL grants write data without write attributes as
// well; a time it gives is still ErrPerm, and a caller granted no write sets
// neither.
func TestAWriterSetsTheServersTimeOnWriteData(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: "2000"}, {Scheme: entity.SchemeSID, Value: "sid-staff"}}}
	s.must(t, errOf(s.cp.PutGroup(ctx, staff, 0, entity.Alloc{})))
	s.must(t, s.cp.AddMember(ctx, entity.Membership{Group: staff.Principal, Member: s.bob.Principal}))
	g := s.file(t, "g", s.alice.Principal, 0o664)
	s.must(t, errOf(s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, g, entity.Attrs{}.WithGroup(staff.Principal), nil, nil, nil)))
	acl := s.file(t, "acl", s.alice.Principal, 0o644)
	s.must(t, errOf(s.SetACL(ctx, admin, vfs.Target{H: acl}, entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes, Who: s.bob.Principal},
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes | entity.WriteAttributes, Who: entity.Owner},
	}})))
	past := time.Unix(1_000_000_000, 0)
	for _, h := range []vfs.Handle{g, acl} {
		s.must(t, errOf(s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithModify(past), nil, nil, nil)))
	}
	now := vfs.AttrChange{Attrs: entity.Attrs{}.WithModifyNow()}
	for name, h := range map[string]vfs.Handle{"the 0664 group writer": g, "the ACL's writer": acl} {
		if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, now); err != nil {
			t.Errorf("%s's set of Modify to the server's time: %v, want allowed", name, err)
		}
		if got := s.record(t, h).Modify; !got.After(past) {
			t.Errorf("%s's set of Modify to the server's time left %v, want past %v", name, got, past)
		}
		if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(past)}); !errors.Is(err, vfs.ErrPerm) && !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s's set of Modify to a time it gives: %v, want refused", name, err)
		}
	}
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: g}, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(past)}); !errors.Is(err, vfs.ErrPerm) {
		t.Errorf("the 0664 group writer's set of Modify to a time it gives: %v, want ErrPerm", err)
	}

	id, _, err := s.tab.Clients().Connect(ctx, openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}, nil)
	s.must(t, err)
	who := openstate.Caller{Client: id, Principal: s.bob.Principal, Caps: vfs.SMBCaps}
	res, err := s.tab.Opens().Open(ctx, who, keyOf(s.record(t, g)), openstate.OpenRequest{Access: entity.ReadData | entity.WriteData})
	s.must(t, err)
	viaOpen := smbCall(bob)
	viaOpen.Client = id
	ref := &openstate.OpenRef{Kind: openstate.RefOpened, State: res.Open.Ref, Open: res.Open.ID, Handle: g}
	if _, err := s.SetAttr(ctx, viaOpen, vfs.Target{H: g, Open: ref}, now); err != nil {
		t.Errorf("the group writer's set of Modify to the server's time through an open granting write data alone: %v, want allowed", err)
	}

	carol := s.user(t, "carol", "", s.share, entity.AccessReadWrite)
	if _, err := s.SetAttr(ctx, proven(carol.Principal, inLab), vfs.Target{H: g}, now); !errors.Is(err, vfs.ErrAccess) && !errors.Is(err, vfs.ErrPerm) {
		t.Errorf("a caller granted only read set Modify to the server's time: %v, want refused", err)
	}
}

// Only an admin reads or writes the audit list: the owner reads none back,
// her set carrying audit entries is ErrAccess, and one carrying none, what
// she read back included, keeps the file's, as an admin's does (RFC 19
// §3.5).
func TestOnlyAnAdminReadsOrWritesTheAuditList(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	audited := entity.ACL{
		Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes | entity.WriteAttributes, Who: entity.Owner}},
		Audit:   []entity.ACE{{Type: entity.ACEAudit, Flags: entity.ACESuccessfulAccess | entity.ACEFailedAccess, Mask: entity.ReadData, Who: entity.Everyone}},
	}
	_, err := s.SetACL(ctx, admin, vfs.Target{H: h}, audited)
	s.must(t, err)
	if _, err := s.SetACL(ctx, alice, vfs.Target{H: h}, audited); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("the owner's set carrying audit entries: %v, want ErrAccess", err)
	}
	plain, err := s.GetACL(ctx, alice, vfs.Target{H: h}, vfs.ACLAccess|vfs.ACLAuditIfHeld|vfs.ACLListFlags)
	s.must(t, err)
	if len(plain.ACL.Audit) != 0 {
		t.Errorf("the owner read the audit list: %+v", plain.ACL.Audit)
	}
	if got, err := s.GetACL(ctx, admin, vfs.Target{H: h}, vfs.ACLAccess|vfs.ACLAudit); err != nil || len(got.ACL.Audit) != 1 {
		t.Errorf("the admin's read of the audit list: %+v, %v", got.ACL.Audit, err)
	}
	if _, err := s.SetACL(ctx, alice, vfs.Target{H: h}, plain.ACL); err != nil {
		t.Errorf("the owner's set of what she read back: %v", err)
	}
	if got := s.stored(t, h); len(got.Audit) != 1 {
		t.Errorf("the owner's set erased the audit list: %+v", got.Audit)
	}
	_, err = s.SetACL(ctx, admin, vfs.Target{H: h}, plain.ACL)
	s.must(t, err)
	if got := s.stored(t, h); len(got.Audit) != 1 {
		t.Errorf("the admin's set with no audit entries erased the audit list: %+v", got.Audit)
	}
}

// SetACL is a set of the access list and its flags, and of the audit list
// and its flags when it carries audit entries, so it stores the access
// list's flags it is sent, for the owner as for an admin, and, as the first
// change after an exclusive create, clears the create's verifier for both.
func TestSetACLSetsTheListsItCarries(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
	pub, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "pub", metadata.Dir(0o777))
	for name, c := range map[string]vfs.Call{"the owner": alice, "an admin": admin} {
		ca := vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o644), Verifier: &[8]byte{7}}
		r, err := s.Create(ctx, alice, pub, []byte(name), ca)
		s.must(t, err)
		sent := vfs.ACL{Entries: []entity.ACE{ownerRW}, Flags: entity.ACLProtected}
		if _, err := s.SetACL(ctx, c, vfs.Target{H: r.Handle}, sent); err != nil {
			t.Fatalf("%s's SetACL: %v", name, err)
		}
		if got := s.stored(t, r.Handle); got.Flags != entity.ACLProtected {
			t.Errorf("%s's SetACL of a protected access list stored flags %b, want %b", name, got.Flags, entity.ACLProtected)
		}
		if _, err := s.Create(ctx, alice, pub, []byte(name), ca); !errors.Is(err, vfs.ErrExist) {
			t.Errorf("an exclusive create's retry after %s's SetACL: %v, want ErrExist, the verifier cleared", name, err)
		}
	}
}

// countingChecks is open state's checks, counting the changes it is asked
// to judge.
type countingChecks struct {
	openstate.Checks
	changes atomic.Int32
}

func (c *countingChecks) CheckChange(ctx context.Context, who openstate.Caller, f openstate.FileKey, via *openstate.OpenRef, k openstate.ChangeMask) error {
	c.changes.Add(1)
	return c.Checks.CheckChange(ctx, who, f, via, k)
}

// An ACL set the store could not store as given is ErrInvalid before open
// state is asked to judge it, so it recalls no other client's grant: one
// naming no list, one holding an entry of the wrong list, and one past RFC
// 19 §2.8's limit, through SetAttr, and the last two through SetACL, an
// admin's included.
func TestAMalformedACLSetRecallsNothing(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	before := s.stored(t, h)
	cc := &countingChecks{Checks: s.checks}
	s.checks = cc
	over := vfs.ACL{Entries: slices.Repeat([]entity.ACE{ownerRW}, entity.MaxACEs+1)}
	wrong := vfs.ACL{Entries: []entity.ACE{everyoneAudit}}
	for name, set := range map[string]vfs.ACLSet{
		"naming no list":                     {ACL: over, Parts: vfs.ACLListFlags},
		"holding an entry of the wrong list": {ACL: wrong, Parts: vfs.ACLAccess},
		"past the entry limit":               {ACL: over, Parts: vfs.ACLAccess},
	} {
		if err := s.setACL(t, admin, h, set.Parts, set.ACL); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("a set %s: %v, want ErrInvalid", name, err)
		}
	}
	for name, acl := range map[string]vfs.ACL{"holding an entry of the wrong list": wrong, "past the entry limit": over} {
		if _, err := s.SetACL(ctx, admin, vfs.Target{H: h}, acl); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("an admin's SetACL %s: %v, want ErrInvalid", name, err)
		}
	}
	if n := cc.changes.Load(); n != 0 {
		t.Errorf("the malformed sets asked open state %d times, want never", n)
	}
	if got := s.stored(t, h); !reflect.DeepEqual(got, before) {
		t.Errorf("the malformed sets left %+v, want %+v", got, before)
	}
}

// A GetACL names a list (RFC 7 §2.6): one naming none, the flags alone or
// the audit list where held alone, is ErrInvalid, for a caller the file
// grants nothing as for an admin, and in a pseudo directory.
func TestAGetACLNamingNoListIsInvalid(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o600)
	root, _, err := s.Root(ctx, vfs.Call{}, vfs.ShareRef{})
	s.must(t, err)
	for name, c := range map[string]vfs.Call{"bob": bob, "an admin": admin} {
		for _, parts := range []vfs.ACLParts{0, vfs.ACLListFlags, vfs.ACLAuditIfHeld} {
			if got, err := s.GetACL(ctx, c, vfs.Target{H: h}, parts); !errors.Is(err, vfs.ErrInvalid) {
				t.Errorf("%s's GetACL of parts %b: %+v, %v; want ErrInvalid", name, parts, got, err)
			}
			if got, err := s.GetACL(ctx, c, vfs.Target{H: root}, parts); !errors.Is(err, vfs.ErrInvalid) {
				t.Errorf("%s's GetACL of parts %b in the pseudo-root: %+v, %v; want ErrInvalid", name, parts, got, err)
			}
		}
	}
}

// ownerRW and everyoneAudit are an access entry and an audit entry the ACL
// tests set.
var (
	ownerRW       = entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes | entity.WriteAttributes, Who: entity.Owner}
	everyoneAudit = entity.ACE{Type: entity.ACEAudit, Flags: entity.ACEFailedAccess, Mask: entity.ReadData, Who: entity.Everyone}
)

// setACL sets the parts named of acl on h through SetAttr, as c.
func (s *attrs) setACL(t *testing.T, c vfs.Call, h vfs.Handle, parts vfs.ACLParts, acl vfs.ACL) error {
	_, err := s.SetAttr(t.Context(), c, vfs.Target{H: h}, vfs.AttrChange{ACL: &vfs.ACLSet{ACL: acl, Parts: parts}})
	return err
}

// GetACL returns the parts named and nothing else (RFC 17 §3.1): the
// administrator reads the audit list with its own flags, the owner is
// refused it, and the owner's read of it where held is the access list alone.
func TestGetACLReturnsThePartsNamed(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	whole := vfs.ACL{Entries: []entity.ACE{ownerRW}, Flags: entity.ACLProtected, Audit: []entity.ACE{everyoneAudit}, AuditFlags: entity.ACLDefaulted}
	s.must(t, s.setACL(t, admin, h, vfs.ACLAccess|vfs.ACLAudit|vfs.ACLListFlags, whole))
	got, err := s.GetACL(ctx, admin, vfs.Target{H: h}, vfs.ACLAudit|vfs.ACLListFlags)
	if want := (vfs.ACL{Audit: whole.Audit, AuditFlags: whole.AuditFlags}); err != nil || !reflect.DeepEqual(got.ACL, want) {
		t.Errorf("the administrator's read of the audit list: %+v, %v; want %+v", got.ACL, err, want)
	}
	if _, err := s.GetACL(ctx, alice, vfs.Target{H: h}, vfs.ACLAudit); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("the owner's read of the audit list: %v, want ErrAccess", err)
	}
	got, err = s.GetACL(ctx, alice, vfs.Target{H: h}, vfs.ACLAccess|vfs.ACLAuditIfHeld)
	if want := (vfs.ACL{Entries: whole.Entries}); err != nil || !reflect.DeepEqual(got.ACL, want) {
		t.Errorf("the owner's read of the access list and the audit list where held: %+v, %v; want %+v", got.ACL, err, want)
	}
}

// An ACL set through SetAttr changes the parts it names and keeps the rest
// (RFC 21 §11.3): a set of the access list alone keeps the stored audit
// list for the owner and for the administrator, only a set naming the audit
// list replaces it, which the owner is refused, and no set names the audit
// list where held.
func TestAnACLSetKeepsTheAuditListUnlessItNamesIt(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	want := vfs.ACL{Entries: []entity.ACE{ownerRW}, Audit: []entity.ACE{everyoneAudit}, AuditFlags: entity.ACLProtected}
	s.must(t, s.setACL(t, admin, h, vfs.ACLAccess|vfs.ACLAudit|vfs.ACLListFlags, want))
	for name, c := range map[string]vfs.Call{"the owner": alice, "the administrator": admin} {
		if err := s.setACL(t, c, h, vfs.ACLAccess, vfs.ACL{Entries: want.Entries}); err != nil {
			t.Errorf("a set of the access list alone by %s: %v", name, err)
		}
		if got := s.stored(t, h); !reflect.DeepEqual(got, want) {
			t.Errorf("a set of the access list alone by %s left %+v, want the audit list and its flags kept: %+v", name, got, want)
		}
	}
	if err := s.setACL(t, alice, h, vfs.ACLAccess|vfs.ACLAudit, vfs.ACL{Entries: want.Entries}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("the owner's set naming the audit list: %v, want ErrAccess", err)
	}
	if err := s.setACL(t, admin, h, vfs.ACLAccess|vfs.ACLAuditIfHeld, vfs.ACL{Entries: want.Entries}); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("a set naming the audit list where held: %v, want ErrInvalid", err)
	}
	if got := s.stored(t, h); !reflect.DeepEqual(got, want) {
		t.Errorf("the refused sets left %+v, want %+v", got, want)
	}
	s.must(t, s.setACL(t, admin, h, vfs.ACLAudit, vfs.ACL{}))
	want.Audit = nil
	if got := s.stored(t, h); !reflect.DeepEqual(got, want) {
		t.Errorf("the administrator's set of an empty audit list left %+v, want %+v", got, want)
	}
	// Under an admission narrowed to read-only the administrator reads the
	// audit list and no longer sets it (RFC 19 §3.5).
	s.must(t, s.setACL(t, admin, h, vfs.ACLAudit, vfs.ACL{Audit: []entity.ACE{everyoneAudit}}))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, ReadOnly: true}, policyVersion(t, s.cp, s.share))))
	if got, err := s.GetACL(ctx, admin, vfs.Target{H: h}, vfs.ACLAudit); err != nil || len(got.ACL.Audit) != 1 {
		t.Errorf("the administrator's read of the audit list on a read-only share: %+v, %v", got.ACL.Audit, err)
	}
	if err := s.setACL(t, admin, h, vfs.ACLAudit, vfs.ACL{}); !errors.Is(err, vfs.ErrReadOnly) {
		t.Errorf("the administrator's set of the audit list on a read-only share: %v, want ErrReadOnly", err)
	}
	if got := s.stored(t, h); len(got.Audit) != 1 {
		t.Errorf("the set refused on a read-only share left the audit list %+v", got.Audit)
	}
}

// An attribute change carrying an ACL asks, through the chokepoint, write
// the ACL beside the attributes' rights, and the system-security right for
// the audit list: a caller granted write attributes alone is refused, the
// refusal names the rights asked, and neither the time nor the ACL changes.
func TestAnAttributeChangeCarryingAnACLAsksItsRights(t *testing.T) {
	s, rec := auditedAttrs(t)
	ctx := t.Context()
	admin, alice, bob := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	held := []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | entity.WriteAttributes, Who: s.bob.Principal}, ownerRW}
	s.must(t, s.setACL(t, admin, h, vfs.ACLAccess, vfs.ACL{Entries: held}))
	at := time.Unix(1_900_000_000, 0)
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(at)}); err != nil {
		t.Fatalf("a time set by a caller granted write attributes: %v", err)
	}
	change := vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(at.Add(time.Hour)), ACL: &vfs.ACLSet{ACL: vfs.ACL{Entries: []entity.ACE{ownerRW}}, Parts: vfs.ACLAccess}}
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, change); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a time set carrying an ACL by a caller without write the ACL: %v, want ErrAccess", err)
	}
	if err := s.setACL(t, alice, h, vfs.ACLAudit, vfs.ACL{Audit: []entity.ACE{everyoneAudit}}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("the owner's set of the audit list: %v, want ErrAccess", err)
	}
	got := refusals(rec, vfs.OpSetAttr)
	if len(got) != 2 || got[0].Want != entity.WriteAttributes|entity.WriteACL || got[1].Want != entity.SystemSecurity {
		t.Errorf("the refused changes' events: %+v, want one asking write attributes and write the ACL, then one asking system security", got)
	}
	if f, acl := s.record(t, h), s.stored(t, h); !f.Modify.Equal(at) || !reflect.DeepEqual(acl, vfs.ACL{Entries: held}) {
		t.Errorf("the refused changes left mtime %v and ACL %+v, want %v and %+v", f.Modify, acl, at, held)
	}
}

// V48: a mode sent with an access list stores the list as sent, with setuid from
// the mode and the permission bits the list's own (RFC 19 §4.3); a mode
// under a mask changes only the mask's bits, and a zero mask none.
func TestSetAttrCarriesTheACLAndTheModeMask(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice := proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	sent := []entity.ACE{
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.Execute, Who: entity.Owner},
		{Type: entity.ACEAllow, Mask: entity.ReadData, Who: entity.Everyone},
	}
	// With an ACL stored, which a chmod alone would merge into: the list
	// implies 0744, which a merge of 0750 would cut to 0740.
	s.must(t, s.setACL(t, alice, h, vfs.ACLAccess, entity.ACLFromMode(0o644, false)))
	w, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o4750), ACL: &vfs.ACLSet{ACL: vfs.ACL{Entries: sent}, Parts: vfs.ACLAccess}})
	if err != nil || w.After.Mode != 0o4744 {
		t.Fatalf("mode 04750 with an access list: mode %o, %v; want 4744, setuid and the list's own bits", w.After.Mode, err)
	}
	if got := s.stored(t, h); !reflect.DeepEqual(got.Entries, sent) {
		t.Errorf("mode 04750 with an access list stored %+v, want the list as sent %+v", got.Entries, sent)
	}
	g := s.file(t, "g", s.alice.Principal, 0o644)
	for _, c := range []struct{ mode, mask, want uint32 }{{0o050, 0o070, 0o654}, {0o777, 0, 0o654}} {
		w, err := s.SetAttr(ctx, alice, vfs.Target{H: g}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(c.mode), ModeMask: &c.mask})
		if err != nil || w.After.Mode != c.want {
			t.Errorf("mode %o under mask %o: mode %o, %v; want %o", c.mode, c.mask, w.After.Mode, err, c.want)
		}
	}
	if _, err := s.SetAttr(ctx, alice, vfs.Target{H: g}, vfs.AttrChange{ModeMask: new(uint32)}); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("a mode mask with no mode: %v, want ErrInvalid", err)
	}
}

// A change of flags under a mask changes those flags alone and is judged on
// the flags it leaves: an unprivileged caller's naming immutable is ErrPerm.
// A mask with no flags is refused.
func TestSetAttrCarriesTheFlagMask(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice := proven(s.alice.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	const locked = entity.FlagImmutable
	for _, c := range []struct {
		name string
		a    vfs.Attrs
		err  error
		want entity.FileFlags
	}{
		{"hidden, unmasked", vfs.Attrs{}.WithFlags(vfs.FlagHidden), nil, vfs.FlagHidden},
		{"sparse set", vfs.Attrs{}.WithFlagsIn(vfs.FlagSparse, vfs.FlagSparse), nil, vfs.FlagHidden | vfs.FlagSparse},
		{"hidden cleared", vfs.Attrs{}.WithFlagsIn(0, vfs.FlagHidden), nil, vfs.FlagSparse},
		{"immutable set", vfs.Attrs{}.WithFlagsIn(locked, locked), vfs.ErrPerm, vfs.FlagSparse},
		{"immutable outside the mask", vfs.Attrs{}.WithFlagsIn(locked, vfs.FlagSparse), nil, 0},
		{"a mask with no flags", vfs.Attrs{FlagMask: new(entity.FileFlags)}, vfs.ErrInvalid, 0},
	} {
		w, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: c.a})
		if !errors.Is(err, c.err) || err == nil && w.After.Flags != c.want {
			t.Errorf("%s: flags %b, %v; want %b, %v", c.name, w.After.Flags, err, c.want, c.err)
		}
		if got := s.record(t, h).Flags; got != c.want {
			t.Errorf("%s: stored flags %b, want %b", c.name, got, c.want)
		}
	}
}

// Naming the sparse marker on a directory, set or cleared, is ErrIsDir as a
// TypeError before open state is asked to judge it, so it recalls no other
// client's grant, and a hidden change beside it is not made.
func TestSetAttrRefusesSparseOnADirectory(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	dir, before := s.fs.Create(t, s.fs.Admin, s.fs.Root, "d", metadata.Dir(0o755))
	cc := &countingChecks{Checks: s.checks}
	s.checks = cc
	for name, flags := range map[string]entity.FileFlags{"set": vfs.FlagHidden | vfs.FlagSparse, "cleared": vfs.FlagHidden} {
		a := vfs.Attrs{}.WithFlagsIn(flags, vfs.FlagHidden|vfs.FlagSparse)
		_, err := s.SetAttr(ctx, admin, vfs.Target{H: dir}, vfs.AttrChange{Attrs: a})
		if want := (&vfs.TypeError{Err: vfs.ErrIsDir}); !errors.Is(err, want) {
			t.Errorf("sparse %s on a directory beside hidden: %v, want %v", name, err, want)
		}
		if got := s.record(t, dir); got.Flags != 0 || got.Version != before.Version {
			t.Errorf("sparse %s on a directory left flags %b at version %v, want none at %v", name, got.Flags, got.Version, before.Version)
		}
	}
	if n := cc.changes.Load(); n != 0 {
		t.Errorf("sparse on a directory asked open state %d times, want never", n)
	}
}

// Two callers changing different flags of one file at once both take effect.
func TestTwoCallersChangeDifferentFlags(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o644)
	callers := map[entity.FileFlags]vfs.Call{
		vfs.FlagHidden: proven(s.alice.Principal, inLab),
		vfs.FlagSparse: proven(s.fs.Admin.Principal, inLab),
	}
	const rounds = 100
	for i := range rounds {
		want := [...]entity.FileFlags{vfs.FlagHidden | vfs.FlagSparse, 0}[i%2]
		var wg sync.WaitGroup
		start := make(chan struct{})
		for flag, c := range callers {
			wg.Go(func() {
				<-start
				if _, err := s.SetAttr(ctx, c, vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithFlagsIn(want, flag)}); err != nil {
					t.Errorf("round %d: a change of flag %b: %v", i, flag, err)
				}
			})
		}
		close(start)
		wg.Wait()
		if got := s.record(t, h).Flags; got != want {
			t.Fatalf("round %d: two callers changing one flag each left flags %b, want %b", i, got, want)
		}
	}
}

// changeIn names an ACL set to open state as a change of security, and
// judges a masked mode by the bits its mask names.
func TestChangeInJudgesTheACLSetAndTheMaskedMode(t *testing.T) {
	const security = openstate.ChangeAttrs | openstate.ChangeSecurity
	perm, all := entity.ModeRWX, entity.ModePerm
	for _, c := range []struct {
		name string
		ch   vfs.AttrChange
		want openstate.ChangeMask
	}{
		{"nothing", vfs.AttrChange{}, 0},
		{"an ACL set alone", vfs.AttrChange{ACL: &vfs.ACLSet{Parts: vfs.ACLAccess}}, security},
		{"setuid outside the mask", vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o4755), ModeMask: &perm}, security},
		{"setuid inside the mask", vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o4755), ModeMask: &all}, security | openstate.ChangeSetID},
	} {
		if got := changeIn(c.ch); got != c.want {
			t.Errorf("%s: %b, want %b", c.name, got, c.want)
		}
	}
}

// A create carries its ACL set and its umask into the create's transaction
// (RFC 19 §4.4): naming the audit list without the system-security right is
// ErrAccess and creates nothing; an access list alone takes the inherited
// one's place, keeps the inherited audit list and gives the mode its bits,
// the umask ignored; with only the audit list inherited, or nothing, and
// nothing sent the file takes the mode sent with the umask applied, and its
// owner reads and writes it.
func TestACreateCarriesItsACLSetAndUmask(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
	d, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "audited", metadata.Dir(0o777))
	inherits := entity.ACEFileInherit | entity.ACEDirInherit
	passed := everyoneAudit
	passed.Flags |= inherits
	s.must(t, s.setACL(t, admin, d, vfs.ACLAccess|vfs.ACLAudit, vfs.ACL{
		Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ModeRights(7, true), Who: entity.Everyone}},
		Audit:   []entity.ACE{passed},
	}))
	sent := []entity.ACE{
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData, Who: entity.Owner},
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData, Who: entity.OwnerGroup},
	}
	args := func(mode uint32, parts vfs.ACLParts, acl vfs.ACL) vfs.CreateArgs {
		return vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(mode), Umask: 0o022, ACL: &vfs.ACLSet{ACL: acl, Parts: parts}}
	}
	_, err := s.Create(ctx, alice, d, []byte("refused"), args(0o644, vfs.ACLAccess|vfs.ACLAudit, vfs.ACL{Entries: sent, Audit: []entity.ACE{everyoneAudit}}))
	if !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a create carrying audit entries by a caller without the system-security right: %v, want ErrAccess", err)
	}
	if _, _, err := s.Lookup(ctx, admin, d, []byte("refused")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("the refused create left its name: %v, want ErrNotFound", err)
	}
	r, err := s.Create(ctx, admin, d, []byte("listed"), args(0o644, vfs.ACLAccess, vfs.ACL{Entries: sent}))
	s.must(t, err)
	kept := everyoneAudit
	if got, want := s.stored(t, r.Handle), (vfs.ACL{Entries: sent, Audit: []entity.ACE{kept}}); r.File.Mode != 0o660 || !reflect.DeepEqual(got, want) {
		t.Errorf("the administrator's create with an access list: mode %o and ACL %+v; want 660, the list's own bits, and %+v", r.File.Mode, got, want)
	}
	r, err = s.Create(ctx, alice, d, []byte("audited"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666), Umask: 0o022})
	s.must(t, err)
	if got, want := s.stored(t, r.Handle), (vfs.ACL{Entries: entity.ACLFromMode(0o644, false).Entries, Flags: entity.ACLDefaulted, Audit: []entity.ACE{kept}}); r.File.Mode != 0o644 || !reflect.DeepEqual(got, want) {
		t.Errorf("a create with mode 0666 and umask 022 inheriting only an audit entry: mode %o and ACL %+v; want 644 and %+v", r.File.Mode, got, want)
	}
	if got, err := s.Access(ctx, alice, r.Handle, nil, entity.ReadData|entity.WriteData); err != nil || got != entity.ReadData|entity.WriteData {
		t.Errorf("the owner's read and write of her file inheriting only an audit entry: %#x, %v; want both", got, err)
	}
	pub, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "pub", metadata.Dir(0o777))
	plain, err := s.Create(ctx, alice, pub, []byte("plain"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666), Umask: 0o022})
	if err != nil || plain.File.Mode != 0o644 {
		t.Errorf("a create with mode 0666 and umask 022, nothing inherited: mode %o, %v; want 644", plain.File.Mode, err)
	}
}

// A create whose built list passes RFC 19 §2.8's limit fails ErrNoSpace and
// creates nothing (§4.4); at the limit the list is stored whole.
func TestACreatePastTheEntryLimitIsNoSpace(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
	d, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "wide", metadata.Dir(0o777))
	pass := entity.ACE{Type: entity.ACEAllow, Flags: entity.ACEFileInherit, Mask: entity.ModeRights(7, true), Who: entity.Everyone}
	s.must(t, s.setACL(t, admin, d, vfs.ACLAccess, vfs.ACL{Entries: slices.Repeat([]entity.ACE{pass}, entity.MaxACEs-1)}))
	dir := func(mode uint32) vfs.CreateArgs {
		return vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: entity.Attrs{}.WithMode(mode)}
	}
	// The inherit-only copies and the one entry 0700 implies; 0770 implies two.
	r, err := s.Create(ctx, alice, d, []byte("full"), dir(0o700))
	s.must(t, err)
	if n := len(s.stored(t, r.Handle).Entries); n != entity.MaxACEs {
		t.Errorf("a create at the entry limit stored %d entries, want %d", n, entity.MaxACEs)
	}
	if _, err := s.Create(ctx, alice, d, []byte("over"), dir(0o770)); !errors.Is(err, vfs.ErrNoSpace) {
		t.Errorf("a create one entry past the limit: %v, want ErrNoSpace", err)
	}
	if _, _, err := s.Lookup(ctx, admin, d, []byte("over")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("the create past the limit left its name: %v, want ErrNotFound", err)
	}
}

// A chown by a caller other than the file's owner asks change the owner
// first (RFC 19 §3.1), refused ErrAccess without it; holding it from an ACL
// entry, an unprivileged caller may take the file and may not give it to
// another principal, refused ErrPerm (RFC 7 §7.4).
func TestAChownHoldingTheRightNamesOnlyTheCaller(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	carol := s.user(t, "carol", "", s.share, entity.AccessReadWrite)
	for _, row := range []struct {
		name  string
		right entity.AccessMask
		to    entity.Principal
		want  error
		owner entity.Principal
	}{
		{"bob holding change the owner gives alice's file to carol", entity.WriteOwner, carol.Principal, vfs.ErrPerm, s.alice.Principal},
		{"bob holding change the owner takes alice's file", entity.WriteOwner, s.bob.Principal, nil, s.bob.Principal},
		{"bob without change the owner gives alice's file to carol", 0, carol.Principal, vfs.ErrAccess, s.alice.Principal},
	} {
		h := s.file(t, row.name, s.alice.Principal, 0o644)
		acl := entity.ACL{Entries: []entity.ACE{
			{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | row.right, Who: s.bob.Principal},
			{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes | entity.WriteAttributes, Who: entity.Owner},
		}}
		_, err := s.SetACL(ctx, admin, vfs.Target{H: h}, acl)
		s.must(t, err)
		_, err = s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(row.to)})
		if row.want == nil && err != nil || row.want != nil && !errors.Is(err, row.want) {
			t.Errorf("%s: %v, want %v", row.name, err, row.want)
		}
		if got := s.record(t, h).Owner; got != row.owner {
			t.Errorf("%s: the file is owned by %v after, want %v", row.name, got, row.owner)
		}
	}
}

// A chgrp by a caller other than the file's owner asks change the owner too,
// and gives the file only a group the caller is in (RFC 7 §7.4). Catches a
// chgrp kept to the file's owner, whatever its ACL grants.
func TestAChgrpHoldingTheRightNamesTheCallersGroups(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	ids := func(gid, sid string) entity.ProtocolIDs {
		return entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: gid}, {Scheme: entity.SchemeSID, Value: sid}}
	}
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: ids("2000", "sid-staff")}
	finance := entity.Group{Principal: entity.NewGroup(), Name: "finance", IDs: ids("2001", "sid-finance")}
	for _, g := range []entity.Group{staff, finance} {
		s.must(t, errOf(s.cp.PutGroup(ctx, g, 0, entity.Alloc{})))
	}
	s.must(t, s.cp.AddMember(ctx, entity.Membership{Group: staff.Principal, Member: s.bob.Principal}))
	for _, row := range []struct {
		name  string
		right entity.AccessMask
		to    entity.Principal
		want  error
	}{
		{"bob holding change the owner gives alice's file a group of his", entity.WriteOwner, staff.Principal, nil},
		{"bob holding change the owner gives alice's file another group", entity.WriteOwner, finance.Principal, vfs.ErrPerm},
		{"bob holding write attributes gives alice's file a group of his", entity.WriteAttributes, staff.Principal, vfs.ErrAccess},
	} {
		h := s.file(t, row.name, s.alice.Principal, 0o644)
		want := s.record(t, h).Group
		if row.want == nil {
			want = row.to
		}
		acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | row.right, Who: s.bob.Principal}}}
		s.must(t, errOf(s.SetACL(ctx, admin, vfs.Target{H: h}, acl)))
		if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithGroup(row.to)}); !errors.Is(err, row.want) {
			t.Errorf("%s: %v, want %v", row.name, err, row.want)
		}
		if got := s.record(t, h).Group; got != want {
			t.Errorf("%s: the file has the group %v after, want %v", row.name, got, want)
		}
	}
}

// A time set to the server's beside a new owner or group asks write data, or write
// attributes, as it does alone, and one the caller gives asks write attributes (RFC
// 7 §7.7). Catches both refused in one request to a caller who may make each alone,
// and a refusal made only after open state was asked, which recalls another client's
// grant for nothing.
func TestAServerTimeBesideANewOwnerOrGroup(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{
		{Scheme: entity.SchemeGID, Value: "2000"}, {Scheme: entity.SchemeSID, Value: "sid-staff"}}}
	s.must(t, errOf(s.cp.PutGroup(ctx, staff, 0, entity.Alloc{})))
	s.must(t, s.cp.AddMember(ctx, entity.Membership{Group: staff.Principal, Member: s.bob.Principal}))
	group, owner := entity.Attrs{}.WithGroup(staff.Principal), entity.Attrs{}.WithOwner(s.bob.Principal)
	asked := &countingChecks{Checks: s.checks}
	s.checks = asked
	for _, row := range []struct {
		name   string
		rights entity.AccessMask
		set    entity.Attrs
		want   error
	}{
		{"a group, holding write data", entity.WriteOwner | entity.WriteData, group.WithModifyNow(), nil},
		{"the caller as owner, holding write data", entity.WriteOwner | entity.WriteData, owner.WithModifyNow(), nil},
		{"a group, holding write attributes", entity.WriteOwner | entity.WriteAttributes, group.WithModifyNow(), nil},
		{"a group, holding neither", entity.WriteOwner, group.WithModifyNow(), vfs.ErrAccess},
		{"a group, holding write data and not change the owner", entity.WriteData, group.WithModifyNow(), vfs.ErrAccess},
		{"a group and a time the caller gives, holding write data", entity.WriteOwner | entity.WriteData, group.WithModify(time.Unix(1, 0)), vfs.ErrAccess},
	} {
		h := s.file(t, row.name, s.alice.Principal, 0o644)
		was := s.record(t, h)
		acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | row.rights, Who: s.bob.Principal}}}
		s.must(t, errOf(s.SetACL(ctx, admin, vfs.Target{H: h}, acl)))
		asked.changes.Store(0)
		if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: row.set}); !errors.Is(err, row.want) {
			t.Errorf("%s: %v, want %v", row.name, err, row.want)
		}
		if n := asked.changes.Load(); row.want != nil && n != 0 {
			t.Errorf("%s: refused, it asked open state %d times, want never", row.name, n)
		}
		now, applied := s.record(t, h), row.want == nil
		if changed := now.Owner != was.Owner || now.Group != was.Group; changed != applied || now.Modify.After(was.Modify) != applied {
			t.Errorf("%s: owner %v, group %v, modify %v after %v, %v, %v; want changed %v", row.name, now.Owner, now.Group, now.Modify, was.Owner, was.Group, was.Modify, applied)
		}
	}
}

// A time set to the server's beside a new size or mode asks what each asks alone:
// write data for the size, write data or write attributes for the time, write the ACL
// for the mode, and write attributes for a time the caller gives (RFC 7 §7.7). Catches a truncate that sets
// the modify time, as ftruncate(2) does over NFS, refused to a caller an ACL grants
// write data alone; a refused chmod no longer ErrPerm; and part of a refused change
// applied.
func TestAServerTimeBesideASizeOrAMode(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	const data, chmod = entity.WriteData, entity.WriteACL
	sized, mode, given := entity.Attrs{}.WithSize(1), entity.Attrs{}.WithMode(0o600), time.Unix(1, 0) // a cut, from 9 bytes
	asked := &countingChecks{Checks: s.checks}
	s.checks = asked
	for _, row := range []struct {
		name   string
		rights entity.AccessMask
		set    entity.Attrs
		want   error
	}{
		{"a size, holding write data", data, sized.WithModifyNow(), nil},
		{"a size and both times, holding write data", data, sized.WithModifyNow().WithAccessNow(), nil},
		{"a size, holding write attributes alone", entity.WriteAttributes, sized.WithModifyNow(), vfs.ErrAccess},
		{"a size and a time the caller gives, holding write data", data, sized.WithModify(given), vfs.ErrAccess},
		{"a size and a flag, holding write data", data, sized.WithModifyNow().WithFlags(entity.FlagHidden), vfs.ErrAccess},
		{"a mode, holding write the ACL and write data", chmod | data, mode.WithModifyNow(), nil},
		{"a mode, holding write the ACL and write attributes", chmod | entity.WriteAttributes, mode.WithModifyNow(), nil},
		{"a mode, holding write data", data, mode.WithModifyNow(), vfs.ErrPerm},
		{"a mode, holding write the ACL", chmod, mode.WithModifyNow(), vfs.ErrPerm},
		{"a mode and a time the caller gives, holding write the ACL and write data", chmod | data, mode.WithModify(given), vfs.ErrPerm},
		{"a mode and a size, holding write the ACL and write data", chmod | data, mode.WithSize(1).WithModifyNow(), nil},
		{"a mode and a size, holding write data", data, mode.WithSize(1).WithModifyNow(), vfs.ErrAccess},
	} {
		h := s.file(t, row.name, s.alice.Principal, 0o644)
		s.must(t, errOf(s.SetAttr(ctx, admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(9)})))
		acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | row.rights, Who: s.bob.Principal}}}
		s.must(t, errOf(s.SetACL(ctx, admin, vfs.Target{H: h}, acl)))
		was := s.shown(t, h)
		asked.changes.Store(0)
		if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: row.set}); !errors.Is(err, row.want) {
			t.Errorf("%s: %v, want %v", row.name, err, row.want)
		}
		if n := asked.changes.Load(); row.want != nil && n != 0 {
			t.Errorf("%s: refused, it asked open state %d times, want never", row.name, n)
		}
		now, applied := s.shown(t, h), row.want == nil
		newSize, newMode := applied && row.set.Changes(entity.AttrSize), applied && row.set.Changes(entity.AttrMode)
		if now.Modify.After(was.Modify) != applied || (now.Size != was.Size) != newSize || (now.Mode != was.Mode) != newMode {
			t.Errorf("%s: size %d, mode %o, modify %v after %d, %o, %v; want changed %t", row.name, now.Size, now.Mode, now.Modify, was.Size, was.Mode, was.Modify, applied)
		}
	}
}

// A size that only shrinks cuts a longer file to it and changes nothing of one no
// longer: neither its record nor a grant another client holds. It is judged as any
// size, so a caller who may not write is refused though it would change nothing, and
// one beside no size is ErrInvalid. Catches a caller that must read the size first,
// whose set then undoes a cut made in between.
func TestASizeThatOnlyShrinks(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	asked := &countingChecks{Checks: s.checks}
	s.checks = asked
	shrink := func(n int64) vfs.AttrChange {
		ch := size(n)
		ch.ShrinkOnly = true
		return ch
	}
	h := s.file(t, "f", s.alice.Principal, 0o644)
	s.must(t, errOf(s.SetAttr(ctx, admin, vfs.Target{H: h}, size(9))))
	for _, row := range []struct {
		name string
		by   vfs.Call
		set  vfs.AttrChange
		want error
		size int64
	}{
		{"to more", admin, shrink(100), nil, 9},
		{"to its size", admin, shrink(9), nil, 9},
		{"to less, by a caller who may not write", bob, shrink(4), vfs.ErrAccess, 9},
		{"to more, by a caller who may not write", bob, shrink(100), vfs.ErrAccess, 9},
		{"to less", admin, shrink(4), nil, 4},
		{"back to more", admin, shrink(9), nil, 4},
		{"below 0", admin, shrink(-1), vfs.ErrInvalid, 4},
		{"beside no size", admin, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o600), ShrinkOnly: true}, vfs.ErrInvalid, 4},
	} {
		was := s.shown(t, h)
		asked.changes.Store(0)
		if _, err := s.SetAttr(ctx, row.by, vfs.Target{H: h}, row.set); !errors.Is(err, row.want) {
			t.Errorf("%s: %v, want %v", row.name, err, row.want)
		}
		now := s.shown(t, h)
		if now.Size != row.size {
			t.Errorf("%s: %d bytes, want %d", row.name, now.Size, row.size)
		}
		if n := asked.changes.Load(); was.Size == row.size && (n != 0 || !reflect.DeepEqual(now, was)) {
			t.Errorf("%s: it asked open state %d times and left\n%+v, want never and\n%+v", row.name, n, now, was)
		}
	}

	ch := shrink(100)
	ch.Attrs = ch.WithMode(0o600)
	s.must(t, errOf(s.SetAttr(ctx, admin, vfs.Target{H: h}, ch)))
	if now := s.shown(t, h); now.Size != 4 || now.Mode&0o777 != 0o600 {
		t.Errorf("beside a mode: %d bytes of mode %o, want 4 of 600", now.Size, now.Mode)
	}
}

// Under an entry that names owner rights the file's owner asks for a size and the
// server's time what a writer asks, write data alone, and beside a mode the time asks
// write attributes of it (RFC 19 §3.1). Catches the owner's truncate refused as its
// chmod is.
func TestAnOwnersServerTimeUnderOwnerRights(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
	const held = entity.ReadData | entity.ReadAttributes | entity.WriteData | entity.WriteACL
	acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: held, Who: entity.OwnerRights}}}
	for _, row := range []struct {
		name string
		set  entity.Attrs
		want error
	}{
		{"a size", entity.Attrs{}.WithSize(1), nil},
		{"a mode", entity.Attrs{}.WithMode(0o600), vfs.ErrAccess},
	} {
		h := s.file(t, row.name, s.alice.Principal, 0o644)
		s.must(t, errOf(s.SetACL(ctx, admin, vfs.Target{H: h}, acl)))
		if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: row.set.WithModifyNow()}); !errors.Is(err, row.want) {
			t.Errorf("%s: %v, want %v", row.name, err, row.want)
		}
	}
}

// An ACL set beside the server's time asks write the ACL and write data, as each does
// alone, and change the owner beside a new owner. Catches the time asking write
// attributes because an ACL goes with it, either part's right not asked, and a change
// the store refuses that another client's grant was recalled for first.
func TestAServerTimeBesideAnACL(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, bob := proven(s.fs.Admin.Principal, inLab), proven(s.bob.Principal, inLab)
	const writer = entity.WriteACL | entity.WriteData
	now := entity.Attrs{}.WithModifyNow()
	asked := &countingChecks{Checks: s.checks}
	s.checks = asked
	for _, row := range []struct {
		name   string
		rights entity.AccessMask
		set    entity.Attrs
		want   error
	}{
		{"holding write the ACL and write data", writer, now, nil},
		{"with itself as the owner, holding change the owner too", writer | entity.WriteOwner, now.WithOwner(s.bob.Principal), nil},
		{"with itself as the owner, without change the owner", writer, now.WithOwner(s.bob.Principal), vfs.ErrAccess},
		{"without write data", entity.WriteACL, now, vfs.ErrAccess},
		{"without write the ACL", entity.WriteData, now, vfs.ErrAccess},
		{"with a time the caller gives", writer, entity.Attrs{}.WithModify(time.Unix(1, 0)), vfs.ErrAccess},
	} {
		h := s.file(t, row.name, s.alice.Principal, 0o644)
		held := vfs.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | row.rights, Who: s.bob.Principal}, ownerRW}}
		s.must(t, s.setACL(t, admin, h, vfs.ACLAccess, held))
		was := s.record(t, h)
		sent := vfs.ACLSet{ACL: vfs.ACL{Entries: []entity.ACE{ownerRW}}, Parts: vfs.ACLAccess}
		asked.changes.Store(0)
		if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: row.set, ACL: &sent}); !errors.Is(err, row.want) {
			t.Errorf("%s: %v, want %v", row.name, err, row.want)
		}
		if n := asked.changes.Load(); row.want != nil && n != 0 {
			t.Errorf("%s: refused, it asked open state %d times, want never", row.name, n)
		}
		want, applied := held, row.want == nil
		if applied {
			want = sent.ACL
		}
		owner := was.Owner
		if applied && row.set.Changes(entity.AttrOwner) {
			owner = row.set.Owner
		}
		if f, acl := s.record(t, h), s.stored(t, h); f.Modify.After(was.Modify) != applied || f.Owner != owner || !reflect.DeepEqual(acl, want) {
			t.Errorf("%s: modify %v after %v, owner %v and ACL %+v, want changed %t, %v and %+v", row.name, f.Modify, was.Modify, f.Owner, acl, applied, owner, want)
		}
	}
}

// A size and the server's time through an open both ask write data of its grant.
// Catches the time asking write attributes of the open, and the size no longer
// asking write data of it.
func TestASizeAndTheServersTimeThroughAnOpen(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o644)
	acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.ReadAttributes | entity.WriteData, Who: s.bob.Principal}}}
	s.must(t, errOf(s.SetACL(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: h}, acl)))
	id, _, err := s.tab.Clients().Connect(ctx, openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}, nil)
	s.must(t, err)
	who := openstate.Caller{Client: id, Principal: s.bob.Principal, Caps: vfs.SMBCaps}
	bob := smbCall(proven(s.bob.Principal, inLab))
	bob.Client = id
	for _, c := range []struct {
		name   string
		access vfs.Access
		served bool
	}{
		{"granting write data", entity.ReadData | entity.WriteData, true},
		{"granting read alone", entity.ReadData, false},
	} {
		res, err := s.tab.Opens().Open(ctx, who, keyOf(s.record(t, h)), openstate.OpenRequest{Access: c.access})
		s.must(t, err)
		was := s.shown(t, h)
		ref := &openstate.OpenRef{Kind: openstate.RefOpened, State: res.Open.Ref, Open: res.Open.ID, Handle: h}
		_, err = s.SetAttr(ctx, bob, vfs.Target{H: h, Open: ref}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(was.Size + 1).WithModifyNow()})
		if now := s.shown(t, h); (err == nil) != c.served || (now.Size != was.Size) != c.served || now.Modify.After(was.Modify) != c.served {
			t.Errorf("through an open %s: %v, size %d and modify %v after %d and %v; want applied %t", c.name, err, now.Size, now.Modify, was.Size, was.Modify, c.served)
		}
	}
}

// RFC 7 §7.9: the marker is read when the access is decided, so a truncate that
// sets the read-only marker with the size is not refused by it at its clear of
// setuid, and the next truncate is refused.
func TestATruncateSettingTheMarkerClearsSetID(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o4666)
	alice := proven(s.alice.Principal, inLab)
	ch := vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(3).WithFlags(entity.FlagReadOnly)}
	w, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, ch)
	if err != nil || w.After.Size != 3 || w.After.Mode != 0o666 || !w.After.IsReadOnly() {
		t.Errorf("a truncate to 3 setting the marker on a setuid file: size %d, mode %o, read-only %t, %v; want 3, 666, read-only", w.After.Size, w.After.Mode, w.After.IsReadOnly(), err)
	}
	for _, again := range []vfs.AttrChange{size(0), ch} {
		if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, again); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a truncate of the file once marked: %v, want ErrAccess", err)
		}
	}
}

// A truncate's clear of setuid and setgid changes the mode alone: a named
// entry of the stored ACL, which a chmod would merge, is kept as it was.
func TestATruncatesSetIDClearKeepsTheACL(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o6754)
	acl := entity.ACLFromMode(0o754, false)
	acl.Entries = append(acl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.WriteAttributes, Who: s.bob.Principal})
	_, err := s.SetACL(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: h}, acl)
	s.must(t, err)
	before, err := s.fs.Store.Files().ACL(ctx, s.fs.Admin, h, entity.ACLAccess|entity.ACLListFlags, nil)
	s.must(t, err)
	if _, err := s.SetAttr(ctx, proven(s.bob.Principal, inLab), vfs.Target{H: h}, size(1)); err != nil {
		t.Fatal(err)
	}
	after, err := s.fs.Store.Files().ACL(ctx, s.fs.Admin, h, entity.ACLAccess|entity.ACLListFlags, nil)
	s.must(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("bob's truncate rewrote the ACL:\n before %+v\n after  %+v", before, after)
	}
	// The ACL's mode has bob's read and write in the group class (RFC 19
	// §4.2).
	if m := s.record(t, h).Mode; m != 0o774 {
		t.Errorf("bob's truncate left mode %o, want 774", m)
	}
}

// A size change is checked against the locks from the file's current size
// on: growing a file across another owner's mandatory lock is ErrLocked.
func TestAGrowingSizeChangeMeetsTheLocksPastTheOldSize(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	f := s.record(t, h)
	_, err := s.engine.Write(ctx, f.Share, f.ID, 99, []byte{1}, WriteOpts{})
	s.must(t, err)
	id, _, err := s.tab.Clients().Connect(ctx, openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}, nil)
	s.must(t, err)
	who := openstate.Caller{Client: id, Principal: s.alice.Principal, Caps: vfs.SMBCaps}
	res, err := s.tab.Opens().Open(ctx, who, keyOf(f), openstate.OpenRequest{Access: entity.ReadData | entity.WriteData})
	s.must(t, err)
	owner := openstate.LockOwner{Client: id, Name: binary.BigEndian.AppendUint64(nil, uint64(res.Open.ID)), Stack: true}
	_, err = s.tab.Locks().Lock(ctx, who, keyOf(f), openstate.LockReq{Owner: owner,
		Open:   openstate.OpenRef{Kind: openstate.RefOpened, Open: res.Open.ID, State: openstate.StateRef{Shard: res.Open.Ref.Shard}},
		Ranges: []openstate.LockRange{{ByteRange: openstate.ByteRange{Offset: 150, Length: 10}, Exclusive: true}}})
	s.must(t, err)
	if _, err := s.SetAttr(ctx, proven(s.bob.Principal, inLab), vfs.Target{H: h}, size(300)); !errors.Is(err, vfs.ErrLocked) {
		t.Errorf("growing a file from 100 to 300 across a lock at 150: %v, want ErrLocked", err)
	}
}

// changeOf names to open state each kind of change an attribute change
// makes: the attributes always, its size, its times, a security change for
// an owner, group or mode, and setuid or setgid set.
func TestChangeOfNamesWhatOpenStateJudges(t *testing.T) {
	const attrs = openstate.ChangeAttrs
	for _, c := range []struct {
		name string
		a    vfs.Attrs
		want openstate.ChangeMask
	}{
		{"nothing", entity.Attrs{}, 0},
		{"size", entity.Attrs{}.WithSize(1), attrs | openstate.ChangeSize},
		{"times", entity.Attrs{}.WithModify(time.Unix(1, 0)), attrs | openstate.ChangeTimes},
		{"chmod", entity.Attrs{}.WithMode(0o644), attrs | openstate.ChangeSecurity},
		{"chmod setuid", entity.Attrs{}.WithMode(0o4755), attrs | openstate.ChangeSecurity | openstate.ChangeSetID},
		{"chown", entity.Attrs{}.WithOwner(entity.NewUser()), attrs | openstate.ChangeSecurity},
	} {
		if got := changeOf(c.a); got != c.want {
			t.Errorf("%s: %b, want %b", c.name, got, c.want)
		}
	}
}

// A time set through an open asks write attributes in the open's grant,
// write data being none of it; a mode set beside it asks write the ACL of the
// grant, and a write-ACL holder sets no setuid on another's file; an ACL set
// beside it is decided by the open's grant and the time with it, so an open
// without write attributes refuses both, whatever the file's ACL grants its
// caller; and an admin sets no time through a read-only open, one granted with
// backup intent included.
func TestATimeThroughAnOpenAsksWriteAttributesInItsGrant(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: "2000"}, {Scheme: entity.SchemeSID, Value: "sid-staff"}}}
	s.must(t, errOf(s.cp.PutGroup(ctx, staff, 0, entity.Alloc{})))
	s.must(t, s.cp.AddMember(ctx, entity.Membership{Group: staff.Principal, Member: s.bob.Principal}))
	g := s.file(t, "g", s.alice.Principal, 0o664)
	_, err := s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, g, entity.Attrs{}.WithGroup(staff.Principal), nil, nil, nil)
	s.must(t, err)
	at := time.Unix(1_900_000_000, 0)
	id, _, err := s.tab.Clients().Connect(ctx, openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}, nil)
	s.must(t, err)
	open := func(h vfs.Handle, p entity.Principal, access entity.AccessMask, privileged ...bool) *openstate.OpenRef {
		t.Helper()
		res, err := s.tab.Opens().Open(ctx, openstate.Caller{Client: id, Principal: p, Caps: vfs.SMBCaps}, keyOf(s.record(t, h)), openstate.OpenRequest{Access: access, Privileged: len(privileged) > 0 && privileged[0]})
		s.must(t, err)
		return &openstate.OpenRef{Kind: openstate.RefOpened, State: res.Open.Ref, Open: res.Open.ID, Handle: h}
	}
	bob := proven(s.bob.Principal, inLab)
	bob = smbCall(bob)
	bob.Client = id
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: g, Open: open(g, s.bob.Principal, entity.ReadData|entity.WriteData)}, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(at)}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a group writer's time set through an open holding write data alone: %v, want ErrAccess", err)
	}
	adminCall := proven(s.fs.Admin.Principal, inLab)
	granted := entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes | entity.WriteAttributes | entity.ReadACL | entity.WriteACL, Who: s.bob.Principal},
		{Type: entity.ACEAllow, Mask: entity.EntryRights, Who: entity.Owner},
	}}
	k := s.file(t, "k", s.alice.Principal, 0o644)
	_, err = s.SetACL(ctx, adminCall, vfs.Target{H: k}, granted)
	s.must(t, err)
	m := s.file(t, "m", s.alice.Principal, 0o644)
	_, err = s.SetACL(ctx, adminCall, vfs.Target{H: m}, granted)
	s.must(t, err)
	change := vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(at), ACL: &vfs.ACLSet{ACL: granted, Parts: vfs.ACLAccess}}
	for _, tc := range []struct {
		held entity.AccessMask
		want error
	}{
		{entity.ReadData | entity.WriteData | entity.WriteACL, vfs.ErrAccess},
		{entity.ReadData | entity.WriteACL | entity.WriteAttributes, nil},
	} {
		if _, err := s.SetAttr(ctx, bob, vfs.Target{H: m, Open: open(m, s.bob.Principal, tc.held)}, change); !errors.Is(err, tc.want) {
			t.Errorf("an ACL set beside a time by a caller holding both rights, through an open granted %#x: %v, want %v", tc.held, err, tc.want)
		}
	}
	chmod := vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o4755).WithModify(at)}
	wa := open(k, s.bob.Principal, entity.ReadData|entity.WriteData|entity.WriteAttributes)
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: k, Open: wa}, chmod); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a write-ACL holder's chmod beside a time through an open without write the ACL: %v, want ErrAccess", err)
	}
	wa = open(k, s.bob.Principal, entity.ReadData|entity.WriteACL|entity.WriteAttributes)
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: k, Open: wa}, chmod); err != nil {
		t.Errorf("a write-ACL holder's chmod beside a time through its open: %v", err)
	}
	if got := s.record(t, k).Mode & 0o7777; got != 0o755 {
		t.Errorf("the mode after a write-ACL holder's chmod 4755 beside a time: %o, want 755 with setuid dropped", got)
	}
	admin := adminCall
	admin = smbCall(admin)
	admin.Client = id
	for _, backup := range []bool{false, true} {
		if _, err := s.SetAttr(ctx, admin, vfs.Target{H: g, Open: open(g, s.fs.Admin.Principal, entity.ReadData, backup)}, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(at)}); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("an admin's time set through its read-only open, backup intent %v: %v, want ErrAccess", backup, err)
		}
	}
}

// RFC 19 §3.1: the file's owner asks nothing to set the owner, so on a file
// whose mode grants no one change the owner, and on one whose stored ACL
// withholds it from her, she sets herself as owner, alone or with the file's
// group, as cp -p and tar do, and her give-away to bob reaches RFC 7 §7.4's
// rule, which refuses it ErrPerm. A non-owner naming the current owner asks
// change the owner, which the walk refuses, though the mode grants it write
// attributes, as chown(2) refuses it.
func TestAnOwnerSetsItselfAsOwner(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	stored := s.file(t, "g", s.alice.Principal, 0o644)
	withheld := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData | entity.ReadAttributes | entity.WriteAttributes, Who: entity.Owner}}}
	_, err := s.SetACL(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: stored}, withheld)
	s.must(t, err)
	alice := proven(s.alice.Principal, inLab)
	for file, h := range map[string]vfs.Handle{"with no stored ACL": h, "whose stored ACL withholds change the owner": stored} {
		group := s.record(t, h).Group
		for name, a := range map[string]entity.Attrs{
			"alone":               entity.Attrs{}.WithOwner(s.alice.Principal),
			"with the file group": entity.Attrs{}.WithOwner(s.alice.Principal).WithGroup(group),
		} {
			if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: a}); err != nil {
				t.Errorf("the owner of a file %s setting herself as owner %s: %v", file, name, err)
			}
		}
		if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(s.bob.Principal)}); !errors.Is(err, vfs.ErrPerm) {
			t.Errorf("the owner of a file %s giving it to bob: %v, want ErrPerm", file, err)
		}
	}
	bob := proven(s.bob.Principal, inLab)
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(s.alice.Principal)}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("bob setting the owner to alice, its owner already: %v, want ErrAccess", err)
	}
	if got := s.record(t, h).Owner; got != s.alice.Principal {
		t.Errorf("the owner is %v, want alice", got)
	}
}

// The owner's chown asks nothing of Decide but is still cut by the share
// ceiling: on a read-only share its chown to itself and its give-away are
// both ErrReadOnly (RFC 19 §3.1). Only the give-away guards mayChange's grant
// check, as its closing authorize refuses the chown to itself again.
func TestAReadOnlyShareRefusesTheOwnersChown(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, ReadOnly: true}, policyVersion(t, s.cp, s.share))))
	alice := proven(s.alice.Principal, inLab)
	for name, owner := range map[string]entity.Principal{"to herself": s.alice.Principal, "to bob": s.bob.Principal} {
		_, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithOwner(owner)})
		if !errors.Is(err, vfs.ErrReadOnly) {
			t.Errorf("the owner's chown %s on a read-only share: %v, want ErrReadOnly", name, err)
		}
	}
}

// A size change through a read delegation is refused open mode before
// another client's delegation is recalled: alice's truncate under her read
// delegation recalls nothing, bob's read delegation on the file stays served,
// and the file keeps its bytes.
func TestSizeSetAttrNoRecall(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	s.user(t, "alice", "1000", s.share, entity.AccessReadWrite)
	s.user(t, "bob", "1001", s.share, entity.AccessReadWrite)
	h, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "f", metadata.Regular(0o666))
	_, err := s.Write(ctx, s.as(t, 1000, inLab), vfs.Anonymous(h), 0, []byte("abc"), vfs.Unstable)
	s.must(t, err)

	read := func(c vfs.Call) *vfs.CachingGrant {
		t.Helper()

		q := vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData}
		q.Want = openstate.GrantRead
		r, err := s.Open(ctx, c, q)
		s.must(t, err)

		if r.Grant == nil || r.Grant.Kind != openstate.GrantRead {
			t.Fatalf("the read open was offered %+v, want a read delegation", r.Grant)
		}

		return r.Grant
	}
	alice := s.nfs41(t, "a-host", 1000, 1)
	mine := vfs.Delegated(read(alice).ID, h)
	info := vfs.ClientInfo{Protocol: entity.ProtocolNFSv4, Name: []byte("b-host"), Boot: [8]byte{1}}
	info.Recovery = entity.RecoverStatus
	bob, cb := s.connected(t, s.as(t, 1001, inLab), info)
	bob.Caps, bob.Session = vfs.NFSv4Caps, vfs.SessionRef{ID: 2}
	theirs := read(bob)

	_, err = s.SetAttr(ctx, alice, vfs.Target{H: h, Open: &mine}, size(0))
	if !stateKind(err, vfs.StateOpenMode) {
		t.Errorf("a size change through a read delegation: %v, want StateError OpenMode", err)
	}

	none(t, s.Filesystem, "bob's client", cb)

	buf := make([]byte, 3)

	rd, err := s.Read(ctx, bob, vfs.Delegated(theirs.ID, h), 0, buf)
	n := rd.N
	if err != nil || string(buf[:n]) != "abc" {
		t.Errorf("bob's read through his delegation: %q, %v; want abc", buf[:n], err)
	}
}

// A file holding the immutable or append-only flag accepts one SetAttr: an admin
// turning those two flags alone, which is audited as any other. Anything beside
// them, and anyone else, is refused before open state is asked to recall a grant.
func TestOnlyAnAdminTurnsTheLockFlags(t *testing.T) {
	flags := func(f entity.FileFlags) vfs.AttrChange { return vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(f)} }
	const both = entity.FlagImmutable | entity.FlagAppendOnly
	for name, held := range map[string]entity.FileFlags{"immutable": entity.FlagImmutable, "append-only": entity.FlagAppendOnly} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{}
			sh := newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditChanges })
			s := &attrs{shares: sh, alice: sh.user(t, "alice", "", sh.share, entity.AccessReadWrite)}
			ctx := t.Context()
			admin, alice := proven(s.fs.Admin.Principal, inLab), proven(s.alice.Principal, inLab)
			h := s.file(t, "f", s.alice.Principal, 0o644)
			set := func(who vfs.Call, ch vfs.AttrChange) error { return errOf(s.SetAttr(ctx, who, vfs.Target{H: h}, ch)) }
			s.must(t, set(admin, flags(held)))
			pc := s.smb(t, "pc", s.fs.Admin.Principal)
			ref := s.opener(t, pc, "f", entity.ReadData)

			asked := &countingChecks{Checks: s.checks}
			s.checks = asked
			for _, c := range []struct {
				what string
				who  vfs.Call
				ch   vfs.AttrChange
			}{
				{"the owner clearing it", alice, flags(0)},
				{"an admin setting another flag beside it", admin, flags(held | entity.FlagHidden)},
				{"an admin clearing it for another flag", admin, flags(entity.FlagHidden)},
				{"an admin clearing it with a time", admin, vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(0).WithModify(time.Unix(1, 0))}},
				{"an admin clearing it with an ACL", admin, vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(0), ACL: &vfs.ACLSet{Parts: vfs.ACLAccess}}},
			} {
				if err := set(c.who, c.ch); !errors.Is(err, vfs.ErrPerm) {
					t.Errorf("%s: %v, want ErrPerm", c.what, err)
				}
			}
			yes := true
			mark := vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(0), DeleteOnClose: &yes}
			if _, err := s.SetAttr(ctx, pc, vfs.Target{H: h, Open: &ref}, mark); !errors.Is(err, vfs.ErrPerm) {
				t.Errorf("an admin clearing it with a delete on close: %v, want ErrPerm", err)
			}
			if n := asked.changes.Load(); n != 0 {
				t.Errorf("the refused changes asked open state %d times, want never", n)
			}
			if got := s.record(t, h).Flags; got != held {
				t.Fatalf("the refused changes left flags %b, want %b", got, held)
			}

			if n := len(refusals(rec, vfs.OpSetAttr)); n != 6 {
				t.Errorf("six refused changes are audited %d times", n)
			}

			rec.mu.Lock()
			rec.got = nil
			rec.mu.Unlock()
			for _, want := range []entity.FileFlags{both, held, 0} {
				if err := set(admin, flags(want)); err != nil || s.record(t, h).Flags != want {
					t.Fatalf("an admin turning the flags to %b: %v, flags %b", want, err, s.record(t, h).Flags)
				}
			}
			if n := asked.changes.Load(); n != 3 {
				t.Errorf("three changes of the flags asked open state %d times", n)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if n := len(rec.got); n != 3 {
				t.Fatalf("three changes of the flags are audited %d times: %+v", n, rec.got)
			}
			for _, e := range rec.got {
				if e.Op != vfs.OpSetAttr || !e.Allowed || e.Want != entity.WriteAttributes {
					t.Errorf("a change of the flags is audited %+v, want a SetAttr allowed write attributes", e)
				}
			}
		})
	}
}

// An admin's change that names the lock flags alone in its mask keeps the
// file's other flags, and one whose mask names another flag is refused.
func TestAnAdminTurnsTheLockFlagsThroughAMask(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	const lock = entity.FlagImmutable | entity.FlagAppendOnly
	admin := proven(s.fs.Admin.Principal, inLab)
	h := s.file(t, "f", s.alice.Principal, 0o644)
	set := func(flags, mask entity.FileFlags) error {
		return errOf(s.SetAttr(ctx, admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithFlagsIn(flags, mask)}))
	}
	const held = entity.FlagImmutable | entity.FlagHidden
	s.must(t, set(held, held))
	if err := set(0, held); !errors.Is(err, vfs.ErrPerm) || s.record(t, h).Flags != held {
		t.Errorf("clearing immutable and hidden: %v, flags %b; want ErrPerm and %b", err, s.record(t, h).Flags, held)
	}
	if err := set(0, lock); err != nil || s.record(t, h).Flags != entity.FlagHidden {
		t.Errorf("clearing the lock flags alone: %v, flags %b; want hidden kept, %b", err, s.record(t, h).Flags, entity.FlagHidden)
	}
}

// A share narrowed to read-only refuses an admin's change of the lock flags
// too, before open state is asked.
func TestAReadOnlyShareKeepsTheLockFlags(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o644)
	s.must(t, errOf(s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithFlags(entity.FlagImmutable), nil, nil, nil)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, ReadOnly: true}, policyVersion(t, s.cp, s.share))))
	asked := &countingChecks{Checks: s.checks}
	s.checks = asked
	_, err := s.SetAttr(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(0)})
	if n := asked.changes.Load(); !errors.Is(err, vfs.ErrReadOnly) || n != 0 {
		t.Errorf("an admin clearing immutable on a read-only share: %v, open state asked %d times; want ErrReadOnly and never", err, n)
	}
}
