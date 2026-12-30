package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errLinkOfDirectory is a FileLinkInformation through a directory's open.
var errLinkOfDirectory = errors.New("smb: a hard link to a directory")

// renameLeast is the length of a rename's or a link's structure up to its name
// (MS-FSCC 2.4.42.2, 2.4.28.2).
//
// decision: MS-FSA 2.1.5.15.12 refuses a buffer shorter than the structure with
// its padding, 24 bytes. One of 20 or more that holds its name whole is served,
// since the padding says nothing. Overturned by a client that counts on the
// refusal.
const renameLeast = 20

// newName is the path name spells from the share's root, a rename's or a link's,
// or the refusal of what the request alone decides.
func (c setting) newName(root uint64, name string) (smbPath, error) {
	if root != 0 {
		return smbPath{}, fmt.Errorf("%w: a new name under the directory %#x", core.ErrDecode, root)
	}
	t := c.s.Tree
	path, form := parsePath(name, t.Names, t.MaxNameBytes, true)
	return path, form.rename()
}

// rename moves the entry the open was made through to the path named, by the
// open's grant (RFC 22 §13). The path is judged before the open's right, so a
// target that names a stream is refused alike through every open (RFC 22 §12.1).
//
// decision: a directory replaces nothing, though MS-FSA 2.1.5.15.12 lets it
// replace a file: the service, as POSIX has it, lets it replace an empty
// directory alone, which MS-FSA refuses. Both are STATUS_ACCESS_DENIED, as a
// file's rename over a directory is. Overturned by a client that puts a
// directory in a file's place in one rename.
func (c setting) rename(ctx context.Context) error {
	var r wire.FileRenameInformation
	if err := c.decode(&r); err != nil {
		return err
	}
	path, err := c.newName(r.RootDirectory, r.FileName)
	if err != nil {
		return err
	}
	if c.open.Access&vfs.Delete == 0 {
		return fmt.Errorf("%w: a rename through an open granted %#x", vfs.ErrAccess, c.open.Access)
	}
	at, err := c.h.resolve(ctx, c.call, c.s.Tree.Root, path, false)
	if err != nil {
		return err
	}
	name, _, _ := strings.Cut(r.FileName, ":") // "f::$DATA" is f
	moved, err := c.s.Files.Reserve(name)      // before the rename, which can't be taken back
	if err != nil {
		return err
	}
	replace := r.ReplaceIfExists != 0
	res, err := c.h.VFS.Rename(ctx, c.call, vfs.Target{H: c.open.Ref.Handle, Open: &c.open.Ref}, nil, at.dir, at.name, !replace || c.open.Directory)
	// Onto another name of its file the rename moves nothing, and the open keeps the
	// name it was made through.
	kept := err == nil && res.From.Before != nil && res.From.Before.Version == res.From.After.Version
	if err != nil || kept || !c.s.Files.Renamed(c.s.Tree.ID, c.open.ID, moved) { // closed meanwhile, the open needs no name
		moved.Release()
	}
	switch {
	case len(path.dirs) > 0 && errors.Is(err, vfs.ErrStale):
		return errPathNotFound // a directory the walk found, removed since
	case replace && (errors.Is(err, vfs.ErrExist) || errors.Is(err, vfs.ErrIsDir)):
		return fmt.Errorf("%w: a rename of a directory, or over one, replaces nothing", vfs.ErrAccess)
	case !c.open.Directory && errors.Is(err, vfs.ErrInvalid) && !errors.Is(err, &vfs.InvalidError{Cause: vfs.BadName}):
		// Past a name the share refuses, the one ErrInvalid of a file's rename is of
		// a named stream's open, which has no entry; a directory's is of a target
		// inside itself.
		return fmt.Errorf("%w: a rename through a named stream's open", core.ErrNotSupported)
	}
	return err
}

// link names the open's file at the path given as well (MS-FSA 2.1.5.15.7). It
// asks no right of the open.
//
// decision: a name that is taken is STATUS_OBJECT_NAME_COLLISION with
// ReplaceIfExists set too, where MS-FSA replaces it. The service's Link replaces
// nothing, and an unlink before it would be a second change in one request (RFC
// 20 §4.3), which could take the name and give nothing back. Overturned by a
// client that sets it.
//
// decision: one backslash before the path is dropped, where a rename's is
// refused. MS-FSA 2.1.5.15.7 has no such refusal for a link, and Samba's client
// sends one. Overturned by a Windows server shown to refuse it.
//
// ponytail: a file marked for deletion, and one through a named stream's open,
// take the new name, where MS-FSA refuses both: the service's Link is told of no
// open. Give it the open, as Rename has it, when a client is seen to need either
// refusal.
func (c setting) link(ctx context.Context) error {
	var l wire.FileLinkInformation
	if err := c.decode(&l); err != nil {
		return err
	}
	path, err := c.newName(l.RootDirectory, strings.TrimPrefix(l.FileName, `\`))
	if err != nil {
		return err
	}
	if c.open.Directory {
		return errLinkOfDirectory
	}
	at, err := c.h.resolve(ctx, c.call, c.s.Tree.Root, path, false)
	if err != nil {
		return err
	}
	_, err = c.h.VFS.Link(ctx, c.call, at.dir, at.name, c.open.Ref.Handle)
	if errors.Is(err, vfs.ErrStale) {
		f, gone := c.h.VFS.GetAttr(ctx, c.call, c.open.Ref.Handle)
		switch {
		case gone != nil:
			return gone // the share is being removed
		case f.Nlink == 0: // which MS-FSA answers so
			return fmt.Errorf("%w: a link to a file that has no name left", vfs.ErrAccess)
		case len(path.dirs) > 0:
			return errPathNotFound // a directory the walk found, removed since
		}
	}
	return err
}
