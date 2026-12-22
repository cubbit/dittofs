package v4

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// getattr runs GETATTR of attrs on fh as c at minor version v and answers
// its result.
func getattr(t *testing.T, rn *adaptertest.Runner, c vfs.Call, v core.Version, fh vfs.Handle, attrs ...int) []byte {
	t.Helper()
	in := newCompound(t, rn, c, v)
	in.state().Cur.FH = fh
	return in.do(codeGetAttr, bitmap(attrs...))
}

// attrsResult is GETATTR's result on a success: its head and the fattr4
// holding attrs, whose values, in the order of their numbers, are vals.
func attrsResult(attrs []int, vals ...[]byte) []byte {
	return append(opHead(codeGetAttr, statusOK), fattr4(attrs, vals...)...)
}

// boolean is XDR's encoding of a bool (RFC 4506 section 4.4).
func boolean(b bool) []byte {
	if b {
		return words(1)
	}
	return words(0)
}

// claiming is a call over AUTH_SYS claiming uid, and as its gid one no
// principal holds as a uid, proving nothing, from the address the
// administrator's calls come from.
func claiming(rn *adaptertest.Runner, uid uint32) vfs.Call {
	return vfs.Call{Identity: vfs.Identity{
		Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: uid, GID: 4000}, Client: rn.Mem.Admin().Identity.Client,
	}, Caps: vfs.NFSv4Caps}
}

// uidOf is the uid p holds.
func uidOf(t *testing.T, rn *adaptertest.Runner, p vfs.Principal) uint32 {
	t.Helper()
	s, err := rn.Mem.Spell(t.Context(), p, vfs.SchemeUID)
	if err != nil {
		t.Fatalf("Spell: %v", err)
	}
	return s.Num
}

