package v4

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errAttrNotSupp is a value the client sent naming an attribute this server
// does not serve at the request's minor version, or that no minor version
// defines: NFS4ERR_ATTRNOTSUPP (RFC 8881 section 15.1). unsupported answers
// it.
var errAttrNotSupp = errors.New("nfs4: an attribute this server does not serve")

// errSetOnlyAttr is a request for a set-only attribute's value, which a
// SETATTR sets and no reply returns: NFS4ERR_INVAL (RFC 8881 section 5.5).
var errSetOnlyAttr = errors.New("nfs4: a set-only attribute asked for")

// fattr is fattr4 (RFC 8881 section 3.3.7): its attrmask, and one field per
// attribute this server serves, numbered as RFC 8881 sections 5.6 and 5.7,
// RFC 7862 section 12.1 and RFC 8276 section 8.6 number them: every REQUIRED
// attribute, and every one RFC 21's Appendix B serves, each from the minor
// version that defines it. A field is present when its bit is set and is read from attr_vals in
// bit order (RFC 21 section 11), so a reply is filled by setting bits and
// values in a fattr held by value, and an owner string is a slice of the
// receive buffer, or of the reply's storage, as is each who of an ACL. Its
// decode allocates only for fs_locations' and the ACLs' lists, and its encode
// only to grow the output. The mask holds
// every attribute number up to NFSv4.2's highest, 82; a client's mask may run
// to maxRequestWords, a bit past the third word an attribute not served. A bitmap attribute holds all
// eight, so a value the client sent is kept whole for a comparison of it.
//
// A value the client sent naming an attribute not served at the request's
// minor version, a newer client's numbered past the mask's words among them,
// decodes with no error, unserved set, the mask cleared and no attribute
// read, so no field reads as present even to a handler that does not look;
// the handler answers it errAttrNotSupp, through unsupported. A refusal by
// the decode would reach the client as NFS4ERR_BADXDR, since a member's
// decode error loses its cause.
type fattr struct {
	Mask              [3]uint32   `xdr:"bitmap,max=32"`
	SupportedAttrs    [8]uint32   `xdr:"attr=0,bitmap,max=8"`
	Type              uint32      `xdr:"attr=1"` // nfs_ftype4
	FHExpireType      uint32      `xdr:"attr=2"`
	Change            uint64      `xdr:"attr=3"`
	Size              uint64      `xdr:"attr=4"`
	LinkSupport       bool        `xdr:"attr=5"`
	SymlinkSupport    bool        `xdr:"attr=6"`
	NamedAttr         bool        `xdr:"attr=7"`
	FSID              fsid        `xdr:"attr=8"`
	UniqueHandles     bool        `xdr:"attr=9"`
	LeaseTime         uint32      `xdr:"attr=10"`
	RdattrError       uint32      `xdr:"attr=11"`           // nfsstat4
	ACL               []nfsace4   `xdr:"attr=12,max=65792"` // nfsace4<>, at aclDecodeMax
	ACLSupport        uint32      `xdr:"attr=13"`
	Archive           bool        `xdr:"attr=14"`
	Cansettime        bool        `xdr:"attr=15"`
	CaseInsensitive   bool        `xdr:"attr=16"`
	CasePreserving    bool        `xdr:"attr=17"`
	ChownRestricted   bool        `xdr:"attr=18"`
	Filehandle        []byte      `xdr:"attr=19,max=128"` // nfs_fh4, at NFS4_FHSIZE
	Fileid            uint64      `xdr:"attr=20"`
	FilesAvail        uint64      `xdr:"attr=21"`
	FilesFree         uint64      `xdr:"attr=22"`
	FilesTotal        uint64      `xdr:"attr=23"`
	FSLocations       fsLocations `xdr:"attr=24"`
	Hidden            bool        `xdr:"attr=25"`
	Homogeneous       bool        `xdr:"attr=26"`
	Maxfilesize       uint64      `xdr:"attr=27"`
	Maxlink           uint32      `xdr:"attr=28"`
	Maxname           uint32      `xdr:"attr=29"`
	Maxread           uint64      `xdr:"attr=30"`
	Maxwrite          uint64      `xdr:"attr=31"`
	Mode              uint32      `xdr:"attr=33"`
	NoTrunc           bool        `xdr:"attr=34"`
	Numlinks          uint32      `xdr:"attr=35"`
	Owner             []byte      `xdr:"attr=36,max=1048576"` // utf8str_mixed, at RFC 21 section 2.3's 1 MiB
	OwnerGroup        []byte      `xdr:"attr=37,max=1048576"`
	QuotaAvailHard    uint64      `xdr:"attr=38"`
	QuotaAvailSoft    uint64      `xdr:"attr=39"`
	QuotaUsed         uint64      `xdr:"attr=40"`
	Rawdev            specData    `xdr:"attr=41"`
	SpaceAvail        uint64      `xdr:"attr=42"`
	SpaceFree         uint64      `xdr:"attr=43"`
	SpaceTotal        uint64      `xdr:"attr=44"`
	SpaceUsed         uint64      `xdr:"attr=45"`
	System            bool        `xdr:"attr=46"`
	TimeAccess        nfsTime     `xdr:"attr=47"`
	TimeAccessSet     setTime     `xdr:"attr=48"`
	TimeCreate        nfsTime     `xdr:"attr=50"`
	TimeDelta         nfsTime     `xdr:"attr=51"`
	TimeMetadata      nfsTime     `xdr:"attr=52"`
	TimeModify        nfsTime     `xdr:"attr=53"`
	TimeModifySet     setTime     `xdr:"attr=54"`
	MountedOnFileid   uint64      `xdr:"attr=55"`
	DACL              nfsacl41    `xdr:"attr=58,since=1"`
	SACL              nfsacl41    `xdr:"attr=59,since=1"`
	ModeSetMasked     modeMasked  `xdr:"attr=74,since=1"`
	SuppattrExclcreat [8]uint32   `xdr:"attr=75,bitmap,max=8,since=1"`
	FSCharsetCap      uint32      `xdr:"attr=76,since=1"`
	CloneBlksize      uint32      `xdr:"attr=77,since=2"`
	ChangeAttrType    uint32      `xdr:"attr=79,since=2"` // change_attr_type4
	ModeUmask         modeUmask   `xdr:"attr=81,since=2"`
	XattrSupport      bool        `xdr:"attr=82,since=2"`
	unserved          bool        `xdr:"unserved"`
}

