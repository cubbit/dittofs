package v4

import "errors"

// errAttrNotSupp is a value the client sent naming an attribute this server
// does not serve at the request's minor version, or that no minor version
// defines: NFS4ERR_ATTRNOTSUPP (RFC 8881 section 15.1). fattr's generated
// decode refuses with it.
var errAttrNotSupp = errors.New("nfs4: an attribute this server does not serve")

// fattr is fattr4 (RFC 8881 section 3.3.7): its attrmask, and one field per
// attribute this server serves, numbered as RFC 8881 sections 5.6 and 5.7,
// RFC 7862 section 12.1 and RFC 8276 section 8.6 number them: every REQUIRED
// attribute, and every one RFC 21's Appendix B serves but the ACL attributes,
// mode_umask and mode_set_masked, each from the minor version that defines
// it. A field is present when its bit is set and is read from attr_vals in
// bit order (RFC 21 section 11), so a reply is filled by setting bits and
// values in a fattr held by value, and an owner string is a slice of the
// receive buffer, or of the reply's storage. The mask holds every attribute
// number up to NFSv4.2's highest, 82; a client's mask may run to eight words,
// those past the third zero.
type fattr struct {
	Mask              [3]uint32   `xdr:"bitmap,max=8"`
	SupportedAttrs    [3]uint32   `xdr:"attr=0,bitmap,max=8"`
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
	SuppattrExclcreat [3]uint32   `xdr:"attr=75,bitmap,max=8,since=1"`
	FSCharsetCap      uint32      `xdr:"attr=76,since=1"`
	CloneBlksize      uint32      `xdr:"attr=77,since=2"`
	ChangeAttrType    uint32      `xdr:"attr=79,since=2"` // change_attr_type4
	XattrSupport      bool        `xdr:"attr=82,since=2"`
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

// setTime is settime4 (RFC 8881 section 3.3.3): the client's time, or, by the
// default arm, the server's.
type setTime struct {
	How  uint32   `xdr:"union"`
	Time nfsTime  `xdr:"case=1"`  // SET_TO_CLIENT_TIME4
	_    struct{} `xdr:"default"` // SET_TO_SERVER_TIME4
}

// fsLocations is fs_locations4 (RFC 7530 section 2.2.7): the filesystem's
// root path and the servers it is found on.
//
// decision: a path holds at most 32 names of at most 255 bytes, and the list
// at most 4 locations of 4 servers each, far below RFC 21 section 2.3's
// transfer size, since this server lists no location (RFC 21 section 7.4)
// and a client, which cannot set the attribute, sends it only to compare it;
// a longer one does not decode. Raise the bounds when this server lists
// locations.
type fsLocations struct {
	Root      []component  `xdr:"max=32"`
	Locations []fsLocation `xdr:"max=4"`
}

// fsLocation is fs_location4 (RFC 7530 section 2.2.6).
type fsLocation struct {
	Server   []component `xdr:"max=4"` // utf8str_cis server<>
	Rootpath []component `xdr:"max=32"`
}

// component is a component4, a name in a path, or one server's name (RFC 7530
// section 2.1), bounded as fsLocations says.
type component struct {
	Name []byte `xdr:"max=255"`
}
