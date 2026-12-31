package ops

import (
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
)

// createRequest is a CREATE's arguments: its message, and what the message's
// contexts ask. A row takes this type and never createMessage, whose own
// DecodeWire accepts contexts readCreateContexts refuses.
type createRequest struct {
	createMessage
	Asked createContexts
}

// DecodeWire decodes the message, then its contexts' values.
func (x *createRequest) DecodeWire(b []byte, v uint32) (int, error) {
	n, err := x.createMessage.DecodeWire(b, v)
	if err != nil {
		return n, err
	}
	x.Asked, err = readCreateContexts(x.Contexts)
	return n, err
}

// maxCreateContexts is the most bytes a CREATE's contexts take, and the data of
// one.
//
// decision: 1 MiB, past which the request is refused. MS-SMB2 sets no limit.
// The largest a client needs, a descriptor and a list of attributes past the
// 64 KiB a share takes, which the service and not the codec refuses, is well
// inside it. Overturned by a client that sends more.
const maxCreateContexts = 1 << 20

// mostCreateContexts is how many contexts a CREATE may carry.
//
// decision: 64, past which the request is refused before any context is
// decoded, since a decoded context is larger than the bytes of a short one.
// MS-SMB2 sets no limit. Each of the 14 contexts the server knows comes once,
// and the rest is room for ones it ignores. Overturned by a client that sends
// more.
const mostCreateContexts = 64

// createMessage is MS-SMB2 2.2.13's CREATE request. Its SecurityFlags and
// SmbCreateFlags are reserved, and a client may send bytes in them. A name's
// maximum is the longest a Windows path's 16-bit byte count holds.
type createMessage struct {
	_                    uint16 `smb2:"size=57"`
	_                    uint8  // SecurityFlags
	RequestedOplockLevel uint8
	ImpersonationLevel   uint32
	_                    uint64 // SmbCreateFlags
	_                    uint64
	DesiredAccess        uint32
	FileAttributes       uint32
	ShareAccess          uint32
	CreateDisposition    uint32
	CreateOptions        uint32
	_                    uint16          `smb2:"name=NameOffset"`
	_                    uint16          `smb2:"name=NameLength"`
	_                    uint32          `smb2:"name=CreateContextsOffset"`
	_                    uint32          `smb2:"name=CreateContextsLength"`
	Name                 string          `smb2:"offset=NameOffset,len=NameLength,max=65534,align=8,utf16"`
	Contexts             []createContext `smb2:"offset=CreateContextsOffset,len=CreateContextsLength,max=1048576,align=8,chain=Next,most=64"`
}

// createAnswer is what a CREATE is answered: its response, or the symbolic link
// that stopped it, which its status goes out with.
type createAnswer struct {
	createResponse
	Stopped *wire.Symlink
}

// EncodeWire appends the one x holds.
func (x *createAnswer) EncodeWire(v uint32, out *resources.Buf) error {
	switch {
	case x == nil:
		return nil
	case x.Stopped != nil:
		return x.Stopped.EncodeError(v, out)
	}
	return x.createResponse.EncodeWire(v, out)
}

// MaxWire is the longer one's, since a reply's is asked before it is made.
//
// ponytail: the longest target's, so every CREATE reserves a buffer of the
// class past the small one. Reserve the small one and grow it for a link when
// the reply pool is shown to queue behind CREATEs.
func (*createAnswer) MaxWire(v uint32) int {
	return max((*createResponse)(nil).MaxWire(v), wire.SymlinkErrorLen+wire.SymlinkCodeUnitLen*translate.MaxTarget)
}

// IsZero reports whether x holds neither.
func (x *createAnswer) IsZero() bool { return x.Stopped == nil && x.createResponse.IsZero() }

