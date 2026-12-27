package translate

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/vfs"
)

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

// The refusals of an SMB CREATE's fields, by the field, so each can be counted
// and answered by its own status.
var (
	ErrShareAccess    = errors.New("translate: a share access bit beside read, write and delete")
	ErrDisposition    = errors.New("translate: no such create disposition")
	ErrCreateOption   = errors.New("translate: a create option that does not exist, or that a directory does not take")
	ErrOptionUnserved = errors.New("translate: a create option this server does not serve")
	ErrNoAccess       = errors.New("translate: a create that asks no access")
	ErrImpersonation  = errors.New("translate: no such impersonation level")
)

// genericRights is Windows' file generic mapping: the rights each generic bit
// stands for, on a file and a directory alike (RFC 22 §6.1, MS-SMB2
// 2.2.13.1). The bits are those of genericBits.
var genericRights = [...]struct {
	bit    uint32
	rights vfs.Access
}{
	{0x80000000, vfs.ReadData | vfs.ReadNamedAttrs | vfs.ReadAttributes | vfs.ReadACL | vfs.Synchronize},                     // GENERIC_READ
	{0x40000000, vfs.WriteData | vfs.AppendData | vfs.WriteNamedAttrs | vfs.WriteAttributes | vfs.ReadACL | vfs.Synchronize}, // GENERIC_WRITE
	{0x20000000, vfs.Execute | vfs.ReadAttributes | vfs.ReadACL | vfs.Synchronize},                                           // GENERIC_EXECUTE
	{0x10000000, vfs.EntryRights}, // GENERIC_ALL
}

// fileRights is the rights a Windows access mask asks of the service, each
// generic bit replaced by the rights it stands for. Every other bit is the
// service's own and stays: MAXIMUM_ALLOWED is vfs.MaximumAllowed, which it
// resolves, ACCESS_SYSTEM_SECURITY it grants an administrator alone, and one
// that names no right it refuses.
func fileRights(mask uint32) vfs.Access {
	rights := vfs.Access(mask &^ genericBits)
	for _, g := range genericRights {
		if mask&g.bit != 0 {
			rights |= g.rights
		}
	}
	return rights
}

// shareAccess is each ShareAccess bit and the access it lets other opens have
// (MS-SMB2 2.2.13).
var shareAccess = [...]struct {
	bit    uint32
	access vfs.Access
}{
	{0x1, vfs.ReadData},  // FILE_SHARE_READ
	{0x2, vfs.WriteData}, // FILE_SHARE_WRITE
	{0x4, vfs.Delete},    // FILE_SHARE_DELETE
}

// DenyMode is the access an open sharing share refuses other opens: read,
// write and delete, less what share allows (RFC 22 §16.4). ErrShareAccess for
// any other bit.
func DenyMode(share uint32) (vfs.Access, error) {
	var deny vfs.Access
	for _, s := range shareAccess {
		if share&s.bit == 0 {
			deny |= s.access
		}
		share &^= s.bit
	}
	if share != 0 {
		return 0, ErrShareAccess
	}
	return deny, nil
}

// dispositions is each CreateDisposition by its number (MS-SMB2 2.2.13).
var dispositions = [...]vfs.Disposition{
	0: vfs.Supersede,         // FILE_SUPERSEDE
	1: vfs.OpenExisting,      // FILE_OPEN
	2: vfs.CreateNew,         // FILE_CREATE
	3: vfs.OpenOrCreate,      // FILE_OPEN_IF
	4: vfs.Overwrite,         // FILE_OVERWRITE
	5: vfs.OverwriteOrCreate, // FILE_OVERWRITE_IF
}

// Disposition is d, a CreateDisposition, in the service's terms, and
// ErrDisposition for a number that is none.
func Disposition(d uint32) (vfs.Disposition, error) {
	if uint64(d) >= uint64(len(dispositions)) {
		return 0, ErrDisposition
	}
	return dispositions[d], nil
}

// CreateAction is the CreateAction of an open under d, which made the file
// when created (MS-SMB2 2.2.14).
func CreateAction(created bool, d vfs.Disposition) uint32 {
	const superseded, opened, made, overwritten = 0, 1, 2, 3
	switch {
	case created:
		return made
	case d == vfs.Supersede:
		return superseded
	case d == vfs.Overwrite || d == vfs.OverwriteOrCreate:
		return overwritten
	default:
		return opened
	}
}

