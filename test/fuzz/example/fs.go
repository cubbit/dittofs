// Package example is a toy component, a key-value log, and the fuzz target
// that drives it against a model. It shows how a component target uses
// test/fuzz, and that the harness finds a planted bug. See DESIGN.md §10.2.
package example

import (
	"errors"
	"os"
	"path/filepath"
)

// The fault points of FS, as Points lists them.
const (
	// PointWrite tears the next write: it writes half of its bytes and fails.
	PointWrite = "write"
	// PointFsync fails the next sync, which then makes nothing durable.
	PointFsync = "fsync"
)

// ErrInjected is the error of a call an armed fault fails.
var ErrInjected = errors.New("example: injected fault")

// Points is the fault points of FS.
func Points() []string {
	return []string{PointWrite, PointFsync}
}

// FS is a filesystem over real files in one directory, with fault points and a
// crash that drops what no sync covered. Create and Rename are atomic and
// durable: that is this toy filesystem's rule, not a real one's.
type FS struct {
	dir string

	// synced is, per file, how many leading bytes the last sync made durable.
	synced map[string]int64
	armed  map[string]bool
}

// NewFS returns a filesystem over dir, with no fault armed.
func NewFS(dir string) *FS {
	return &FS{
		dir:    dir,
		synced: map[string]int64{},
		armed:  map[string]bool{},
	}
}

// Arm makes the next call at point fail.
func (fs *FS) Arm(point string) {
	fs.armed[point] = true
}

// take reports whether a fault is armed at point, and disarms it.
func (fs *FS) take(point string) bool {
	armed := fs.armed[point]
	delete(fs.armed, point)

	return armed
}

// Crash drops every byte no sync covered, as a power loss would.
func (fs *FS) Crash() error {
	for name, size := range fs.synced {
		if err := os.Truncate(fs.path(name), size); err != nil {
			return err
		}
	}

	return nil
}

// ReadFile returns the file's bytes, none when it does not exist.
func (fs *FS) ReadFile(name string) ([]byte, error) {
	data, err := os.ReadFile(fs.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	return data, err
}

// Open opens a file for writing, creating it empty when it does not exist.
func (fs *FS) Open(name string) (*File, error) {
	return fs.open(name, os.O_RDWR|os.O_CREATE)
}

// Create opens a file emptied.
func (fs *FS) Create(name string) (*File, error) {
	f, err := fs.open(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err == nil {
		fs.synced[name] = 0
	}

	return f, err
}

func (fs *FS) open(name string, flag int) (*File, error) {
	f, err := os.OpenFile(fs.path(name), flag, 0o600)
	if err != nil {
		return nil, err
	}

	if _, ok := fs.synced[name]; !ok {
		fs.synced[name] = 0
	}

	return &File{
		fs:   fs,
		name: name,
		file: f,
	}, nil
}

// Rename replaces newName by oldName.
func (fs *FS) Rename(oldName, newName string) error {
	if err := os.Rename(fs.path(oldName), fs.path(newName)); err != nil {
		return err
	}

	fs.synced[newName] = fs.synced[oldName]
	delete(fs.synced, oldName)

	return nil
}

func (fs *FS) path(name string) string {
	return filepath.Join(fs.dir, name)
}

// File is an open file of FS.
type File struct {
	fs   *FS
	name string
	file *os.File
}

// WriteAt writes b at off. With PointWrite armed it writes the first half of b
// and fails.
func (f *File) WriteAt(b []byte, off int64) error {
	// Bytes from off on are no longer the ones the last sync covered.
	f.fs.synced[f.name] = min(f.fs.synced[f.name], off)

	if f.fs.take(PointWrite) {
		_, err := f.file.WriteAt(b[:len(b)/2], off)

		return errors.Join(ErrInjected, err)
	}

	_, err := f.file.WriteAt(b, off)

	return err
}

// Sync makes the whole file durable. With PointFsync armed it fails and makes
// nothing durable.
func (f *File) Sync() error {
	if f.fs.take(PointFsync) {
		return ErrInjected
	}

	if err := f.file.Sync(); err != nil {
		return err
	}

	info, err := f.file.Stat()
	if err != nil {
		return err
	}

	f.fs.synced[f.name] = info.Size()

	return nil
}

// Close closes the file. What no sync covered stays volatile.
func (f *File) Close() error {
	return f.file.Close()
}