// The names of the create contexts RFC 22 Appendix D lists (MS-SMB2 2.2.13.2).
// A struct tag spells its own out again.
const (
	contextDurable            = "DHnQ"
	contextReconnect          = "DHnC"
	contextDurableV2          = "DH2Q"
	contextReconnectV2        = "DH2C"
	contextAllocationSize     = "AlSi"
	contextTimeWarp           = "TWrp"
	contextMaximalAccess      = "MxAc"
	contextDiskID             = "QFid"
	contextLease              = "RqLs"
	contextSecurityDescriptor = "SecD"
	contextEAs                = "ExtA"
	contextAppInstance        = "\x45\xbc\xa6\x6a\xef\xa7\xf7\x4a\x90\x08\xfa\x46\x2e\x14\x4d\x74"
	contextAppInstanceVersion = "\xb9\x82\xd0\xb7\x3b\x56\x07\x4f\xa0\x7b\x52\x4a\x81\x16\xa0\x10"
	contextSharedDisk         = "\x9c\xcb\xcf\x9e\x04\xc1\xe6\x43\x98\x0e\x15\x8d\xa1\xf6\xec\x83" // SVHDX_OPEN_DEVICE_CONTEXT
)

// createContext is MS-SMB2 2.2.13.2's SMB2_CREATE_CONTEXT in a request, its
// data decoded by its name, each arm exactly its struct's bytes. MxAc, RqLs and
// ExtA have no one struct of a fixed form and stay bytes, which
// readCreateContexts decodes, and so does SecD. A name the server does not know
// is kept with its bytes, whatever its length.
type createContext struct {
	_               uint32             `smb2:"name=Next"`
	_               uint16             `smb2:"name=NameOffset"`
	_               uint16             `smb2:"name=NameLength"`
	_               uint16             // Reserved
	_               uint16             `smb2:"name=DataOffset"`
	_               uint32             `smb2:"name=DataLength"`
	Name            []byte             `smb2:"offset=NameOffset,len=NameLength,max=65535,align=8,union"`
	Durable         durableRequest     `smb2:"offset=DataOffset,len=DataLength,align=8,case=DHnQ,exact"`
	Reconnect       durableReconnect   `smb2:"offset=DataOffset,len=DataLength,align=8,case=DHnC,exact"`
	DurableV2       durableRequestV2   `smb2:"offset=DataOffset,len=DataLength,align=8,case=DH2Q,exact"`
	ReconnectV2     durableReconnectV2 `smb2:"offset=DataOffset,len=DataLength,align=8,case=DH2C,exact"`
	AllocationSize  allocationSize     `smb2:"offset=DataOffset,len=DataLength,align=8,case=AlSi,exact"`
	TimeWarp        timeWarp           `smb2:"offset=DataOffset,len=DataLength,align=8,case=TWrp,exact"`
	DiskID          diskIDRequest      `smb2:"offset=DataOffset,len=DataLength,align=8,case=QFid,exact"`
	Instance        appInstance        `smb2:"offset=DataOffset,len=DataLength,align=8,case=\x45\xbc\xa6\x6a\xef\xa7\xf7\x4a\x90\x08\xfa\x46\x2e\x14\x4d\x74,exact"`
	InstanceVersion appInstanceVersion `smb2:"offset=DataOffset,len=DataLength,align=8,case=\xb9\x82\xd0\xb7\x3b\x56\x07\x4f\xa0\x7b\x52\x4a\x81\x16\xa0\x10,exact"`
	Data            []byte             `smb2:"offset=DataOffset,len=DataLength,align=8,max=1048576,default,known=MxAc|RqLs|SecD|ExtA"`
}

// durableRequest is MS-SMB2 2.2.13.2.3's SMB2_CREATE_DURABLE_HANDLE_REQUEST,
// all of it reserved.
type durableRequest struct {
	_ [16]byte
}

// durableReconnect is MS-SMB2 2.2.13.2.4's
// SMB2_CREATE_DURABLE_HANDLE_RECONNECT.
type durableReconnect struct {
	FileIDPersistent uint64
	FileIDVolatile   uint64
}

// durableRequestV2 is MS-SMB2 2.2.13.2.11's
// SMB2_CREATE_DURABLE_HANDLE_REQUEST_V2, its Timeout in milliseconds.
type durableRequestV2 struct {
	Timeout    uint32
	Flags      uint32
	_          uint64
	CreateGUID [16]byte
}

