package engine

import (
	"context"
	"io/fs"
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
// sync and close of a file, rename, remove and syncdir.
type FSRecord struct {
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

func (r *FSRecord) keep(err error, call ...string) error {
	if err == nil {
		r.mu.Lock()
		r.calls = append(r.calls, call)
		r.mu.Unlock()
	}
	return err
}

func (r *FSRecord) Mkdir(name string, perm fs.FileMode) error {
	return r.keep(r.fsys.Mkdir(name, perm), "mkdir", name)
}

func (r *FSRecord) Create(name string) (salvageFile, error) {
	f, err := r.fsys.Create(name)
	if err != nil {
		return nil, err
	}
	return recFile{f, r, name}, r.keep(nil, "create", name)
}

func (r *FSRecord) Rename(oldName, newName string) error {
	return r.keep(r.fsys.Rename(oldName, newName), "rename", oldName, newName)
}

func (r *FSRecord) Remove(name string) error {
	return r.keep(r.fsys.Remove(name), "remove", name)
}

func (r *FSRecord) SyncDir(name string) error {
	return r.keep(r.fsys.SyncDir(name), "syncdir", name)
}

type recFile struct {
	salvageFile
	r    *FSRecord
	name string
}

func (f recFile) Sync() error  { return f.r.keep(f.salvageFile.Sync(), "sync", f.name) }
func (f recFile) Close() error { return f.r.keep(f.salvageFile.Close(), "close", f.name) }
