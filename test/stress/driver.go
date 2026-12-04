// Package stress runs seeded filesystem scenarios against a Driver and checks
// the tree they leave against a Model of what each answered call should have
// done.
//
// A Driver is addressed by slash-separated paths below its root, as io/fs
// spells them ("." is the root), and a file through the File it returned. The
// package imports the standard library only, which its own import test holds,
// so a mounted directory implements the contract with os and nothing else
// (Dir), and a run through a kernel mount needs nothing of the service it
// mounts. Changing the contract changes every driver.
package stress

import (
	"context"
)

// Driver is one client's view of a filesystem.
type Driver interface {
	// Mkdir makes a directory whose parent exists.
	Mkdir(ctx context.Context, path string) error
	// Create makes an empty file and opens it for reading and writing. It
	// fails with an error matching fs.ErrExist if path exists.
	Create(ctx context.Context, path string) (File, error)
	// Open opens a file for reading and writing. It fails with an error
	// matching fs.ErrNotExist if path does not exist.
	Open(ctx context.Context, path string) (File, error)
	// Rename moves from to to, replacing a file at to.
	Rename(ctx context.Context, from, to string) error
	// Remove removes a file, or an empty directory.
	Remove(ctx context.Context, path string) error
	// ReadDir lists a directory's entries, in any order.
	ReadDir(ctx context.Context, path string) ([]Entry, error)
	// Stat describes path. The root's Name is ".".
	Stat(ctx context.Context, path string) (Entry, error)
}

// File is an open file.
type File interface {
	// WriteAt writes all of p at off, or fails.
	WriteAt(ctx context.Context, p []byte, off int64) error
	// ReadAt reads len(p) bytes at off, as os.File.ReadAt does: it returns
	// n < len(p) only with a non-nil error, which is io.EOF when the file
	// ends before off+len(p). A read that fills p returns a nil error, even
	// when it ends exactly at the end of the file.
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
	// Truncate sets the file's size, dropping its tail or extending it with
	// zeros.
	Truncate(ctx context.Context, size int64) error
	// Sync makes the file's content and size durable.
	Sync(ctx context.Context) error
	// Close releases the file.
	Close(ctx context.Context) error
}

// Entry describes one name in a directory.
type Entry struct {
	Name string
	Dir  bool
	// Size is a file's length in bytes. A driver reports zero for a
	// directory.
	Size int64
}

// Restarter is a Driver whose server can be restarted under it.
type Restarter interface {
	Driver
	// Restart stops the server and starts it again over what it kept.
	// Afterwards the driver resolves every path again, so nothing it
	// learned before the restart answers for the server after it.
	Restart(ctx context.Context) error
}
