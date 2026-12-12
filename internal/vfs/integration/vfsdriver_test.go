//go:build vfs_load

package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/test/stress"
)

// The modes the VFS driver creates with, as the usual umask of 022 leaves
// them: a directory its owner changes and every user lists and enters, a
// file its owner writes and every user reads.
//
// decision: every user reads what each client makes, so the check, which
// reads the whole tree as the first client, reads the other clients' files
// too; no client writes another's, which the clients scenario's prefixes
// keep apart. Withdraw this if a scenario must show one user refused
// another's files: the check then needs a reader every mode admits.
const (
	vfsDirMode  = 0o755
	vfsFileMode = 0o644
)

// vfsPageEntries is the most entries one ReadDir call asks for.
const vfsPageEntries = 256

// vfsDriver is stress's Driver over vfs.Service, shaped as an NFSv3 client:
// every call is one client's call, a file is written and read through an
// anonymous reference to its handle, Sync commits the whole file, Close
// releases nothing, a write, truncate or sync answered vfs.ErrDelay is tried
// again, and the handle of every path the client named is kept in a cache
// its own renames and removes update.
//
// ponytail: an NFSv3-shaped client, so a run loads no open state: no open,
// grant or recall is made. Add an NFSv4.1-shaped profile, with sessions and
// opens, when a scenario must load open state.
type vfsDriver struct {
	svc  vfs.Service
	call vfs.Call
	// handles is the handle of each path resolved, "." the share's root.
	handles map[string]vfs.Handle
}

// newVFSDriver is the driver for one client's call over svc, rooted at the
// share's root, which it asks svc for, as a mount does.
func newVFSDriver(ctx context.Context, svc vfs.Service, call vfs.Call, share vfs.ShareRef) (*vfsDriver, error) {
	root, _, err := svc.Root(ctx, call, share)
	if err != nil {
		return nil, fmt.Errorf("the share's root: %w", err)
	}
	return &vfsDriver{svc: svc, call: call, handles: map[string]vfs.Handle{".": root}}, nil
}

// pathErr is err as the stress contract reads it: the service's not-found
// and exists answers as fs.ErrNotExist and fs.ErrExist, the service's error
// kept beside them.
func pathErr(op, p string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, vfs.ErrNotFound):
		err = errors.Join(fs.ErrNotExist, err)
	case errors.Is(err, vfs.ErrExist):
		err = errors.Join(fs.ErrExist, err)
	}
	return &fs.PathError{Op: op, Path: p, Err: err}
}

// resolve is p's handle, from the cache or looked up a name at a time from
// the nearest cached ancestor.
func (d *vfsDriver) resolve(ctx context.Context, p string) (vfs.Handle, error) {
	if h, ok := d.handles[p]; ok {
		return h, nil
	}
	dir, name := path.Split(p)
	dir = path.Clean(dir)
	parent, err := d.resolve(ctx, dir)
	if err != nil {
		return nil, err
	}
	h, _, err := d.svc.Lookup(ctx, d.call, parent, []byte(name))
	if err != nil {
		return nil, err
	}
	d.handles[p] = h
	return h, nil
}

// parent is the handle of p's directory and p's last name.
func (d *vfsDriver) parent(ctx context.Context, p string) (vfs.Handle, []byte, error) {
	dir, name := path.Split(p)
	h, err := d.resolve(ctx, path.Clean(dir))
	return h, []byte(name), err
}

// create makes p as kind with mode and caches its handle.
func (d *vfsDriver) create(ctx context.Context, op, p string, kind vfs.CreateKind, mode uint32) (vfs.Handle, error) {
	dir, name, err := d.parent(ctx, p)
	if err != nil {
		return nil, pathErr(op, p, err)
	}
	res, err := d.svc.Create(ctx, d.call, dir, name, vfs.CreateArgs{Kind: kind, Attrs: vfs.Attrs{}.WithMode(mode)})
	if err != nil {
		return nil, pathErr(op, p, err)
	}
	d.handles[p] = res.Handle
	return res.Handle, nil
}

func (d *vfsDriver) Mkdir(ctx context.Context, p string) error {
	_, err := d.create(ctx, "mkdir", p, vfs.CreateDir, vfsDirMode)
	return err
}

func (d *vfsDriver) Create(ctx context.Context, p string) (stress.File, error) {
	h, err := d.create(ctx, "create", p, vfs.CreateRegular, vfsFileMode)
	if err != nil {
		return nil, err
	}
	return &vfsFile{d: d, path: p, ref: vfs.Anonymous(h)}, nil
}

func (d *vfsDriver) Open(ctx context.Context, p string) (stress.File, error) {
	h, err := d.resolve(ctx, p)
	if err != nil {
		return nil, pathErr("open", p, err)
	}
	return &vfsFile{d: d, path: p, ref: vfs.Anonymous(h)}, nil
}

func (d *vfsDriver) Rename(ctx context.Context, from, to string) error {
	fdir, fname, err := d.parent(ctx, from)
	if err != nil {
		return pathErr("rename", from, err)
	}
	tdir, tname, err := d.parent(ctx, to)
	if err != nil {
		return pathErr("rename", to, err)
	}
	if _, err := d.svc.Rename(ctx, d.call, vfs.Target{H: fdir}, fname, tdir, tname, false); err != nil {
		return pathErr("rename", from, err)
	}
	d.forget(to)
	for p, h := range d.handles {
		if p == from || strings.HasPrefix(p, from+"/") {
			delete(d.handles, p)
			d.handles[to+strings.TrimPrefix(p, from)] = h
		}
	}
	return nil
}