// durableReconnectV2 is MS-SMB2 2.2.13.2.12's
// SMB2_CREATE_DURABLE_HANDLE_RECONNECT_V2.
type durableReconnectV2 struct {
	FileIDPersistent uint64
	FileIDVolatile   uint64
	CreateGUID       [16]byte
	Flags            uint32
}

// allocationSize is MS-SMB2 2.2.13.2.6's SMB2_CREATE_ALLOCATION_SIZE.
type allocationSize struct {
	AllocationSize uint64
}

// timeWarp is MS-SMB2 2.2.13.2.7's SMB2_CREATE_TIMEWARP_TOKEN, a FILETIME.
type timeWarp struct {
	Timestamp uint64
}

// diskIDRequest is MS-SMB2 2.2.13.2.9's SMB2_CREATE_QUERY_ON_DISK_ID, which
// carries no data.
type diskIDRequest struct{}

// appInstance is MS-SMB2 2.2.13.2.13's SMB2_CREATE_APP_INSTANCE_ID.
type appInstance struct {
	_  uint16 `smb2:"size=20"`
	_  uint16
	ID [16]byte
}

// appInstanceVersion is MS-SMB2 2.2.13.2.15's SMB2_CREATE_APP_INSTANCE_VERSION.
type appInstanceVersion struct {
	_    uint16 `smb2:"size=24"`
	_    uint16
	_    uint32
	High uint64
	Low  uint64
}

// maximalAccessRequest is MS-SMB2 2.2.13.2.5's
// SMB2_CREATE_QUERY_MAXIMAL_ACCESS_REQUEST, a FILETIME a client may leave out.
type maximalAccessRequest struct {
	Timestamp uint64 `smb2:""`
}

// leaseContext is the one layout of a lease's request and response of the
// first version (MS-SMB2 2.2.13.2.8, 2.2.14.2.10), its LeaseDuration reserved.
type leaseContext struct {
	LeaseKey   [16]byte `smb2:""`
	LeaseState uint32
	LeaseFlags uint32
	_          uint64
}

// leaseContextV2 is the one layout of a lease's request and response of the
// second version (MS-SMB2 2.2.13.2.10, 2.2.14.2.11).
type leaseContextV2 struct {
	LeaseKey       [16]byte `smb2:""`
	LeaseState     uint32
	LeaseFlags     uint32
	_              uint64
	ParentLeaseKey [16]byte
	Epoch          uint16
	_              uint16
}

// createResponse is MS-SMB2 2.2.14's CREATE response.
type createResponse struct {
	_                uint16 `smb2:"size=89,empty"`
	OplockLevel      uint8
	Flags            uint8
	CreateAction     uint32
	CreationTime     uint64
	LastAccessTime   uint64
	LastWriteTime    uint64
	ChangeTime       uint64
	AllocationSize   uint64
	EndOfFile        uint64
	FileAttributes   uint32
	_                uint32
	FileIDPersistent uint64
	FileIDVolatile   uint64
	_                uint32               `smb2:"name=CreateContextsOffset"`
	_                uint32               `smb2:"name=CreateContextsLength"`
	Contexts         []createReplyContext `smb2:"offset=CreateContextsOffset,len=CreateContextsLength,max=200,align=8,chain=Next"`
}

// A reply's contexts are at most four: MxAc, QFid, one of the two durable ones,
// of which DH2Q is the longer, and RqLs, each a header, a name and data at a
// multiple of 8.
const (
	nextLen       = 4
	nameOffsetLen = 2
	nameLengthLen = 2
	reservedLen   = 2
	dataOffsetLen = 2
	dataLengthLen = 4
	shortNameLen  = 4
	shortNamePad  = 4
	contextLead   = nextLen + nameOffsetLen + nameLengthLen + reservedLen + dataOffsetLen + dataLengthLen + shortNameLen + shortNamePad

	maximalAccessReplyLen = 8
	diskIDReplyLen        = 32
	durableReplyV2Len     = 8
	leaseContextV2Len     = 52
	leaseContextV2Pad     = 4

	maxReplyContexts = 4*contextLead +
		maximalAccessReplyLen + diskIDReplyLen + durableReplyV2Len + leaseContextV2Len + leaseContextV2Pad
)