// unsupported is errAttrNotSupp where the value the client sent named an
// attribute not served at the request's minor version, and nil where it named
// none.
//
// decision: writability is the SETATTR handler's to judge, not unsupported's:
// a SETATTR of a get-only attribute served here, type or fileid among them,
// decodes and answers nil, and the handler refuses it with NFS4ERR_INVAL (RFC
// 8881 section 5.5), since VERIFY and NVERIFY compare the same fattr, where
// such an attribute is valid.
func (f *fattr) unsupported() error {
	if f.unserved {
		return errAttrNotSupp
	}
	return nil
}

// The refusals of a value the client sent to be set, each a named value no
// default stands in for (RFC 21 section 12): an attribute this server does not
// set, NFS4ERR_INVAL (RFC 8881 section 18.30.4), and a size past the largest
// file, NFS4ERR_FBIG.
var (
	errNotSettable = errors.New("nfs4: an attribute this server does not set")
	errFBig        = errors.New("nfs4: a size past the largest file")
)

// The attributes a SETATTR sets, by number (RFC 8881 sections 5.6 and 5.7).
const (
	attrSize          = 4
	attrMode          = 33
	attrOwner         = 36
	attrOwnerGroup    = 37
	attrTimeAccessSet = 48
	attrTimeCreate    = 50
	attrTimeModifySet = 54
)

// settable is the mask of the attributes a SETATTR sets: size, acl, mode,
// owner, owner_group, time_access_set, time_create, time_modify_set, dacl,
// sacl and mode_set_masked.
//
// decision: archive, hidden and system, which RFC 8881 lets a client set, are
// refused errNotSettable with every attribute that is read-only: the service
// sets a file's flags whole, so setting one of them alone would need the
// flags read first and written back, racing an SMB client changing another.
// Linux's client never sets them. Overturned when AttrChange carries a mask
// of the flags it sets, or a client is seen setting them.
var settable = maskOf(attrSize, attrACL, attrMode, attrOwner, attrOwnerGroup, attrTimeAccessSet, attrTimeCreate,
	attrTimeModifySet, attrDACL, attrSACL, attrModeSetMasked)

// has reports whether attribute n is present.
func (f *fattr) has(n int) bool { return f.Mask[n/32]&(1<<(n%32)) != 0 }

