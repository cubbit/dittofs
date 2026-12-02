package v4

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// errAttrNotSupp is a value the client sent naming an attribute this server
// does not serve at the request's minor version, or that no minor version
// defines: NFS4ERR_ATTRNOTSUPP (RFC 8881 section 15.1). unsupported answers
// it.
var errAttrNotSupp = errors.New("nfs4: an attribute this server does not serve")

// fattr is fattr4 (RFC 8881 section 3.3.7): its attrmask, and one field per
// attribute this server serves, numbered as RFC 8881 sections 5.6 and 5.7,
// RFC 7862 section 12.1 and RFC 8276 section 8.6 number them: every REQUIRED
// attribute, and every one RFC 21's Appendix B serves but the ACL attributes,
// mode_umask and mode_set_masked, each from the minor version that defines
// it. A field is present when its bit is set and is read from attr_vals in
// bit order (RFC 21 section 11), so a reply is filled by setting bits and
// values in a fattr held by value, and an owner string is a slice of the
// receive buffer, or of the reply's storage. Its decode allocates only for
// fs_locations' lists, and its encode only to grow the output. The mask holds
// every attribute number up to NFSv4.2's highest, 82; a client's mask may run
// to eight words, those past the third zero. A bitmap attribute holds all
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
	Mask              [3]uint32   `xdr:"bitmap,max=8"`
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
	RdattrError       uint32      `xdr:"attr=11"` // nfsstat4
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
	SuppattrExclcreat [8]uint32   `xdr:"attr=75,bitmap,max=8,since=1"`
	FSCharsetCap      uint32      `xdr:"attr=76,since=1"`
	CloneBlksize      uint32      `xdr:"attr=77,since=2"`
	ChangeAttrType    uint32      `xdr:"attr=79,since=2"` // change_attr_type4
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

// settable is the mask of the attributes a SETATTR sets: size, mode, owner,
// owner_group, time_access_set, time_create and time_modify_set.
//
// decision: archive, hidden and system, which RFC 8881 lets a client set, are
// refused errNotSettable with every attribute that is read-only: the service
// sets a file's flags whole, so setting one of them alone would need the
// flags read first and written back, racing an SMB client changing another.
// Linux's client never sets them. Overturned when AttrChange carries a mask
// of the flags it sets, or a client is seen setting them.
var settable = [3]uint32{
	1 << attrSize,
	1<<(attrMode-32) | 1<<(attrOwner-32) | 1<<(attrOwnerGroup-32) |
		1<<(attrTimeAccessSet-32) | 1<<(attrTimeCreate-32) | 1<<(attrTimeModifySet-32),
	0,
}

// has reports whether attribute n is present.
func (f *fattr) has(n int) bool { return f.Mask[n/32]&(1<<(n%32)) != 0 }

// attrs is the change f names, but its owner and group, which only Find
// resolves: errAttrNotSupp where it names an attribute not served, before any
// field is read; errNotSettable where it names one this server does not set;
// a size past the largest file errFBig; a client time whose nanoseconds are a
// second or more ErrInvalid; each time set to the server's through
// WithAccessNow or WithModifyNow, and a client's as given. Nothing else is
// refused, and no value maps to a default.
func (f *fattr) attrs() (vfs.Attrs, error) {
	if err := f.unsupported(); err != nil {
		return vfs.Attrs{}, err
	}
	for i, w := range f.Mask {
		if w&^settable[i] != 0 {
			return vfs.Attrs{}, errNotSettable
		}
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
// name whatever the call's proof. A string no principal holds is
// ErrUnknownPrincipal, NFS4ERR_BADOWNER; the adapter parses no owner string
// itself.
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
