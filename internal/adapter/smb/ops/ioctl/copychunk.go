package ioctl

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// resumeKeyResponse is MS-SMB2 2.2.32.3's SRV_REQUEST_RESUME_KEY response: the
// 24 bytes of the key, which are the open's FileId and keyMark, and a context
// of no byte. It is 32 bytes long whatever the context (3.3.5.15.5).
type resumeKeyResponse struct {
	Persistent uint64 `smb2:""`
	Volatile   uint64
	Mark       [8]byte
	_          uint32 // ContextLength
	_          uint32
}

// copyHead is MS-SMB2 2.2.31.1's SRV_COPYCHUNK_COPY before its chunks: the
// source's resume key, and how many chunks follow.
type copyHead struct {
	Persistent uint64 `smb2:""`
	Volatile   uint64
	Mark       [8]byte
	ChunkCount uint32
	_          uint32
}

// copyChunk is MS-SMB2 2.2.31.1.1's SRV_COPYCHUNK.
type copyChunk struct {
	SourceOffset uint64 `smb2:""`
	TargetOffset uint64
	Length       uint32
	_            uint32
}

// copyResponse is MS-SMB2 2.2.32.1's SRV_COPYCHUNK_RESPONSE: what a copy
// wrote, or, beside ErrCopyLimits, the server's limits in the same order.
type copyResponse struct {
	ChunksWritten     uint32 `smb2:""`
	ChunkBytesWritten uint32 // of the chunk the copy stopped inside
	TotalBytesWritten uint32
}

// The lengths of the structs above.
const (
	resumeKeyLen = 32
	copyHeadLen  = 32
	copyChunkLen = 24
	copyReplyLen = 12
)

// What one request copies at most: chunks, bytes of a chunk, and bytes in all
// (RFC 22 Appendix F).
const (
	maxChunks   = 256
	maxChunkLen = 1 << 20
	maxCopyLen  = 16 << 20
)

// atEnd is the one negative target offset that is not past the limits
// (MS-SMB2 3.3.5.15.6): 2^64-1, signed.
const atEnd = -1

// keyMark ends every resume key.
var keyMark = [8]byte{'d', 'i', 't', 't', 'o', 'k', 'e', 'y'}

// resumeKey answers the key that names the request's open as a copy's source.
func (h *Handlers) resumeKey(_ context.Context, r *core.Request, c Call) ([]byte, error) {
	if c.Room < resumeKeyLen {
		return nil, fmt.Errorf("%w: the client takes %d bytes of a %d-byte resume key", core.ErrDecode, c.Room, resumeKeyLen)
	}
	var out resources.Buf
	err := (&resumeKeyResponse{Persistent: c.Open.ID.Persistent, Volatile: c.Open.ID.Volatile, Mark: keyMark}).EncodeWire(r.Version, &out)
	return out.B, err
}

// source is the open a's key names, on any tree of the session.
//
// decision: a key is its open's FileId and keyMark, compared whole in the
// requester's own table, so nothing keeps keys: one dies with its open, no
// later open takes its FileId, and another session's or node's names nothing.
// It is no secret, since who holds it was answered the FileId too. Overturned
// if a key has to outlive its open, or a table comes to issue a FileId twice.
//
// decision: a source whose tree encrypts may be copied by a request on one that
// does not: its bytes do not cross the network, and the caller could read them
// through the open the key names. MS-SMB2 has no such check. Overturned if a
// share is to keep its content from leaving it.
func source(s *protocol.State, a *copyHead) (protocol.Open, error) {
	open, ok := s.Files.GetAcrossTrees(wire.FileID{Persistent: a.Persistent, Volatile: a.Volatile})
	if !ok || a.Mark != keyMark {
		return protocol.Open{}, fmt.Errorf("%w: a resume key that names no open", vfs.ErrNotFound)
	}
	return open, nil
}

