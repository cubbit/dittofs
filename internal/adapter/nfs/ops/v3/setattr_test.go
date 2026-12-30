package v3

import (
	"bytes"
	"math"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// setattr is a SetAttr call due, its Find calls outside the rule.
var setattr = adaptertest.Expect{Call: vfs.OpSetAttr, NamesPrincipal: true}

// time3Of is t as the client sends it.
func time3Of(t time.Time) nfstime3 {
	return nfstime3{Seconds: uint32(t.Unix()), Nseconds: uint32(t.Nanosecond())}
}

// Each sattr3 arm reaches the file, the size last, since a time set after a
// write the content still stages reads back as the write's (the store's
// SetAttrs ponytail), and the reply's wcc_data is the file's
// size, mtime and ctime before the change and its fattr3 after, as the
// service holds them: a mode, a uid and a gid, a size, and each time set to
// the client's, stored as given, earlier than the file's, or to the server's,
// which the service draws one microsecond past a time ahead of every clock,
// so a time the handler read from its own clock shows.
func TestSetattrArms(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	past := time.Unix(315_532_800, 123_456_789) // 1980
	ahead := time.Unix(4_102_444_800, 0)        // 2100
	for _, c := range []struct {
		name  string
		set   sattr3
		check func(t *testing.T, f vfs.File)
	}{
		{"mode", sattr3{Mode: &setUint32{Value: 0o604}}, func(t *testing.T, f vfs.File) {
			if f.Mode != 0o604 {
				t.Errorf("mode %o, want 604", f.Mode)
			}
		}},
		{"uid and gid", sattr3{UID: &setUint32{Value: 100}, GID: &setUint32{Value: 0}}, func(t *testing.T, f vfs.File) {
			if f.Owner != g.admin.Identity.Evidence.Principal {
				t.Errorf("owner %v, want the administrator, uid 100", f.Owner)
			}
			if s, err := g.rn.Mem.Spell(t.Context(), f.Group, vfs.SchemeGID); err != nil || s.Num != 0 {
				t.Errorf("group spells gid %d, %v; want 0", s.Num, err)
			}
		}},
		{"client times", sattr3{Atime: setTime{How: setToClientTime, Time: time3Of(past)}, Mtime: setTime{How: setToClientTime, Time: time3Of(past)}}, func(t *testing.T, f vfs.File) {
			if !f.Access.Equal(past) || !f.Modify.Equal(past) {
				t.Errorf("access %v, modify %v; want both %v as given", f.Access, f.Modify, past)
			}
		}},
		{"client times ahead", sattr3{Atime: setTime{How: setToClientTime, Time: time3Of(ahead)}, Mtime: setTime{How: setToClientTime, Time: time3Of(ahead)}}, nil},
		{"server times", sattr3{Atime: setTime{How: setToServerTime}, Mtime: setTime{How: setToServerTime}}, func(t *testing.T, f vfs.File) {
			if want := ahead.Add(time.Microsecond); !f.Access.Equal(want) || !f.Modify.Equal(want) {
				t.Errorf("access %v, modify %v; want both %v, the service's clamp past the stored time", f.Access, f.Modify, want)
			}
		}},
		{"size", sattr3{Size: &setUint64{Value: 9}}, func(t *testing.T, f vfs.File) {
			if f.Size != 9 {
				t.Errorf("size %d, want 9", f.Size)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := g.file(t, h)
			got := g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: c.set}, setattr)
			after := g.file(t, h)
			uid := uint32(100)
			gid := uint32(65534)
			if s, err := g.rn.Mem.Spell(t.Context(), after.Group, vfs.SchemeGID); err == nil {
				gid = s.Num
			}
			want := append(words(0), wccOf(&before, fattrOf(after, 1, uid, gid))...)
			if !bytes.Equal(got, want) {
				t.Errorf("SETATTR answered\n%x\nwant\n%x", got, want)
			}
			if c.check != nil {
				c.check(t, after)
			}
		})
	}
}

