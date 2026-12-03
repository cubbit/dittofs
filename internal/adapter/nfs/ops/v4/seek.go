package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The data_content4 values a SEEK asks for (RFC 7862 section 15.11.1).
const (
	contentData = 0 // NFS4_CONTENT_DATA
	contentHole = 1 // NFS4_CONTENT_HOLE
)

// seekArgs is SEEK4args (RFC 7862 section 15.11.1): the stateid the search is
// made under, the offset it starts from and what it looks for, a
// data_content4 read as a number, so a value no content names is a refusal
// of its own rather than arguments that do not decode.
type seekArgs struct {
	Stateid stateid4
	Offset  uint64
	What    uint32
}

// seekRes is SEEK4res past its status: seek_res4 on a success, its fail arm
// void.
type seekRes struct {
	Ok *seekResOk `xdr:"arm"`
}

// seekResOk is seek_res4: whether nothing was found before the file's end,
// and the offset answered.
type seekResOk struct {
	EOF    bool
	Offset uint64
}

// seekWhat is what a data_content4 asks Seek for: data or a hole, and any
// other value errUnionNotSupp (RFC 7862 section 11.2).
func seekWhat(w uint32) (vfs.SeekWhat, error) {
	switch w {
	case contentData:
		return vfs.SeekData, nil
	case contentHole:
		return vfs.SeekHole, nil
	}
	return 0, errUnionNotSupp
}

// seek answers SEEK: the stateid read as openRef reads it for an operation
// that changes no data, then what it asks for translated, then one Seek of
// the current filehandle through that open, with no limit, whose offset and
// end of file are answered as they come. Holes and data come from that answer
// alone, and an offset at or past the file's end is the service's ErrPastEnd
// (RFC 7862 section 15.11.3, RFC 17 section 5.2). The offset is placed as a
// read of no byte there, as the service judges a Seek: one past the largest
// file, 2^63 - 1 bytes, is sought from that largest offset, past every file's
// end, so the share still admits or refuses the caller and the answer is
// ErrPastEnd, as from any offset past the end.
//
// decision: the stateid is read first, as the reference server reads it
// before sa_what, but what it names is judged by the service's call, which an
// unknown sa_what never reaches: beside sa_what 2, a stateid only the service
// refuses, the anonymous one of a caller the file refuses among them, is
// NFS4ERR_UNION_NOTSUPP. Overturned if the reference server is found to
// answer such a caller's refusal first.
func (h *Handlers) seek(ctx context.Context, r *core.Request, a seekArgs) (seekRes, error) {
	ref, err := openRef(a.Stateid, r.State.(*protocol.State).Cur.FH, false)
	if err != nil {
		return seekRes{}, err
	}
	what, err := seekWhat(a.What)
	if err != nil {
		return seekRes{}, err
	}
	off, _ := translate.ReadWindow(a.Offset, 0)
	at, eof, err := h.VFS.Seek(ctx, r.Call, ref, off, what, 0)
	if err != nil {
		return seekRes{}, err
	}
	return seekRes{Ok: &seekResOk{EOF: eof, Offset: uint64(at)}}, nil
}
