package vfs

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A POSIX program that opens a file, chmods it to 0 and keeps using the open
// descriptor must not lose its data access, and NFSv3 cannot tie a READ or a
// WRITE to the open that checked it. So an anonymous data access, a read, a
// write and a size change, is granted to the file's owner whatever the mode
// says, as knfsd's NFSD_MAY_OWNER_OVERRIDE; another caller is still refused.
func TestTheOwnerKeepsItsDataAccessAfterChmodZero(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o600)
	alice, bob := proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)
	_, err := s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithMode(0), nil, nil, nil)
	s.must(t, err)

	if w, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable); err != nil || w.N != 5 {
		t.Fatalf("the owner's v3 write after chmod 0: n=%d, %v; want it written", w.N, err)
	}
	buf := make([]byte, 5)
	if rd, err := s.Read(ctx, alice, vfs.Anonymous(h), 0, buf); err != nil || string(buf[:rd.N]) != "hello" {
		t.Errorf("the owner's v3 read after chmod 0: %q, %v; want it served", buf[:rd.N], err)
	}
	if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(2)}); err != nil {
		t.Errorf("the owner's truncate after chmod 0: %v; want it truncated", err)
	}
	if f, err := s.GetAttr(ctx, alice, h); err != nil || f.Size != 2 {
		t.Errorf("the file's size after the owner's truncate: %d, %v; want 2", f.Size, err)
	}

	if _, err := s.Write(ctx, bob, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("another caller's v3 write after the owner's chmod 0: %v; want ErrAccess", err)
	}
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(0)}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("another caller's truncate after the owner's chmod 0: %v; want ErrAccess", err)
	}
}

// The owner's open descriptor survives a stored ACL that denies it data too,
// as knfsd's override is judged before the ACL: alice reads and writes her
// file whose ACL denies OWNER@ write data; bob, granted read alone, does not.
func TestTheOwnerKeepsItsDataAccessThroughAnACLDenyingIt(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o600)
	alice, bob := proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)
	_, err := s.SetACL(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: h}, entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEDeny, Mask: entity.WriteData, Who: entity.Owner},
		{Type: entity.ACEAllow, Mask: entity.ReadData, Who: entity.Everyone},
	}})
	s.must(t, err)

	if _, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable); err != nil {
		t.Errorf("the owner's v3 write through an ACL denying OWNER@ write data: %v; want it written", err)
	}
	buf := make([]byte, 5)
	if rd, err := s.Read(ctx, alice, vfs.Anonymous(h), 0, buf); err != nil || string(buf[:rd.N]) != "hello" {
		t.Errorf("the owner's v3 read through the ACL: %q, %v; want it served", buf[:rd.N], err)
	}
	if _, err := s.Write(ctx, bob, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("another caller's v3 write through the ACL: %v; want ErrAccess", err)
	}
}

// The override is not a way past admission: on a share that grants the owner
// read alone, an anonymous write is still refused.
func TestTheOwnerOverrideStaysBehindTheShareGrant(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	ro := s.user(t, "ro", "", s.share, entity.AccessRead)
	h := s.file(t, "f", ro.Principal, 0)
	_, err := s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithMode(0), nil, nil, nil)
	s.must(t, err)

	c := proven(ro.Principal, inLab)
	if _, err := s.Write(ctx, c, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a read-only grant's anonymous write after chmod 0: %v; want ErrAccess", err)
	}
}

// The owner's access through an open was already checked at open, and stays:
// a write and a read through the state after a chmod 0 are served, both on
// the path an NFSv4.0 client takes.
func TestAnOwnerKeepsItsOpenThroughChmodZero(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o600)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	_, err := s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithMode(0), nil, nil, nil)
	s.must(t, err)

	if _, err := s.Write(ctx, pc, ref, 0, []byte("hello"), vfs.Unstable); err != nil {
		t.Errorf("the owner's write through its open after chmod 0: %v; want it written", err)
	}
	buf := make([]byte, 5)
	if rd, err := s.Read(ctx, pc, ref, 0, buf); err != nil || string(buf[:rd.N]) != "hello" {
		t.Errorf("the owner's read through its open after chmod 0: %q, %v; want it served", buf[:rd.N], err)
	}
}

