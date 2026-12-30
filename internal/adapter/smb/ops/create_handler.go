package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	// The refusals of a security descriptor a client sends (RFC 22 §11): bytes
	// that are none or a list that cannot be stored, and an owner or a group no
	// principal is.
	errDescriptor      = errors.New("smb: a security descriptor that cannot be stored")
	errDescriptorOwner = errors.New("smb: a security descriptor whose owner is no principal")
	errDescriptorGroup = errors.New("smb: a security descriptor whose group is no principal")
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
// A replay is answered with the entry of the open its first run made, the FileId and
// the CreateAction that run was answered (RFC 22 §6.5).
//
// ponytail: a replay that overtakes its first run, granted its open and not yet in
// the table, enters the open itself. The two answers then name it by two FileIds,
// both good until one is closed, and the replay's action is that of a file it found.
// Have the replay wait for the first run's entry if a client is seen using both.
func (h *Handlers) create(ctx context.Context, r *core.Request, a createRequest) (createAnswer, error) {
	s := r.State.(*protocol.State)
	t := s.Tree
	if t.Pipe {
		return createAnswer{}, errUnserved
	}
	c, err := h.creation(ctx, r, &a)
	if err != nil {
		return stopped(s, a.Name, err)
	}
	open, err := s.Files.Reserve(c.name)
	if err != nil {
		return createAnswer{}, err
	}
	res, err := h.VFS.Open(ctx, r.Call, c.req)
	if err != nil {
		open.Release()
		switch {
		case c.undescribed != nil && errors.Is(err, vfs.ErrNotFound):
			err = c.undescribed
		case c.req.RefuseSymlink && errors.Is(err, &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}):
			err = &symlinkError{target: res.File.Target, before: c.before}
		case c.gone != nil && errors.Is(err, vfs.ErrStale):
			err = c.gone
		}
		return stopped(s, a.Name, err)
	}
	r.Replayed = res.Replayed
	first, entered := protocol.Open{}, false
	if res.Replayed {
		first, entered = s.Files.Opened(t.ID, res.Ref.Open)
	}
	if entered {
		open.Release()
		open = first
	} else {
		open.Tree, open.Ref, open.Access, open.Lease = t.ID, res.Ref, res.Granted, c.req.Lease
		open.Action = translate.CreateAction(res.Created, c.disposition)
		open.WriteThrough, open.Persistent = res.WriteThrough, res.Durability == vfs.DurabilityPersistent
		open.LockReplay = (a.Asked.DurableV2 != nil || a.Asked.ReconnectV2 != nil) && res.Durability != vfs.DurabilityNone
		if g := res.Grant; g != nil && g.Key == (vfs.LeaseKey{}) {
			open.Oplock = g.ID
		} else if g != nil {
			open.Lease = g.Key
		}
		open.SequentialOnly = a.CreateOptions&wire.FileSequentialOnly != 0
		open.Directory, open.Symlink = res.File.IsDir(), res.File.Type == vfs.TypeSymlink
		if open.ID, err = s.Files.Add(open); err != nil {
			open.Release()
			// A replay's open is its first run's to close.
			if errors.Is(err, core.ErrNoTree) && !res.Replayed {
				h.closeAll(ctx, r, []protocol.Open{open})
			}
			return createAnswer{}, err
		}
	}
	setCurrent(s, open)
	out := createAnswer{createResponse: createReply(t, &a, open, res)}
	answerDurable(&a, c.asked.want, &res, &out.createResponse)
	c.asked.answer(res.Grant, res.File.IsDir(), &out.createResponse)
	return out, nil
}

// creation is the one Open a CREATE makes, and what its refusal and its reply need of
// what the client asked.
type creation struct {
	req         vfs.OpenRequest
	asked       caching
	name        string          // the path its open is kept with
	disposition vfs.Disposition // the client's, where req's may be narrower (describe)
	before      int             // how many components of the path come before its last
	gone        error           // what a refusal as stale is answered, nil for the refusal itself
	undescribed error           // why its descriptor cannot be given to a new file, nil if it can
}

// creation is what a, the CREATE r, asks. A refusal as stale says of a reconnect that the
// open's file or its share is gone (RFC 22 §16.5), and else that a directory the walk
// found was removed since.
func (h *Handlers) creation(ctx context.Context, r *core.Request, a *createRequest) (creation, error) {
	s := r.State.(*protocol.State)
	if a.Asked.reconnects() {
		return reconnectRequest(s, a)
	}
	req, path, err := openRequest(s.Tree, a)
	if err != nil {
		return creation{}, err
	}
	at, err := h.resolve(ctx, r.Call, s.Tree.Root, path, true)
	if err != nil {
		return creation{}, err
	}
	req.Dir, req.Name, req.H = at.dir, at.name, at.h
	c := creation{asked: askedCaching(s, a), name: path.kept(a.Name), disposition: req.Disposition, before: len(path.dirs)}
	if c.before > 0 {
		c.gone = errPathNotFound
	}
	c.asked.ask(s, &req)
	askDurable(s, r.Call.Channel.Replay, a, &req)
	// A share that outlives its server loses no write it answered (RFC 22 §9.4).
	outlives := s.Tree.Available && s.Conn.Negotiated.Load().Caps.Durable == protocol.DurablePersistent
	req.WriteThrough = a.CreateOptions&wire.FileWriteThrough != 0 || outlives
	// decision: the SIDs of a descriptor are looked up before the Open authorises
	// the CREATE, so one that is then refused can leave a record of each principal
	// it names. The ceiling is the directory's size, one record for each account it
	// holds. Overturned by a lookup that makes no record.
	c.undescribed = describe(ctx, a.Asked.SecurityDescriptor, sidNames{svc: h.VFS, c: r.Call}, &req)
	if c.undescribed != nil && c.disposition == vfs.CreateNew {
		return creation{}, c.undescribed
	}
	c.req = req
	return c, nil
}

