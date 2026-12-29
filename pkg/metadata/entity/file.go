package entity

import (
	"errors"
	"io/fs"
	"time"
)

// File is every object a name can resolve to: regular file, directory,
// symlink, device, FIFO, socket, and a named stream. It carries no name, no
// path and no list of the entries naming it: entries name it.
type File struct {
	ID    FileID
	Share ShareID
	Type  FileType

	// Mode agrees with the ACL when one is stored.
	Owner, Group Principal
	Mode         uint32 // permission bits only, setuid, setgid and sticky included; the type is Type
	Flags        FileFlags

	// Birth is set once at create; Change advances on every change; Modify
	// only on a content change.
	Birth, Access, Modify, Change time.Time

	// Version rises on every change, metadata or content. It is drawn from
	// the journal's version counter, so it is a journal version; the NFSv4
	// change attribute and SMB change detection report its counter half.
	Version JournalVersion

	// Size, Charged, Applied, RemovedThrough, RemovedFrom, MaxSpan and
	// MaxOverwrite are the write path's: only an existence commit and a
	// removal set them. A symlink holds no content, so none of them touches
	// it: its Size is its target's length in bytes and it charges nothing.
	Size    int64
	Charged int64 // logical bytes charged to Owner, Group and Project, holes excluded
	Applied JournalVersion
	// RemovedThrough is the version of the newest truncate-down, deallocate
	// below the old size or clone into this file, and RemovedFrom the lowest
	// offset any of them removed from: a truncate's new size, or a deallocate's
	// or clone destination's start. RemovedThrough zero means no such removal,
	// and RemovedFrom then means nothing. Set by the removal's phase 1;
	// Existence.Versions reports RemovedThrough over offsets at and past
	// RemovedFrom.
	//
	// ponytail: Existence.Versions reads these bounds, but the engine reconcile
	// that consumes it is unbuilt; wire the sweep when the reconcile runs.
	RemovedThrough JournalVersion
	RemovedFrom    int64
	// MaxSpan is the length of the longest hole the file has ever had, and
	// MaxOverwrite that of its longest overwrite record. Neither is ever
	// lowered, so every record of the kind over an offset, live or in
	// history, starts within its bound below it.
	MaxSpan      int64
	MaxOverwrite int64

	// Nlink is the number of entries naming the file. A share's root and a
	// named stream have none.
	Nlink uint32

	// Subdirs is, for a directory, the number of its entries that name a
	// directory, without the changes still in unfolded time deltas. It is
	// signed so a fold always stores what the deltas sum to: a value below
	// zero is a breach the recount repairs, never clamped in the record.
	Subdirs int64

	Parent FileID // Directory only: the directory holding its one entry; a root's is itself

	Shard   uint64 // zero: the whole share is one shard
	Project uint64 // the tree quota it is charged to, inherited at create; zero: none
	Number  uint64 // the numeric file id within the share: set at create, never reused, never zero

	// CreateVerifier is the verifier of the exclusive create that made the
	// file; nil otherwise, and cleared by the first SetAttrs.
	CreateVerifier []byte

	Target   []byte   // Symlink only: the target as given, never resolved here
	Device   DeviceID // BlockDevice and CharDevice only
	StreamOf FileID   // Stream only: the file it belongs to
}

type DeviceID struct{ Major, Minor uint32 }

type FileType uint8

const (
	Regular FileType = iota + 1
	Directory
	Symlink
	BlockDevice
	CharDevice
	FIFO
	Socket
	Stream // a named stream; never has an entry
)

var fileTypes = []string{
	Regular: "regular", Directory: "directory", Symlink: "symlink", BlockDevice: "block-device",
	CharDevice: "char-device", FIFO: "fifo", Socket: "socket", Stream: "stream",
}

func (t FileType) String() string                { return enumString(fileTypes, t) }
func (t FileType) MarshalText() ([]byte, error)  { return enumMarshal(fileTypes, t) }
func (t *FileType) UnmarshalText(b []byte) error { return enumUnmarshal(fileTypes, t, b) }