// attrs is the change f names, but its owner and group and its ACL, which
// only Find resolves: errAttrNotSupp where it names an attribute not served,
// before any field is read; errNotSettable where it names one this server
// does not set; acl with dacl or sacl errACLTwice, and mode with
// mode_set_masked errModeTwice; a size past the largest file errFBig; a
// client time whose nanoseconds are a second or more ErrInvalid; each time
// set to the server's through WithAccessNow or WithModifyNow, and a client's
// as given; mode_set_masked's value as the mode, which modeMask makes apply
// to its mask's bits alone. Nothing else is refused, and no value maps to a
// default.
func (f *fattr) attrs() (vfs.Attrs, error) {
	if err := f.unsupported(); err != nil {
		return vfs.Attrs{}, err
	}
	for i, w := range f.Mask {
		if w&^settable[i] != 0 {
			return vfs.Attrs{}, errNotSettable
		}
	}
	if f.has(attrACL) && (f.has(attrDACL) || f.has(attrSACL)) {
		return vfs.Attrs{}, errACLTwice
	}
	if f.has(attrMode) && f.has(attrModeSetMasked) {
		return vfs.Attrs{}, errModeTwice
	}
	var a vfs.Attrs
	if f.has(attrSize) {
		if f.Size > math.MaxInt64 {
			return vfs.Attrs{}, errFBig
		}
		a = a.WithSize(int64(f.Size))
	}
	if f.has(attrMode) {
		a = a.WithMode(f.Mode)
	}
	if f.has(attrModeSetMasked) {
		a = a.WithMode(f.ModeSetMasked.Value)
	}
	if f.has(attrTimeCreate) {
		t, err := fromNFSTime(f.TimeCreate)
		if err != nil {
			return vfs.Attrs{}, err
		}
		a = a.WithBirth(t)
	}
	for _, t := range []struct {
		n      int
		set    setTime
		now    func(vfs.Attrs) vfs.Attrs
		client func(vfs.Attrs, time.Time) vfs.Attrs
	}{
		{attrTimeAccessSet, f.TimeAccessSet, vfs.Attrs.WithAccessNow, vfs.Attrs.WithAccess},
		{attrTimeModifySet, f.TimeModifySet, vfs.Attrs.WithModifyNow, vfs.Attrs.WithModify},
	} {
		if !f.has(t.n) {
			continue
		}
		// The decode refuses any time_how4 but these two.
		if t.set.How == setToServerTime {
			a = t.now(a)
			continue
		}
		at, err := fromNFSTime(t.set.Time)
		if err != nil {
			return vfs.Attrs{}, err
		}
		a = t.client(a, at)
	}
	return a, nil
}

// modeMask is the bits of the mode a change applies, mode_set_masked's mask
// where f names it, and nil, every bit, otherwise (RFC 8881 section 6.2.5).
func (f *fattr) modeMask() *uint32 {
	if !f.has(attrModeSetMasked) {
		return nil
	}
	m := f.ModeSetMasked.Mask
	return &m
}

// setToServerTime is time_how4's SET_TO_SERVER_TIME4 (RFC 8881 section
// 3.3.3).
const setToServerTime = 0

// fromNFSTime is the time an nfstime4 names, as given, and ErrInvalid where
// its nanoseconds are a second or more, which no time is (RFC 8881 section
// 3.3.2).
func fromNFSTime(t nfsTime) (time.Time, error) {
	if t.NSeconds >= uint32(time.Second) {
		return time.Time{}, vfs.ErrInvalid
	}
	return time.Unix(t.Seconds, int64(t.NSeconds)), nil
}

// attrChange is f as the service's change: attrs', then its owner and group
// found through Find, owner under SchemeOwner and owner_group under
// SchemeOwnerGroup, which read a decimal string by number and name@domain by
// name whatever the call's proof. A decimal string no record holds is that
// number's own principal; a name no principal holds is ErrUnknownPrincipal,
// NFS4ERR_BADOWNER; the adapter parses no owner string itself. An empty
// string is no owner string at all, so it is ErrInvalid, NFS4ERR_INVAL,
// before any Find, as knfsd answers it and pynfs SATT16 and SATT17 expect.
//
// decision: Find runs before SetAttr admits the call, so a caller the share
// refuses learns whether an owner string it names is held, NFS4ERR_BADOWNER
// against the refusal, as NFSv3's SETATTR does for a uid. Overturned when
// AttrChange carries an owner string for the service to resolve after
// admission.
func (h *Handlers) attrChange(ctx context.Context, c vfs.Call, f *fattr, a vfs.Attrs) (vfs.Attrs, error) {
	for _, o := range []struct {
		n      int
		s      []byte
		scheme vfs.Scheme
		with   func(vfs.Attrs, vfs.Principal) vfs.Attrs
	}{
		{attrOwner, f.Owner, vfs.SchemeOwner, vfs.Attrs.WithOwner},
		{attrOwnerGroup, f.OwnerGroup, vfs.SchemeOwnerGroup, vfs.Attrs.WithGroup},
	} {
		if !f.has(o.n) {
			continue
		}
		if len(o.s) == 0 {
			return vfs.Attrs{}, vfs.ErrInvalid
		}
		p, err := h.VFS.Find(ctx, c, vfs.Spelling{Scheme: o.scheme, Text: string(o.s)})
		if err != nil {
			return vfs.Attrs{}, err
		}
		a = o.with(a, p)
	}
	return a, nil
}

