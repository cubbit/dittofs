package vfs

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// RFC 14 L74: every way to mark a directory for deletion, or to remove it, ends the
// watch on it. Its holder is told so once, though its filter names nothing that
// happened, though it may list the directory and not traverse it, and though its own
// open still holds the directory; and it can set no new watch there. Catches a client
// left waiting on a directory in which nothing can change any more.
func TestAWatchOfADeletedDirectoryEnds(t *testing.T) {
	disposition := func(now bool) func(*testing.T, *names, vfs.Call) error {
		return func(t *testing.T, n *names, pc vfs.Call) error {
			r := n.openToDelete(t, pc, "d", false)
			return errOf(n.SetAttr(t.Context(), pc, vfs.Target{H: r.Ref.Handle, Open: &r.Ref}, deletion(false, now)))
		}
	}
	for how, remove := range map[string]func(t *testing.T, n *names, pc vfs.Call) error{
		"a disposition":    disposition(false),
		"a delete at once": disposition(true),
		"a delete on close": func(t *testing.T, n *names, pc vfs.Call) error {
			return errOf(n.Close(t.Context(), pc, n.openToDelete(t, pc, "d", true).Ref, vfs.Seqs{}))
		},
		"an NFS RMDIR": func(t *testing.T, n *names, _ vfs.Call) error {
			return errOf(n.Rmdir(t.Context(), n.admin, vfs.Target{H: n.fs.Root}, []byte("d")))
		},
		"a rename over it": func(t *testing.T, n *names, _ vfs.Call) error {
			n.create(t, n.admin, n.fs.Root, "other", vfs.CreateDir)
			return errOf(n.Rename(t.Context(), n.admin, vfs.Target{H: n.fs.Root}, []byte("other"), n.fs.Root, []byte("d"), false))
		},
	} {
		t.Run(how, func(t *testing.T) {
			n := newNames(t)
			n.writableRoot(t)
			ctx := t.Context()
			pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
			alice, cb := n.connected(t, signedIn(n.user(t, "alice", "", n.share, entity.AccessReadWrite).Principal, 1), smb("alice-pc", 1))
			d, _ := n.fs.Create(t, n.fs.Admin, n.fs.Root, "d", metadata.Dir(0o744))
			_, err := n.Open(ctx, alice, byName(n.fs.Root, "d", vfs.OpenExisting, entity.ListDirectory))
			n.must(t, err)
			spec := vfs.WatchSpec{Dir: d, Filter: openstate.ChangeSize}
			w, err := n.Watch(ctx, alice, spec)
			n.must(t, err)

			if err := remove(t, n, pc); err != nil {
				t.Fatal(err)
			}
			settled(t, n.Filesystem)
			got := cb.Delivered()
			if len(got) != 1 || got[0].Method != "Notify" || got[0].Args[0] != w || !reflect.DeepEqual(got[0].Args[1], []vfs.Change{{What: vfs.ChangeDeletePending}}) {
				t.Errorf("the watch's client saw %v, want one ChangeDeletePending on the watch", got)
			}
			if _, held := n.watchers.held(alice.Client, w); held {
				t.Error("the ended watch is still held")
			}
			if _, err := n.Watch(ctx, alice, spec); !errors.Is(err, vfs.ErrDeletePending) {
				t.Errorf("a new watch on the directory: %v, want ErrDeletePending", err)
			}
		})
	}
}

// A renamed directory keeps its watch, and a share's root, which no entry names, takes
// one. Catches a watch ended by any change of a directory's name, and a root taken for
// a removed directory.
func TestAWatchOutlivesARename(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice, cb := s.connected(t, signedIn(s.alice.Principal, 1), smb("alice-pc", 1))
	d := s.mkdir(t, s.fs.Root, "d", 0o755)
	for _, dir := range []vfs.Handle{d, s.fs.Root} {
		_, err := s.Watch(ctx, alice, vfs.WatchSpec{Dir: dir, Filter: openstate.ChangeAddEntry})
		s.must(t, err)
	}
	_, err := s.Rename(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: s.fs.Root}, []byte("d"), s.fs.Root, []byte("e"), false)
	s.must(t, err)
	s.touch(t, d, "in the directory")
	s.touch(t, s.fs.Root, "in the root")
	heard(t, s, cb, "in the directory", "in the root")
}

