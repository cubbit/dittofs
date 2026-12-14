package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
)

// readArgs is READ4args (RFC 8881 section 18.22): the stateid the read is
// made under, the offset and the count asked.
type readArgs struct {
	Stateid stateid4
	Offset  uint64
	Count   uint32
}

// readRes is READ4res past its status: READ4resok on a success, its fail arm
// void.
type readRes struct {
	Ok *readResOk `xdr:"arm"`
}

// readResOk is READ4resok: whether the data reaches the file's end, and the
// data, a segment of its own lent to the reply, never copied in (RFC 20
// section 5.3).
type readResOk struct {
	EOF  bool
	Data *resources.Buf `xdr:"max=1048576"`
}

// readFixed is a READ reply's bytes but its data's: the codec's largest
// encoding less transferSize's.
var readFixed = new(readRes).MaxWire(0) - transferSize

// readBound is READ's Bound: clampRead over READ's fixed bytes.
func readBound(r *core.Request, a *readArgs, room int) (int, bool) {
	return clampRead(r, &a.Count, room, readFixed)
}

// clampRead is the Bound of a read whose reply is fixed bytes and the data.
// Where SEQUENCE has set the session's budget, it lowers room by what the
// grant, ca_maxresponsesize, falls short of the record cap; room already
// counts every member's result head. It clamps *count to transferSize and to
// what room then holds past fixed, whole XDR units so the padding fits, and
// answers the reply's size at that count. A count room cannot hold one byte
// of is not ok; a count of 0 stays 0 (RFC 21 section 2.3, RFC 20 sections 4.3
// and 4.7).
func clampRead(r *core.Request, count *uint32, room, fixed int) (int, bool) {
	if st := r.State.(*protocol.State); st.Budgeted {
		room -= wire.MaxRecord - st.Grant
	}
	*count = min(*count, transferSize)
	if left := (room - fixed) &^ (wire.XDRUnit - 1); int(*count) > left {
		if left < wire.XDRUnit {
			return fixed, false
		}
		*count = uint32(left)
	}
	return fixed + (int(*count)+wire.XDRUnit-1)&^(wire.XDRUnit-1), true
}

// read answers READ: the stateid read as openRef reads it for an operation
// that changes no data, then one Read of the current filehandle through that
// open, lock state or delegation, its bytes into a buffer from the handlers'
// read pool lent to the reply as its data, at the window translate.ReadWindow
// gives its offset and count. Over NFSv4.0 the call is judged as the holder
// of the state the stateid names (byHolder), and a revoke by an administrator
// is answered once (revoked40). The buffer's bytes are charged once, by the
// reply reservation core takes at the row's Bound, which counts the data;
// core releases the handler's reference once the request has its final
// answer, and the reply's own once it is sent.
func (h *Handlers) read(ctx context.Context, r *core.Request, a readArgs) (readRes, error) {
	ref, err := openRef(r, a.Stateid, false)
	if err != nil {
		return readRes{}, err
	}
	off, count := translate.ReadWindow(a.Offset, a.Count)
	buf := protocol.ReadBuffer(h.Reads, count)
	rd, err := translate.ShortRead(h.VFS.Read(ctx, r.Call, ref, off, buf.B))
	// ShortRead answers an error with no byte read, so Lend releases buf.
	data := protocol.Lend(buf, rd.N)
	if err != nil {
		return readRes{}, h.revoked40(ctx, r, ref, err)
	}
	return readRes{Ok: &readResOk{EOF: rd.EOF, Data: data}}, nil
}

// Release drops the handler's reference to the data's buffer, which core
// calls once the request has its final answer.
func (res *readRes) Release() {
	if res.Ok != nil && res.Ok.Data != nil {
		res.Ok.Data.Release()
	}
}