// fsid is fsid4 (RFC 8881 section 3.3.5).
type fsid struct {
	Major uint64
	Minor uint64
}

// specData is specdata4 (RFC 8881 section 3.3.4): a device's numbers.
type specData struct {
	Specdata1 uint32
	Specdata2 uint32
}

// setTime is settime4 (RFC 8881 section 3.3.3): the client's time, or the
// server's. Its discriminant is a time_how4, an enum of these two alone, so
// any other value is refused (RFC 4506 section 4.3), where settime4's default
// arm would take it.
type setTime struct {
	How  uint32   `xdr:"union"`
	_    struct{} `xdr:"case=0"` // SET_TO_SERVER_TIME4
	Time nfsTime  `xdr:"case=1"` // SET_TO_CLIENT_TIME4
}

// fsLocations is fs_locations4 (RFC 7530 section 2.2.7): the filesystem's
// root path and the servers it is found on.
//
// decision: a name holds RFC 21 section 2.3's 1 MiB, but a path holds at most
// 32 names and the list at most 16 locations of 16 servers each, far fewer
// than 1 MiB of names would allow: multiplied out, these counts keep the
// attribute's largest encoding near 800 MiB, under the generator's 2^31-byte
// bound with room for every struct that holds a fattr. This server lists no
// location (RFC 21 section 7.4) and a client, which cannot set the attribute,
// sends it only to compare it; a longer one does not decode. Raise the counts
// when this server lists locations or a client is seen sending more.
type fsLocations struct {
	Root      []component  `xdr:"max=32"`
	Locations []fsLocation `xdr:"max=16"`
}

// fsLocation is fs_location4 (RFC 7530 section 2.2.6).
type fsLocation struct {
	Server   []component `xdr:"max=16"` // utf8str_cis server<>
	Rootpath []component `xdr:"max=32"`
}

// component is a component4, a name in a path, or one server's name (RFC 7530
// section 2.1).
type component struct {
	Name []byte `xdr:"max=1048576"`
}

// The attribute numbers the encoder names, past those a SETATTR sets (RFC 8881
// sections 5.6 and 5.7, RFC 8276 section 8.6).
const (
	attrLinkSupport     = 5
	attrLeaseTime       = 10
	attrCaseInsensitive = 16
	attrCasePreserving  = 17
	attrFilehandle      = 19
	attrFileid          = 20
	attrFilesAvail      = 21
	attrFilesFree       = 22
	attrFilesTotal      = 23
	attrMaxname         = 29
	attrQuotaAvailHard  = 38
	attrQuotaAvailSoft  = 39
	attrQuotaUsed       = 40
	attrSpaceAvail      = 42
	attrSpaceFree       = 43
	attrSpaceTotal      = 44
	attrTimeDelta       = 51
	attrMountedOnFileid = 55
	attrFSCharsetCap    = 76
	attrXattrSupport    = 82
)

// The attributes a reply makes a call of its own for, or never carries:
// those StatFS answers, those Quota answers, and the set-only ones.
var (
	fsAttrs = maskOf(attrLinkSupport, attrCaseInsensitive, attrCasePreserving, attrFilesAvail, attrFilesFree,
		attrFilesTotal, attrMaxname, attrSpaceAvail, attrSpaceFree, attrSpaceTotal, attrTimeDelta,
		attrFSCharsetCap, attrXattrSupport)
	quotaAttrs   = maskOf(attrQuotaAvailHard, attrQuotaAvailSoft, attrQuotaUsed)
	setOnlyAttrs = maskOf(attrTimeAccessSet, attrTimeModifySet, attrModeSetMasked, attrModeUmask)
)

// exclCreat is suppattr_exclcreat at minor version v: the attributes an
// exclusive create may carry, mode, owner, owner_group, acl and the two
// set-only times, and mode_umask at NFSv4.2, the one minor version that
// defines it (RFC 21 Appendix B). acl and mode_umask are named because
// createAttrs, the one conversion every create's attributes go through,
// applies them in the create's own transaction.
func exclCreat(v uint32) [3]uint32 {
	m := maskOf(attrMode, attrOwner, attrOwnerGroup, attrACL, attrTimeAccessSet, attrTimeModifySet)
	if v >= modeUmaskSince {
		um := maskOf(attrModeUmask)
		for i := range m {
			m[i] |= um[i]
		}
	}
	return m
}

