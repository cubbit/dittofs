package openstate

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// dirIn creates directory name in the share's root, holding one entry when
// full, and returns its key and the request that opens it through the root.
func (f *fixture) dirIn(t *testing.T, name string, full bool) (FileKey, OpenRequest) {
	t.Helper()
	h, dir := f.fs.Create(t, f.fs.Admin, f.fs.Root, name, metadata.NewFile{Type: entity.Directory, Mode: 0o755})
	if full {
		f.fs.Create(t, f.fs.Admin, h, "child", metadata.NewFile{Type: entity.Regular, Mode: 0o644})
	}
	_, root, err := f.fs.Root.Parse()
	if err != nil {
		t.Fatal(err)
	}
	return FileKey{Share: f.fs.Share.ID, Shard: ShardID(dir.Shard), ID: dir.ID}, OpenRequest{Via: root, Name: []byte(name)}
}

// deletePending is what DeletePending answers for file.
func (f *fixture) deletePending(t *testing.T, file FileKey) bool {
	t.Helper()
	got, err := f.Opens().DeletePending(ctx, file)
	if err != nil {
		t.Fatalf("DeletePending: %v", err)
	}
	return got
}

// The mark of one open is read whichever open asks: none is there while the
// open that asked delete on close is open, and it stays while another open
// keeps the file once that one closed.
func TestDeletePendingIsTheFilesNotTheOpens(t *testing.T) {
	f := newFixture(t)
	p, q := f.caller(t, smb("p-pc")), f.caller(t, smb("q-pc"))
	file := anyFile()
	marker := f.mustOpen(t, p, file, OpenRequest{Access: rd | del, DeleteOnClose: true})
	f.mustOpen(t, q, file, OpenRequest{Access: rd})
	if f.deletePending(t, file) {
		t.Error("delete pending while the delete-on-close open is still open")
	}
	f.close(t, p, marker)
	if !f.deletePending(t, file) {
		t.Error("not delete pending once the delete-on-close open closed beside another")
	}
}

// A disposition is refused on a directory holding an entry, and leaves it
// unmarked; the refusal comes after the open's own rights, and clearing the
// mark checks no entry.
func TestADirectoryHoldingAnEntryIsNotMarked(t *testing.T) {
	f := newFixture(t)
	p := f.caller(t, smb("p-pc"))
	yes, no := true, false
	set := func(o Open, v *bool) error { return f.Opens().Update(ctx, p, o.ID, OpenUpdate{Delete: v}) }

	full, r := f.dirIn(t, "full", true)
	r.Access = rd
	if err := set(f.mustOpen(t, p, full, r), &yes); !errors.Is(err, ErrAccess) {
		t.Errorf("a disposition through an open without delete access: %v, want ErrAccess", err)
	}
	r.Access = rd | del
	o := f.mustOpen(t, p, full, r)
	if err := set(o, &yes); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("a disposition on a directory holding an entry: %v, want ErrNotEmpty", err)
	}
	if f.deletePending(t, full) {
		t.Error("the refused disposition left the directory delete pending")
	}
	if err := set(o, &no); err != nil {
		t.Errorf("clearing the disposition of a directory holding an entry: %v", err)
	}

	empty, r := f.dirIn(t, "empty", false)
	r.Access = rd | del
	o = f.mustOpen(t, p, empty, r)
	if err := set(o, &yes); err != nil {
		t.Fatalf("a disposition on an empty directory: %v", err)
	}
	if !f.deletePending(t, empty) {
		t.Error("an empty directory is not delete pending after its disposition was set")
	}
}

// Every way an open ends applies its delete on close alike: an empty
// directory's unlink is handed to the service, and one holding an entry, or
// whose entries cannot be read, is left unmarked.
func TestDeleteOnCloseOfADirectory(t *testing.T) {
	type end struct {
		name string
		end  func(t *testing.T, f *fixture, c Caller, o Open)
	}
	ends := []end{
		{"closed", func(t *testing.T, f *fixture, c Caller, o Open) {
			if r := f.close(t, c, o); r.Unlink != nil {
				f.sink.Closed(entity.FileID{}, r) // told as the table's own closes are
			}
		}},
		{"timed out", func(t *testing.T, f *fixture, c Caller, _ Open) {
			f.disconnect(t, c, s1)
			f.idle(time.Minute)
		}},
		{"revoked", func(t *testing.T, f *fixture, c Caller, _ Open) {
			if err := f.Revoke(ctx, c.Client); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, dir := range []struct {
		name             string
		full, unreadable bool
		removed          bool
	}{
		{name: "empty", removed: true},
		{name: "holding an entry", full: true},
		{name: "unreadable", unreadable: true},
	} {
		for _, e := range ends {
			t.Run(dir.name+"/"+e.name, func(t *testing.T) {
				f := newFixture(t)
				c, other := f.caller(t, smbMachine("pc-a")), f.caller(t, smb("pc-b"))
				file, r := f.dirIn(t, "d", dir.full)
				r.Access, r.DeleteOnClose, r.Lease, r.Want = rd|del, true, LeaseKey{3}, rh
				o := f.mustOpen(t, c, file, keep(r, entity.DurabilityDurable, s1, time.Minute, 1))
				f.entries.fail.Store(dir.unreadable)
				e.end(t, f, c, o)
				f.entries.fail.Store(false)

				if _, held := f.byID.get(o.ID); held {
					t.Fatal("the open is still held")
				}
				unlinks := 0
				for _, cl := range f.sink.closed {
					if cl.r.Unlink != nil {
						unlinks++
					}
				}
				if got := unlinks == 1; got != dir.removed {
					t.Errorf("%d unlinks handed to the service, want removed = %v", unlinks, dir.removed)
				}
				if !dir.removed {
					f.mustOpen(t, other, file, OpenRequest{Access: rd})
				}
			})
		}
	}
}

// A disposition whose entry read fails is refused with the read's error, and
// marks nothing.
func TestAnUnreadableDirectoryIsNotMarked(t *testing.T) {
	f := newFixture(t)
	p := f.caller(t, smb("p-pc"))
	file, r := f.dirIn(t, "d", false)
	r.Access = rd | del
	o := f.mustOpen(t, p, file, r)
	f.entries.fail.Store(true)
	yes := true
	if err := f.Opens().Update(ctx, p, o.ID, OpenUpdate{Delete: &yes}); !errors.Is(err, errEntries) {
		t.Errorf("a disposition whose entry read fails: %v, want the read's error", err)
	}
	if f.deletePending(t, file) {
		t.Error("the failed disposition left the directory delete pending")
	}
}
