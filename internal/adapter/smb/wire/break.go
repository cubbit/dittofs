package wire

import "encoding/binary"

// OplockLevel is the caching a break leaves an oplock, or an acknowledgement
// accepts (MS-SMB2 2.2.23.1, 2.2.24.1).
type OplockLevel uint8

// The levels an oplock breaks to.
const (
	OplockLevelNone      OplockLevel = 0x00
	OplockLevelII        OplockLevel = 0x01
	OplockLevelExclusive OplockLevel = 0x08 // a batch oplock's without its handle caching
)

// LeaseState is the caching a lease holds, a set of bits, none of them for no
// caching (MS-SMB2 2.2.23.2).
type LeaseState uint32

// The bits of a LeaseState.
const (
	LeaseReadCaching   LeaseState = 0x01
	LeaseHandleCaching LeaseState = 0x02
	LeaseWriteCaching  LeaseState = 0x04
)

// LeaseBreakFlags are a lease break notification's flags (MS-SMB2 2.2.23.2).
type LeaseBreakFlags uint32

// LeaseBreakAckRequired is SMB2_NOTIFY_BREAK_LEASE_FLAG_ACK_REQUIRED: the
// holder must acknowledge the break.
const LeaseBreakAckRequired LeaseBreakFlags = 0x01

// OplockBreak is the one layout of an oplock break's three messages: the
// notification, the client's acknowledgement and the response to it (MS-SMB2
// 2.2.23.1, 2.2.24.1, 2.2.25.1).
//
// decision: any level decodes, one no break leaves among them: the handler
// answers those.
type OplockBreak struct {
	_                uint16 `smb2:"size=24"`
	OplockLevel      OplockLevel
	_                uint8
	_                uint32
	FileIDPersistent uint64
	FileIDVolatile   uint64
}

// LeaseBreakNotification is MS-SMB2 2.2.23.2's lease break notification. Its
// last three fields, BreakReason, AccessMaskHint and ShareMaskHint, are
// reserved. NewEpoch is 0 for a lease of the first version.
type LeaseBreakNotification struct {
	_                 uint16 `smb2:"size=44"`
	NewEpoch          uint16
	Flags             LeaseBreakFlags
	LeaseKey          [16]byte
	CurrentLeaseState LeaseState
	NewLeaseState     LeaseState
	_                 uint32
	_                 uint32
	_                 uint32
}

// LeaseBreakAck is the one layout of a lease break's acknowledgement and the
// response to it (MS-SMB2 2.2.24.2, 2.2.25.2). Its Flags and LeaseDuration are
// reserved.
//
// decision: any state decodes, one the break did not ask for among them: the
// handler answers those.
type LeaseBreakAck struct {
	_          uint16 `smb2:"size=36"`
	_          uint16
	_          uint32
	LeaseKey   [16]byte
	LeaseState LeaseState
	_          uint64
}

// IsLeaseBreakAck reports whether body, an OPLOCK_BREAK request's, is a
// LeaseBreakAck by its StructureSize, all that tells it from an OplockBreak
// (MS-SMB2 2.2.24). A body that is neither is not one, and decoding it as an
// OplockBreak refuses it.
func IsLeaseBreakAck(body []byte) bool {
	const (
		sizeLen           = 2  // StructureSize
		leaseBreakAckSize = 36 // a LeaseBreakAck's
	)
	return len(body) >= sizeLen && binary.LittleEndian.Uint16(body) == leaseBreakAckSize
}
