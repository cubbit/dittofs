package translate

import (
	"encoding/binary"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// VolumeSerial is the serial number of share's volume, wherever SMB reports
// one: the first bytes of its ID, which is random and never changes.
//
// decision: 32 bits, all FileFsVolumeInformation has room for, so two shares
// may have one serial, by chance one pair in 2^32. Overturned by a client that
// confuses two shares by it.
func VolumeSerial(share vfs.ShareID) uint32 {
	return binary.LittleEndian.Uint32(share[:])
}
