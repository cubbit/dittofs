package wire

// LockRequest is MS-SMB2 2.2.26's LOCK request, its elements in the order
// sent. LockSequence is LockSequenceNumber in its low 4 bits and
// LockSequenceIndex in the 28 above, one Reserved field before 2.1.
//
// decision: a list with no element decodes, and any count its two bytes hold,
// since the handler refuses the one and the service bounds the other: the
// codec reads the layout alone. A count past the bytes left is refused
// before anything is made for it.
type LockRequest struct {
	_                uint16 `smb2:"size=48"`
	_                uint16 `smb2:"name=LockCount"`
	LockSequence     uint32
	FileIDPersistent uint64
	FileIDVolatile   uint64
	Locks            []LockElement `smb2:"count=LockCount,max=65535,chain"`
}

// LockElement is MS-SMB2 2.2.26.1's SMB2_LOCK_ELEMENT.
//
// decision: any flag bits, offset and length decode, a combination the
// section does not list and a range past the last byte among them: the
// handler refuses those over the whole list before any range is touched (RFC
// 22 section 7).
type LockElement struct {
	Offset uint64
	Length uint64
	Flags  uint32
	_      uint32
}

// LockResponse is MS-SMB2 2.2.27's LOCK response: its size and Reserved.
type LockResponse struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}