// mode is the type's io/fs mode bits. A stream reads as a regular file.
func (t FileType) mode() fs.FileMode {
	switch t {
	case Directory:
		return fs.ModeDir
	case Symlink:
		return fs.ModeSymlink
	case BlockDevice:
		return fs.ModeDevice
	case CharDevice:
		return fs.ModeDevice | fs.ModeCharDevice
	case FIFO:
		return fs.ModeNamedPipe
	case Socket:
		return fs.ModeSocket
	}
	return 0
}

// FileFlags are the generic flags both protocols set: SMB's DOS attributes
// and the immutable and append-only flags. Their bits are stored, so a new flag
// goes after the last. FlagSparse is a marker alone: any file may have holes.
type FileFlags uint32

const (
	FlagHidden FileFlags = 1 << iota
	FlagSystem
	FlagArchive
	FlagReadOnly
	FlagImmutable
	FlagAppendOnly
	FlagSparse
)

// Markers are the flags a create stores, and that an open replacing a file's
// content may replace with it: SMB's DOS attributes.
const Markers = FlagHidden | FlagSystem | FlagArchive | FlagReadOnly

// Permission bits beyond rwx; ModeRWX is the nine rwx bits alone.
const (
	ModeSetuid uint32 = 0o4000
	ModeSetgid uint32 = 0o2000
	ModeSticky uint32 = 0o1000
	ModePerm   uint32 = 0o7777
	ModeRWX    uint32 = 0o777
)

// DefaultRootMode is a new share's root's mode when its create names none:
// readable by all, writable by its owner alone, and so by nobody while it
// has none.
const DefaultRootMode uint32 = 0o755

func (f File) IsDir() bool              { return f.Type == Directory }
func (f File) IsRegular() bool          { return f.Type == Regular }
func (f File) IsSymlink() bool          { return f.Type == Symlink }
func (f File) IsStream() bool           { return f.Type == Stream }
func (f File) IsSpecial() bool          { return f.Type >= BlockDevice && f.Type <= Socket }
func (f File) IsRoot() bool             { return f.Type == Directory && f.Parent == f.ID }
func (f File) HasContent() bool         { return f.Type == Regular || f.Type == Stream }
func (f File) HasFlag(x FileFlags) bool { return f.Flags&x == x }
func (f File) IsHidden() bool           { return f.HasFlag(FlagHidden) }
func (f File) IsReadOnly() bool         { return f.HasFlag(FlagReadOnly) }
func (f File) IsImmutable() bool        { return f.HasFlag(FlagImmutable) }
func (f File) IsAppendOnly() bool       { return f.HasFlag(FlagAppendOnly) }

// FSMode is the type bits plus Mode, for io/fs and logs.
func (f File) FSMode() fs.FileMode {
	m := f.Type.mode() | fs.FileMode(f.Mode&0o777)
	if f.Mode&ModeSetuid != 0 {
		m |= fs.ModeSetuid
	}
	if f.Mode&ModeSetgid != 0 {
		m |= fs.ModeSetgid
	}
	if f.Mode&ModeSticky != 0 {
		m |= fs.ModeSticky
	}
	return m
}

// ErrInvalidFile is a File whose fields disagree with its type.
var ErrInvalidFile = errors.New("entity: invalid file")

// Validate checks that the File has an identity and a known type, that Mode
// holds permission bits only, and that each type-specific field is set for
// its type and empty otherwise.
func (f File) Validate() error {
	switch {
	case f.ID.IsZero(), f.Share.IsZero(), f.Type.String() == "", f.Number == 0:
		return ErrInvalidFile
	case f.Mode&^ModePerm != 0:
		return ErrInvalidFile
	case (f.Type == Symlink) != (len(f.Target) > 0):
		return ErrInvalidFile
	case f.Device != (DeviceID{}) && f.Type != BlockDevice && f.Type != CharDevice:
		return ErrInvalidFile
	case (f.Type == Stream) != !f.StreamOf.IsZero():
		return ErrInvalidFile
	case (f.Type == Directory) != !f.Parent.IsZero():
		return ErrInvalidFile
	}
	return nil
}

// AttrMask names the fields an Attrs changes.
type AttrMask uint16