// A guard that holds lets the change through; one that no longer holds is
// NFS3ERR_NOT_SYNC with no attributes and changes nothing; a guarded size
// change of a symlink whose guard holds is NFS3ERR_INVAL, not NOT_SYNC, since
// a client re-reading ctime could never make it succeed.
func TestSetattrGuard(t *testing.T) {
	g := newRig(t)
	root := g.rn.Mem.Store.Root
	h := g.create(t, root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	mode := sattr3{Mode: &setUint32{Value: 0o600}}

	stale := time3Of(g.file(t, h).Change.Add(-time.Second))
	got := g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: mode, Guard: &stale}, setattr)
	if want := append(words(10002), wccOf(nil, nil)...); !bytes.Equal(got, want) { // NFS3ERR_NOT_SYNC
		t.Errorf("a stale guard answered %x, want %x", got, want)
	}
	if m := g.file(t, h).Mode; m != 0o644 {
		t.Errorf("a stale guard's change left mode %o, want 644", m)
	}

	before := g.file(t, h)
	held := time3Of(before.Change)
	got = g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: mode, Guard: &held}, setattr)
	if want := append(words(0), wccOf(&before, fattrOf(g.file(t, h), 1, 100, 65534))...); !bytes.Equal(got, want) {
		t.Errorf("a guard that holds answered\n%x\nwant\n%x", got, want)
	}

	link := g.create(t, root, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("f")})
	linkHeld := time3Of(g.file(t, link).Change)
	got = g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: link}, NewAttributes: sattr3{Size: &setUint64{Value: 0}}, Guard: &linkHeld}, setattr)
	if want := append(words(22), wccOf(nil, nil)...); !bytes.Equal(got, want) { // NFS3ERR_INVAL
		t.Errorf("a symlink's guarded size answered %x, want %x", got, want)
	}
}

// A directory's wcc_data carries its before as a file's does: the
// directory's size, mtime and ctime before the change, and its attributes
// after.
func TestSetattrSendsADirectorysBefore(t *testing.T) {
	g := newRig(t)
	d := g.create(t, g.rn.Mem.Store.Root, "d", vfs.CreateArgs{Kind: vfs.CreateDir})
	before := g.file(t, d)
	got := g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: d}, NewAttributes: sattr3{Mode: &setUint32{Value: 0o700}}}, setattr)
	if want := append(words(0), wccOf(&before, fattrOf(g.file(t, d), 2, 100, 65534))...); !bytes.Equal(got, want) {
		t.Errorf("SETATTR of a directory answered\n%x\nwant\n%x", got, want)
	}
}

// Uid 65534, which a file whose owner has no uid shows,
// sets the owner to anonymous, which shows 65534 again, as cp -p's round trip
// needs; a size past 2^63 - 1 is NFS3ERR_FBIG before any call, never a
// negative size.
func TestSetattrRefusals(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	got := g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: sattr3{UID: &setUint32{Value: 65534}}}, setattr)
	if status := got[:4]; !bytes.Equal(status, words(0)) {
		t.Fatalf("SETATTR of uid 65534 answered %x, want NFS3_OK", got)
	}
	owner := g.file(t, h).Owner
	if owner == g.admin.Identity.Evidence.Principal {
		t.Errorf("SETATTR of uid 65534 left the administrator the owner")
	}
	if s, err := g.rn.Mem.Spell(t.Context(), owner, vfs.SchemeUID); err != nil || s.Num != 65534 {
		t.Errorf("the new owner spells uid %d, %v; want 65534, anonymous", s.Num, err)
	}

	size := sattr3{Size: &setUint64{Value: math.MaxInt64 + 1}}
	got = g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: size}, adaptertest.Expect{})
	if want := append(words(27), wccOf(nil, nil)...); !bytes.Equal(got, want) { // NFS3ERR_FBIG
		t.Errorf("a size of 2^63 answered %x, want %x", got, want)
	}
	if f := g.file(t, h); f.Size != 0 {
		t.Errorf("a size of 2^63 left size %d, want 0", f.Size)
	}
}

