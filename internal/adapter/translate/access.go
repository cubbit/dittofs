package translate

import "github.com/cubbit/dittofs/pkg/vfs"

// The ACCESS bits, which NFSv3's ACCESS3 and NFSv4's ACCESS4 share (RFC 1813
// section 3.3.4, RFC 8881 section 18.1).
const (
	AccessRead    uint32 = 0x01
	AccessLookup  uint32 = 0x02
	AccessModify  uint32 = 0x04
	AccessExtend  uint32 = 0x08
	AccessDelete  uint32 = 0x10
	AccessExecute uint32 = 0x20
)

// accessRow is one ACCESS bit and the rights it needs: all of them, or any one
// where anyOf.
type accessRow struct {
	bit    uint32
	rights vfs.Access
	anyOf  bool
}

// decision: each ACCESS bit is granted from the rights its object's type
// gives it meaning by. On a directory every bit needs all the rights it
// names, since a client reads MODIFY, EXTEND and DELETE together as the
// directory's write permission, so a right granting one half never shows as
// the bit; MODIFY needs add a file as well as delete a child, and EXECUTE is
// never granted. On any other object EXTEND needs write data or append data,
// since either lets a write grow the file and a Linux client refuses a write
// unless MODIFY and EXTEND both come back; LOOKUP and DELETE are never
// granted. ACCESS is advice: the service still judges each operation when it
// runs. Revisit a row if a client is shown to refuse an operation the service
// would allow, or to attempt one it refuses, for want of a bit.
var (
	fileAccess = []accessRow{
		{AccessRead, vfs.ReadData, false},
		{AccessModify, vfs.WriteData, false},
		{AccessExtend, vfs.WriteData | vfs.AppendData, true},
		{AccessExecute, vfs.Execute, false},
	}
	dirAccess = []accessRow{
		{AccessRead, vfs.ListDirectory, false},
		{AccessLookup, vfs.Execute, false}, // traverse
		{AccessModify, vfs.AddFile | vfs.DeleteChild, false},
		{AccessExtend, vfs.AddFile | vfs.AddSubdirectory, false},
		{AccessDelete, vfs.DeleteChild, false},
	}
)

func accessRows(dir bool) []accessRow {
	if dir {
		return dirAccess
	}
	return fileAccess
}

// AccessRights is the rights to ask of the service for the ACCESS bits asked,
// on a directory when dir: every right any asked bit names. A bit with no
// meaning for the type asks nothing.
func AccessRights(asked uint32, dir bool) vfs.Access {
	var want vfs.Access
	for _, r := range accessRows(dir) {
		if asked&r.bit != 0 {
			want |= r.rights
		}
	}
	return want
}

// AccessBits is the bits among asked that granted grants, on a directory when
// dir: a bit whose rights granted holds, all of them or, where the bit takes
// any, one.
func AccessBits(asked uint32, granted vfs.Access, dir bool) uint32 {
	var bits uint32
	for _, r := range accessRows(dir) {
		has := granted & r.rights
		if asked&r.bit != 0 && (has == r.rights || r.anyOf && has != 0) {
			bits |= r.bit
		}
	}
	return bits
}