const (
	AttrOwner AttrMask = 1 << iota
	AttrGroup
	AttrMode
	AttrFlags
	AttrBirth
	AttrAccess
	AttrModify
	AttrSize
	// AttrAccessNow and AttrModifyNow are set beside AttrAccess and
	// AttrModify by a change to the server's time: Apply sets the time from
	// the store's clock, not from the value Attrs carries.
	AttrAccessNow
	AttrModifyNow
)

// LinkCount is what an adapter reports as a directory's link count: 2 plus
// its subdirectories, never below 2 while a recount repairs a negative
// Subdirs. A file's is its Nlink.
func (f File) LinkCount() uint64 {
	if !f.IsDir() {
		return uint64(f.Nlink)
	}
	return 2 + uint64(max(0, f.Subdirs))
}

// Attrs is a SetAttrs: the fields it names in Mask change, the rest are
// untouched. The builders set the mask, so a caller cannot change a field
// and forget to say so. FlagMask, when set, makes Flags apply only to the
// flags it names, the stored ones keeping the rest: an empty mask changes
// none, and nil replaces them all.
type Attrs struct {
	Mask                  AttrMask
	Owner, Group          Principal
	Mode                  uint32
	Flags                 FileFlags
	FlagMask              *FileFlags
	Birth, Access, Modify time.Time
	Size                  int64
}

func (a Attrs) WithOwner(p Principal) Attrs  { a.Owner, a.Mask = p, a.Mask|AttrOwner; return a }
func (a Attrs) WithGroup(p Principal) Attrs  { a.Group, a.Mask = p, a.Mask|AttrGroup; return a }
func (a Attrs) WithMode(m uint32) Attrs      { a.Mode, a.Mask = m, a.Mask|AttrMode; return a }
func (a Attrs) WithBirth(t time.Time) Attrs  { a.Birth, a.Mask = t, a.Mask|AttrBirth; return a }
func (a Attrs) WithAccess(t time.Time) Attrs { a.Access, a.Mask = t, a.Mask|AttrAccess; return a }
func (a Attrs) WithModify(t time.Time) Attrs { a.Modify, a.Mask = t, a.Mask|AttrModify; return a }
func (a Attrs) WithSize(n int64) Attrs       { a.Size, a.Mask = n, a.Mask|AttrSize; return a }

// WithFlags replaces every flag with f, and WithFlagsIn changes only the flags
// mask names, to what f holds of them.
func (a Attrs) WithFlags(f FileFlags) Attrs {
	a.Flags, a.FlagMask, a.Mask = f, nil, a.Mask|AttrFlags
	return a
}

func (a Attrs) WithFlagsIn(f, mask FileFlags) Attrs {
	a = a.WithFlags(f)
	a.FlagMask = &mask
	return a
}

// WithAccessNow and WithModifyNow set the time to the server's, which Apply
// draws from the store's clock.
func (a Attrs) WithAccessNow() Attrs { a.Mask |= AttrAccess | AttrAccessNow; return a }
func (a Attrs) WithModifyNow() Attrs { a.Mask |= AttrModify | AttrModifyNow; return a }

// Changes reports whether a changes every field in m.
func (a Attrs) Changes(m AttrMask) bool { return a.Mask&m == m }

// FlagsOver is what a leaves of a file's stored flags: a rule on a change of
// flags judges this, not Flags, which a mask may leave out.
func (a Attrs) FlagsOver(stored FileFlags) FileFlags {
	switch {
	case !a.Changes(AttrFlags):
		return stored
	case a.FlagMask != nil:
		return stored&^*a.FlagMask | a.Flags&*a.FlagMask
	}
	return a.Flags
}

// Names reports whether a names flag x: in its mask, set or clear, or, with
// no mask, set.
//
// decision: a change of every flag that leaves x clear does not name it, since
// a caller that knows nothing of x sends the same. Overturned by a caller that
// must be told a file cannot hold x when it clears x with no mask.
func (a Attrs) Names(x FileFlags) bool {
	named := a.Flags
	if a.FlagMask != nil {
		named = *a.FlagMask
	}
	return a.Changes(AttrFlags) && named&x != 0
}