// A SetAttr the service refuses is answered its status, and a refused Find
// fails the call before any change, the mode beside the uid included: "no
// principal holds it", which Find answers an unheld uid with a directory
// configured, is NFS3ERR_INVAL, since NFSv3 has no BADOWNER.
func TestSetattrFaults(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	for _, c := range []struct {
		name string
		op   vfs.Op
		err  error
		set  sattr3
		e    adaptertest.Expect
		want uint32
	}{
		{"SetAttr not permitted", vfs.OpSetAttr, vfs.ErrPerm, sattr3{Mode: &setUint32{Value: 0o600}}, setattr, 1},                                                   // NFS3ERR_PERM
		{"SetAttr read-only", vfs.OpSetAttr, vfs.ErrReadOnly, sattr3{Mode: &setUint32{Value: 0o600}}, setattr, 30},                                                  // NFS3ERR_ROFS
		{"SetAttr over quota", vfs.OpSetAttr, &vfs.QuotaError{Scope: vfs.QuotaUser}, sattr3{UID: &setUint32{Value: 100}}, setattr, 69},                              // NFS3ERR_DQUOT
		{"SetAttr finding the uid unavailable", vfs.OpSetAttr, vfs.ErrUnavailable, sattr3{UID: &setUint32{Value: 100}}, setattr, 10006},                             // NFS3ERR_SERVERFAULT
		{"SetAttr finding no principal", vfs.OpSetAttr, vfs.ErrUnknownPrincipal, sattr3{Mode: &setUint32{Value: 0o600}, UID: &setUint32{Value: 4242}}, setattr, 22}, // NFS3ERR_INVAL
	} {
		t.Run(c.name, func(t *testing.T) {
			before := g.file(t, h)
			g.rn.Faults.Fail(c.op, c.err)
			got := g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: c.set}, c.e)
			if want := append(words(c.want), wccOf(nil, nil)...); !bytes.Equal(got, want) {
				t.Errorf("SETATTR answered %x, want %x", got, want)
			}
			if f := g.file(t, h); f.Mode != before.Mode || f.Owner != before.Owner {
				t.Errorf("a refused SETATTR left mode %o and owner %v, want %o and %v", f.Mode, f.Owner, before.Mode, before.Owner)
			}
		})
	}
}

// A change only the file's owner may make, a mode, a time the client gives,
// a uid or a gid, by another user is NFS3ERR_PERM whether or not that user
// may write the file, as chmod(2), utimensat(2) and chown(2) answer EPERM; both times set to the
// server's are NFS3ERR_ACCES for a user who may not write the file and made
// for one who may (RFC 1813 section 3.3.2).
func TestSetattrByAnotherUser(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	other := readWriter(t, g)
	past := time.Unix(1_950_000_000, 0)
	mode := sattr3{Mode: &setUint32{Value: 0o600}}
	client := sattr3{Mtime: setTime{How: setToClientTime, Time: time3Of(past)}}
	server := sattr3{Atime: setTime{How: setToServerTime}, Mtime: setTime{How: setToServerTime}}
	uid := sattr3{UID: &setUint32{Value: 65534}}
	gid := sattr3{GID: &setUint32{Value: 65534}}
	for _, c := range []struct {
		name string
		file uint32
		set  sattr3
		want uint32
	}{
		{"a mode", 0o644, mode, 1},                         // NFS3ERR_PERM
		{"a client time", 0o644, client, 1},                // NFS3ERR_PERM
		{"the server's times", 0o644, server, 13},          // NFS3ERR_ACCES
		{"a uid", 0o644, uid, 1},                           // NFS3ERR_PERM
		{"a gid", 0o644, gid, 1},                           // NFS3ERR_PERM
		{"a mode, writable", 0o666, mode, 1},               // NFS3ERR_PERM
		{"a client time, writable", 0o666, client, 1},      // NFS3ERR_PERM
		{"the server's times, writable", 0o666, server, 0}, // NFS3_OK
		{"a uid, writable", 0o666, uid, 1},                 // NFS3ERR_PERM
		{"a gid, writable", 0o666, gid, 1},                 // NFS3ERR_PERM
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := g.rn.Mem.SetAttr(t.Context(), g.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(c.file)}); err != nil {
				t.Fatal(err)
			}
			got := g.callAs(t, other, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: c.set}, setattr)
			if status := got[:4]; !bytes.Equal(status, words(c.want)) {
				t.Errorf("another user's SETATTR of %s on a %o file answered status %x, want %d", c.name, c.file, status, c.want)
			}
		})
	}
}

