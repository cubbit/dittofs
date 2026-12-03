package stress

import (
	"context"
	"os"
	"path"
	"path/filepath"
)

// fileMode is the permission a created file gets: the owner reads and writes.
const fileMode = 0o600

// dirMode is the permission a made directory gets: the owner lists, enters
// and changes it.
const dirMode = 0o700

// Dir is the Driver over the directory root, through os: a local directory,
// or a mount.
func Dir(root string) Driver { return dirDriver{root: root} }

type dirDriver struct{ root string }

func (d dirDriver) at(p string) string { return filepath.Join(d.root, filepath.FromSlash(p)) }

func (d dirDriver) Mkdir(_ context.Context, p string) error { return os.Mkdir(d.at(p), dirMode) }

func (d dirDriver) Create(_ context.Context, p string) (File, error) {
	f, err := os.OpenFile(d.at(p), os.O_RDWR|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return nil, err
	}

	return osFile{f}, nil
}

func (d dirDriver) Open(_ context.Context, p string) (File, error) {
	f, err := os.OpenFile(d.at(p), os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}

	return osFile{f}, nil
}

func (d dirDriver) Rename(_ context.Context, from, to string) error {
	return os.Rename(d.at(from), d.at(to))
}

func (d dirDriver) Remove(_ context.Context, p string) error { return os.Remove(d.at(p)) }

func (d dirDriver) ReadDir(_ context.Context, p string) ([]Entry, error) {
	des, err := os.ReadDir(d.at(p))
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(des))
	for _, de := range des {
		info, err := de.Info()
		if err != nil {
			return nil, err
		}
		out = append(out, entryOf(de.Name(), info))
	}

	return out, nil
}

func (d dirDriver) Stat(_ context.Context, p string) (Entry, error) {
	info, err := os.Stat(d.at(p))
	if err != nil {
		return Entry{}, err
	}

	return entryOf(path.Base(p), info), nil
}

func entryOf(name string, info os.FileInfo) Entry {
	if info.IsDir() {
		return Entry{Name: name, Dir: true}
	}

	return Entry{Name: name, Size: info.Size()}
}

type osFile struct{ f *os.File }

func (o osFile) WriteAt(_ context.Context, p []byte, off int64) error {
	_, err := o.f.WriteAt(p, off)
	return err
}

func (o osFile) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	return o.f.ReadAt(p, off)
}

func (o osFile) Truncate(_ context.Context, size int64) error { return o.f.Truncate(size) }

func (o osFile) Sync(_ context.Context) error { return o.f.Sync() }

func (o osFile) Close(_ context.Context) error { return o.f.Close() }