// createReplyContext is SMB2_CREATE_CONTEXT in a response, whose data differs
// from a request's of the same name. A lease's Data is a leaseContext's or a
// leaseContextV2's bytes, the version its request named.
type createReplyContext struct {
	_             uint32             `smb2:"name=Next"`
	_             uint16             `smb2:"name=NameOffset"`
	_             uint16             `smb2:"name=NameLength"`
	_             uint16             // Reserved
	_             uint16             `smb2:"name=DataOffset"`
	_             uint32             `smb2:"name=DataLength"`
	Name          []byte             `smb2:"offset=NameOffset,len=NameLength,max=4,align=8,union"`
	MaximalAccess maximalAccessReply `smb2:"offset=DataOffset,len=DataLength,align=8,case=MxAc,exact"`
	DiskID        diskIDReply        `smb2:"offset=DataOffset,len=DataLength,align=8,case=QFid,exact"`
	Durable       durableReply       `smb2:"offset=DataOffset,len=DataLength,align=8,case=DHnQ,exact"`
	DurableV2     durableReplyV2     `smb2:"offset=DataOffset,len=DataLength,align=8,case=DH2Q,exact"`
	Data          []byte             `smb2:"offset=DataOffset,len=DataLength,align=8,max=52,default,known=RqLs"`
}

// maximalAccessReply is MS-SMB2 2.2.14.2.5's
// SMB2_CREATE_QUERY_MAXIMAL_ACCESS_RESPONSE.
type maximalAccessReply struct {
	QueryStatus   uint32
	MaximalAccess uint32
}

// diskIDReply is MS-SMB2 2.2.14.2.9's SMB2_CREATE_QUERY_ON_DISK_ID response:
// the file's 64-bit id and its volume's.
type diskIDReply struct {
	DiskFileID uint64
	VolumeID   uint64
	_          [16]byte
}

// durableReply is MS-SMB2 2.2.14.2.3's SMB2_CREATE_DURABLE_HANDLE_RESPONSE,
// all of it reserved.
type durableReply struct {
	_ uint64
}

// durableReplyV2 is MS-SMB2 2.2.14.2.12's
// SMB2_CREATE_DURABLE_HANDLE_RESPONSE_V2, its Timeout in milliseconds.
type durableReplyV2 struct {
	Timeout uint32
	Flags   uint32
}

// createContexts is what a CREATE's contexts ask, a field zero where its
// context was not sent. Its byte slices are the request's own bytes. An AlSi is
// a hint nothing reads, so it has no field.
type createContexts struct {
	Durable            bool
	Reconnect          *durableReconnect
	DurableV2          *durableRequestV2
	ReconnectV2        *durableReconnectV2
	TimeWarp           *timeWarp
	Instance           *appInstance
	InstanceVersion    *appInstanceVersion
	DiskID             bool
	SharedDisk         bool
	MaximalAccess      *maximalAccessRequest
	Lease              *leaseContext
	LeaseV2            *leaseContextV2
	SecurityDescriptor []byte
	EAs                []createEA
}

// createEAs is MS-SMB2 2.2.13.2.1's SMB2_CREATE_EA_BUFFER, MS-FSCC 2.4.16's
// list, which a SET_INFO of FileFullEaInformation carries too, of at most
// maxCreateEAs entries.
type createEAs struct {
	EAs []createEA `smb2:"max=1048576,align=4,chain=NextEntryOffset,most=1024"`
}

// createEA is MS-FSCC 2.4.16's FILE_FULL_EA_INFORMATION. Its name and value are
// the request's own bytes, copied by whatever keeps them.
type createEA struct {
	_     uint32 `smb2:"name=NextEntryOffset"`
	Flags uint8
	_     uint8  `smb2:"name=EaNameLength"`
	_     uint16 `smb2:"name=EaValueLength"`
	Name  []byte `smb2:"len=EaNameLength,max=255,nul"`
	Value []byte `smb2:"len=EaValueLength,max=65535"`
}