// must fails the test on a setup step's error.
func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// GETATTR answers each attribute of the table alone, from the minor version
// that defines it, with the value its RFC 21 source gives a file whose every
// field is set, and before that version answers without it; a set-only one
// is NFS4ERR_INVAL at every version; and every attribute asked at once is
// answered in the order of its number. fileid is the stored Number, and
// outside the filehandle no byte of the reply is the FileID (RFC 21 sections
// 7.1 and 11.3, Appendix B; RFC 8881 section 5.5).
func TestGetattrAnswersEveryAttribute(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin, root := t.Context(), rn.Mem.Admin(), rn.Mem.Store.Root
	alice := adaptertest.OtherUser(t, rn.Mem).Identity.Evidence.Principal
	staff := rn.Mem.AddGroup(t, "staff", 3000)
	made := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	fh := made.Handle
	must[vfs.WriteResult](t)(rn.Mem.Write(ctx, admin, vfs.Anonymous(fh), 0, []byte("hello"), vfs.FileSync))
	must[vfs.CreateResult](t)(rn.Mem.Link(ctx, admin, root, []byte("g"), fh))
	birth, access, modify := time.Unix(1700000001, 111), time.Unix(1700000002, 222), time.Unix(1700000003, 333)
	must[vfs.WCC](t)(rn.Mem.SetAttr(ctx, admin, vfs.Target{H: fh}, vfs.AttrChange{Attrs: vfs.Attrs{}.
		WithMode(0o640).WithFlags(vfs.FlagHidden | vfs.FlagSystem | vfs.FlagArchive).WithOwner(alice).WithGroup(staff).
		WithBirth(birth).WithAccess(access).WithModify(modify)}))
	f := must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, fh))
	info := must[vfs.FilesystemInfo](t)(rn.Mem.StatFS(ctx, admin, fh))
	if f.Size != 5 || f.Nlink != 2 || f.Number == 0 || info.Usage.Files == 0 {
		t.Fatalf("the file is %+v in %+v, want 5 bytes under 2 links", f, info)
	}
	const unlimited = 1<<63 - 1
	used := must[vfs.Usage](t)(func() (vfs.Usage, error) {
		u, _, err := rn.Mem.Quota(ctx, admin, fh, admin.Identity.Evidence.Principal)
		return u, err
	}())
	// The ACL mode 0640 implies, the file holding none of its own: OWNER@
	// allowed read and write, GROUP@ read, each with the rights every mode
	// bit carries (RFC 19 section 4.1).
	modeACL := append(append(words(2), aceBytes(0, 0, 0x0012019f, "OWNER@")...), aceBytes(0, 0x40, 0x00120089, "GROUP@")...)
	want := map[string][]byte{
		"acl":               modeACL,
		"aclsupport":        words(0xf),
		"dacl":              append(words(0x4), modeACL...), // ACL4_DEFAULTED
		"sacl":              words(0, 0),                    // no audit list, nor flags
		"type":              words(1),                       // NF4REG
		"fh_expire_type":    words(0),                       // FH4_PERSISTENT
		"change":            hyper(f.Version.Counter()),
		"size":              hyper(5),
		"link_support":      boolean(true),
		"symlink_support":   boolean(true),
		"named_attr":        boolean(false),
		"fsid":              f.Share[:],
		"unique_handles":    boolean(true),
		"lease_time":        words(90),
		"rdattr_error":      words(0),
		"archive":           boolean(true),
		"cansettime":        boolean(true),
		"case_insensitive":  boolean(false),
		"case_preserving":   boolean(true),
		"chown_restricted":  boolean(true),
		"filehandle":        opaque(fh),
		"fileid":            hyper(f.Number),
		"files_avail":       hyper(unlimited - uint64(info.Usage.Files)),
		"files_free":        hyper(unlimited - uint64(info.Usage.Files)),
		"files_total":       hyper(unlimited),
		"fs_locations":      words(0, 0),
		"hidden":            boolean(true),
		"homogeneous":       boolean(true),
		"maxfilesize":       hyper(unlimited),
		"maxlink":           words(1<<32 - 1),
		"maxname":           words(255),
		"maxread":           hyper(1 << 20),
		"maxwrite":          hyper(1 << 20),
		"mode":              words(0o640),
		"no_trunc":          boolean(true),
		"numlinks":          words(2),
		"owner":             opaque([]byte("alice@localdomain")),
		"owner_group":       opaque([]byte("staff@localdomain")),
		"quota_avail_hard":  hyper(unlimited - uint64(used.Bytes)),
		"quota_avail_soft":  hyper(unlimited - uint64(used.Bytes)),
		"quota_used":        hyper(uint64(used.Bytes)),
		"rawdev":            words(0, 0),
		"space_avail":       hyper(unlimited - uint64(info.Usage.Bytes)),
		"space_free":        hyper(unlimited - uint64(info.Usage.Bytes)),
		"space_total":       hyper(unlimited),
		"space_used":        hyper(uint64(f.Charged)),
		"system":            boolean(true),
		"time_access":       stamp(access),
		"time_create":       stamp(birth),
		"time_delta":        append(hyper(0), words(1)...),
		"time_metadata":     stamp(f.Change),
		"time_modify":       stamp(modify),
		"mounted_on_fileid": hyper(f.Number),
		"fs_charset_cap":    words(0x1), // FSCHARSET_CAP4_CONTAINS_NON_UTF8
		"clone_blksize":     words(0),
		"change_attr_type":  words(4), // NFS4_CHANGE_TYPE_IS_UNDEFINED
		"xattr_support":     boolean(true),
	}
	for v := range core.Version(3) {
		var supported, all []int
		var vals [][]byte
		for _, r := range served {
			if r.since <= v {
				supported = append(supported, r.n)
			}
		}
		want["supported_attrs"] = bitmap(supported...)
		// mode, owner, owner_group, acl and the set-only times, and
		// mode_umask where it is defined.
		want["suppattr_exclcreat"] = bitmap(12, 33, 36, 37, 48, 54)
		if v >= 2 {
			want["suppattr_exclcreat"] = bitmap(12, 33, 36, 37, 48, 54, 81)
		}
		for _, r := range served {
			got := getattr(t, rn, admin, v, fh, r.n)
			switch val, known := want[r.name]; {
			case r.setOnly:
				if !bytes.Equal(got, opHead(codeGetAttr, statusInval)) {
					t.Errorf("minor %d: GETATTR of %s, set-only, answered %x, want NFS4ERR_INVAL alone", v, r.name, got)
				}
			case !known:
				t.Fatalf("the test holds no value for %s", r.name)
			case r.since > v:
				if !bytes.Equal(got, attrsResult(nil)) {
					t.Errorf("minor %d: GETATTR of %s, defined from %d, answered %x, want no attribute", v, r.name, r.since, got)
				}
			default:
				if !bytes.Equal(got, attrsResult([]int{r.n}, val)) {
					t.Errorf("minor %d: GETATTR of %s answered\n%x\nwant\n%x", v, r.name, got, attrsResult([]int{r.n}, val))
				}
				if r.name != "filehandle" {
					all, vals = append(all, r.n), append(vals, val)
				}
			}
		}
		got := getattr(t, rn, admin, v, fh, all...)
		if !bytes.Equal(got, attrsResult(all, vals...)) {
			t.Errorf("minor %d: GETATTR of every attribute answered\n%x\nwant\n%x", v, got, attrsResult(all, vals...))
		}
		if bytes.Contains(got, f.ID[:]) {
			t.Errorf("minor %d: GETATTR's reply %x carries the FileID %x", v, got, f.ID[:])
		}
	}

	dev := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, root, []byte("tty"), vfs.CreateArgs{Kind: vfs.CreateChar, Dev: 4<<32 | 64}))
	if got, want := getattr(t, rn, admin, 0, dev.Handle, 1, 41), attrsResult([]int{1, 41}, words(4), words(4, 64)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of a character device's type and rawdev answered %x, want %x", got, want)
	}
}