// A setuid file's setid bits are cleared by the owner's change after a chmod 0
// too: the change is allowed on the same open-checked access, so clearing them
// must not refuse it. Another caller is still refused.
func TestTheOwnerClearsSetIDAfterChmodZero(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "suid", s.alice.Principal, 0o4444)
	alice, bob := proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)

	if _, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable); err != nil {
		t.Fatalf("the owner's v3 write to a setuid file after chmod 0: %v; want it written", err)
	}
	if f, err := s.GetAttr(ctx, alice, h); err != nil || f.Mode&0o6000 != 0 {
		t.Errorf("the file's mode after the owner's write: %o, %v; want setid cleared", f.Mode, err)
	}
	_, err := s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithMode(0o4444), nil, nil, nil)
	s.must(t, err)
	if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(0)}); err != nil {
		t.Errorf("the owner's truncate of a setuid file after chmod 0: %v; want it truncated", err)
	}
	if _, err := s.Write(ctx, bob, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("another caller's v3 write to the setuid file: %v; want ErrAccess", err)
	}
}

// chmod(2)'s setgid rule for the owner of a file whose group is gid 65534,
// which uid 65534 maps to as well: claiming uid 65534 with gid 65534 it is in
// the file's group and keeps setgid; claiming uid 65534 with gid 65533 it is
// not, and the bit is cleared while the rest of the mode is set.
func TestChmodByAnOwnerOutsideNogroupClearsSetgid(t *testing.T) {
	c := newClaimedShare(t)
	ctx := t.Context()
	h := c.file(t, "f", entity.AnonymousPrincipal, 0o755)
	_, err := c.fs.Store.Files().SetAttrs(ctx, c.fs.Admin, h, entity.Attrs{}.WithGroup(entity.AnonymousPrincipal), nil, nil, nil)
	c.must(t, err)
	for _, row := range []struct {
		name string
		gid  uint32
		want uint32
	}{
		{"gid 65534, in the file's group", 65534, 0o2755},
		{"gid 65533, outside the file's group", 65533, 0o755},
	} {
		c.must(t, errOf(c.fs.Store.Files().SetAttrs(ctx, c.fs.Admin, h, entity.Attrs{}.WithMode(0o755), nil, nil, nil)))
		if _, err := c.SetAttr(ctx, claimed(inLab, 65534, row.gid), vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o2755)}); err != nil {
			t.Fatalf("%s: chmod 02755 by the owner: %v", row.name, err)
		}
		if got := c.record(t, h).Mode; got != row.want {
			t.Errorf("%s: mode after the owner's chmod 02755 = %o, want %o", row.name, got, row.want)
		}
	}
}

// open(2)'s setgid rule in a setgid directory whose group is gid 65534: a
// file uid 65534 creates there with setgid takes the directory's group, and
// keeps the bit claiming gid 65534, a member, but not claiming gid 65533.
func TestCreateByNobodyOutsideNogroupClearsSetgid(t *testing.T) {
	c := newClaimedShare(t)
	ctx := t.Context()
	_, err := c.fs.Store.Files().SetAttrs(ctx, c.fs.Admin, c.dir, entity.Attrs{}.WithGroup(entity.AnonymousPrincipal).WithMode(0o2777), nil, nil, nil)
	c.must(t, err)
	for _, row := range []struct {
		name string
		gid  uint32
		want uint32
	}{
		{"gid 65534, in the directory's group", 65534, 0o2755},
		{"gid 65533, outside the directory's group", 65533, 0o755},
	} {
		r, err := c.Create(ctx, claimed(inLab, 65534, row.gid), c.dir, []byte(row.name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o2755)})
		if err != nil {
			t.Fatalf("%s: create 02755: %v", row.name, err)
		}
		if got := c.record(t, r.Handle); got.Mode != row.want || got.Group != entity.AnonymousPrincipal {
			t.Errorf("%s: created file's mode %o, group %v; want %o, anonymous", row.name, got.Mode, got.Group, row.want)
		}
	}
}
