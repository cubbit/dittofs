package translate

import (
	"encoding/binary"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// How SMB reports a share's volume: a disk of 512-byte sectors that writes 4096
// bytes at a time, in allocation units of 4096.
//
// decision: the logical sector is 512 bytes, as Windows' own volumes and Samba
// report it, though RFC 22 §9.3 counts space in units of 4096. A logical sector of
// 4096 is a disk that takes no smaller write, on which Windows before 2012
// cannot keep a VHD, whose sectors are 512 bytes. Overturned if a client is
// found that takes 512 for the size to write by.
const (
	BytesPerSector = 512
	SectorsPerUnit = allocationUnit / BytesPerSector
	PhysicalSector = allocationUnit
	rootLinks      = 1 // the links of a share's root, which no entry names
)

// VolumeSpace is a share's size and free space as one caller sees them, each in
// allocation units. Caller is the free space the caller may take, and Free what
// the share has whoever asks.
type VolumeSpace struct {
	Total, Caller, Free uint64
}

// Space is the space of the share fs reports, to a caller whose usage and quota
// there are u and q. The caller's total is the lower of the share's and the
// quota's, and so, on its own, is what is free: a share can have less left than
// the caller's quota leaves them, and the other way round.
func Space(fs vfs.FilesystemInfo, u vfs.Usage, q vfs.Quota) VolumeSpace {
	total, free := Room(fs.Quota.Hard.Bytes, fs.Usage.Bytes)
	limit, left := Room(q.Hard.Bytes, u.Bytes)
	return VolumeSpace{
		Total:  min(total, limit) / allocationUnit,
		Caller: min(free, left) / allocationUnit,
		Free:   free / allocationUnit,
	}
}

// FileID128 is the 128-bit ID of file number on the share whose files' IDs have
// high as their high half (RFC 22 §9.1).
//
// decision: the ID goes out little-endian, its low half first, so its first
// eight bytes are the file's 64-bit ID, as NTFS has it. A client only compares
// it, so another order would do as well; it never changes once clients keep it.
func FileID128(high, number uint64) [16]byte {
	var id [16]byte
	binary.LittleEndian.PutUint64(id[:8], number)
	binary.LittleEndian.PutUint64(id[8:], high)
	return id
}

// Links is how many names f has beside the one a pending delete removes, and
// whether it is on its way out: marked for delete, or with no name left (MS-FSA
// 2.1.5.12.27). A share's root, which no entry names, has one.
func Links(f vfs.File, pending bool) (links uint32, deleted bool) {
	links = f.Nlink
	if f.Type == vfs.TypeDirectory && f.Parent == f.ID {
		links = rootLinks
	}
	if pending && links > 0 {
		links--
	}
	return links, pending || links == 0
}

// VolumeSerial is the serial number of share's volume, wherever SMB reports
// one: the first bytes of its ID, which is random and never changes.
//
// decision: 32 bits, all FileFsVolumeInformation has room for, so two shares
// may have one serial, by chance one pair in 2^32. Overturned by a client that
// confuses two shares by it.
func VolumeSerial(share vfs.ShareID) uint32 {
	return binary.LittleEndian.Uint32(share[:])
}