// A GETATTR asking, beside size, for sec_label, a layout attribute, a number
// no minor version defines and one past the mask's three words is answered
// NFS4_OK with size alone, at every minor version, and the unknown words of a
// longer bitmap are dropped rather than refused (RFC 8881 section 18.7.3,
// RFC 21 section 8.2 and Appendix B).
func TestGetattrLeavesOutWhatIsNotServed(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	root := rn.Mem.Store.Root
	size := must[vfs.File](t)(rn.Mem.GetAttr(t.Context(), rn.Mem.Admin(), root)).Size
	for v := range core.Version(3) {
		if got, want := getattr(t, rn, rn.Mem.Admin(), v, root, 4, 62, 80, 95, 100, 1000), attrsResult([]int{4}, hyper(uint64(size))); !bytes.Equal(got, want) {
			t.Errorf("minor %d: GETATTR answered %x, want size alone, %x", v, got, want)
		}
		for n, name := range notServed {
			if got := getattr(t, rn, rn.Mem.Admin(), v, root, n); !bytes.Equal(got, attrsResult(nil)) {
				t.Errorf("minor %d: GETATTR of %s, not served, answered %x, want NFS4_OK and no attribute", v, name, got)
			}
		}
	}
	c := newCompound(t, rn, rn.Mem.Admin(), 1)
	c.state().Cur.FH = root
	nine := c.want("a request of nine words", codeGetAttr, words(9, 1<<4, 0, 0, 0, 0, 0, 0, 0, 0), statusOK)
	if want := attrsResult([]int{4}, hyper(uint64(size))); !bytes.Equal(nine, want) {
		t.Errorf("a request of nine words answered %x, want size alone, %x", nine, want)
	}
}

// Every attribute bitmap the client sends is read to maxRequestWords: a tag
// cannot name the constant.
func TestAttributeBitmapBound(t *testing.T) {
	want := fmt.Sprintf("max=%d", maxRequestWords)
	for _, c := range []struct {
		typ   reflect.Type
		field string
	}{
		{reflect.TypeFor[getattrArgs](), "Request"},
		{reflect.TypeFor[readdirArgs](), "Request"},
		{reflect.TypeFor[fattr](), "Mask"},
		{reflect.TypeFor[getDirDelegArgs](), "ChildAttributes"},
		{reflect.TypeFor[getDirDelegArgs](), "DirAttributes"},
	} {
		f, ok := c.typ.FieldByName(c.field)
		if !ok || !slices.Contains(strings.Split(f.Tag.Get("xdr"), ","), want) {
			t.Errorf("%s.%s tag = %q, want %s", c.typ.Name(), c.field, f.Tag.Get("xdr"), want)
		}
	}
}

// A set-only attribute asked for is refused before any call: on a current
// filehandle that names nothing the answer is NFS4ERR_INVAL, where the
// service would have answered NFS4ERR_STALE (RFC 8881 section 5.5).
func TestGetattrRefusesASetOnlyAttributeBeforeAnyCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	nothing := vfs.Handle("names nothing")
	for _, n := range []int{48, 54} {
		if got := getattr(t, rn, rn.Mem.Admin(), 1, nothing, 4, n); !bytes.Equal(got, opHead(codeGetAttr, statusInval)) {
			t.Errorf("GETATTR of size and attribute %d answered %x, want NFS4ERR_INVAL alone", n, got)
		}
	}
	if got := getattr(t, rn, rn.Mem.Admin(), 1, nothing, 4); !bytes.Equal(got, opHead(codeGetAttr, statusStale)) {
		t.Errorf("GETATTR of size answered %x, want NFS4ERR_STALE alone", got)
	}
}

// A pseudo directory and the shares mounted below it: the pseudo-root,
// mounted on nothing, reports its own fileid as mounted_on_fileid, and, as
// every pseudo directory, neither link nor xattr support; /a reports the one
// reserved fsid {0, 0}, a link count of 2 plus its two shares, a
// filesystem's name limit and no times; each share's root reports its own
// fsid, its ShareID, and as mounted_on_fileid the number of the pseudo node it
// is mounted on, which is neither its fileid nor its neighbour's; and a file
// inside a share reports its fileid there, also when the request makes a
// StatFS for another attribute. The adapter branches on none of it (RFC 21
// section 7.4, RFC 17 section 4.9).
func TestGetattrAcrossAMount(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin := t.Context(), rn.Mem.Admin()
	_, b := rn.Mem.AddShare(t, "b", "/a/b")
	_, c := rn.Mem.AddShare(t, "c", "/a/c")
	walk := newCompound(t, rn, admin, 1)
	walk.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	top := walk.state().Cur.FH
	walk.want(`LOOKUP "a"`, codeLookup, opaque([]byte("a")), statusOK)
	a := walk.state().Cur.FH
	tf := must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, top))
	if !tf.IsRoot() || tf.Number == 0 {
		t.Fatalf("the pseudo-root is %+v, want a root numbered", tf)
	}
	// link_support, fileid, mounted_on_fileid, xattr_support.
	if got, want := getattr(t, rn, admin, 2, top, 5, 20, 55, 82), attrsResult([]int{5, 20, 55, 82},
		boolean(false), hyper(tf.Number), hyper(tf.Number), boolean(false)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of the pseudo-root answered\n%x\nwant\n%x", got, want)
	}
	nodes := map[string]uint64{}
	for _, e := range must[vfs.Page](t)(rn.Mem.ReadDir(ctx, admin, a, 0, 10, 0)).Entries {
		nodes[string(e.Name)] = e.Number
	}
	if nodes["b"] == 0 || nodes["c"] == 0 || nodes["b"] == nodes["c"] {
		t.Fatalf("/a lists %v, want b and c under numbers of their own", nodes)
	}
	af := must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, a))
	// fsid, fileid, maxname, numlinks, time_modify, mounted_on_fileid.
	if got, want := getattr(t, rn, admin, 1, a, 8, 20, 29, 35, 53, 55), attrsResult([]int{8, 20, 29, 35, 53, 55},
		hyper(0), hyper(0), hyper(af.Number), words(255), words(4), hyper(0), words(0), hyper(af.Number)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of /a answered\n%x\nwant\n%x", got, want)
	}
	for name, root := range map[string]vfs.Handle{"b": b, "c": c} {
		rf := must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, root))
		if rf.Number == nodes[name] {
			t.Fatalf("/a/%s's root and its mount node share the number %d", name, rf.Number)
		}
		if got, want := getattr(t, rn, admin, 1, root, 8, 20, 55), attrsResult([]int{8, 20, 55}, rf.Share[:], hyper(rf.Number), hyper(nodes[name])); !bytes.Equal(got, want) {
			t.Errorf("GETATTR of /a/%s's root answered\n%x\nwant\n%x", name, got, want)
		}
	}
	in := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, b, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	if got, want := getattr(t, rn, admin, 1, in.Handle, 29, 55), attrsResult([]int{29, 55}, words(255), hyper(in.File.Number)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of a file in /a/b answered %x, want its fileid as mounted_on_fileid, %x", got, want)
	}
}

