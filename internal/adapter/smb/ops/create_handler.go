package ops

import (
	"bytes"
	"context"
	"errors"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var (
	// errUnserved is a CREATE that asks what this server does not serve.
	errUnserved = errors.New("smb: a CREATE of a kind this server does not serve")
	// errDurablePair is two durable contexts that MS-SMB2 3.3.5.9.10 and
	// 3.3.5.9.12 refuse beside each other, with the one status RFC 22
	// Appendix D gives every such pair.
	errDurablePair = errors.New("smb: a CREATE with two durable contexts that may not stand together")
)

// The mode of a file a CREATE makes, which SMB does not carry.
//
// decision: every permission bit, with the umask apart. The mode limits the
// ACL a file inherits and the umask does not (RFC 19 §4.4), so an inherited
// ACL is kept whole, as Windows keeps it, and a file that inherits none is its
// owner's to write and everyone's to read, 0644, and a directory 0755. The
// cost: nobody may run a program made where nothing is inherited until its
// mode or an ACL grants execute.
// Overturned by a share that states the mode of its new files.
const (
	createMode     = 0o777
	fileUmask      = 0o133
	directoryUmask = 0o022
)

// create opens or makes a file (MS-SMB2 3.3.5.9) with one Open, and makes the
// open the chain's current one. What the request alone decides is refused
// before any service call, a name that starts with a backslash first.
//
// decision: an open the FileId table refuses is closed only where its tree was
// disconnected while the Open ran, since the disconnect did not see it to close
// it. Any other refusal makes no second call: the open ends with its session.
// Overturned if a table comes to refuse opens in ordinary use.
//
// ponytail: no lease, oplock or durable open is granted, so the contexts that
// ask for one are read and not answered, and a reconnect finds no open. Pass
// them to the Open once the grants are served.
func (h *Handlers) create(ctx context.Context, r *core.Request, a createRequest) (createAnswer, error) {
	s := r.State.(*protocol.State)
	t := s.Tree
	if t.Pipe {
		return createAnswer{}, errUnserved
	}
	req, path, err := openRequest(t, &a)
	if err != nil {
		return createAnswer{}, err
	}
	at, err := h.resolve(ctx, r.Call, t.Root, path, true)
	if err != nil {
		return stopped(s, a.Name, err)
	}
	req.Dir, req.Name, req.H = at.dir, at.name, at.h
	res, err := h.VFS.Open(ctx, r.Call, req)
	if err != nil {
		switch {
		case req.RefuseSymlink && errors.Is(err, &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}):
			err = &symlinkError{target: res.File.Target, before: len(path.dirs)}
		case len(path.dirs) > 0 && errors.Is(err, vfs.ErrStale):
			err = errPathNotFound // a directory the walk found, removed since
		}
		return stopped(s, a.Name, err)
	}
	open := protocol.Open{Tree: t.ID, Ref: res.Ref, Access: res.Granted, WriteThrough: a.CreateOptions&wire.FileWriteThrough != 0}
	if open.ID, err = s.Files.Add(open); err != nil {
		if errors.Is(err, core.ErrNoTree) {
			h.closeAll(ctx, r, []protocol.Open{open})
		}
		return createAnswer{}, err
	}
	setCurrent(s, open)
	return createAnswer{createResponse: createReply(t, &a, open.ID, req.Disposition, res)}, nil
}

// stopped is the answer of a CREATE of name on s's tree that err ends: a symbolic
// link's comes with the link, for the client to follow, and a link whose target
// cannot be shown is refused for that instead.
func stopped(s *protocol.State, name string, err error) (createAnswer, error) {
	link, ok := errors.AsType[*symlinkError](err)
	if !ok {
		return createAnswer{}, err
	}
	target, relative, unshown := translate.TargetToSMB(link.target, s.Tree.Names)
	if unshown != nil {
		return createAnswer{}, unshown
	}
	s.OwnBody = true
	return createAnswer{Stopped: &wire.Symlink{Target: target, Relative: relative, Unparsed: unparsed(name, link.before)}}, err
}

