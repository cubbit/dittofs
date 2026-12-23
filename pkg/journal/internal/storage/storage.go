package storage

// FS is one journal's directory. Names are of files directly inside it.
//
// Every call is one a crash-simulating implementation can record and discard:
// a Create, Rename or Remove made since the last SyncDir that returned nil is
// not durable, and a simulated crash undoes it.
type FS interface {
	// Create creates the file name, empty, and opens it for reading and
	// writing. It fails with an error matching fs.ErrExist if name exists.
	Create(name string) (File, error)

	// Open opens the existing file name for reading and writing. It fails
	// with an error matching fs.ErrNotExist if name does not exist. A file is
	// opened with sharing that permits it to be removed while open.
	Open(name string) (File, error)

	// Rename renames oldName to newName, replacing newName if it exists. The
	// rename is atomic, but a crash before SyncDir may undo it.
	Rename(oldName, newName string) error

	// Remove unlinks name.
	Remove(name string) error

	// List returns the names of the files in the directory, including those
	// the journal does not recognise.
	List() ([]string, error)

	// SyncDir makes every Create, Rename and Remove that returned before it
	// durable. A later success does not stand in for a SyncDir that failed.
	SyncDir() error
}

// File is one open file of a journal's directory.
//
// Every call is one a crash-simulating implementation can record and discard:
// a WriteAt, Allocate or Truncate made since the file's last Sync that
// returned nil is not durable, and a simulated crash discards it. A file
// allocated and never synced comes back short or unallocated.
type File interface {
	// ReadAt reads len(p) bytes at offset off, with the semantics of
	// io.ReaderAt.
	ReadAt(p []byte, off int64) (n int, err error)

	// ReadAtDirect reads as ReadAt does, but bypassing the page cache, so it
	// observes what reached the device.
	ReadAtDirect(p []byte, off int64) (n int, err error)

	// WriteAt writes len(p) bytes at offset off, with the semantics of
	// io.WriterAt.
	WriteAt(p []byte, off int64) (n int, err error)

	// Allocate allocates the n bytes at offset off, so a later WriteAt into
	// them needs no new space. Bytes no write has reached read as zeros.
	// Bytes a write already reached inside the range may read as before or
	// as zeros: a caller allocates a range before it writes to it. An empty
	// range does nothing. A range no file can hold fails.
	Allocate(off, n int64) error

	// Sync makes every WriteAt, Allocate and Truncate that returned before it
	// durable. It is a data-only sync, or a full sync where the platform
	// requires one. A later success does not stand in for a Sync that failed.
	Sync() error

	// Truncate sets the file's size to size.
	Truncate(size int64) error

	// Size returns the file's size in bytes.
	Size() (int64, error)

	// Close releases the file.
	Close() error

	// Name returns the name the file was created or opened under.
	Name() string
}

// DeviceSizer is an FS that reports the total bytes of the device holding
// its directory. An FS that cannot report it implements none, and the
// journal then leaves its maximum as the caller named it and skips the
// first-stock check.
type DeviceSizer interface {
	DeviceSize() (int64, error)
}

// ReadAheader is a File that takes a read-ahead hint: ReadAhead asks the
// platform to bring the n bytes at off into the page cache ahead of their
// use. It is advisory — it changes no byte, no size and no durability, and a
// platform may ignore it — so a File that does not implement it is read as
// taking the hint and doing nothing.
type ReadAheader interface {
	ReadAhead(off, n int64) error
}

// WritebackStarter is a File that takes a writeback hint: StartWriteback asks
// the platform to start writing the file's dirty pages to the device now,
// without waiting for them to land. It is advisory: it makes nothing durable,
// only Sync does, and a File that does not implement it is read as taking the
// hint and doing nothing. The call itself can block for as long as the
// device's queue is full.
type WritebackStarter interface {
	StartWriteback() error
}

// VectorWriter is a File that writes several buffers at one offset in one
// call, so a record's header and its caller's payload reach the file without
// first being copied into one buffer. WritevAt's bytes land where WriteAt of
// their concatenation would place them, with the same semantics: n is the
// bytes written, and an error is returned whenever n is short of their sum.
// A crash-simulating implementation records it as that one WriteAt. A File
// that does not implement it is written through WriteAt of the concatenation.
type VectorWriter interface {
	WritevAt(bufs [][]byte, off int64) (n int, err error)
}