// mounted_on_fileid of a file that is no share's root is its fileid, so a
// GETATTR of it and size makes no StatFS (RFC 21 section 7.4, Appendix D).
func TestGetattrOfAFileMakesNoStatFS(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin := t.Context(), rn.Mem.Admin()
	made := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, rn.Mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	// The runner fails a request that leaves a fault unfired, so the handler
	// is called here and the fault read back, still armed.
	rn.Faults.Fail(vfs.OpStatFS, vfs.ErrIO)
	st := &protocol.State{}
	st.Cur.FH = made.Handle
	res, err := (&Handlers{VFS: rn.Rec}).getattr(ctx, &core.Request{Call: admin, Version: 1, State: st}, getattrArgs{Request: maskOf(4, 55)})
	if err != nil || res.Ok == nil {
		t.Fatalf("GETATTR of size and mounted_on_fileid answered %v, want NFS4_OK", err)
	}
	if got, want := encoded(t, res.Ok.Attrs, 1), fattr4([]int{4, 55}, hyper(0), hyper(made.File.Number)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of size and mounted_on_fileid answered %x, want %x", got, want)
	}
	if armed := rn.Faults.Disarm(); !slices.Equal(armed, []vfs.Op{vfs.OpStatFS}) {
		t.Errorf("GETATTR left the faults on %v armed, want StatFS's: a StatFS made", armed)
	}
}

// Each attribute StatFS answers, asked alone, is answered from a StatFS, as
// it is asked among the others. A file in a share with limits and a pseudo
// directory, which allows only UTF-8 names, show it: between them, each
// attribute differs from what a reply made with no StatFS would carry (RFC 21
// Appendix B).
func TestGetattrMakesAStatFSForEachFilesystemAttribute(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin := t.Context(), rn.Mem.Admin()
	id, b := rn.Mem.AddShare(t, "b", "/a/b")
	var q vfs.Quota
	q.Hard.Bytes, q.Hard.Files = 1000, 100
	must[uint64](t)(rn.Mem.Store.Store.ControlPlane().SetQuota(ctx, id, q, 0))
	in := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, b, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	walk := newCompound(t, rn, admin, 1)
	walk.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	walk.want(`LOOKUP "a"`, codeLookup, opaque([]byte("a")), statusOK)
	rows := map[int]attrRow{}
	for _, r := range served {
		rows[r.n] = r
	}
	// link_support, case_insensitive, case_preserving, files_avail,
	// files_free, files_total, maxname, space_avail, space_free, space_total,
	// time_delta, fs_charset_cap, xattr_support.
	fs := []int{5, 16, 17, 21, 22, 23, 29, 42, 43, 44, 51, 76, 82}
	for name, fh := range map[string]vfs.Handle{"a file in /a/b": in.Handle, "/a": walk.state().Cur.FH} {
		all, head := getattr(t, rn, admin, 2, fh, fs...), len(attrsResult(fs))
		n := head
		for _, a := range fs {
			n += rows[a].size
		}
		if len(all) != n {
			t.Fatalf("%s: GETATTR of every filesystem attribute answered %x, want %d bytes", name, all, n)
		}
		vals := all[head:]
		for _, a := range fs {
			val := vals[:rows[a].size]
			vals = vals[rows[a].size:]
			if got, want := getattr(t, rn, admin, 2, fh, a), attrsResult([]int{a}, val); !bytes.Equal(got, want) {
				t.Errorf("%s: GETATTR of %s alone answered %x, want its value among the others, %x", name, rows[a].name, got, want)
			}
		}
	}
}

// charset is GETATTR of case_insensitive and fs_charset_cap on the root of
// the share newMem builds.
func charset(t *testing.T, newMem func(*testing.T) *memory.Service) []byte {
	rn := adaptertest.NewRunnerOver(t, newMem)
	return getattr(t, rn, rn.Mem.Admin(), 1, rn.Mem.Store.Root, 16, 76)
}

// A case-sensitive share under the posix name rule may hold a name that is
// not UTF-8: fs_charset_cap is FSCHARSET_CAP4_CONTAINS_NON_UTF8 (RFC 21
// section 7.3).
func TestGetattrCharsetOfACaseSensitiveShare(t *testing.T) {
	if got, want := charset(t, memory.New), attrsResult([]int{16, 76}, boolean(false), words(0x1)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR answered %x, want %x", got, want)
	}
}

