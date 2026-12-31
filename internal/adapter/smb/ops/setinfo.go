package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// setInfoRequest is MS-SMB2 2.2.39's SET_INFO request. The most its Info takes
// is MaxTransactSize.
type setInfoRequest struct {
	_                     uint16 `smb2:"size=33"`
	InfoType              uint8
	Class                 uint8
	_                     uint32 `smb2:"name=BufferLength"`
	_                     uint16 `smb2:"name=BufferOffset"`
	_                     uint16
	AdditionalInformation uint32
	Persistent            uint64
	Volatile              uint64
	Info                  []byte `smb2:"offset=BufferOffset,len=BufferLength,max=8388608"`
}

// setInfoResponse is MS-SMB2 2.2.40's SET_INFO response.
type setInfoResponse struct {
	_ uint16 `smb2:"size=2"`
}

// The refusals of a SET_INFO of extended attributes, of which a CREATE's list
// shares errEAName (MS-SMB2 3.3.5.21.1, MS-FSA 2.1.5.15.6).
var (
	errEAList    = errors.New("smb: a list of extended attributes that is too long or not well formed")
	errEAName    = errors.New("smb: an extended attribute of a name or flags that none may have")
	errEAsOfLink = errors.New("smb: extended attributes set on a symbolic link")
)

// The Flags of a FileDispositionInformationEx (MS-FSCC 2.4.12).
const (
	dispositionDelete         = 0x00000001
	dispositionPOSIX          = 0x00000002
	dispositionForceImage     = 0x00000004
	dispositionIgnoreReadOnly = 0x00000010

	// dispositionServed leaves out FILE_DISPOSITION_ON_CLOSE (RFC 22 §16.3).
	dispositionServed = dispositionDelete | dispositionPOSIX | dispositionForceImage | dispositionIgnoreReadOnly
)

// setClass is how SET_INFO serves one information class.
type setClass struct {
	least int        // the length of its structure, which the codec knows, or 0 where it is a list
	right vfs.Access // what the open must have been granted (MS-SMB2 3.3.5.21.1)
	run   func(setting, context.Context) error
}

// setClasses is the file information classes SET_INFO serves (MS-FSCC 2.4).
//
// decision: a class asks its right of the open here, though the service judges
// each change by the open's grant again. A set that changes nothing, as a Basic of
// zeros, makes no call, and MS-SMB2 3.3.5.21.1 refuses that one too. Overturned if
// every set comes to ask the service.
var setClasses = map[uint8]setClass{
	wire.FileBasicInfo:         {longest(&wire.FileBasicInformation{}), vfs.WriteAttributes, setting.basic},
	wire.FileRenameInfo:        {renameLeast, 0, setting.rename}, // asks delete once it has judged the target
	wire.FileLinkInfo:          {renameLeast, 0, setting.link},
	wire.FileDispositionInfo:   {longest(&wire.FileDispositionInformation{}), vfs.Delete, setting.disposition},
	wire.FilePositionInfo:      {longest(&wire.FilePositionInformation{}), 0, setting.position},
	wire.FileFullEaInfo:        {0, vfs.WriteNamedAttrs, setting.fullEa},
	wire.FileModeInfo:          {longest(&wire.FileModeInformation{}), 0, setting.mode},
	wire.FileAllocationInfo:    {longest(&wire.FileAllocationInformation{}), vfs.WriteData, setting.allocation},
	wire.FileEndOfFileInfo:     {longest(&wire.FileEndOfFileInformation{}), vfs.WriteData, setting.endOfFile},
	wire.FileDispositionInfoEx: {longest(&wire.FileDispositionInformationEx{}), vfs.Delete, setting.dispositionEx},
}

// setClassOf is how class of InfoType kind is set. One MS-FSCC lets a client set
// and this server does not is ErrNotSupported, a volume's label, its control and
// a quota, which the management API sets, ErrAccess, and any other errInfoClass
// (MS-SMB2 3.3.5.21, RFC 22 Appendix E.3).
func setClassOf(kind, class uint8) (setClass, error) {
	refusal := errInfoClass
	switch kind {
	case infoFile:
		if c, ok := setClasses[class]; ok {
			return c, nil
		}
		switch class {
		case wire.FilePipeInfo, wire.FileObjectIDInfo, wire.FileQuotaInfo, wire.FileValidDataLenInfo, wire.FileShortNameInfo, wire.FileRenameInfoEx:
			refusal = core.ErrNotSupported
		}
	case infoVolume:
		switch class {
		case wire.FileFsLabelInfo, wire.FileFsControlInfo:
			refusal = vfs.ErrAccess
		case wire.FileFsObjectIDInfo, wire.FileFsDriverPathInfo, wire.FileFsVolumeFlagsInfo:
			refusal = core.ErrNotSupported
		}
	case infoSecurity:
		refusal = core.ErrNotSupported
	case infoQuota:
		refusal = vfs.ErrAccess
	default:
		refusal = core.ErrDecode
	}
	return setClass{}, fmt.Errorf("%w: SET_INFO of class %d of InfoType %d", refusal, class, kind)
}

