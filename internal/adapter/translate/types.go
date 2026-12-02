package translate

import (
	"encoding/binary"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// fileTypes is each type as ftype3 numbers it, which NFSv4's nfs_ftype4 shares
// for these seven (RFC 1813 section 2.6, RFC 8881 section 3.3.11). A named
// stream reads as a regular file, as io/fs reads it; an NFS client never
// reaches one.
var fileTypes = [...]uint32{
	vfs.TypeRegular:     1, // NF3REG
	vfs.TypeDirectory:   2, // NF3DIR
	vfs.TypeBlockDevice: 3, // NF3BLK
	vfs.TypeCharDevice:  4, // NF3CHR
	vfs.TypeSymlink:     5, // NF3LNK
	vfs.TypeSocket:      6, // NF3SOCK
	vfs.TypeFIFO:        7, // NF3FIFO
	vfs.TypeStream:      1,
}

// FileType is t as ftype3 and nfs_ftype4 number it; 0, no type, for a value
// no File holds.
func FileType(t vfs.FileType) uint32 {
	if int(t) >= len(fileTypes) {
		return 0
	}
	return fileTypes[t]
}

// Fold is a share's ID folded to 64 bits: the XOR of its two halves, each
// read big-endian. NFSv3's fsid and the cookie verifier of both NFS versions
// are this one value of the share.
//
// decision: two shares whose IDs fold to one value show one fsid, which a
// client comparing fsids across them would take for one filesystem; random
// IDs make that a 2^-64 chance per pair. Overturned when two shares a client
// compares are seen to fold to one value.
func Fold(id vfs.ShareID) uint64 {
	return binary.BigEndian.Uint64(id[:8]) ^ binary.BigEndian.Uint64(id[8:])
}

// Split is a share's ID as its two halves, each read big-endian: NFSv4's
// fsid, major then minor, which holds the ID whole, so no two shares report
// one.
//
// decision: a pseudo directory's File carries the zero ID, so the
// pseudo-filesystem's fsid is the one value {0, 0}, which no share's random
// ID takes. The ceiling: a share minted with the zero ID would report the
// pseudo-filesystem's fsid.
func Split(id vfs.ShareID) (major, minor uint64) {
	return binary.BigEndian.Uint64(id[:8]), binary.BigEndian.Uint64(id[8:])
}