// A case-insensitive share holds UTF-8 names alone: fs_charset_cap is
// FSCHARSET_CAP4_ALLOWS_ONLY_UTF8 (RFC 21 section 7.3).
func TestGetattrCharsetOfACaseInsensitiveShare(t *testing.T) {
	if got, want := charset(t, memory.NewCaseInsensitive), attrsResult([]int{16, 76}, boolean(true), words(0x2)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR answered %x, want %x", got, want)
	}
}

// change is the file's Version: a write moves it forward, and a SETATTR that
// changes nothing leaves it where it was (RFC 21 sections 8.1 and 9.2).
func TestGetattrChangeFollowsTheVersion(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin := t.Context(), rn.Mem.Admin()
	fh := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, rn.Mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular})).Handle
	change := func() uint64 {
		t.Helper()
		got := getattr(t, rn, admin, 0, fh, 3)
		version := must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, fh)).Version
		if want := attrsResult([]int{3}, hyper(version.Counter())); !bytes.Equal(got, want) {
			t.Fatalf("GETATTR of change answered %x, want the Version's counter, %x", got, want)
		}
		return version.Counter()
	}
	created := change()
	must[vfs.WriteResult](t)(rn.Mem.Write(ctx, admin, vfs.Anonymous(fh), 0, []byte("x"), vfs.Unstable))
	written := change()
	if written <= created {
		t.Errorf("change is %d after a write, from %d: want it moved forward", written, created)
	}
	must[vfs.WCC](t)(rn.Mem.SetAttr(ctx, admin, vfs.Target{H: fh}, vfs.AttrChange{}))
	if after := change(); after != written {
		t.Errorf("change is %d after a SETATTR that changed nothing, from %d: want it unmoved", after, written)
	}
}

// owner and owner_group are RFC 18 section 4.5's strings for the call's
// proof: name@domain on a proven call, the user's under the owner scheme and
// the group's under the group one, and the decimal uid and gid on a claimed
// one; a principal minted without a name is its decimal uid on a proven call
// too; one the name scheme does not spell is asked for its number, and only
// one neither spells is 65534, never an error; any other refusal of Spell is
// the call's (RFC 21 section 11.5).
func TestGetattrSpellsOwners(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin, root := t.Context(), rn.Mem.Admin(), rn.Mem.Store.Root
	alice := adaptertest.OtherUser(t, rn.Mem)
	rn.Mem.Grant(t, rn.Mem.Store.Share.ID, alice.Identity.Evidence.Principal)
	sys := claiming(rn, uidOf(t, rn, alice.Identity.Evidence.Principal))
	staff := rn.Mem.AddGroup(t, "staff", 3000)
	file := func(name string, owner, group vfs.Principal) vfs.Handle {
		t.Helper()
		fh := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular})).Handle
		must[vfs.WCC](t)(rn.Mem.SetAttr(ctx, admin, vfs.Target{H: fh}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(owner).WithGroup(group)}))
		return fh
	}
	named := file("named", alice.Identity.Evidence.Principal, staff)
	unnamed := file("unnamed", rn.Mem.MintUnnamedUser(t, "2000"), staff)
	// A file whose group is a user's principal, which holds no gid and which
	// the group scheme does not spell.
	ungrouped := file("ungrouped", alice.Identity.Evidence.Principal, alice.Identity.Evidence.Principal)
	both := func(owner, group string) []byte {
		return attrsResult([]int{36, 37}, opaque([]byte(owner)), opaque([]byte(group)))
	}
	unknown := vfs.ErrUnknownPrincipal
	for _, c := range []struct {
		name   string
		call   vfs.Call
		fh     vfs.Handle
		faults []error // Spell's answers, in the order of its calls
		want   []byte
	}{
		{"a proven call", alice, named, nil, both("alice@localdomain", "staff@localdomain")},
		{"a claimed call", sys, named, nil, both("1001", "3000")},
		{"a proven call, an owner minted without a name", alice, unnamed, nil, both("2000", "staff@localdomain")},
		{"a proven call, the owner's name not spelled", alice, named, []error{unknown}, both("1001", "staff@localdomain")},
		{"a proven call, the owner spelled by neither scheme", alice, named, []error{unknown, unknown}, both("65534", "staff@localdomain")},
		{"a claimed call, the owner's uid not spelled", sys, named, []error{unknown}, both("65534", "3000")},
		{"a proven call, a group that is no group", alice, ungrouped, nil, both("alice@localdomain", "65534")},
		{"a claimed call, a group with no gid", sys, ungrouped, nil, both("1001", "65534")},
		{"a proven call, Spell unavailable", alice, named, []error{vfs.ErrUnavailable}, opHead(codeGetAttr, statusFault)},
		{"a proven call, Spell unavailable on the number", alice, named, []error{unknown, vfs.ErrUnavailable}, opHead(codeGetAttr, statusFault)},
	} {
		for _, err := range c.faults {
			rn.Faults.Fail(vfs.OpSpell, err)
		}
		if got := getattr(t, rn, c.call, 1, c.fh, 36, 37); !bytes.Equal(got, c.want) {
			t.Errorf("%s: GETATTR of owner and owner_group answered\n%x\nwant\n%x", c.name, got, c.want)
		}
	}
}

