package srvsvc

import (
	"math"

	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The levels of share information served (MS-SRVS 2.2.4.22 to 2.2.4.29).
const (
	levelName      = 0
	levelRemark    = 1
	levelPath      = 2
	levelFlags     = 501
	levelFlagsOnly = 1005
)

// The values of share information's fields.
const (
	typeDisk      = 0              // STYPE_DISKTREE (MS-SRVS 2.2.2.4)
	unlimitedUses = math.MaxUint32 // SHI_USES_UNLIMITED

	// flagAccessBasedEnum is SHI1005_FLAGS_ACCESS_BASED_DIRECTORY_ENUM
	// (MS-SRVS 2.2.4.29). Every share caches manually, whose value is 0, and
	// is in no DFS tree.
	flagAccessBasedEnum = 0x00000800
)

// writeFields writes sh's structure at level, whose strings writeStrings
// writes after it, or after the last structure of an array.
//
// decision: level 2's path is empty, since where a share's files lie on the
// server is nothing a client needs; its count of users is 0, as none is kept.
// Overturned if a client is found that needs either.
func writeFields(w *dcerpc.Writer, level uint32, sh vfs.ShareInfo) {
	if level == levelFlagsOnly {
		w.Uint32(shareFlags(sh))
		return
	}
	w.Pointer(true) // the name
	if level == levelName {
		return
	}
	w.Uint32(typeDisk)
	w.Pointer(true) // the remark
	switch level {
	case levelPath:
		w.Uint32(0) // the permissions, which only a share-level server has
		w.Uint32(unlimitedUses)
		w.Uint32(0)      // the current uses
		w.Pointer(true)  // the path
		w.Pointer(false) // the password, always null (MS-SRVS 2.2.4.26)
	case levelFlags:
		w.Uint32(shareFlags(sh))
	}
}

func writeStrings(w *dcerpc.Writer, level uint32, sh vfs.ShareInfo) {
	if level == levelFlagsOnly {
		return
	}
	w.String(sh.Name)
	if level == levelName {
		return
	}
	w.String(sh.Comment)
	if level == levelPath {
		w.String("")
	}
}

func shareFlags(sh vfs.ShareInfo) uint32 {
	if sh.SMB&vfs.SMBAccessBasedEnumeration != 0 {
		return flagAccessBasedEnum
	}
	return 0
}