// The fixed values (RFC 21 sections 5.1, 7.1, 7.3 and 8.1, Appendix B).
const (
	fh4Persistent   = 0         // fh_expire_type: FH4_PERSISTENT
	maxFileSize     = 1<<63 - 1 // maxfilesize
	maxLink         = 1<<32 - 1 // maxlink: Nlink's range
	changeUndefined = 4         // change_attr_type: NFS4_CHANGE_TYPE_IS_UNDEFINED
	charsetNonUTF8  = 0x1       // fs_charset_cap: FSCHARSET_CAP4_CONTAINS_NON_UTF8
	charsetOnlyUTF8 = 0x2       // fs_charset_cap: FSCHARSET_CAP4_ALLOWS_ONLY_UTF8
)

// transferSize is maxread and maxwrite: the most data one READ or WRITE
// carries, fixed and not a setting (RFC 21 section 2.3).
//
// ponytail: one transfer size for every client and every share. 1 MiB keeps
// per-request overhead small on a fast link, and each request in flight holds
// one buffer of that size, so a larger one costs memory. Raise it, or make it
// per share, when a benchmark on the reference box shows large sequential I/O
// limited by request count rather than by the journal.
const transferSize = 1 << 20

// maxOwner is the longest owner string a reply carries, in bytes: a local
// name of at most 255 bytes, "@" and a domain of at most 255. A longer
// spelling is written in its decimal form.
//
// decision: the limit is this server's, since RFC 18 bounds a local name and
// not a directory's name or the domain, and a reply's bound needs one (RFC 20
// section 4.7). Overturned if RFC 18 sets a longer one.
const maxOwner = 511

// nobody is the owner string of a principal no scheme spells (RFC 18 section
// 4.5).
const nobody = "65534"

// attrMax is the most bytes each attribute takes in a reply, 0 for one no
// reply carries: its XDR type's size, a bitmap4 at the three words a mask
// holds, a filehandle at NFS4_FHSIZE, an owner string at maxOwner padded, and
// fs_locations at its two empty lists, and an ACL at its lists' largest.
//
// decision: an ACL attribute's bound is its largest list, not the file's, as
// the bound is known before the read, so a GETATTR naming acl reserves about
// 130 KiB of the reply whatever the file holds, and an NFSv4.1 session whose
// ca_maxresponsesize is below that is answered NFS4ERR_REP_TOO_BIG for any
// file's acl. Linux's client grants about 1 MiB. Overturned if a client is
// seen granting less and reading an ACL.
var attrMax = [96]int{
	0: 16, 1: 4, 2: 4, 3: 8, 4: 8, 5: 4, 6: 4, 7: 4, 8: 16, 9: 4, 10: 4, 11: 4,
	attrACL: aclMax, attrACLSupport: wire.XDRUnit, 14: 4, 15: 4, 16: 4, 17: 4,
	18: 4, 19: 4 + 128, 20: 8, 21: 8, 22: 8, 23: 8, 24: 8, 25: 4, 26: 4, 27: 8, 28: 4, 29: 4, 30: 8, 31: 8,
	33: 4, 34: 4, 35: 4, attrOwner: 4 + maxOwner + 1, attrOwnerGroup: 4 + maxOwner + 1, 38: 8, 39: 8, 40: 8,
	41: 8, 42: 8, 43: 8, 44: 8, 45: 8, 46: 4, 47: 12, 50: 12, 51: 12, 52: 12, 53: 12, 55: 8,
	attrDACL: acl41Max, attrSACL: acl41Max, 75: 16, 76: 4,
	77: 4, 79: 4, 82: 4,
}

// maskOf is the mask with the bit of each attribute in ns set.
func maskOf(ns ...int) (m [3]uint32) {
	for _, n := range ns {
		m[n/32] |= 1 << (n % 32)
	}
	return m
}

// has reports whether m names attribute n.
func has(m [3]uint32, n int) bool { return m[n/32]&(1<<(n%32)) != 0 }

// overlaps reports whether m names an attribute of of.
func overlaps(m, of [3]uint32) bool { return m[0]&of[0]|m[1]&of[1]|m[2]&of[2] != 0 }

// outside reports whether m names an attribute that of does not.
func outside(m, of [3]uint32) bool { return m[0]&^of[0]|m[1]&^of[1]|m[2]&^of[2] != 0 }