// An owner string spelled in the 511 bytes its bound holds is written as
// spelled, and one spelled past it, a domain taken unchecked from a keytab's
// realm can make one, is written in its decimal form, as is one not spelled,
// so the reply stays within its bound (RFC 20 section 4.7).
func TestAnOwnerPastItsBoundIsWrittenDecimal(t *testing.T) {
	for _, c := range []struct {
		name string
		s    vfs.Spelling
		err  error
		want bool
	}{
		{"spelled in 511 bytes", vfs.Spelling{Text: strings.Repeat("n", 511)}, nil, true},
		{"spelled in 512 bytes", vfs.Spelling{Text: strings.Repeat("n", 512)}, nil, false},
		{"not spelled", vfs.Spelling{}, vfs.ErrUnknownPrincipal, false},
	} {
		if got := carried(c.s, c.err); got != c.want {
			t.Errorf("an owner %s: written as spelled is %v, want %v", c.name, got, c.want)
		}
	}
	if maxOwner != 511 || attrMax[36] != 4+512 || attrMax[37] != 4+512 {
		t.Errorf("an owner string is bounded at %d bytes, %d and %d encoded; want 511, and 516 encoded", maxOwner, attrMax[36], attrMax[37])
	}
}

// The quota attributes are the caller's own: on a claimed call the limits
// and usage of the principal holding the claimed uid, never its gid, on a
// proven one its principal's, and never another's; what a soft limit leaves
// is never more than what the hard one leaves, a soft limit of none
// included; a uid Find refuses has none, nor has a principal Quota
// refuses as no user or group, and the reply is NFS4_OK without them, the
// rest answered; a caller proving and claiming nothing has none either (RFC
// 21 Appendix B).
func TestGetattrQuotaIsTheCallers(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin, root := t.Context(), rn.Mem.Admin(), rn.Mem.Store.Root
	share := rn.Mem.Store.Share.ID
	alice := adaptertest.OtherUser(t, rn.Mem)
	p := alice.Identity.Evidence.Principal
	rn.Mem.Grant(t, share, p)
	fh := must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular})).Handle
	must[vfs.WriteResult](t)(rn.Mem.Write(ctx, admin, vfs.Anonymous(fh), 0, []byte("hello"), vfs.FileSync))
	must[vfs.WCC](t)(rn.Mem.SetAttr(ctx, admin, vfs.Target{H: fh}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithOwner(p).WithGroup(p)}))
	var q vfs.Quota
	q.Principal, q.Hard.Bytes, q.Soft.Bytes = p, 1000, 200
	gen := must[uint64](t)(rn.Mem.Store.Store.ControlPlane().SetQuota(ctx, share, q, 0))
	// size, quota_avail_hard, quota_avail_soft, quota_used. A file's bytes are
	// charged to its owner and to its group, both hers here, so her usage is
	// the file's 5 bytes and the administrator's 0.
	const unlimited = 1<<63 - 1
	size := hyper(uint64(must[vfs.File](t)(rn.Mem.GetAttr(ctx, admin, root)).Size))
	hers := attrsResult([]int{4, 38, 39, 40}, size, hyper(995), hyper(195), hyper(5))
	ask := func(c vfs.Call) []byte {
		t.Helper()
		in := newCompound(t, rn, c, 1)
		in.state().Cur.FH = root
		// Finding the principal a claimed uid names is outside the one-call rule.
		return nfsharness.Member(t, rn, in.members, codeGetAttr, in.r, bitmap(4, 38, 39, 40), adaptertest.Expect{NamesPrincipal: true})
	}
	sys := claiming(rn, uidOf(t, rn, p))
	if got := ask(sys); !bytes.Equal(got, hers) {
		t.Errorf("GETATTR claiming alice's uid answered\n%x\nwant her quota\n%x", got, hers)
	}
	if got := ask(alice); !bytes.Equal(got, hers) {
		t.Errorf("GETATTR proven as alice answered\n%x\nwant her quota\n%x", got, hers)
	}
	if got, want := ask(admin), attrsResult([]int{4, 38, 39, 40}, size, hyper(unlimited), hyper(unlimited), hyper(0)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR proven as the administrator answered\n%x\nwant its own quota, no limit\n%x", got, want)
	}
	q.Soft.Bytes = 0
	must[uint64](t)(rn.Mem.Store.Store.ControlPlane().SetQuota(ctx, share, q, gen))
	if got, want := ask(alice), attrsResult([]int{4, 38, 39, 40}, size, hyper(995), hyper(995), hyper(5)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR proven as alice, under a hard limit and no soft one, answered\n%x\nwant what the hard limit leaves as both\n%x", got, want)
	}
	rn.Faults.Fail(vfs.OpFind, vfs.ErrUnknownPrincipal)
	if got, want := ask(sys), attrsResult([]int{4}, size); !bytes.Equal(got, want) {
		t.Errorf("GETATTR claiming a uid Find refuses answered\n%x\nwant size alone\n%x", got, want)
	}
	rn.Faults.Fail(vfs.OpQuota, vfs.ErrInvalid)
	if got, want := ask(sys), attrsResult([]int{4}, size); !bytes.Equal(got, want) {
		t.Errorf("GETATTR for a principal Quota refuses as no user or group answered\n%x\nwant size alone\n%x", got, want)
	}
	rn.Faults.Fail(vfs.OpFind, vfs.ErrUnavailable)
	if got := ask(sys); !bytes.Equal(got, opHead(codeGetAttr, statusFault)) {
		t.Errorf("GETATTR with Find unavailable answered %x, want NFS4ERR_SERVERFAULT alone", got)
	}
	// No share here admits a caller proving and claiming nothing, so its
	// principal is read where the handler reads it.
	none := vfs.Call{Identity: vfs.Identity{Client: admin.Identity.Client}, Caps: vfs.NFSv4Caps}
	if got, err := (&Handlers{VFS: rn.Rec}).quotaPrincipal(ctx, none); err != nil || got != (vfs.Principal{}) {
		t.Errorf("a caller proving nothing is asked the quota of %v, %v; want no principal", got, err)
	}
}

