package ioctl

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// cloneRange is MS-FSCC 2.3.7.2's SMB2_DUPLICATE_EXTENTS_DATA: the source's
// FileId, and the range.
type cloneRange struct {
	Persistent   uint64 `smb2:""`
	Volatile     uint64
	SourceOffset uint64
	TargetOffset uint64
	ByteCount    uint64
}

// cloneRangeEx is MS-FSCC 2.3.9.2's SMB2_DUPLICATE_EXTENTS_DATA_EX. Its one
// flag asks that the clone be atomic, as every clone is, so none is read.
type cloneRangeEx struct {
	StructureSize uint64 `smb2:""`
	Persistent    uint64
	Volatile      uint64
	SourceOffset  uint64
	TargetOffset  uint64
	ByteCount     uint64
	_             uint32 // Flags
	_             uint32
}

// cloneExSize is the one StructureSize of a cloneRangeEx: the size of the form
// that holds an 8-byte handle, not of the one SMB sends (MS-FSCC 2.3.9.2).
const cloneExSize = 48

// clone answers FSCTL_DUPLICATE_EXTENTS_TO_FILE (MS-SMB2 3.3.5.15.17).
func (h *Handlers) clone(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	var a cloneRange
	if _, err := a.DecodeWire(c.Input, r.Version); err != nil {
		return nil, fmt.Errorf("%w: %v", core.ErrDecode, err)
	}
	src, err := cloneSource(r, a.Persistent, a.Volatile)
	if err != nil {
		return nil, err
	}
	return nil, h.cloneFrom(ctx, r, c, src, a)
}

// cloneEx answers FSCTL_DUPLICATE_EXTENTS_TO_FILE_EX (MS-SMB2 3.3.5.15.18),
// which looks the source up before the file system judges StructureSize.
func (h *Handlers) cloneEx(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	var a cloneRangeEx
	if _, err := a.DecodeWire(c.Input, r.Version); err != nil {
		return nil, fmt.Errorf("%w: %v", core.ErrDecode, err)
	}
	src, err := cloneSource(r, a.Persistent, a.Volatile)
	if err != nil {
		return nil, err
	}
	if a.StructureSize != cloneExSize {
		return nil, fmt.Errorf("%w: a clone whose StructureSize is %d", core.ErrNotSupported, a.StructureSize)
	}
	return nil, h.cloneFrom(ctx, r, c, src, cloneRange{SourceOffset: a.SourceOffset, TargetOffset: a.TargetOffset, ByteCount: a.ByteCount})
}

// cloneSource is the open a clone's source FileId names, on any tree of the
// session.
//
// decision: a source whose tree encrypts may be cloned by a request on one that
// does not, as a copy's may (source).
func cloneSource(r *core.Request, persistent, volatile uint64) (protocol.Open, error) {
	open, ok := r.State.(*protocol.State).Files.GetAcrossTrees(wire.FileID{Persistent: persistent, Volatile: volatile})
	if !ok {
		return protocol.Open{}, ErrNoSource
	}
	return open, nil
}

// cloneFrom is one Clone of a's range of src into the request's open.
//
// decision: the service judges both opens, the range and its length, so a
// source opened with execute alone is read, as a copy's is (copyWith), and a
// range past the service's limit is its plain ErrInvalid. Overturned if Windows
// comes to refuse such a source.
//
// decision: a range of no byte succeeds once the source is found, with neither
// open's rights nor the offsets judged, since the service refuses an empty
// clone. It moves nothing, so it tells the caller nothing. Overturned if a
// client is found that needs it refused.
func (h *Handlers) cloneFrom(ctx context.Context, r *core.Request, c Call, src protocol.Open, a cloneRange) error {
	if a.ByteCount == 0 {
		return nil
	}
	x := vfs.Extent{SrcOff: int64(a.SourceOffset), DstOff: int64(a.TargetOffset), Len: int64(a.ByteCount)} //nolint:gosec // all three are signed (MS-FSCC 2.3.7.2), and the service refuses a negative one
	_, err := h.VFS.Clone(ctx, r.Call, vfs.CopyArgs{Src: src.Ref, Dst: c.Open.Ref, Extents: []vfs.Extent{x}})
	return err
}
