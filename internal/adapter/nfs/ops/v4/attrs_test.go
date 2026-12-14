package v4

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// attrRow is one attribute this server serves, written from RFC 8881's
// tables 4 and 5, RFC 7862 section 12.2 and RFC 8276 section 8.2, and from
// RFC 21's Appendix B: its number, its name, the minor version that defines
// it, whether it is set-only, and the bytes its XDR type takes in a reply,
// the largest this server writes for a variable-length one.
type attrRow struct {
	n       int
	name    string
	since   uint32
	setOnly bool
	size    int
}

// served is every REQUIRED attribute and every attribute of RFC 21's Appendix
// B, and none of its not-supported list. An ACL attribute's
// size is its largest: 128 entries a list, each naming a who of 511 bytes.
var served = []attrRow{
	{0, "supported_attrs", 0, false, 16},
	{1, "type", 0, false, 4},
	{2, "fh_expire_type", 0, false, 4},
	{3, "change", 0, false, 8},
	{4, "size", 0, false, 8},
	{5, "link_support", 0, false, 4},
	{6, "symlink_support", 0, false, 4},
	{7, "named_attr", 0, false, 4},
	{8, "fsid", 0, false, 16},
	{9, "unique_handles", 0, false, 4},
	{10, "lease_time", 0, false, 4},
	{11, "rdattr_error", 0, false, 4},
	{12, "acl", 0, false, 4 + 2*128*(16+512)},
	{13, "aclsupport", 0, false, 4},
	{14, "archive", 0, false, 4},
	{15, "cansettime", 0, false, 4},
	{16, "case_insensitive", 0, false, 4},
	{17, "case_preserving", 0, false, 4},
	{18, "chown_restricted", 0, false, 4},
	{19, "filehandle", 0, false, 4 + 128},
	{20, "fileid", 0, false, 8},
	{21, "files_avail", 0, false, 8},
	{22, "files_free", 0, false, 8},
	{23, "files_total", 0, false, 8},
	{24, "fs_locations", 0, false, 8},
	{25, "hidden", 0, false, 4},
	{26, "homogeneous", 0, false, 4},
	{27, "maxfilesize", 0, false, 8},
	{28, "maxlink", 0, false, 4},
	{29, "maxname", 0, false, 4},
	{30, "maxread", 0, false, 8},
	{31, "maxwrite", 0, false, 8},
	{33, "mode", 0, false, 4},
	{34, "no_trunc", 0, false, 4},
	{35, "numlinks", 0, false, 4},
	{36, "owner", 0, false, 4 + 512},
	{37, "owner_group", 0, false, 4 + 512},
	{38, "quota_avail_hard", 0, false, 8},
	{39, "quota_avail_soft", 0, false, 8},
	{40, "quota_used", 0, false, 8},
	{41, "rawdev", 0, false, 8},
	{42, "space_avail", 0, false, 8},
	{43, "space_free", 0, false, 8},
	{44, "space_total", 0, false, 8},
	{45, "space_used", 0, false, 8},
	{46, "system", 0, false, 4},
	{47, "time_access", 0, false, 12},
	{48, "time_access_set", 0, true, 0},
	{50, "time_create", 0, false, 12},
	{51, "time_delta", 0, false, 12},
	{52, "time_metadata", 0, false, 12},
	{53, "time_modify", 0, false, 12},
	{54, "time_modify_set", 0, true, 0},
	{55, "mounted_on_fileid", 0, false, 8},
	{58, "dacl", 1, false, 4 + 4 + 128*(16+512)},
	{59, "sacl", 1, false, 4 + 4 + 128*(16+512)},
	{74, "mode_set_masked", 1, true, 0},
	{75, "suppattr_exclcreat", 1, false, 16},
	{76, "fs_charset_cap", 1, false, 4},
	{77, "clone_blksize", 2, false, 4},
	{79, "change_attr_type", 2, false, 4},
	{81, "mode_umask", 2, true, 0},
	{82, "xattr_support", 2, false, 4},
}

// notServed is RFC 21 Appendix B's not-supported list, the layout attributes
// a single node does not serve.
var notServed = map[int]string{
	32: "mimetype", 49: "time_backup", 56: "dir_notif_delay",
	57: "dirent_notif_delay", 60: "change_policy", 61: "fs_status",
	62: "fs_layout_type", 63: "layout_hint", 64: "layout_type", 65: "layout_blksize",
	66: "layout_alignment", 67: "fs_locations_info", 68: "mdsthreshold", 69: "retention_get",
	70: "retention_set", 71: "retentevt_get", 72: "retentevt_set", 73: "retention_hold",
	78: "space_freed", 80: "sec_label",
}