// With a share's file limit lowered below its usage, files_avail and
// files_free are 0 and files_total the limit, never a count wrapped below
// zero, and the space figures are the byte limit and what is left of it (RFC
// 21 Appendix B).
func TestGetattrFreeSpaceNeverWraps(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx, admin, root := t.Context(), rn.Mem.Admin(), rn.Mem.Store.Root
	must[vfs.CreateResult](t)(rn.Mem.Create(ctx, admin, root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular}))
	info := must[vfs.FilesystemInfo](t)(rn.Mem.StatFS(ctx, admin, root))
	if info.Usage.Files != 2 || info.Usage.Bytes != 0 {
		t.Fatalf("the share's usage is %+v, want the root and an empty file, and no bytes", info.Usage)
	}
	var q vfs.Quota
	q.Hard.Bytes, q.Hard.Files = 100, 1
	must[uint64](t)(rn.Mem.Store.Store.ControlPlane().SetQuota(ctx, rn.Mem.Store.Share.ID, q, 0))
	// files_avail, files_free, files_total, space_avail, space_free, space_total.
	got := getattr(t, rn, admin, 0, root, 21, 22, 23, 42, 43, 44)
	if want := attrsResult([]int{21, 22, 23, 42, 43, 44}, hyper(0), hyper(0), hyper(1), hyper(100), hyper(100), hyper(100)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR with 2 files under a limit of 1 answered\n%x\nwant\n%x", got, want)
	}
}

// PUTFH of a Kerberos-only share's root over AUTH_SYS is NFS4_OK, since it
// makes no call, and the GETATTR after it, whose call the share refuses, is
// NFS4ERR_WRONGSEC, never NFS4ERR_ACCESS (RFC 21 sections 10 and 11.5).
func TestGetattrMeetsTheSharesFlavour(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := adaptertest.OtherUser(t, rn.Mem)
	krb, root := rn.Mem.AddShare(t, "krb", "/krb")
	rn.Mem.Admit(t, krb, memory.Policy{Flavors: []string{"kerberos"}, MinProof: "ticket"})
	rn.Mem.Grant(t, krb, alice.Identity.Evidence.Principal)
	c := newCompound(t, rn, claiming(rn, uidOf(t, rn, alice.Identity.Evidence.Principal)), 0)
	c.want("PUTFH over AUTH_SYS", codePutFH, opaque(root), statusOK)
	if got := c.do(codeGetAttr, bitmap(1)); !bytes.Equal(got, opHead(codeGetAttr, statusWrongSec)) {
		t.Errorf("GETATTR over AUTH_SYS answered %x, want NFS4ERR_WRONGSEC alone", got)
	}
	c = newCompound(t, rn, alice, 0)
	c.want("PUTFH under a ticket", codePutFH, opaque(root), statusOK)
	c.want("GETATTR under a ticket", codeGetAttr, bitmap(1), statusOK)
}

// GETATTR of filehandle answers the bytes PUTFH put, and keeps the current
// filehandle (RFC 8881 sections 5.8.1.13 and 18.7.3).
func TestGetattrOfFilehandleAnswersWhatPutFHPut(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	admin := rn.Mem.Admin()
	fh := must[vfs.CreateResult](t)(rn.Mem.Create(t.Context(), admin, rn.Mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular})).Handle
	c := newCompound(t, rn, admin, 0)
	c.want("PUTFH", codePutFH, opaque(fh), statusOK)
	if got, want := c.do(codeGetAttr, bitmap(19)), attrsResult([]int{19}, opaque(fh)); !bytes.Equal(got, want) {
		t.Errorf("GETATTR of filehandle answered %x, want %x", got, want)
	}
	if got := c.state().Cur.FH; !bytes.Equal(got, fh) {
		t.Errorf("GETATTR left the current filehandle %x, want %x", got, fh)
	}
}

// A call GETATTR makes beside GetAttr that the service refuses is answered
// its status, with nothing past it: StatFS for a filesystem attribute and
// Quota for a quota attribute (RFC 21 section 11.5, Appendix D).
func TestGetattrAnswersARefusedCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		name string
		op   vfs.Op
		err  error
		attr int
		want uint32
	}{
		{"StatFS delayed", vfs.OpStatFS, vfs.ErrDelay, 29, statusDelay},
		{"StatFS of a share's root, for mounted_on_fileid", vfs.OpStatFS, vfs.ErrStale, 55, statusStale},
		{"Quota refused", vfs.OpQuota, vfs.ErrAccess, 40, statusAccess},
		{"GetAttr failing a read", vfs.OpGetAttr, vfs.ErrIO, 4, statusIO},
	} {
		rn.Faults.Fail(c.op, c.err)
		if got := getattr(t, rn, rn.Mem.Admin(), 1, rn.Mem.Store.Root, c.attr); !bytes.Equal(got, opHead(codeGetAttr, c.want)) {
			t.Errorf("%s: GETATTR answered %x, want %d alone", c.name, got, c.want)
		}
	}
}

