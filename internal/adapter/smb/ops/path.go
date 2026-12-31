package ops

import (
	"context"
	"errors"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The refusals of a path, each a row of the error table.
var (
	errNameInvalid   = errors.New("smb: a path names what no file can be called")
	errPathParameter = errors.New("smb: a path no request may name: an absolute one, or a rename's empty one")
	errPathSyntax    = errors.New("smb: a CREATE's path starts above the share's root")
	errStreamTarget  = errors.New("smb: a rename's target names a stream")
	errPathNotFound  = errors.New("smb: a directory of a path does not exist")
	errSymlink       = errors.New("smb: a CREATE's path goes through a symlink")
)

// symlinkError is errSymlink with the target stored in the link met, which
// the client resolves the path by, and how many components are before the link
// in it.
type symlinkError struct {
	target []byte
	before int
}

func (*symlinkError) Error() string { return errSymlink.Error() }
func (*symlinkError) Unwrap() error { return errSymlink }

// dataType is the one stream type a path may name, matched without case
// (RFC 22 §12.1).
const dataType = "$DATA"

// smbPath is a path as the share stores its names: the directories from the
// tree's root down, then the file's name, empty for the root itself, and the
// name of its stream, empty for the file itself.
type smbPath struct {
	dirs         [][]byte
	name, stream []byte
}

// pathForm is what a path is, which a CREATE and a rename answer apart.
type pathForm uint8

const (
	pathBad       pathForm = iota // refused, for no cause the forms below name
	pathRoot                      // empty
	pathFile                      // a file, or a directory
	pathData                      // a file's own data, "name::$DATA", which no directory has
	pathStream                    // a file's named stream
	pathBackslash                 // refused: it starts with a backslash
	pathColon                     // refused: it starts with a colon, whatever follows
	pathDotDot                    // refused: its first component is ".."
)

// create is the refusal of a CREATE's path of form f, nil for one it opens. A
// pathData opens a regular file alone, which the caller asks, and refuses
// beside FILE_DIRECTORY_FILE (MS-FSA 2.1.5.1).
func (f pathForm) create() error {
	switch f {
	case pathRoot, pathFile, pathData, pathStream:
		return nil
	case pathBackslash:
		return errPathParameter
	case pathDotDot:
		return errPathSyntax
	default:
		return errNameInvalid
	}
}

// rename is the refusal of a rename target of form f, nil for a file's name.
func (f pathForm) rename() error {
	switch f {
	case pathFile, pathData:
		return nil
	case pathRoot, pathBackslash: // MS-FSA 2.1.5.15.12
		return errPathParameter
	case pathStream, pathColon:
		return errStreamTarget
	default:
		return errNameInvalid
	}
}

// parsePath splits a CREATE's or a rename target's name, as the codec decodes
// it, into the names a share of rule stores, each at most maxBytes long. A
// component is split at the wire's colons before its private-use characters
// are mapped back, so a mapped colon starts no stream. With naming, the
// request may give a new file the last name, which is then no device's. The
// path is zero for a refused form.
//
// decision: this is the one parser of a path, for a CREATE and a rename
// target alike, and it answers the form it met rather than a status, since
// the two answer some forms apart. An empty component, "." and ".." are
// refused here because Lookup would resolve the dots. That refuses "dir\",
// whose last backslash MS-FSA 2.1.5.1 strips from a directory's name;
// overturned if a client is found to send one.
func parsePath(p string, rule vfs.NameRule, maxBytes int, naming bool) (smbPath, pathForm) {
	first, _, _ := strings.Cut(p, `\`)
	switch {
	case p == "":
		return smbPath{}, pathRoot
	case p[0] == '\\':
		return smbPath{}, pathBackslash
	case p[0] == ':':
		return smbPath{}, pathColon
	case first == "..":
		return smbPath{}, pathDotDot
	}
	var out smbPath
	last := p
	if i := strings.LastIndexByte(p, '\\'); i >= 0 {
		last = p[i+1:]
		for c := range strings.SplitSeq(p[:i], `\`) {
			// A colon is refused with the other reserved characters, so no
			// directory names a stream or a type.
			dir, err := translate.NameFromSMB(c, rule, maxBytes)
			if err != nil {
				return smbPath{}, pathBad
			}
			out.dirs = append(out.dirs, dir)
		}
	}
	base, rest, colon := strings.Cut(last, ":")
	stream, typ, typed := strings.Cut(rest, ":")
	if typed && !strings.EqualFold(typ, dataType) || colon && !typed && stream == "" {
		return smbPath{}, pathBad
	}
	stored := translate.NameFromSMB
	if naming {
		stored = translate.NewNameFromSMB
	}
	var err error
	if out.name, err = stored(base, rule, maxBytes); err != nil {
		return smbPath{}, pathBad
	}
	switch {
	case stream == "" && typed:
		return out, pathData
	case stream == "":
		return out, pathFile
	}
	if out.stream, err = translate.NameFromSMB(stream, rule, maxBytes); err != nil {
		return smbPath{}, pathBad
	}
	return out, pathStream
}

// pathTarget is what a path names, in OpenRequest's terms: name in dir, or, for
// the empty path, the tree's root by its handle h, with dir and name empty.
type pathTarget struct {
	dir, h       vfs.Handle
	name, stream []byte
}

// resolve looks up p's directories one by one from root, the tree's, each
// judged by the File its Lookup answered. A missing one, or one that is no
// directory, is errPathNotFound, but a symlink stops a CREATE, create set,
// with a symlinkError: only its reply can carry a target. The last name is not
// looked up: the call that takes the target finds it or answers ErrNotFound,
// in one step with what it does to it.
func (h *Handlers) resolve(ctx context.Context, c vfs.Call, root vfs.Handle, p smbPath, create bool) (pathTarget, error) {
	if len(p.name) == 0 {
		return pathTarget{h: root}, nil
	}
	dir := root
	for i, name := range p.dirs {
		next, f, err := h.VFS.Lookup(ctx, c, dir, name)
		switch {
		case errors.Is(err, vfs.ErrNotFound):
			return pathTarget{}, errPathNotFound
		case i > 0 && errors.Is(err, vfs.ErrStale): // of a directory this walk found, not of the root
			return pathTarget{}, h.removedSince(ctx, c, root)
		case err != nil:
			return pathTarget{}, err
		}
		if create && f.Type == vfs.TypeSymlink {
			return pathTarget{}, &symlinkError{target: f.Target, before: i}
		}
		if f.Type != vfs.TypeDirectory {
			return pathTarget{}, errPathNotFound
		}
		dir = next
	}
	return pathTarget{dir: dir, name: p.name, stream: p.stream}, nil
}

// removedSince is what a call in the directory a walk from root found answers once
// that directory has gone stale: it was removed since, or its whole share was.
func (h *Handlers) removedSince(ctx context.Context, c vfs.Call, root vfs.Handle) error {
	if _, err := h.VFS.GetAttr(ctx, c, root); errors.Is(err, vfs.ErrStale) {
		return err
	}
	return errPathNotFound
}