// readable is the attributes of an attribute request a reply at minor
// version v carries: those served there, any other dropped, never refused
// (RFC 21 section 8.2). A request naming a set-only attribute is
// errSetOnlyAttr.
func readable(want [3]uint32, v uint32) ([3]uint32, error) {
	if overlaps(want, setOnlyAttrs) {
		return [3]uint32{}, errSetOnlyAttr
	}
	served := (*fattr)(nil).servedXDR(v)
	return [3]uint32{want[0] & served[0], want[1] & served[1], want[2] & served[2]}, nil
}

// replyBound is the most bytes the fattr4 answering the attribute request
// want takes at minor version v: its mask, attr_vals' length and each
// attribute a reply carries at its attrMax.
func replyBound(want [3]uint32, v uint32) int {
	m, _ := readable(want, v)
	n := 4 + 4 // the mask's count and attr_vals' length
	for i, w := range m {
		if w != 0 {
			n = 4 + 4*(i+1) + 4
		}
	}
	for attr, size := range attrMax {
		if has(m, attr) {
			n += size
		}
	}
	return n
}

// attrs is the fattr4 of the file f, whose handle is fh, holding the
// attributes of mask, which readable answered: f's own from f, the
// filesystem's from one StatFS, made only where statFSFor asks for it, the
// caller's quota from one Quota, the owner strings from Spell, and acl, dacl
// and sacl from one GetACL (RFC 21 Appendix D, section 11.3).
func (h *Handlers) attrs(ctx context.Context, r *core.Request, mask [3]uint32, fh vfs.Handle, f vfs.File) (fattr, error) {
	var info vfs.FilesystemInfo
	if statFSFor(mask, f) {
		var err error
		if info, err = h.VFS.StatFS(ctx, r.Call, fh); err != nil {
			return fattr{}, err
		}
	}
	return h.attrsIn(ctx, r, mask, fh, f, info)
}

// statFSFor reports whether the attributes of mask, for the file f, are read
// from its filesystem's StatFS: mask names a filesystem attribute, or
// mounted_on_fileid on a share's root.
func statFSFor(mask [3]uint32, f vfs.File) bool {
	return overlaps(mask, fsAttrs) || has(mask, attrMountedOnFileid) && f.IsRoot()
}

// attrsIn is attrs of f in the filesystem info describes, which StatFS
// answered for it where statFSFor asks for one.
func (h *Handlers) attrsIn(ctx context.Context, r *core.Request, mask [3]uint32, fh vfs.Handle, f vfs.File, info vfs.FilesystemInfo) (fattr, error) {
	var err error
	a := newFattr(mask, r.Version, fh, f, info)
	if has(mask, attrLeaseTime) {
		lease, err := h.VFS.Lease(ctx)
		if err != nil {
			return fattr{}, err
		}
		a.LeaseTime = uint32(lease / time.Second) // open state's lease, as the node set it
	}
	if overlaps(mask, quotaAttrs) {
		if err = h.quota(ctx, r.Call, fh, &a); err != nil {
			return fattr{}, err
		}
	}
	if has(mask, attrOwner) {
		if a.Owner, err = h.owner(ctx, r.Call, f.Owner, vfs.SchemeOwner, vfs.SchemeUID); err != nil {
			return fattr{}, err
		}
	}
	if has(mask, attrOwnerGroup) {
		if a.OwnerGroup, err = h.owner(ctx, r.Call, f.Group, vfs.SchemeOwnerGroup, vfs.SchemeGID); err != nil {
			return fattr{}, err
		}
	}
	if aclParts(mask) != 0 {
		if err = h.acls(ctx, r.Call, fh, &a); err != nil {
			return fattr{}, err
		}
	}
	return a, nil
}

// quota sets a's quota attributes to the caller's own in fh's share: its
// usage, and what its hard and its soft limit leave above it, as
// translate.Room counts them, the soft figure never above the hard one, which
// a hard limit with no soft limit would otherwise leave. A caller with no
// principal has no quota, and the three are cleared from a's mask, the rest
// of the reply answered, as for an attribute not served (RFC 21 section 8.2,
// Appendix B).
//
// decision: a principal Quota refuses ErrInvalid, one that is no user or
// group, as root and the anonymous principal a claimed uid can name are, has
// no quota either, and the three are left out the same way rather than
// failing the GETATTR with NFS4ERR_INVAL. Overturned if Quota comes to
// answer ErrInvalid for a cause the client should see.
func (h *Handlers) quota(ctx context.Context, c vfs.Call, fh vfs.Handle, a *fattr) error {
	p, err := h.quotaPrincipal(ctx, c)
	if err != nil {
		return err
	}
	var u vfs.Usage
	var q vfs.Quota
	if p != (vfs.Principal{}) {
		u, q, err = h.VFS.Quota(ctx, c, fh, p)
	}
	switch {
	case p == (vfs.Principal{}), errors.Is(err, vfs.ErrInvalid):
		for i := range a.Mask {
			a.Mask[i] &^= quotaAttrs[i]
		}
		return nil
	case err != nil:
		return err
	}
	a.QuotaUsed = uint64(max(u.Bytes, 0))
	_, hard := translate.Room(q.Hard.Bytes, u.Bytes)
	_, soft := translate.Room(q.Soft.Bytes, u.Bytes)
	a.QuotaAvailHard, a.QuotaAvailSoft = hard, min(soft, hard)
	return nil
}

