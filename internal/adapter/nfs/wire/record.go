package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// MaxFragments is the most fragments one record comes in: one mark per XDR
// unit a record of MaxRecord holds, plus a last fragment that may be empty
// (RFC 21 section 2.3).
//
// decision: RFC 5531 section 11 lets a record arrive in fragments of any
// length, 0 bytes up, so a record split into 1-byte fragments is legal and this
// ceiling refuses it: the cap is this server's own, one mark per XDR unit of
// the record cap plus an empty last one, and a record past it closes the
// connection, as one past the cap does. A record at the cap takes no more than
// that when fragments are a unit or longer, which every common client sends.
// Raise it, or count marks without a ceiling, if a client is seen splitting
// finer than a unit.
const MaxFragments = MaxRecord/XDRUnit + 1

// MaxRecord is the most a record may be: the transfer class's capacity, 1 MiB
// and its 4 KiB of header room, its fragments together (RFC 21 section 2.3).
const MaxRecord = 1<<20 + 4<<10

// RecordMarkLen is the record mark's size, and LastFragment its last-fragment
// bit (RFC 5531 section 11).
const (
	RecordMarkLen = 4
	LastFragment  = 1 << 31
)

var (
	errShortMark = errors.New("a mark shorter than its four bytes")
	errPastCap   = errors.New("a fragment past the cap")
)

// Fragment reads a record mark: the length of the fragment's body and whether
// it ends the record. A mark shorter than four bytes is refused, and so is a
// length past MaxRecord, past which the connection closes (RFC 20 section 5.2).
func Fragment(mark []byte) (n int, last bool, err error) {
	if len(mark) < RecordMarkLen {
		return 0, false, fmt.Errorf("nfs/wire: %w: %d bytes", errShortMark, len(mark))
	}
	m := binary.BigEndian.Uint32(mark)
	n, last = int(m&^LastFragment), m&LastFragment != 0
	if n > MaxRecord {
		return 0, false, fmt.Errorf("nfs/wire: %w: %d bytes, past %d", errPastCap, n, MaxRecord)
	}
	return n, last, nil
}

// AppendRecordMark appends a record mark for a body of n bytes, its
// last-fragment bit set, and returns the record. A body past MaxRecord is a
// program bug, greater than the bit can state: the mark panics, naming the
// cap, rather than write one the reader would refuse or truncate.
func AppendRecordMark(dst []byte, n int) []byte {
	if n < 0 || n > MaxRecord {
		panic(fmt.Sprintf("nfs/wire: a record mark of %d bytes, past %d", n, MaxRecord))
	}
	return binary.BigEndian.AppendUint32(dst, LastFragment|uint32(n))
}
