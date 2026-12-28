package wire

import "unicode/utf16"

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
// request may ask; NotifySize tells what is past what one did ask.
type ChangeNotifyResponse struct {
	_       uint16                  `smb2:"size=9,empty"`
	_       uint16                  `smb2:"name=OutputBufferOffset"`
	_       uint32                  `smb2:"name=OutputBufferLength"`
	Entries []FileNotifyInformation `smb2:"offset=OutputBufferOffset,len=OutputBufferLength,max=8388608,align=4,chain=NextEntryOffset,pad"`
}

// NotifyFixed is the length of a CHANGE_NOTIFY response's fixed part:
// StructureSize, OutputBufferOffset and OutputBufferLength.
const NotifyFixed = 2 + 2 + 4

const (
	notifyNameAt = 4 + 4 + 4 // where an entry's name begins, after its three fields
	notifyAlign  = 4         // what each entry begins at a multiple of
	utf16Unit    = 2
)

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

// Size is the bytes x takes in a response, but for what pads it to a multiple of 4.
func (x *FileNotifyInformation) Size() int {
	n := notifyNameAt
	for _, r := range x.FileName {
		n += utf16Unit * utf16.RuneLen(r)
	}
	return n
}

// NotifySize is the length of a response's Buffer that holds entries, a name that can't
// be written counted as if it could: each entry's Size and its padding, the last one's
// too.
func NotifySize(entries []FileNotifyInformation) (n int) {
	for i := range entries {
		n += (entries[i].Size() + notifyAlign - 1) &^ (notifyAlign - 1)
	}
	return n
}