// copyWith is a copy's control code: its chunks are one Copy, in the order
// sent, whose destination is the request's open and has to have been granted
// needs. The checks are in MS-SMB2 3.3.5.15.6's order: the key, the output
// buffer, the limits, the access. A copy cut short is a success that counts
// what it wrote.
//
// decision: needs is judged here, from the access the open was granted, since
// the service sees one Copy for both control codes and cannot tell them apart.
// It judges the source's read data and the destination's write data itself.
// Overturned if the service comes to take what a copy needs.
//
// decision: a source opened with execute alone is read, as the service judges
// it, though MS-SMB2 3.3.5.15.6 asks for FILE_READ_DATA: Windows and Samba
// serve one, and smbtorture's smb2.ioctl.copy_chunk_bad_access asks it.
// Overturned if Windows comes to refuse one.
//
// decision: a copy of no chunk reaches the service, which judges both opens,
// and succeeds with zeros: MS-SMB2 sets no least count. Overturned if a client
// is found that needs it refused.
func (h *Handlers) copyWith(needs vfs.Access) func(context.Context, *core.Request, Call) ([]byte, error) {
	return func(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
		s := r.State.(*protocol.State)
		var a copyHead
		var src protocol.Open
		whole := len(c.Input) >= copyHeadLen // one cut shorter has no key to look up
		if whole {
			_, err := a.DecodeWire(c.Input, r.Version)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", core.ErrDecode, err)
			}
			if src, err = source(s, &a); err != nil {
				return nil, err
			}
		}
		if c.Room < copyReplyLen {
			return nil, fmt.Errorf("%w: the client takes %d bytes of a copy's %d-byte answer", core.ErrDecode, c.Room, copyReplyLen)
		}
		if !whole || s.Tree.Pipe {
			return limits(r.Version)
		}
		xs, ok := extents(a.ChunkCount, c.Input[copyHeadLen:], r.Version)
		if !ok {
			return limits(r.Version)
		}
		if c.Open.Access&needs != needs {
			return nil, fmt.Errorf("%w: a copy onto an open granted %#x, which needs %#x", vfs.ErrAccess, c.Open.Access, needs)
		}
		res, err := h.VFS.Copy(ctx, r.Call, vfs.CopyArgs{Src: src.Ref, Dst: c.Open.Ref, Extents: xs})
		if err != nil {
			return nil, err
		}
		return encodeCopy(counts(xs, res.N), r.Version)
	}
}

// limits is the answer to a copy past the server's limits: the limits, beside
// ErrCopyLimits.
//
// decision: a client may lower its limits to these for as long as it is
// mounted, so nothing but this file's own checks answers them. What the service
// refuses with the same status, as ranges that overlap, is a plain failure.
// Overturned if the service comes to have a limit of its own a client can keep
// to.
func limits(v core.Version) ([]byte, error) {
	b, err := encodeCopy(copyResponse{ChunksWritten: maxChunks, ChunkBytesWritten: maxChunkLen, TotalBytesWritten: maxCopyLen}, v)
	if err != nil {
		return nil, err
	}
	return b, ErrCopyLimits
}

func encodeCopy(a copyResponse, v core.Version) ([]byte, error) {
	var out resources.Buf
	err := a.EncodeWire(v, &out)
	return out.B, err
}

// extents is the count chunks at the start of b, in order, and whether they
// are within the limits: all of them there, none of no byte or too long, no
// more bytes in all than a copy takes, and none at a negative target but atEnd,
// which MS-SMB2 3.3.5.15.6 leaves to the copy to refuse.
//
// decision: the count is checked here, before a chunk is read or room made for
// one, and is no maximum of the codec's: one chunk too many would then be a
// request that does not decode, whose client never learns the limits.
// Overturned if the codec comes to tell that error from its others.
func extents(count uint32, b []byte, v core.Version) ([]vfs.Extent, bool) {
	if count > maxChunks || len(b) < int(count)*copyChunkLen {
		return nil, false
	}
	xs := make([]vfs.Extent, count)
	var total int64
	for i := range xs {
		var k copyChunk
		if _, err := k.DecodeWire(b[i*copyChunkLen:][:copyChunkLen], v); err != nil {
			return nil, false
		}
		x := vfs.Extent{SrcOff: int64(k.SourceOffset), DstOff: int64(k.TargetOffset), Len: int64(k.Length)} //nolint:gosec // the offsets are signed (MS-SMB2 3.3.5.15.6)
		total += x.Len
		if x.Len == 0 || x.Len > maxChunkLen || total > maxCopyLen || x.DstOff < atEnd {
			return nil, false
		}
		xs[i] = x
	}
	return xs, true
}

// counts is the answer of a copy of xs that wrote n bytes: the chunks written
// whole, the bytes of the one it stopped inside, and the bytes in all.
func counts(xs []vfs.Extent, n int64) copyResponse {
	a := copyResponse{TotalBytesWritten: uint32(n)} //nolint:gosec // at most maxCopyLen
	for _, x := range xs {
		if n < x.Len {
			a.ChunkBytesWritten = uint32(n) //nolint:gosec // less than a chunk
			break
		}
		a.ChunksWritten++
		n -= x.Len
	}
	return a
}