// Every change reported says whether its entry is a directory, whichever call made it.
// Here a directory's name starts with d and a file's with f. Catches a filter of file
// names alone, or of directory names alone, that cannot tell the two apart.
func TestAChangeSaysWhetherItsEntryIsADirectory(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin, root := proven(s.fs.Admin.Principal, inLab), vfs.Target{H: s.fs.Root}
	alice, cb := s.connected(t, signedIn(s.alice.Principal, 1), smb("alice-pc", 1))
	_, err := s.Watch(ctx, alice, vfs.WatchSpec{Dir: s.fs.Root, Recursive: true, Filter: ^openstate.ChangeMask(0)})
	s.must(t, err)
	mode := vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o750)}

	to, dir, file := s.mkdir(t, s.fs.Root, "dto", 0o755), s.mkdir(t, s.fs.Root, "d1", 0o755), s.touch(t, s.fs.Root, "f1")
	s.must(t, errOf(s.Link(ctx, admin, s.fs.Root, []byte("f"), file)))
	for _, name := range []string{"d", "f"} {
		s.must(t, errOf(s.Rename(ctx, admin, root, []byte(name+"1"), s.fs.Root, []byte(name+"2"), false)))
		s.must(t, errOf(s.Rename(ctx, admin, root, []byte(name+"2"), to, []byte(name+"3"), false)))
	}
	s.must(t, errOf(s.SetAttr(ctx, admin, vfs.Target{H: dir}, mode))) // through no open: only a directory is reported
	for _, name := range []string{"d3", "f3"} {
		pc := s.smb(t, "pc-"+name, s.fs.Admin.Principal)
		r, err := s.Open(ctx, pc, byName(to, name, vfs.OpenExisting, entity.ReadData|entity.WriteACL))
		s.must(t, err)
		s.must(t, errOf(s.SetAttr(ctx, pc, vfs.Target{H: r.Ref.Handle, Open: &r.Ref}, mode)))
		s.must(t, errOf(s.Unlink(ctx, admin, vfs.Target{H: to}, []byte(name))))
	}

	heard(t, s, cb, "dto", "d1", "f1", "f",
		"d1>d2", "d2", "dto/d3", "f1>f2", "f2", "dto/f3",
		"dto/d3", "dto/d3", "dto/d3", "dto/f3", "dto/f3")
	for _, ch := range changes(cb) {
		name := string(ch.Name[strings.LastIndexByte(string(ch.Name), '/')+1:])
		if ch.Dir != (name[0] == 'd') {
			t.Errorf("the change %b of %s says directory %v", ch.What, ch.Name, ch.Dir)
		}
	}
}

// A watch gives nothing to its holder once its account is disabled, but its client can
// still end it (RFC 18 §3.7). Catches an Unwatch refused as a new watch is, which leaves
// the watch behind for as long as the client lives.
func TestADisabledUsersWatchCanBeEnded(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	bob := s.user(t, "bob2", "", s.share, entity.AccessReadWrite)
	pc, _ := s.connected(t, signedIn(bob.Principal, 1), smb("bob-pc", 1))
	spec := vfs.WatchSpec{Dir: s.fs.Root, Filter: openstate.ChangeAddEntry}
	w, err := s.Watch(ctx, pc, spec)
	s.must(t, err)
	bob.Disabled = true
	s.must(t, errOf(s.cp.PutUser(ctx, bob, userGeneration(t, s.fs.Store, bob.Principal), entity.Alloc{})))
	if _, err := s.Watch(ctx, pc, spec); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a new watch: %v, want ErrAccess", err)
	}
	if err := s.Unwatch(ctx, pc, w); err != nil {
		t.Errorf("the end of the watch: %v", err)
	}
	if _, held := s.watchers.held(pc.Client, w); held {
		t.Error("the watch is still held")
	}
}