// newFattr is the fattr4 of the file f, whose handle is fh and whose
// filesystem reports info, at minor version v, mask its attrmask: every
// attribute but the owner strings and the quota, each from the field RFC 21
// section 11.3 and Appendix B read it from. fileid is the file's Number,
// never the FileID its handle carries; numlinks a directory's 2 plus its
// subdirectories; time_metadata the file's Change, which moves on every
// change; and no attribute tells a pseudo directory from a share's: the
// service answers both.
func newFattr(mask [3]uint32, v uint32, fh vfs.Handle, f vfs.File, info vfs.FilesystemInfo) fattr {
	caps := info.Capabilities
	// decision: a share reports no capacity, so space_total and files_total
	// are its hard limit, or its project's, and 2^63 - 1 with none, and the
	// free and available figures that less usage, floored at 0, as NFSv3's
	// FSSTAT reports them. maxlink is Nlink's range, and no_trunc,
	// chown_restricted and cansettime are true: a long name is refused, never
	// cut, ownership changes are the privileged caller's, and a client's
	// time is stored. Overturned when the service reports a capacity, or
	// states one of the three per share.
	spaceTotal, spaceFree := translate.Room(info.Quota.Hard.Bytes, info.Usage.Bytes)
	filesTotal, filesFree := translate.Room(info.Quota.Hard.Files, info.Usage.Files)
	mountedOn := f.Number
	if f.IsRoot() && info.MountedOn != 0 {
		mountedOn = info.MountedOn
	}
	major, minor := translate.Split(f.Share)
	charset := uint32(charsetNonUTF8)
	if caps.UTF8Only {
		charset = charsetOnlyUTF8
	}
	a := fattr{
		Mask:         mask,
		Type:         translate.FileType(f.Type),
		FHExpireType: fh4Persistent,
		// decision: change is the counter half of the file's Version, which
		// only rises; its epoch half is zero in this format. Overturned if
		// the counter can fall when the epoch rises.
		Change:      f.Version.Counter(),
		Size:        uint64(max(f.Size, 0)),
		LinkSupport: caps.Links,
		NamedAttr:   false, // named attributes are not served (RFC 21 section 8.2)
		// decision: symlink_support is true on every filesystem, since every
		// share stores symbolic links and the service states no capability
		// for them; a pseudo directory, which holds none and where none can
		// be made, reports it true too, as no capability tells it apart.
		// Overturned when the service states one.
		SymlinkSupport: true,
		FSID:           fsid{Major: major, Minor: minor},
		UniqueHandles:  true,
		// decision: rdattr_error, a REQUIRED attribute that reports a
		// listing's failure to read an entry, is NFS4_OK wherever the
		// attributes were read, a GETATTR's reply included: a server returns
		// every attribute it supports that is asked for (RFC 8881 section
		// 18.7.3). Overturned if a client is seen misreading it there.
		RdattrError:     0,
		ACLSupport:      aclSupportAll,
		Archive:         f.HasFlag(vfs.FlagArchive),
		Cansettime:      true,
		CaseInsensitive: !caps.CaseSensitive,
		CasePreserving:  caps.CasePreserving,
		ChownRestricted: true,
		Filehandle:      fh,
		Fileid:          f.Number,
		FilesAvail:      filesFree,
		FilesFree:       filesFree,
		FilesTotal:      filesTotal,
		// decision: fs_locations names no location and MoveTarget is not
		// called: on one node it answers no address (RFC 21 section 7.4).
		// Overturned when a drain towards another gateway can name one.
		FSLocations:     fsLocations{},
		Hidden:          f.HasFlag(vfs.FlagHidden),
		Homogeneous:     true,
		Maxfilesize:     maxFileSize,
		Maxlink:         maxLink,
		Maxname:         uint32(caps.MaxNameBytes),
		Maxread:         transferSize,
		Maxwrite:        transferSize,
		Mode:            f.Mode,
		NoTrunc:         true,
		Numlinks:        uint32(min(f.LinkCount(), maxLink)),
		Rawdev:          specData{Specdata1: f.Device.Major, Specdata2: f.Device.Minor},
		SpaceAvail:      spaceFree,
		SpaceFree:       spaceFree,
		SpaceTotal:      spaceTotal,
		SpaceUsed:       uint64(max(f.Charged, 0)),
		System:          f.HasFlag(vfs.FlagSystem),
		TimeAccess:      time4(f.Access),
		TimeCreate:      time4(f.Birth),
		TimeDelta:       nfsTime{Seconds: int64(caps.TimeGranularity / time.Second), NSeconds: uint32(caps.TimeGranularity % time.Second)},
		TimeMetadata:    time4(f.Change),
		TimeModify:      time4(f.Modify),
		MountedOnFileid: mountedOn,
		FSCharsetCap:    charset,
		ChangeAttrType:  changeUndefined,
		XattrSupport:    caps.Xattrs,
	}
	served := a.servedXDR(v)
	copy(a.SupportedAttrs[:], served[:])
	excl := exclCreat(v)
	copy(a.SuppattrExclcreat[:], excl[:])
	return a
}