// unparsed is what follows, in a CREATE's path, the component that before others
// precede, its separator first (MS-SMB2 2.2.2.2.1.1).
//
// decision: a link's stream or its "::$DATA" is unparsed too, colon first, so a
// client that puts the target in the link's place still asks for the same data.
// MS-SMB2 shows a path past a directory's link alone. Overturned by a Windows server shown to
// count no stream.
func unparsed(path string, before int) string {
	for range before {
		_, path, _ = strings.Cut(path, `\`)
	}
	if i := strings.IndexAny(path, `\:`); i >= 0 {
		return path[i:]
	}
	return ""
}

// openRequest is the Open a asks on t but for where its path leads, and the
// path, or the refusal of what a alone decides.
func openRequest(t *protocol.Tree, a *createRequest) (vfs.OpenRequest, smbPath, error) {
	refuse := func(err error) (vfs.OpenRequest, smbPath, error) { return vfs.OpenRequest{}, smbPath{}, err }
	d, unknown := translate.Disposition(a.CreateDisposition)
	path, form := parsePath(a.Name, t.Names, t.MaxNameBytes, d != vfs.OpenExisting && d != vfs.Overwrite)
	if err := form.create(); err != nil {
		return refuse(err)
	}
	if err := unservedContexts(&a.Asked, d); err != nil {
		return refuse(err)
	}
	deny, err := translate.DenyMode(a.ShareAccess)
	if err := errors.Join(unknown, err, translate.Impersonation(a.ImpersonationLevel)); err != nil {
		return refuse(err)
	}
	req := vfs.OpenRequest{Stream: path.stream, Deny: deny}
	asks := translate.CreateOptions(a.DesiredAccess, d, a.CreateOptions, &req)
	if asks != nil && !errors.Is(asks, translate.ErrNoAccess) {
		return refuse(asks)
	}
	if err := translate.CreateAttributes(a.FileAttributes, &req); err != nil {
		return refuse(err)
	}
	if asks != nil {
		return refuse(asks)
	}
	req.Create.Attrs = req.Create.Attrs.WithMode(createMode)
	if req.Create.Umask = fileUmask; req.DirectoryOnly {
		req.Create.Umask = directoryUmask
	}
	switch {
	case len(a.Asked.EAs) > 0 && a.CreateOptions&wire.FileNoEaKnowledge != 0:
		return refuse(vfs.ErrAccess)
	case form == pathStream && req.DeleteOnClose && req.Access&vfs.Delete != 0:
		// A stream has no delete of its own (RFC 22 §12.1).
		return refuse(errUnserved)
	case form == pathData && req.DirectoryOnly:
		// decision: no directory has data (MS-FSA 2.1.5.1), so this is refused
		// before the name is looked up, a symlink's included, which is then not
		// followed. Overturned by a client that asks both of a link.
		return refuse(vfs.ErrNotDir)
	}
	// name::$DATA names a file's data, which a directory has none of.
	req.NonDirectory = req.NonDirectory || form == pathData
	for _, ea := range a.Asked.EAs {
		req.Create.Xattrs = append(req.Create.Xattrs, vfs.Xattr{Name: bytes.Clone(ea.Name), Value: bytes.Clone(ea.Value)})
	}
	if w := a.Asked.TimeWarp; w != nil {
		req.Snapshot = translate.SnapshotToken(w.Timestamp)
	}
	return req, path, nil
}

// unservedContexts refuses the contexts of a CREATE of disposition d that may
// not stand together (RFC 22 Appendix D) and, after them, those that ask what
// is not served: a reconnect, as no open is kept for one, a shared virtual
// disk, and a descriptor for a file the CREATE may make, which would be left
// with the ACL it inherits in place of the client's.
func unservedContexts(c *createContexts, d vfs.Disposition) error {
	v1 := c.Durable || c.Reconnect != nil
	switch {
	case c.DurableV2 != nil && (v1 || c.ReconnectV2 != nil), c.ReconnectV2 != nil && v1:
		return errDurablePair
	case c.Reconnect != nil, c.ReconnectV2 != nil:
		return vfs.ErrNotFound
	case c.SharedDisk, len(c.SecurityDescriptor) > 0 && d != vfs.OpenExisting && d != vfs.Overwrite:
		return errUnserved
	}
	return nil
}

// createReply answers a, whose Open under d was answered res and has the
// FileId id.
func createReply(t *protocol.Tree, a *createRequest, id wire.FileID, d vfs.Disposition, res vfs.OpenResult) createResponse {
	f := translate.SMBFileInfo(res.File)
	out := createResponse{
		CreateAction: translate.CreateAction(res.Created, d),
		CreationTime: f.CreationTime, LastAccessTime: f.LastAccessTime, LastWriteTime: f.LastWriteTime, ChangeTime: f.ChangeTime,
		AllocationSize: f.AllocationSize, EndOfFile: f.EndOfFile, FileAttributes: f.Attributes,
		FileIDPersistent: id.Persistent, FileIDVolatile: id.Volatile,
	}
	if m := a.Asked.MaximalAccess; m != nil {
		c := createReplyContext{Name: []byte(contextMaximalAccess)}
		// A client whose copy has the file's change time has its access too
		// (MS-SMB2 3.3.5.9.5). One that sends no time is read as sending 0,
		// which is no file's.
		if m.Timestamp == f.ChangeTime {
			c.MaximalAccess.QueryStatus = wire.StatusNoneMapped
		} else {
			c.MaximalAccess.MaximalAccess = uint32(res.MaximalAccess)
		}
		out.Contexts = append(out.Contexts, c)
	}
	if a.Asked.DiskID {
		out.Contexts = append(out.Contexts, createReplyContext{
			Name:   []byte(contextDiskID),
			DiskID: diskIDReply{DiskFileID: res.File.Number, VolumeID: uint64(translate.VolumeSerial(t.Share))},
		})
	}
	return out
}