// GETATTR's row decodes the attribute requests knfsd's clients sent, to the
// three words each carries; its bound is the request's, read through the
// row, never the reply's MaxWire; and GETATTR of lease_time at the
// pseudo-root answers the bytes knfsd answered (RFC 20 sections 4.7 and 5.4).
func TestGetattrAgainstKnfsdsCaptures(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	row := Table(&Handlers{VFS: rn.Rec}).Ops[wire.ProcCompound].Members.Ops[codeGetAttr]
	for _, c := range []struct {
		name  string
		v     core.Version
		want  [3]uint32
		bound int
	}{
		{"knfsd-nfs4-nfs40-putrootfh-getattr-call", 0, [3]uint32{1 << 10}, 4 + 4 + 4 + 4},
		// supported_attrs, fh_expire_type, link_support, symlink_support,
		// aclsupport, the two case attributes and suppattr_exclcreat.
		{"knfsd-nfs4-nfs41-getattr-call", 1, [3]uint32{0x00032065, 0, 0x800}, 4 + 12 + 4 + 16 + 6*4 + 16},
		{"knfsd-nfs4-nfs42-getattr-call", 2, [3]uint32{0x00032065, 0, 0x00400800}, 4 + 12 + 4 + 16 + 6*4 + 16},
	} {
		call := golden(t, c.name)
		args := call[len(call)-4*(1+words4(c.want)):]
		var a getattrArgs
		if n, err := a.DecodeWire(args, c.v); err != nil || n != len(args) || a.Request != c.want {
			t.Errorf("%s: its request decodes as %#x, %d of %d bytes, %v; want %#x", c.name, a.Request, n, len(args), err, c.want)
		}
		inv, _, err := row.Decode(args, c.v)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		r := &core.Request{Version: c.v, State: &protocol.State{}}
		if got, err := inv.Bound(r, 1); err != nil || got != c.bound {
			t.Errorf("%s: its reply is bounded at %d bytes, %v; want %d whatever the room", c.name, got, err, c.bound)
		}
	}
	c := newCompound(t, rn, rn.Mem.Admin(), 0)
	c.want("PUTROOTFH", codePutRootFH, nil, statusOK)
	reply := golden(t, "knfsd-nfs4-nfs40-putrootfh-getattr-reply")
	if got, want := c.do(codeGetAttr, bitmap(10)), reply[len(reply)-24:]; !bytes.Equal(got, want) {
		t.Errorf("GETATTR of lease_time answered %x, knfsd %x", got, want)
	}
}

// words4 is the words a bitmap4 holding m takes: up to its highest set.
func words4(m [3]uint32) int {
	n := 3
	for n > 0 && m[n-1] == 0 {
		n--
	}
	return n
}

// GETATTR's request decodes, and its reply holding every attribute a reply
// carries but fs_locations' lists encodes, with no allocation (RFC 20 section
// 6.10).
func TestGetattrCodecAllocatesNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	var all []int
	for _, r := range served {
		if !r.setOnly {
			all = append(all, r.n)
		}
	}
	args := bitmap(all...)
	var a getattrArgs
	if n := testing.AllocsPerRun(100, func() { _, _ = a.DecodeWire(args, 2) }); n != 0 || a.Request != maskOf(all...) {
		t.Errorf("the decode allocates %v times and reads %#x, want none and %#x", n, a.Request, maskOf(all...))
	}
	f, info, fh := tableFile()
	attrs := newFattr(a.Request, 2, fh, f, info)
	attrs.Owner, attrs.OwnerGroup = []byte("alice@corp.example"), []byte("staff@corp.example")
	res := getattrRes{Ok: &getattrResOk{Attrs: attrs}}
	room := resources.Buf{B: make([]byte, 0, replyBound(a.Request, 2))}
	if n := testing.AllocsPerRun(100, func() {
		room.B = room.B[:0]
		_ = res.EncodeWire(2, &room)
	}); n != 0 || len(room.B) == 0 {
		t.Errorf("the encode allocates %v times and writes %d bytes, want none and the reply", n, len(room.B))
	}
}

// GETATTR of a symlink reports its target's length in bytes as size and
// nothing as space_used, at every minor version.
func TestGetattrOfASymlinkReportsItsTargetsLength(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	const target, targetBytes = "dé/目", 7
	link := newFile(t, rn, "l", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte(target)})
	const spaceUsed = 45 // FATTR4_SPACE_USED
	attrs := []int{attrSize, spaceUsed}
	for v := range core.Version(3) {
		if got, want := getattr(t, rn, rn.Mem.Admin(), v, link, attrs...), attrsResult(attrs, hyper(targetBytes), hyper(0)); !bytes.Equal(got, want) {
			t.Errorf("minor version %d: GETATTR's size and space_used of a symlink are %x, want %x", v, got, want)
		}
	}
}