const (
	// minContextName is the shortest name a create context may have (MS-SMB2
	// 3.3.5.9).
	minContextName = 4
	// maxCreateEAs is how many extended attributes a CREATE or a SET_INFO may
	// list, and a QUERY_INFO may name: the count a file may hold.
	maxCreateEAs = 1024
	// maxEAName and needEA are the longest name of an extended attribute and the
	// one flag it may have, FILE_NEED_EA (MS-FSCC 2.4.16).
	maxEAName = 254
	needEA    = 0x80
)

var (
	errNoData = errors.New("no data")
	errLength = errors.New("data longer than its structure")
)

// readCreateContexts reads a CREATE's contexts by their names, those Appendix D
// does not list ignored. It refuses a name shorter than 4 bytes, data of
// another length than its context's structure, and a listed context sent twice,
// of which a createContexts holds one.
//
// decision: a list of more than 1024 extended attributes is refused before it
// is made. The count the store holds a file to bounds the names that result,
// which a list repeating one name never passes, so without this a request of
// 1 MiB makes a list of some 87 thousand entries. Overturned if a file may
// hold more.
func readCreateContexts(cs []createContext) (createContexts, error) {
	var r createContexts
	seen := map[string]bool{}
	for i := range cs {
		c := &cs[i]
		if len(c.Name) < minContextName {
			return createContexts{}, fmt.Errorf("a create context whose name is %d bytes", len(c.Name))
		}
		name := string(c.Name)
		if seen[name] {
			return createContexts{}, fmt.Errorf("a CREATE with two %q contexts", name)
		}
		var err error
		switch name {
		case contextDurable:
			r.Durable = true
		case contextReconnect:
			r.Reconnect = &c.Reconnect
		case contextDurableV2:
			r.DurableV2 = &c.DurableV2
		case contextReconnectV2:
			r.ReconnectV2 = &c.ReconnectV2
		case contextAllocationSize:
		case contextTimeWarp:
			r.TimeWarp = &c.TimeWarp
		case contextAppInstance:
			r.Instance = &c.Instance
		case contextAppInstanceVersion:
			r.InstanceVersion = &c.InstanceVersion
		case contextDiskID:
			r.DiskID = true
		case contextSharedDisk:
			r.SharedDisk = true
		case contextMaximalAccess:
			r.MaximalAccess = new(maximalAccessRequest)
			if len(c.Data) > 0 {
				err = decodeWhole(r.MaximalAccess, c.Data)
			}
		case contextLease:
			// The length alone tells the versions apart (MS-SMB2 2.2.13.2.8,
			// 2.2.13.2.10).
			if len(c.Data) <= r.Lease.MaxWire(0) {
				r.Lease = new(leaseContext)
				err = decodeWhole(r.Lease, c.Data)
			} else {
				r.LeaseV2 = new(leaseContextV2)
				err = decodeWhole(r.LeaseV2, c.Data)
			}
		case contextSecurityDescriptor:
			if len(c.Data) == 0 {
				err = errNoData
			}
			r.SecurityDescriptor = c.Data
		case contextEAs:
			if len(c.Data) == 0 {
				err = errNoData
				break
			}
			var list createEAs
			err = decodeWhole(&list, c.Data)
			r.EAs = list.EAs
		default:
			continue
		}
		if err != nil {
			return createContexts{}, fmt.Errorf("a %q create context: %w", name, err)
		}
		seen[name] = true
	}
	return r, nil
}

// decodeWhole decodes data into x, refused unless x takes every byte.
func decodeWhole(x interface {
	DecodeWire([]byte, uint32) (int, error)
}, data []byte) error {
	n, err := x.DecodeWire(data, 0)
	if err == nil && n != len(data) {
		err = errLength
	}
	return err
}