// The CreateOptions bits (MS-SMB2 2.2.13).
const (
	optDirectory       uint32 = 0x00000001 // FILE_DIRECTORY_FILE
	optWriteThrough    uint32 = 0x00000002 // FILE_WRITE_THROUGH
	optNoBuffering     uint32 = 0x00000008 // FILE_NO_INTERMEDIATE_BUFFERING
	optSyncAlert       uint32 = 0x00000010 // FILE_SYNCHRONOUS_IO_ALERT
	optSyncNonalert    uint32 = 0x00000020 // FILE_SYNCHRONOUS_IO_NONALERT
	optNonDirectory    uint32 = 0x00000040 // FILE_NON_DIRECTORY_FILE
	optTreeConnection  uint32 = 0x00000080 // FILE_CREATE_TREE_CONNECTION, which MS-SMB2 leaves undefined
	optIfOplocked      uint32 = 0x00000100 // FILE_COMPLETE_IF_OPLOCKED
	optNoEAKnowledge   uint32 = 0x00000200 // FILE_NO_EA_KNOWLEDGE
	optRemoteInstance  uint32 = 0x00000400 // FILE_OPEN_REMOTE_INSTANCE
	optDeleteOnClose   uint32 = 0x00001000 // FILE_DELETE_ON_CLOSE
	optByFileID        uint32 = 0x00002000 // FILE_OPEN_BY_FILE_ID
	optBackupIntent    uint32 = 0x00004000 // FILE_OPEN_FOR_BACKUP_INTENT
	optNoCompression   uint32 = 0x00008000 // FILE_NO_COMPRESSION
	optRequireOplock   uint32 = 0x00010000 // FILE_OPEN_REQUIRING_OPLOCK
	optReserveOpfilter uint32 = 0x00100000 // FILE_RESERVE_OPFILTER
	optReparsePoint    uint32 = 0x00200000 // FILE_OPEN_REPARSE_POINT
	optFreeSpaceQuery  uint32 = 0x00800000 // FILE_OPEN_FOR_FREE_SPACE_QUERY

	// optMapped is what CreateOptions maps.
	optMapped = optDirectory | optNonDirectory | optDeleteOnClose | optBackupIntent | optReparsePoint | optNoBuffering
	// optCallers is what no field of an OpenRequest states, so the caller
	// reads it from the options itself.
	optCallers = optWriteThrough | optNoEAKnowledge
	// optUnserved is what is refused as not supported: nothing finds a file
	// by a number (RFC 7 §6.5), and the other two have no meaning here.
	optUnserved = optTreeConnection | optByFileID | optReserveOpfilter
	// optDirectoryHints is what is accepted and changes nothing, beside
	// FILE_DIRECTORY_FILE too.
	optDirectoryHints = optSyncAlert | optSyncNonalert | optIfOplocked | optRemoteInstance | optNoCompression | optRequireOplock | optFreeSpaceQuery
	// optBesideDirectory is FILE_DIRECTORY_FILE and what may stand beside it,
	// MS-FSA 2.1.5.1's ValidDirectoryCreateOptions but for
	// FILE_OPEN_BY_FILE_ID, which is unserved.
	optBesideDirectory = optDirectory | optWriteThrough | optDeleteOnClose | optBackupIntent | optReparsePoint | optDirectoryHints
	// optHints is every option accepted that changes nothing.
	optHints = optDirectoryHints |
		0x00000004 | // FILE_SEQUENTIAL_ONLY
		0x00000800 | // FILE_RANDOM_ACCESS
		0x00020000 | // FILE_DISALLOW_EXCLUSIVE
		0x00040000 | // undefined
		0x00080000 | // undefined
		0x00400000 // FILE_OPEN_NO_RECALL
)

// CreateOptions sets on r what a CREATE's DesiredAccess, its disposition d and
// its CreateOptions ask: the rights, the type of the object a create makes and
// an open takes, delete on close, and backup intent. FILE_WRITE_THROUGH and
// FILE_NO_EA_KNOWLEDGE have no field on r, and the caller reads them.
//
// A refusal leaves r unchanged. In order: a bit no option has is
// ErrCreateOption; an option this server does not serve is ErrOptionUnserved,
// beside FILE_DIRECTORY_FILE too; that option beside another, or a
// disposition, no directory takes is ErrCreateOption, since an overwrite asked
// of a directory would truncate a file; delete on close of a file already there,
// under a type option the open cannot state, is ErrOptionUnserved; and a request
// that asks no right is ErrNoAccess.
//
// FILE_NO_INTERMEDIATE_BUFFERING clears the request's own FILE_APPEND_DATA
// (MS-SMB2 3.3.5.9), before the generic bits are mapped, so a GENERIC_WRITE
// beside it still asks append.
//
// decision: FILE_NON_DIRECTORY_FILE opens a regular file alone, but not
// beside FILE_OPEN_REPARSE_POINT, which asks for a symlink itself; that pair
// then opens a directory too. FILE_DIRECTORY_FILE types only what a create
// makes, so an open under it takes a file. Neither may ask delete on close with
// any disposition but FILE_CREATE, or the close would delete an object of the
// type not asked for; the cost is that such an open of the right type is refused
// too. Overturned when an open can state
// that it takes a directory alone, any type but a directory, or no symlink:
// each type option then sets its own field whatever stands beside it, a
// CREATE without FILE_OPEN_REPARSE_POINT refuses a symlink, and RegularOnly,
// which refuses a directory's named stream too, is no longer set.
func CreateOptions(desired uint32, d vfs.Disposition, options uint32, r *vfs.OpenRequest) error {
	directory, nonDirectory := options&optDirectory != 0, options&optNonDirectory != 0
	switch {
	case options&^(optMapped|optCallers|optUnserved|optHints) != 0:
		return ErrCreateOption
	case options&optUnserved != 0:
		return ErrOptionUnserved
	case directory && (options&^optBesideDirectory != 0 || d != vfs.CreateNew && d != vfs.OpenExisting && d != vfs.OpenOrCreate):
		return ErrCreateOption
	case options&optDeleteOnClose != 0 && d != vfs.CreateNew && (directory || nonDirectory && options&optReparsePoint != 0):
		return ErrOptionUnserved
	}
	if options&optNoBuffering != 0 {
		desired &^= uint32(vfs.AppendData)
	}
	if desired == 0 {
		return ErrNoAccess
	}
	r.Access, r.Disposition = fileRights(desired), d
	r.Create.Kind = vfs.CreateRegular
	if directory {
		r.Create.Kind = vfs.CreateDir
	}
	r.RegularOnly = nonDirectory && options&optReparsePoint == 0
	r.DeleteOnClose = options&optDeleteOnClose != 0
	r.Backup = options&optBackupIntent != 0
	return nil
}

// Impersonation judges a CREATE's ImpersonationLevel: one MS-SMB2 2.2.13
// defines, Anonymous to Delegate, is a hint and changes nothing, since a call
// acts as its session's caller; any other is ErrImpersonation.
func Impersonation(level uint32) error {
	const delegate = 3 // the last level
	if level > delegate {
		return ErrImpersonation
	}
	return nil
}