// hyper is XDR's encoding of a 64-bit value (RFC 4506 section 4.5).
func hyper(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// stamp is t as nfstime4 lays it out: 64-bit seconds, then nanoseconds (RFC
// 8881 section 3.3.1).
func stamp(t time.Time) []byte {
	return append(hyper(uint64(t.Unix())), words(uint32(t.Nanosecond()))...)
}

// bitmap is a bitmap4 naming attrs, as many words as its highest needs (RFC
// 8881 section 3.3.7).
func bitmap(attrs ...int) []byte {
	var m []uint32
	for _, n := range attrs {
		for len(m) <= n/32 {
			m = append(m, 0)
		}
		m[n/32] |= 1 << (n % 32)
	}
	return append(words(uint32(len(m))), words(m...)...)
}

// fattr4 is a fattr4 holding attrs, whose values, in the order of their
// numbers, are vals.
func fattr4(attrs []int, vals ...[]byte) []byte {
	return append(bitmap(attrs...), opaque(bytes.Join(vals, nil))...)
}

// encoded is a's encoding at minor version v.
func encoded(t *testing.T, a fattr, v uint32) []byte {
	t.Helper()
	var out resources.Buf
	if err := a.EncodeWire(v, &out); err != nil {
		t.Fatalf("encode at %d: %v", v, err)
	}
	return out.B
}

// The file the attribute table's vectors are written for: every field RFC 21
// section 11.3 maps set to a value of its own, so a field read from another's
// source shows.
func tableFile() (vfs.File, vfs.FilesystemInfo, vfs.Handle) {
	f := vfs.File{
		ID:      vfs.FileID{0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8, 0xf9, 0xfa, 0xfb, 0xfc, 0xfd, 0xfe, 0xff, 0xf0},
		Share:   vfs.ShareID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		Type:    vfs.TypeRegular,
		Mode:    0o4640,
		Flags:   vfs.FlagHidden | vfs.FlagArchive,
		Birth:   time.Unix(1000000001, 11),
		Access:  time.Unix(1000000002, 22),
		Modify:  time.Unix(1000000003, 33),
		Change:  time.Unix(1000000004, 44),
		Version: [16]byte{14: 0x12, 15: 0x34},
		Size:    4097,
		Charged: 8192,
		Nlink:   3,
		Number:  0x1122334455667788,
	}
	f.Device.Major, f.Device.Minor = 8, 1
	info := vfs.FilesystemInfo{
		Share: f.Share,
		Capabilities: vfs.Capabilities{
			CasePreserving: true, MaxNameBytes: 255, Xattrs: true, Links: true,
			TimeGranularity: time.Nanosecond, UTF8Only: true,
		},
		MountedOn: 0x99,
	}
	info.Usage.Bytes, info.Usage.Files = 1000, 10
	info.Quota.Hard.Bytes, info.Quota.Hard.Files = 5000, 100
	return f, info, vfs.Handle("handle-bytes-01")
}

// The attribute table: one file's fattr4, every attribute a reply carries at
// each minor version, is the hand-written vector's, each value laid out from
// the RFCs' XDR and read from the field RFC 21 section 11.3 and Appendix B
// name; fileid is the Number, and no byte of the reply is the FileID; acl
// holds both lists' entries and no flags, dacl and sacl one list each with
// its aclflag4 (RFC 21 sections 7.1, 11.3 and 11.6).
func TestTheAttributeTable(t *testing.T) {
	f, info, fh := tableFile()
	for v := range uint32(3) {
		var all []int
		for _, r := range served {
			if !r.setOnly && r.since <= v {
				all = append(all, r.n)
			}
		}
		a := newFattr(maskOf(all...), v, fh, f, info)
		a.Owner, a.OwnerGroup = []byte("alice@corp.example"), []byte("staff@corp.example")
		a.QuotaAvailHard, a.QuotaAvailSoft, a.QuotaUsed = 700, 200, 300
		a.LeaseTime = uint32(vfs.DefaultLease / time.Second) // the service's, which attrs reads
		staff := nfsace4{Type: 0, Flag: 0x40, Mask: 0x00120081, Who: []byte("staff@corp.example")}
		audit := nfsace4{Type: 2, Flag: 0x20, Mask: 0x2, Who: []byte("EVERYONE@")}
		a.ACL = []nfsace4{staff, audit}
		a.DACL = nfsacl41{Flag: 0x2, ACEs: []nfsace4{staff}}
		a.SACL = nfsacl41{Flag: 0x1, ACEs: []nfsace4{audit}}
		got := append(opHead(codeGetAttr, statusOK), encoded(t, a, v)...)
		name := []string{"rfc-nfs4-getattr-v0-result", "rfc-nfs4-getattr-v1-result", "rfc-nfs4-getattr-v2-result"}[v]
		if want := golden(t, name); !bytes.Equal(got, want) {
			t.Errorf("minor %d: the attributes encode as\n%x\nthe vector %s holds\n%x", v, got, name, want)
		}
		if bytes.Contains(got, f.ID[:]) {
			t.Errorf("minor %d: the attributes carry the FileID %x", v, f.ID[:])
		}
	}
}

// supported_attrs lists, at each minor version, exactly the attributes the
// table above gives that version, the set-only ones among them: every
// REQUIRED attribute, fs_charset_cap and suppattr_exclcreat from 1,
// clone_blksize, change_attr_type and xattr_support at 2, and never
// sec_label, a layout attribute or one of Appendix B's not-supported list. An
// attribute served and missing from the table, or the reverse, fails here
// (RFC 21 section 8.2, Appendix B).
func TestSupportedAttrsPerMinorVersion(t *testing.T) {
	f, info, fh := tableFile()
	for v := range uint32(3) {
		var want []int
		for _, r := range served {
			if r.since <= v {
				want = append(want, r.n)
			}
			if name, not := notServed[r.n]; not {
				t.Fatalf("the test lists %s, attribute %d, as served and as not", name, r.n)
			}
		}
		got := encoded(t, newFattr(maskOf(0), v, fh, f, info), v)
		if want := fattr4([]int{0}, bitmap(want...)); !bytes.Equal(got, want) {
			t.Errorf("minor %d: supported_attrs encodes as %x, want %x", v, got, want)
		}
	}
}

// A directory's numlinks is 2 plus its subdirectories and never below 2, a
// count below zero while its recount runs reading as none, and a file's its
// Nlink (RFC 21 section 11.3, Appendix B).
func TestNumlinks(t *testing.T) {
	for _, c := range []struct {
		name string
		f    vfs.File
		want uint32
	}{
		{"a directory with Subdirs -1", vfs.File{Type: vfs.TypeDirectory, Subdirs: -1, Nlink: 9}, 2},
		{"a directory with Subdirs 0", vfs.File{Type: vfs.TypeDirectory, Nlink: 9}, 2},
		{"a directory with Subdirs 3", vfs.File{Type: vfs.TypeDirectory, Subdirs: 3, Nlink: 9}, 5},
		{"a file with Nlink 7", vfs.File{Type: vfs.TypeRegular, Nlink: 7, Subdirs: 3}, 7},
	} {
		got := encoded(t, newFattr(maskOf(35), 0, nil, c.f, vfs.FilesystemInfo{}), 0)
		if want := fattr4([]int{35}, words(c.want)); !bytes.Equal(got, want) {
			t.Errorf("%s: numlinks encodes as %x, want %x", c.name, got, want)
		}
	}
}

// case_preserving, maxname and time_delta are the capabilities StatFS
// states, the granularity split into seconds and nanoseconds (RFC 21
// Appendix B).
func TestFilesystemAttributesFollowTheCapabilities(t *testing.T) {
	info := vfs.FilesystemInfo{Capabilities: vfs.Capabilities{MaxNameBytes: 143, TimeGranularity: 1500 * time.Millisecond}}
	got := encoded(t, newFattr(maskOf(17, 29, 51), 0, nil, vfs.File{}, info), 0)
	if want := fattr4([]int{17, 29, 51}, boolean(false), words(143), append(hyper(1), words(500_000_000)...)); !bytes.Equal(got, want) {
		t.Errorf("case_preserving, maxname and time_delta encode as %x, want %x", got, want)
	}
}

// A reply's bound is its request's: for type and size, the mask's count and
// one word, attr_vals' length and the two fixed sizes; for every attribute a
// reply carries, each at the size its XDR type takes, the ACLs aside far
// under the reply's MaxWire, which holds an owner string's megabyte, and the
// ACLs at their largest lists; an attribute not served at
// the minor version, or served nowhere, adds nothing (RFC 20 section 4.7, RFC
// 21 section 2.3).
func TestTheReplyBoundIsTheRequests(t *testing.T) {
	for v := range uint32(3) {
		if got, want := replyBound(maskOf(1, 4), v), 4+4+4+4+8; got != want {
			t.Errorf("minor %d: type and size are bounded at %d bytes, want %d", v, got, want)
		}
		want, words, acls := 0, 0, 0
		var all []int
		for _, r := range served {
			if r.setOnly {
				continue
			}
			all = append(all, r.n)
			if r.since <= v {
				want, words = want+r.size, r.n/32+1
			}
			if r.since <= v && (r.name == "acl" || r.name == "dacl" || r.name == "sacl") {
				acls += r.size
			}
			alone := 4 + 4
			if r.since <= v {
				alone = 4 + 4*(r.n/32+1) + 4 + r.size
			}
			if got := replyBound(maskOf(r.n), v); got != alone {
				t.Errorf("minor %d: %s alone is bounded at %d bytes, want %d", v, r.name, got, alone)
			}
		}
		want += 4 + 4*words + 4
		got := replyBound(maskOf(all...), v)
		if got != want {
			t.Errorf("minor %d: every attribute is bounded at %d bytes, want %d", v, got, want)
		}
		if most := (*getattrRes)(nil).MaxWire(v); got-acls > 4<<10 || most < 1<<20 {
			t.Errorf("minor %d: every attribute but the ACLs is bounded at %d bytes, want under 4 KiB, where the reply's MaxWire is %d", v, got-acls, most)
		}
		for n, name := range notServed {
			if got := replyBound(maskOf(n), v); got != 4+4 {
				t.Errorf("minor %d: %s, not served, is bounded at %d bytes, want an empty fattr4's 8", v, name, got)
			}
		}
	}
}