// setInfo answers SET_INFO (MS-SMB2 3.3.5.21): it changes what one class holds of
// an open's file, or of the open, in at most one call.
func (h *Handlers) setInfo(ctx context.Context, r *core.Request, a setInfoRequest) (setInfoResponse, error) {
	s := r.State.(*protocol.State)
	o, err := openOf(s, wire.FileID{Persistent: a.Persistent, Volatile: a.Volatile})
	if err != nil {
		return setInfoResponse{}, err
	}
	if o.Pipe != nil {
		return setInfoResponse{}, fmt.Errorf("%w: a SET_INFO on a named pipe", core.ErrNotSupported)
	}
	if len(a.Info) == 0 || !s.Pays(uint64(len(a.Info))) {
		return setInfoResponse{}, fmt.Errorf("%w: a SET_INFO of %d bytes, none or past its CreditCharge", core.ErrDecode, len(a.Info))
	}
	c, err := setClassOf(a.InfoType, a.Class)
	if err != nil {
		return setInfoResponse{}, err
	}
	if o.Access&c.right != c.right {
		return setInfoResponse{}, fmt.Errorf("%w: a set of class %d through an open granted %#x", vfs.ErrAccess, a.Class, o.Access)
	}
	if len(a.Info) < c.least {
		return setInfoResponse{}, fmt.Errorf("%w: %d bytes for a set of class %d", errInfoRoom, len(a.Info), a.Class)
	}
	return setInfoResponse{}, afterCall(s, o, c.run(setting{h: h, call: r.Call, s: s, open: o, info: a.Info, v: r.Version}, ctx))
}

// setting is one SET_INFO as its class sees it.
type setting struct {
	h    *Handlers
	call vfs.Call
	s    *protocol.State
	open protocol.Open
	info []byte
	v    uint32
}

// decode reads the information into the class's structure.
func (c setting) decode(into interface {
	DecodeWire(b []byte, v uint32) (int, error)
}) error {
	if _, err := into.DecodeWire(c.info, c.v); err != nil {
		return fmt.Errorf("%w: %v", core.ErrDecode, err)
	}
	return nil
}

// change makes ch through the open, whose grant decides it (RFC 17 §4.6).
func (c setting) change(ctx context.Context, ch vfs.AttrChange) error {
	_, err := c.h.VFS.SetAttr(ctx, c.call, vfs.Target{H: c.open.Ref.Handle, Open: &c.open.Ref}, ch)
	return err
}

// keep changes the open's entry, which holds what the service has no use for.
func (c setting) keep(change func(*protocol.Open)) error {
	if !c.s.Files.Change(c.s.Tree.ID, c.open.ID, change) {
		return errFileClosed
	}
	return nil
}

// basic sets the file's times and DOS attributes. One that names none makes no
// call.
func (c setting) basic(ctx context.Context) error {
	var b wire.FileBasicInformation
	if err := c.decode(&b); err != nil {
		return err
	}
	ch, err := translate.BasicChange(translate.FileInfo{
		CreationTime: b.CreationTime, LastAccessTime: b.LastAccessTime, LastWriteTime: b.LastWriteTime, ChangeTime: b.ChangeTime,
		Attributes: b.FileAttributes,
	}, c.open.Directory)
	if err != nil || ch == (vfs.AttrChange{}) {
		return err
	}
	return c.change(ctx, ch)
}

func (c setting) endOfFile(ctx context.Context) error {
	var e wire.FileEndOfFileInformation
	if err := c.decode(&e); err != nil {
		return err
	}
	size := int64(e.EndOfFile) //nolint:gosec // one past an int64 is below 0, which the service refuses
	return c.change(ctx, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(size)})
}

