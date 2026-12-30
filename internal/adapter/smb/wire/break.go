package wire

import (
	"encoding/binary"

	"github.com/cubbit/dittofs/pkg/resources"
)

// OplockLevel is the caching a CREATE asks and is granted, a break leaves an oplock,
// or an acknowledgement accepts (MS-SMB2 2.2.13, 2.2.14, 2.2.23.1, 2.2.24.1).
type OplockLevel uint8

// The levels of an oplock, which breaks to OplockLevelII or to OplockLevelNone.
const (
	OplockLevelNone      OplockLevel = 0x00
	OplockLevelII        OplockLevel = 0x01
	OplockLevelExclusive OplockLevel = 0x08 // a batch oplock's without its handle caching
	OplockLevelBatch     OplockLevel = 0x09
	OplockLevelLease     OplockLevel = 0xFF // no oplock's: a CREATE's that asks for a lease, and its answer's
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

// BreakAck is an OPLOCK_BREAK request, and the response to it, in either form:
// a lease's when its StructureSize is a LeaseBreakAck's, all that tells the two
// apart (MS-SMB2 2.2.24), and otherwise an oplock's, whose decoder refuses a
// size that is neither's.
type BreakAck struct {
	Lease  *LeaseBreakAck // nil for an oplock's
	Oplock OplockBreak
}

// DecodeWire reads the form b's StructureSize names.
func (x *BreakAck) DecodeWire(b []byte, v uint32) (int, error) {
	const (
		sizeLen           = 2  // StructureSize
		leaseBreakAckSize = 36 // a LeaseBreakAck's
	)
	*x = BreakAck{}
	if len(b) >= sizeLen && binary.LittleEndian.Uint16(b) == leaseBreakAckSize {
		x.Lease = new(LeaseBreakAck)
		return x.Lease.DecodeWire(b, v)
	}
	return x.Oplock.DecodeWire(b, v)
}

// EncodeWire appends the form x holds.
func (x *BreakAck) EncodeWire(v uint32, out *resources.Buf) error {
	switch {
	case x == nil:
		return nil
	case x.Lease != nil:
		return x.Lease.EncodeWire(v, out)
	}
	return x.Oplock.EncodeWire(v, out)
}

// MaxWire is the longer form's, since a reply's is asked before it is made.
func (*BreakAck) MaxWire(v uint32) int {
	return max((*LeaseBreakAck)(nil).MaxWire(v), (*OplockBreak)(nil).MaxWire(v))
}

// IsZero reports whether x holds neither form.
func (x *BreakAck) IsZero() bool { return x.Lease == nil && x.Oplock.IsZero() }