// kept is name, whose parts are p, as its open is kept with it: "f::$DATA" is f.
func (p smbPath) kept(name string) string {
	if p.stream == nil {
		name, _, _ = strings.Cut(name, ":")
	}
	return name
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
	path, form := parsePath(a.Name, t.Names, t.MaxNameBytes, mayMake(d))
	if err := form.create(); err != nil {
		return refuse(err)
	}
	if err := unservedContexts(&a.Asked); err != nil {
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
	req.Create.Xattrs = xattrs(a.Asked.EAs)
	if w := a.Asked.TimeWarp; w != nil {
		req.Snapshot = translate.SnapshotToken(w.Timestamp)
	}
	return req, path, nil
}

// mayMake reports a disposition under which a CREATE makes a file that is not
// there.
func mayMake(d vfs.Disposition) bool { return d != vfs.OpenExisting && d != vfs.Overwrite }

// describe has the Open req give a file it makes the owner, the group and the
// lists of the security descriptor sd, which came with a CREATE, or is empty
// (RFC 22 §11). Where they cannot be given it answers why, and req opens only a
// file that is there: such an open ignores the descriptor (MS-SMB2 3.3.5.9.2),
// and the adapter looks for no file before the one Open.
//
// ponytail: neither a refusal nor what was cleared or left out to fit the model is
// counted. Pass the reason and the counts on once a series takes them.
//
// ponytail: a CREATE that finds its file has waited for the lookups all the same,
// which shows where the directory is slow. Have the Open ask for the descriptor
// once it is to make the file.
func describe(ctx context.Context, sd []byte, n translate.SIDNames, req *vfs.OpenRequest) error {
	if len(sd) == 0 || !mayMake(req.Disposition) {
		return nil
	}
	set, _, err := translate.NewFileFromDescriptor(ctx, sd, n)
	if err != nil {
		if req.Disposition == vfs.OpenOrCreate {
			req.Disposition = vfs.OpenExisting
		} else {
			req.Disposition = vfs.Overwrite // what a supersede does to a file that is there too
		}
		return descriptorError(err)
	}
	if set.Owner != nil {
		req.Create.Attrs = req.Create.Attrs.WithOwner(*set.Owner)
	}
	if set.Group != nil {
		req.Create.Attrs = req.Create.Attrs.WithGroup(*set.Group)
	}
	req.Create.ACL = set.ACL
	return nil
}

// descriptorError is what answers err, a descriptor's translation's, by the
// part that is refused. A lookup's own error answers for itself: the store or
// the directory was not reached, which says nothing of the descriptor.
func descriptorError(err error) error {
	var part string
	var re *translate.RefusedError
	if errors.As(err, &re) {
		part = re.Part
	} else if !errors.Is(err, vfs.ErrInvalid) {
		return err
	}
	refused := errDescriptor
	switch part {
	case translate.PartOwner:
		refused = errDescriptorOwner
	case translate.PartGroup:
		refused = errDescriptorGroup
	}
	return fmt.Errorf("%w: %v", refused, err)
}

// xattrs is the attributes that eas, a CREATE's or a SET_INFO's list, names, each a
// copy, since the request's bytes go back to their pool. An entry's Flags are
// dropped: the store keeps none.
func xattrs(eas []createEA) []vfs.Xattr {
	var xs []vfs.Xattr
	for _, ea := range eas {
		xs = append(xs, vfs.Xattr{Name: bytes.Clone(ea.Name), Value: bytes.Clone(ea.Value)})
	}
	return xs
}

// unservedContexts refuses the contexts of a CREATE that may not stand together
// (RFC 22 Appendix D) and, after them, one that asks what is not served, a shared
// virtual disk.
func unservedContexts(c *createContexts) error {
	switch {
	case c.DurableV2 != nil && c.Durable:
		return errDurablePair
	case c.SharedDisk:
		return errUnserved
	}
	return nil
}

// createReply answers a, whose Open was answered res and is entered as open.
func createReply(t *protocol.Tree, a *createRequest, open protocol.Open, res vfs.OpenResult) createResponse {
	f := translate.SMBFileInfo(res.File)
	out := createResponse{
		CreateAction: open.Action,
		CreationTime: f.CreationTime, LastAccessTime: f.LastAccessTime, LastWriteTime: f.LastWriteTime, ChangeTime: f.ChangeTime,
		AllocationSize: f.AllocationSize, EndOfFile: f.EndOfFile, FileAttributes: f.Attributes,
		FileIDPersistent: open.ID.Persistent, FileIDVolatile: open.ID.Volatile,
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