// OnlyServerTimes reports whether a changes nothing but the access or modify
// time, each to the server's: a touch, which write data suffices for where a
// time the client gives asks write attributes (RFC 7 section 7.7).
func (a Attrs) OnlyServerTimes() bool {
	const now = AttrAccess | AttrAccessNow | AttrModify | AttrModifyNow
	return a.Mask != 0 && a.Mask&^now == 0 &&
		a.Changes(AttrAccess) == a.Changes(AttrAccessNow) && a.Changes(AttrModify) == a.Changes(AttrModifyNow)
}

// Apply is the File a SetAttrs of a would produce, before the store stamps
// Change and Version, now being the store's time. A time a names is stored as
// given; one set to the server's is ServerTime(now, its current value). A
// change of the owner or group of anything but a directory clears setuid, and
// setgid where group execute is set, whoever makes it: a program given away
// keeps no privilege. Every SetAttrs clears the exclusive-create verifier.
func (f File) Apply(a Attrs, now time.Time) File {
	if a.Changes(AttrMode) {
		f.Mode = a.Mode & ModePerm
	}
	if (a.Changes(AttrOwner) && a.Owner != f.Owner) || (a.Changes(AttrGroup) && a.Group != f.Group) {
		if !f.IsDir() {
			f.Mode = clearSetID(f.Mode)
		}
	}
	if a.Changes(AttrOwner) {
		f.Owner = a.Owner
	}
	if a.Changes(AttrGroup) {
		f.Group = a.Group
	}
	f.Flags = a.FlagsOver(f.Flags)
	if a.Changes(AttrBirth) {
		f.Birth = a.Birth
	}
	switch {
	case a.Changes(AttrAccessNow):
		f.Access = ServerTime(now, f.Access)
	case a.Changes(AttrAccess):
		f.Access = a.Access
	}
	switch {
	case a.Changes(AttrModifyNow):
		f.Modify = ServerTime(now, f.Modify)
	case a.Changes(AttrModify):
		f.Modify = a.Modify
	}
	if a.Changes(AttrSize) {
		f.Size = a.Size
	}
	f.CreateVerifier = nil
	return f
}

// ServerTime is a time the server chooses for a field holding prev: now, or
// one microsecond past prev where now is not later, so a clock behind the one
// that wrote prev never moves the field backward (RFC 7 section 9.4).
func ServerTime(now, prev time.Time) time.Time {
	if next := prev.Add(time.Microsecond); !now.After(next) {
		return next
	}
	return now
}

// clearSetID clears setuid, and setgid when group execute is set: without
// group execute the setgid bit marks mandatory locking, and stays.
func clearSetID(mode uint32) uint32 {
	mode &^= ModeSetuid
	if mode&0o010 != 0 {
		mode &^= ModeSetgid
	}
	return mode
}

// ClearSetID is the mode an unprivileged caller's write leaves on a regular
// file; other types keep their bits.
func (f File) ClearSetID() uint32 {
	if f.Type != Regular {
		return f.Mode
	}
	return clearSetID(f.Mode)
}

// Entry is one name in one directory. A file with two hard links has two
// entries and one File.
type Entry struct {
	Parent FileID
	Name   []byte // the bytes as given; the key may be folded
	Child  FileID
	Type   FileType // the child's type, written with the entry
	Number uint64   // the child's Number, written with the entry, so a listing reads no File for it
}

// IsDir reports whether the entry names a directory, from the type copied
// into it. Entry does not implement io/fs.DirEntry: its Name and Type fields
// would collide with that interface's methods.
func (e Entry) IsDir() bool { return e.Type == Directory }

// Xattr is one small named value on a file, its own record: a share setting
// bounds its size and how many a file may have, and larger data is a named
// stream.
type Xattr struct {
	File  FileID
	Name  []byte
	Value []byte
}

// XattrSize is an xattr as a listing without values shows it.
type XattrSize struct {
	Name []byte
	Size int // the length of its value
}

// ErrXattrTooBig is an xattr value past the bound for one: its own sentinel,
// as ErrNameTooLong is, so the service answers it apart from every other
// invalid argument (RFC 17 §4.3).
var ErrXattrTooBig = errors.New("entity: xattr value too large")