// time4 is t as nfstime4.
//
// decision: a time the File does not hold, the zero time, is written as
// 1970's zero rather than as year 1's seconds, which a client would show as
// a date: a pseudo directory has no times. Overturned if the service comes to
// state every time.
func time4(t time.Time) nfsTime {
	if t.IsZero() {
		return nfsTime{}
	}
	return nfsTime{Seconds: t.Unix(), NSeconds: uint32(t.Nanosecond())}
}

// quotaPrincipal is the principal the caller's quota attributes are asked
// for: the one its proof bound, or for a claimed uid the one Find answers,
// the number's own principal when no record holds it, and the zero principal
// where there is none, a caller proving and claiming nothing or a uid Find
// refuses.
//
// decision: a squashed caller is reported the quota of the uid it claims,
// not of the identity the share squashes it to, since squashing is the
// service's and Quota takes a principal. Overturned when Quota answers for
// the call's own resolved principal.
func (h *Handlers) quotaPrincipal(ctx context.Context, c vfs.Call) (vfs.Principal, error) {
	switch id := c.Identity; {
	case id.Proof >= vfs.ProofSecret:
		return id.Evidence.Principal, nil
	case id.Proof == vfs.ProofClaimed:
		p, err := h.VFS.Find(ctx, c, vfs.Spelling{Scheme: vfs.SchemeUID, Num: id.Claims.UID})
		if errors.Is(err, vfs.ErrUnknownPrincipal) {
			return vfs.Principal{}, nil
		}
		return p, err
	}
	return vfs.Principal{}, nil
}

// owner is p as an owner string: on a call whose proof is a secret or more,
// its spelling under named, name@domain, and otherwise, or where named does
// not spell it or spells it past maxOwner, its decimal uid or gid under
// numbered; a principal neither spells is nobody, never an error. Any other
// refusal is the call's (RFC 18 section 4.5, RFC 21 section 11.5).
//
// decision: the scheme follows the call's proof, since Spell takes no call:
// a client that claims its ids names users by number, and one that proves
// its identity shares the server's names. Overturned if a client is shown to
// need names on a claimed call.
//
// ponytail: one Spell per owner and per group and no cache in the adapter,
// so a listing of n entries asking for both makes 2n calls. Upgrade with a
// batched Spell when a listing's benchmark shows them.
func (h *Handlers) owner(ctx context.Context, c vfs.Call, p vfs.Principal, named, numbered vfs.Scheme) ([]byte, error) {
	if c.Identity.Proof >= vfs.ProofSecret {
		s, err := h.VFS.Spell(ctx, p, named)
		switch {
		case carried(s, err):
			return []byte(s.Text), nil
		case err != nil && !errors.Is(err, vfs.ErrUnknownPrincipal):
			return nil, err
		}
	}
	s, err := h.VFS.Spell(ctx, p, numbered)
	switch {
	case errors.Is(err, vfs.ErrUnknownPrincipal):
		return []byte(nobody), nil
	case err != nil:
		return nil, err
	}
	return strconv.AppendUint(nil, uint64(s.Num), 10), nil
}

// carried reports whether an owner string is written as Spell spelled it,
// Spell having answered s and err: a spelling answered with no error and of
// at most maxOwner bytes is.
func carried(s vfs.Spelling, err error) bool { return err == nil && len(s.Text) <= maxOwner }
