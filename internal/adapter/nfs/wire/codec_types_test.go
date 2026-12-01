package wire_test

import "github.com/cubbit/dittofs/pkg/resources"

//go:generate go run ./gen -o codec_gen_test.go codec_types_test.go

// The structs the codec's suite is written against (RFC 20 section 5.4): NFS's
// own wherever a captured or specified message carries the tag rule, and
// Sample for the rules none here does. Where the protocol gives a field no
// bound, the bound is the test's.

// SetClientIDArgs is SETCLIENTID4args (RFC 7530 section 16.33).
type SetClientIDArgs struct {
	Client        ClientID
	Callback      CBClient
	CallbackIdent uint32
}

// ClientID is nfs_client_id4.
type ClientID struct {
	Verifier [8]byte
	ID       []byte `xdr:"max=1024"` // NFS4_OPAQUE_LIMIT
}

// CBClient is cb_client4.
type CBClient struct {
	Program  uint32
	Location NetAddr
}

// NetAddr is netaddr4.
type NetAddr struct {
	NetID string `xdr:"max=16"`
	Addr  string `xdr:"max=64"`
}

// SetattrArgs is SETATTR4args (RFC 7530 section 16.32).
type SetattrArgs struct {
	StateID StateID
	Attrs   FAttr
}

// StateID is stateid4.
type StateID struct {
	Seqid uint32
	Other [12]byte
}

// FAttr is fattr4: its attrmask, and its attributes as their bytes.
type FAttr struct {
	Mask []uint32 `xdr:"max=4"`
	List []byte   `xdr:"max=4096"`
}

// ACL is fattr4_acl (RFC 7530 section 6.2.1), as many entries as 1 MiB holds
// at an entry's least, 16 bytes.
type ACL struct {
	ACEs []ACE `xdr:"max=65536"`
}

// ACE is nfsace4.
type ACE struct {
	Type       uint32
	Flag       uint32
	AccessMask uint32
	Who        string `xdr:"max=1024"`
}

// OpenClaimType is open_claim_type4, an enum.
type OpenClaimType uint32

// OpenClaim is open_claim4 (RFC 8881 section 18.16.1): an arm per claim, the
// last three on the wire from minor version 1, and no default.
type OpenClaim struct {
	Claim            OpenClaimType `xdr:"union"`
	File             string        `xdr:"case=0,max=255"` // CLAIM_NULL
	DelegateType     uint32        `xdr:"case=1"`         // CLAIM_PREVIOUS
	DelegateCur      DelegateCur   `xdr:"case=2"`         // CLAIM_DELEGATE_CUR
	FileDelegatePrev string        `xdr:"case=3,max=255"` // CLAIM_DELEGATE_PREV
	_                struct{}      `xdr:"case=4,since=1"` // CLAIM_FH
	DelegateStateID  StateID       `xdr:"case=5,since=1"` // CLAIM_DELEG_CUR_FH
	_                struct{}      `xdr:"case=6,since=1"` // CLAIM_DELEG_PREV_FH
}

// DelegateCur is open_claim_delegate_cur4.
type DelegateCur struct {
	StateID StateID
	File    string `xdr:"max=255"`
}

// SetTime is settime4 (RFC 7530 section 2.2): the client's time, or the
// server's, and no other, its discriminant a time_how4 of these two alone.
type SetTime struct {
	How  uint32   `xdr:"union"`
	_    struct{} `xdr:"case=0"` // SET_TO_SERVER_TIME4
	Time NFSTime  `xdr:"case=1"` // SET_TO_CLIENT_TIME4
}

// NFSTime is nfstime4.
type NFSTime struct {
	Seconds  int64
	NSeconds uint32
}

// PostOpFH is post_op_fh3 (RFC 1813), whose bool arm is optional data.
type PostOpFH struct {
	Handle *FH3
}

// FH3 is nfs_fh3.
type FH3 struct {
	Data []byte `xdr:"max=64"` // NFS3_FHSIZE
}

// StableHow is stable_how4, an enum.
type StableHow uint32

// Write4Args is WRITE4args (RFC 7530 section 16.36), its data up to RFC 21
// section 2.3's 1 MiB.
type Write4Args struct {
	StateID StateID
	Offset  uint64
	Stable  StableHow
	Data    []byte `xdr:"max=1048576"`
}