func (d *vfsDriver) Remove(ctx context.Context, p string) error {
	dir, name, err := d.parent(ctx, p)
	if err != nil {
		return pathErr("remove", p, err)
	}
	h, err := d.resolve(ctx, p)
	if err != nil {
		return pathErr("remove", p, err)
	}
	f, err := d.svc.GetAttr(ctx, d.call, h)
	if err != nil {
		return pathErr("remove", p, err)
	}
	if f.Type == vfs.TypeDirectory {
		_, err = d.svc.Rmdir(ctx, d.call, vfs.Target{H: dir}, name)
	} else {
		_, err = d.svc.Unlink(ctx, d.call, vfs.Target{H: dir}, name)
	}
	if err != nil {
		return pathErr("remove", p, err)
	}
	d.forget(p)
	return nil
}

// forget drops p and everything cached below it.
func (d *vfsDriver) forget(p string) {
	for q := range d.handles {
		if q == p || strings.HasPrefix(q, p+"/") {
			delete(d.handles, q)
		}
	}
}

func (d *vfsDriver) ReadDir(ctx context.Context, p string) ([]stress.Entry, error) {
	h, err := d.resolve(ctx, p)
	if err != nil {
		return nil, pathErr("readdir", p, err)
	}
	var out []stress.Entry
	for after := vfs.Cursor(0); ; {
		page, err := d.svc.ReadDir(ctx, d.call, h, after, vfsPageEntries, vfs.EntryFile)
		if err != nil {
			return nil, pathErr("readdir", p, err)
		}
		for _, e := range page.Entries {
			name := string(e.Name)
			if name == "." || name == ".." {
				continue
			}
			if e.File == nil {
				return nil, pathErr("readdir", path.Join(p, name), errors.New("listed without its attributes"))
			}
			out = append(out, entryOf(name, *e.File))
		}
		if page.EOF {
			return out, nil
		}
		after = page.Next
	}
}

func (d *vfsDriver) Stat(ctx context.Context, p string) (stress.Entry, error) {
	h, err := d.resolve(ctx, p)
	if err != nil {
		return stress.Entry{}, pathErr("stat", p, err)
	}
	f, err := d.svc.GetAttr(ctx, d.call, h)
	if err != nil {
		return stress.Entry{}, pathErr("stat", p, err)
	}
	return entryOf(path.Base(p), f), nil
}

func entryOf(name string, f vfs.File) stress.Entry {
	if f.Type == vfs.TypeDirectory {
		return stress.Entry{Name: name, Dir: true}
	}
	return stress.Entry{Name: name, Size: f.Size}
}

// The pause between a delayed call and its retry, and the longest a call
// is retried before its delay is answered as its error.
const (
	vfsDelayPause    = 5 * time.Millisecond
	vfsDelayBackstop = time.Minute
)

// retried runs call until it answers anything but vfs.ErrDelay, as an
// NFSv3 client retries a call answered NFS3ERR_JUKEBOX, polling the call
// itself with a short pause between tries.
//
// decision: a delay is retried, not failed, because the service answers it
// for a condition that passes on its own, as the journal's spare segments
// running short while N clients write at once at the small scale's two
// streams, and a client is expected to try again. The backstop keeps a delay
// that never passes a failure. Withdraw the retry for a cause a scenario
// must show is never answered.
func retried(ctx context.Context, call func() error) error {
	deadline := time.Now().Add(vfsDelayBackstop)
	for {
		err := call()
		if !errors.Is(err, vfs.ErrDelay) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(vfsDelayPause):
		}
	}
}

// vfsFile is a file the VFS driver opened: an anonymous reference to its
// handle.
type vfsFile struct {
	d    *vfsDriver
	path string
	ref  vfs.OpenRef
}

func (f *vfsFile) WriteAt(ctx context.Context, p []byte, off int64) error {
	for len(p) > 0 {
		var res vfs.WriteResult
		err := retried(ctx, func() (err error) {
			res, err = f.d.svc.Write(ctx, f.d.call, f.ref, off, p, vfs.Unstable)
			return err
		})
		if err != nil {
			return pathErr("write", f.path, err)
		}
		if res.N == 0 {
			return pathErr("write", f.path, io.ErrShortWrite)
		}
		p, off = p[res.N:], off+int64(res.N)
	}
	return nil
}

// ReadAt reads until p is full or the service answers the end of the file,
// which a short p answers as io.EOF.
func (f *vfsFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	read := 0
	for read < len(p) {
		rd, err := f.d.svc.Read(ctx, f.d.call, f.ref, off+int64(read), p[read:])
		n, eof := rd.N, rd.EOF
		read += n
		if err != nil {
			return read, pathErr("read", f.path, err)
		}
		if eof && read < len(p) {
			return read, io.EOF
		}
		if n == 0 && !eof {
			return read, pathErr("read", f.path, io.ErrNoProgress)
		}
	}
	return read, nil
}

func (f *vfsFile) Truncate(ctx context.Context, size int64) error {
	err := retried(ctx, func() error {
		_, err := f.d.svc.SetAttr(ctx, f.d.call, vfs.Target{H: f.ref.Handle}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(size)})
		return err
	})
	return pathErr("truncate", f.path, err)
}

// Sync commits the whole file: a commit of offset and length zero.
func (f *vfsFile) Sync(ctx context.Context) error {
	err := retried(ctx, func() error {
		_, err := f.d.svc.Commit(ctx, f.d.call, f.ref, 0, 0)
		return err
	})
	return pathErr("sync", f.path, err)
}

// Close releases nothing: the reference is anonymous.
func (f *vfsFile) Close(context.Context) error { return nil }
