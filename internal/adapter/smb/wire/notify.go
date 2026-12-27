package wire

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/resources"
)

// ErrNotifyBuffer is a CHANGE_NOTIFY reply whose entries pass the bytes it may
// take.
var ErrNotifyBuffer = errors.New("smb: notification entries past the reply's buffer")

// ChangeNotifyRequest is MS-SMB2 2.2.35's CHANGE_NOTIFY request.
type ChangeNotifyRequest struct {
	_                  uint16 `smb2:"size=32"`
	Flags              uint16
	OutputBufferLength uint32
	FileIDPersistent   uint64
	FileIDVolatile     uint64
	CompletionFilter   uint32
	_                  uint32
}

// ChangeNotifyResponse is MS-SMB2 2.2.36's CHANGE_NOTIFY response. Its
// entries' maximum is MaxTransactSize (RFC 22 section 3.3), past which no
// request may ask; EncodeWithin holds them to what one did ask.
type ChangeNotifyResponse struct {
	_       uint16                  `smb2:"size=9,empty"`
	_       uint16                  `smb2:"name=OutputBufferOffset"`
	_       uint32                  `smb2:"name=OutputBufferLength"`
	Entries []FileNotifyInformation `smb2:"offset=OutputBufferOffset,len=OutputBufferLength,max=8388608,align=4,chain=NextEntryOffset,pad"`
}

// notifyFixed is the length of a CHANGE_NOTIFY response's fixed part:
// StructureSize, OutputBufferOffset and OutputBufferLength.
const notifyFixed = 2 + 2 + 4

// FileNotifyInformation is MS-FSCC 2.7.1's FILE_NOTIFY_INFORMATION: one
// change, by the name of what changed relative to the directory watched. Each
// entry begins at a multiple of 4 and its name is padded to one, the last
// entry's too. A name's maximum is the longest a Windows path's 16-bit byte
// count holds.
type FileNotifyInformation struct {
	_        uint32 `smb2:"name=NextEntryOffset"`
	Action   uint32
	_        uint32 `smb2:"name=FileNameLength"`
	FileName string `smb2:"len=FileNameLength,max=65534,utf16"`
}

// EncodeWithin is EncodeWire with the entries, their padding counted, held to
// limit bytes, the request's OutputBufferLength or less. It refuses entries
// past it with ErrNotifyBuffer, out left as it was: they are sent all or none
// (RFC 22 section 8). Entries past their own maxima pass any limit and are
// refused the same.
func (x *ChangeNotifyResponse) EncodeWithin(limit int, v uint32, out *resources.Buf) error {
	start := len(out.B)
	err := x.EncodeWire(v, out)
	if errors.Is(err, errMax) || err == nil && len(out.B)-start-notifyFixed > limit {
		out.B = out.B[:start]
		return ErrNotifyBuffer
	}
	return err
}