// allocation cuts a file longer than the allocation size, and is a hint for any
// other (RFC 22 §9.3).
func (c setting) allocation(ctx context.Context) error {
	var a wire.FileAllocationInformation
	if err := c.decode(&a); err != nil {
		return err
	}
	size, err := translate.EndOfAllocation(a.AllocationSize)
	if err != nil {
		return err
	}
	return c.change(ctx, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(size), ShrinkOnly: true})
}

// position keeps where the client says the open reads next, for its own queries.
//
// decision: MS-FSA 2.1.5.15.10 also refuses a place that is no multiple of a
// sector through an open made with FILE_NO_INTERMEDIATE_BUFFERING, a bit the
// server ignores at a CREATE. It is kept here, since nothing reads from it.
// Overturned if the server comes to hold a client to that bit.
func (c setting) position(context.Context) error {
	var p wire.FilePositionInformation
	if err := c.decode(&p); err != nil {
		return err
	}
	if int64(p.CurrentByteOffset) < 0 { //nolint:gosec // the sign is what is asked
		return fmt.Errorf("%w: a position below 0", vfs.ErrInvalid)
	}
	return c.keep(func(o *protocol.Open) { o.Position = p.CurrentByteOffset })
}

// mode sets whether each WRITE on the open is stable (RFC 22 §9.4). MS-FSA
// 2.1.5.15.8 has a client set two bits more, both of a synchronous open, which
// no open over SMB is (MS-SMB2 2.2.13).
//
// ponytail: write-through is held with the entry alone, so an open that moves to
// another connection comes back with what its CREATE asked. Set it at the open's
// primary, with AttrChange.WriteThrough, once the service has it.
func (c setting) mode(context.Context) error {
	var m wire.FileModeInformation
	if err := c.decode(&m); err != nil {
		return err
	}
	if m.Mode&^(wire.FileWriteThrough|wire.FileSequentialOnly) != 0 {
		return fmt.Errorf("%w: a mode of %#x", vfs.ErrInvalid, m.Mode)
	}
	return c.keep(func(o *protocol.Open) {
		o.WriteThrough, o.SequentialOnly = m.Mode&wire.FileWriteThrough != 0, m.Mode&wire.FileSequentialOnly != 0
	})
}

func (c setting) disposition(ctx context.Context) error {
	var d wire.FileDispositionInformation
	if err := c.decode(&d); err != nil {
		return err
	}
	deletes := d.DeletePending != 0
	return c.dispose(ctx, vfs.AttrChange{DeleteOnClose: &deletes})
}

func (c setting) dispositionEx(ctx context.Context) error {
	var d wire.FileDispositionInformationEx
	if err := c.decode(&d); err != nil {
		return err
	}
	if d.Flags&^dispositionServed != 0 {
		return fmt.Errorf("%w: a disposition of flags %#x", core.ErrNotSupported, d.Flags)
	}
	deletes := d.Flags&dispositionDelete != 0
	return c.dispose(ctx, vfs.AttrChange{
		DeleteOnClose:  &deletes,
		DeleteNow:      deletes && d.Flags&dispositionPOSIX != 0,
		IgnoreReadOnly: deletes && d.Flags&dispositionIgnoreReadOnly != 0,
	})
}

// dispose makes the delete ch asks, or takes it back. The service's one ErrInvalid
// for it is of a named stream's open, which has no delete of its own (RFC 22
// §12.1).
//
// ponytail: any ErrInvalid is taken for that one. Give the service's refusal a
// cause of its own, a vfs.InvalidCause, when SMB opens named streams.
func (c setting) dispose(ctx context.Context, ch vfs.AttrChange) error {
	err := c.change(ctx, ch)
	if errors.Is(err, vfs.ErrInvalid) {
		return fmt.Errorf("%w: a delete through a named stream's open", core.ErrNotSupported)
	}
	return err
}

// fullEa sets and removes the extended attributes the list names, all of them or
// none.
func (c setting) fullEa(ctx context.Context) error {
	if c.open.Symlink {
		return errEAsOfLink
	}
	var list createEAs
	if err := decodeWhole(&list, c.info); err != nil {
		return fmt.Errorf("%w: %v", errEAList, err)
	}
	xs, err := xattrs(list.EAs)
	if err != nil {
		return err
	}
	_, err = c.h.VFS.ChangeXattrs(ctx, c.call, vfs.Target{H: c.open.Ref.Handle, Open: &c.open.Ref}, xs)
	return err
}