// Void is NULL's arguments and result (RFC 7530 section 15.1): void, no bytes
// (RFC 4506 section 4.16).
type Void struct{}

// Segmented is READ4resok's shape for the codec's suite (RFC 7530 section
// 16.23): its data a segment of the reply the generated encoder lends
// through Attach, never copied in (RFC 20 section 5.3), and the decoder
// reads as the record's bytes.
type Segmented struct {
	EOF  bool
	Data *resources.Buf `xdr:"max=1048576"`
}

// Attrs is fattr4 (RFC 8881 section 3.3.7) decoded by its attrmask, each
// attribute numbered as RFC 8881 sections 5.6 and 5.7 number it: those
// knfsd's captured GETATTR and SETATTR carry, codec-setattr-args' ACL, mode
// and owner, and suppattr_exclcreat on the wire from minor version 1; and
// unserved, set where a value names an attribute it has no field for.
type Attrs struct {
	Mask              [3]uint32 `xdr:"bitmap,max=8"`
	SupportedAttrs    [8]uint32 `xdr:"attr=0,bitmap,max=8"`
	Type              uint32    `xdr:"attr=1"`
	FHExpireType      uint32    `xdr:"attr=2"`
	Change            uint64    `xdr:"attr=3"`
	Size              uint64    `xdr:"attr=4"`
	LinkSupport       bool      `xdr:"attr=5"`
	SymlinkSupport    bool      `xdr:"attr=6"`
	FSID              FSID      `xdr:"attr=8"`
	LeaseTime         uint32    `xdr:"attr=10"`
	ACL               ACL       `xdr:"attr=12"`
	ACLSupport        uint32    `xdr:"attr=13"`
	CaseInsensitive   bool      `xdr:"attr=16"`
	CasePreserving    bool      `xdr:"attr=17"`
	FileID            uint64    `xdr:"attr=20"`
	Mode              uint32    `xdr:"attr=33"`
	NumLinks          uint32    `xdr:"attr=35"`
	Owner             []byte    `xdr:"attr=36,max=1024"`
	SpaceUsed         uint64    `xdr:"attr=45"`
	TimeAccess        NFSTime   `xdr:"attr=47"`
	TimeAccessSet     SetTime   `xdr:"attr=48"`
	TimeMetadata      NFSTime   `xdr:"attr=52"`
	TimeModify        NFSTime   `xdr:"attr=53"`
	TimeModifySet     SetTime   `xdr:"attr=54"`
	MountedOnFileID   uint64    `xdr:"attr=55"`
	SuppattrExclcreat [8]uint32 `xdr:"attr=75,bitmap,max=8,since=1"`
	unserved          bool      `xdr:"unserved"`
}

// FSID is fsid4.
type FSID struct {
	Major uint64
	Minor uint64
}

// AttrRequest is GETATTR4args (RFC 8881 section 18.7.1): an attribute
// request, a bitmap4 held in three words, those past them dropped.
type AttrRequest struct {
	Request [3]uint32 `xdr:"bitmap,max=8"`
}

// Exports is MOUNT's exports (RFC 1813 Appendix I): a linked list of
// exportnode, each holding its own linked list of groupnode (RFC 4506 section
// 4.19). The protocol bounds neither list; the test's bounds are small, so
// the fuzz target reaches them.
type Exports struct {
	Nodes []ExportNode `xdr:"list,max=4"`
}

// ExportNode is exportnode, its ex_next the list's own link.
type ExportNode struct {
	Dir    string      `xdr:"max=1024"` // dirpath, MNTPATHLEN
	Groups []GroupNode `xdr:"list,max=3"`
}

// GroupNode is groupnode, its gr_next the list's own link.
type GroupNode struct {
	Name string `xdr:"max=255"` // name, MNTNAMLEN
}

// Sample is no protocol's: a fixed-length array of three uint32, a bool, a
// string and an array whose vectors sit at their bounds, and a field on the
// wire from minor version 1.
type Sample struct {
	Words [3]uint32
	Flag  bool
	Name  string   `xdr:"max=8"`
	Mask  []uint32 `xdr:"max=3"`
	Extra uint64   `xdr:"since=1"`
}
