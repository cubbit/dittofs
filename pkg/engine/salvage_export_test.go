package engine

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal"
)

// ExportTag writes one salvage export of tag on j, identified by id and
// attached at floor, into dir, sealed by s, its filesystem calls made on the
// os and, when rec is not nil, kept by rec.
func ExportTag(ctx context.Context, s Salvage, rec *FSRecord, j Journal, id journal.JournalID, floor journal.Version, tag journal.ShareTag, dir string) error {
	var fsys salvageFS = osFS{}
	if rec != nil {
		rec.fsys = fsys
		fsys = rec
	}
	return salvager{seal: s, fsys: fsys}.export(ctx, j, id, floor, tag, dir)
}

// FSRecord passes each filesystem call of an export to the os and keeps the
// ones that succeeded, each as its op and the paths it names: mkdir, create,
// write (one entry for a run of writes), sync and close of a file, rename,
// remove and syncdir. When Fail returns an error for a call, the call fails
// with it instead of reaching the os, and is not kept.
type FSRecord struct {
	Fail  func(call ...string) error
	fsys  salvageFS
	mu    sync.Mutex
	calls [][]string
}

// Calls is the calls kept so far, in order.
func (r *FSRecord) Calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.calls...)
}

// do runs op unless Fail fails call, and keeps call if it succeeded.
func (r *FSRecord) do(op func() error, call ...string) error {
	if r.Fail != nil {
		if err := r.Fail(call...); err != nil {
			return err
		}
	}
	if err := op(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if call[0] != "write" || len(r.calls) == 0 || !slices.Equal(r.calls[len(r.calls)-1], call) {
		r.calls = append(r.calls, call)
	}
	return nil
}

func (r *FSRecord) Mkdir(name string, perm fs.FileMode) error {
	return r.do(func() error { return r.fsys.Mkdir(name, perm) }, "mkdir", name)
}

func (r *FSRecord) Lstat(name string) (fs.FileInfo, error) { return r.fsys.Lstat(name) }

func (r *FSRecord) ReadDir(name string) ([]fs.DirEntry, error) { return r.fsys.ReadDir(name) }

func (r *FSRecord) Create(name string) (salvageFile, error) {
	var f salvageFile
	err := r.do(func() (err error) { f, err = r.fsys.Create(name); return err }, "create", name)
	if err != nil {
		return nil, err
	}
	return recFile{f, r, name}, nil
}

func (r *FSRecord) Rename(oldName, newName string) error {
	return r.do(func() error { return r.fsys.Rename(oldName, newName) }, "rename", oldName, newName)
}

func (r *FSRecord) Remove(name string) error {
	return r.do(func() error { return r.fsys.Remove(name) }, "remove", name)
}

func (r *FSRecord) SyncDir(name string) error {
	return r.do(func() error { return r.fsys.SyncDir(name) }, "syncdir", name)
}

type recFile struct {
	f    salvageFile
	r    *FSRecord
	name string
}

func (f recFile) Write(p []byte) (n int, err error) {
	err = f.r.do(func() (err error) { n, err = f.f.Write(p); return err }, "write", f.name)
	return n, err
}
func (f recFile) Sync() error { return f.r.do(f.f.Sync, "sync", f.name) }

// Close closes the real file even when Fail fails it, so a failed close
// leaves no file open behind it.
func (f recFile) Close() error {
	if f.r.Fail != nil {
		if err := f.r.Fail("close", f.name); err != nil {
			return errors.Join(err, f.f.Close())
		}
	}
	return f.r.do(f.f.Close, "close", f.name)
}

// SalvageRetry is the interval of the salvage rounds.
const SalvageRetry = salvageRetry

// RecordSalvage has the engine's salvage rounds make their filesystem calls
// through rec, around the os. Call it before Start.
func (e *Engine) RecordSalvage(rec *FSRecord) {
	rec.fsys = osFS{}
	e.salvageFS = rec
}

// SharedRefusal is err as the path check refuses a salvage.path that shares
// storage with a journal.
func SharedRefusal(err error) error { return salvageShared{err} }