// A SETATTR of the size and the server's modify time in one, which Linux sends for
// ftruncate(2) and O_TRUNC, is NFS3_OK for a user the file's ACL grants write data
// alone, and cuts the file; the size beside a time the client gives is NFS3ERR_ACCES.
func TestSetattrTruncatesOnWriteDataAlone(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	other := readWriter(t, g)
	acl := vfs.ACL{Entries: []vfs.ACE{{Type: vfs.ACEAllow, Mask: vfs.ReadData | vfs.ReadAttributes | vfs.WriteData, Who: other.Identity.Evidence.Principal}}}
	if _, err := g.rn.Mem.SetACL(t.Context(), g.admin, vfs.Target{H: h}, acl); err != nil {
		t.Fatal(err)
	}
	if _, err := g.rn.Mem.SetAttr(t.Context(), g.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(20)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		size uint64
		time setTime
		want uint32
	}{
		{"the server's time", 9, setTime{How: setToServerTime}, 0},                                            // NFS3_OK
		{"a client's time", 5, setTime{How: setToClientTime, Time: time3Of(time.Unix(1_950_000_000, 0))}, 13}, // NFS3ERR_ACCES
	} {
		set := sattr3{Size: &setUint64{Value: c.size}, Mtime: c.time}
		got := g.callAs(t, other, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: set}, setattr)
		f, err := g.rn.Mem.GetAttr(t.Context(), g.admin, h)
		if status := got[:4]; !bytes.Equal(status, words(c.want)) || err != nil || f.Size != 9 {
			t.Errorf("a SETATTR of size %d and %s answered status %x, the file %d bytes after it, %v; want %d and 9 bytes", c.size, c.name, status, f.Size, err, c.want)
		}
	}
}

// A SETATTR of mode 02755 by the owner of a file whose owner and group are
// uid and gid 65534, under AUTH_SYS: claiming gid 65534 it is in the file's
// group and the file keeps setgid; claiming gid 65533 it is not, and the bit
// is cleared while the rest of the mode is set, as chmod(2) does.
func TestSetattrByNobodyOutsideNogroupClearsSetgid(t *testing.T) {
	g := newRig(t)
	g.rn.Mem.OpenToEveryone(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o755)})
	if _, err := g.rn.Mem.SetAttr(t.Context(), g.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(vfs.AnonymousPrincipal).WithGroup(vfs.AnonymousGroupPrincipal)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		gid  uint32
		want uint32
	}{
		{"gid 65534, in the file's group", 65534, 0o2755},
		{"gid 65533, outside the file's group", 65533, 0o755},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := g.rn.Mem.SetAttr(t.Context(), g.admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(0o755)}); err != nil {
				t.Fatal(err)
			}
			nobody := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: 65534, GID: c.gid}}, Caps: vfs.NFSv3Caps}
			got := g.callAs(t, nobody, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: sattr3{Mode: &setUint32{Value: 0o2755}}}, setattr)
			if status := got[:4]; !bytes.Equal(status, words(0)) {
				t.Fatalf("the owner's SETATTR of mode 02755 answered status %x, want NFS3_OK", status)
			}
			if mode := g.file(t, h).Mode; mode != c.want {
				t.Errorf("mode after the owner's SETATTR of 02755 = %o, want %o", mode, c.want)
			}
		})
	}
}

// A SETATTR naming a uid and a gid no record holds answers NFS3_OK, and the
// reply's attributes carry the bare numbers.
func TestSetattrToAnIDNoRecordHolds(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	const unheld = 4242 // a uid and gid no principal of the rig holds
	before := g.file(t, h)
	got := g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: sattr3{UID: &setUint32{Value: unheld}, GID: &setUint32{Value: unheld}}}, setattr)
	want := append(words(0), wccOf(&before, fattrOf(g.file(t, h), 1, unheld, unheld))...)
	if !bytes.Equal(got, want) {
		t.Errorf("SETATTR to uid and gid %d answered\n%x\nwant\n%x", unheld, got, want)
	}
}

// A SETATTR naming uid or gid 4294967295, (uid_t)-1, which chown(2) never
// sets, is NFS3ERR_INVAL and changes nothing: no file is owned by it.
func TestSetattrToNoIDIsInval(t *testing.T) {
	g := newRig(t)
	h := g.create(t, g.rn.Mem.Store.Root, "f", vfs.CreateArgs{Kind: vfs.CreateRegular})
	before := g.file(t, h)
	for _, set := range []sattr3{{UID: &setUint32{Value: math.MaxUint32}}, {GID: &setUint32{Value: math.MaxUint32}}} {
		got := g.call(t, procSetattr, &setattr3Args{Object: nfsFH3{Data: h}, NewAttributes: set}, setattr)
		if want := append(words(22), wccOf(nil, nil)...); !bytes.Equal(got, want) { // NFS3ERR_INVAL
			t.Errorf("SETATTR to %+v answered %x, want NFS3ERR_INVAL %x", set, got, want)
		}
		if f := g.file(t, h); f.Owner != before.Owner || f.Group != before.Group {
			t.Errorf("SETATTR to (uid_t)-1 left owner %v, group %v; want %v, %v", f.Owner, f.Group, before.Owner, before.Group)
		}
	}
}
