package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// rtmax is the most a READ answers, 1 MiB, which the reply record's room
// holds with its header (RFC 21 section 2.3).
const rtmax = 1 << 20

// read3Args is READ3args (RFC 1813 section 3.3.6).
type read3Args struct {
	File   nfsFH3
	Offset uint64
	Count  uint32
}

// read3Res is READ3res past its status: the file's post_op_attr, both arms',
// then READ3resok's own fields on a success.
type read3Res struct {
	FileAttributes *fattr3
	Ok             *read3ResOk `xdr:"arm"`
}

// read3ResOk is READ3resok past its post_op_attr: the data a segment of its
// own, lent to the reply, never copied in (RFC 20 section 5.3).
type read3ResOk struct {
	Count uint32
	EOF   bool
	Data  *resources.Buf `xdr:"max=1048576"`
}

// readFixed is a READ reply's bytes but its data's: the codec's largest
// encoding less rtmax's.
var readFixed = new(read3Res).MaxWire(0) - rtmax

// readBound is READ's Bound: it clamps the count to rtmax and to what room
// holds past the reply's fixed bytes, whole XDR units so the padding fits,
// and answers the reply's size at that count. A count room cannot hold
// one byte of is not ok; a count of 0 stays 0. core hands room within both
// the record cap and the reply pool's largest reply, so a pool too small for
// 1 MiB is answered a short read.
func readBound(_ *core.Request, a *read3Args, room int) (int, bool) {
	a.Count = min(a.Count, rtmax)
	if left := (room - readFixed) &^ (wire.XDRUnit - 1); int(a.Count) > left {
		if left < wire.XDRUnit {
			return readFixed, false
		}
		a.Count = uint32(left)
	}
	return readFixed + (int(a.Count)+wire.XDRUnit-1)&^(wire.XDRUnit-1), true
}

// read answers READ: one Read of the handle through the anonymous open, its
// bytes into a buffer from the handlers' read pool lent to the reply as its
// data, at the window translate.ReadWindow gives its offset and count. The
// reply's post_op_attr is the File the Read answers, as it judged the read,
// so its size is the size at the read; a client refreshes its attribute
// cache from it as from a GETATTR. A refused Read answers none, and a READ
// whose owner or group cannot be spelled answers its data without them. The buffer's
// bytes are charged once, by the reply reservation core takes at the row's
// Bound, which counts the data; core releases the handler's reference once
// the request has its final answer, and the reply's own once it is sent.
func (h *Handlers) read(ctx context.Context, r *core.Request, a read3Args) (read3Res, error) {
	fh, _ := a.File.handle()
	off, count := translate.ReadWindow(a.Offset, a.Count)
	buf := protocol.ReadBuffer(h.Reads, count)
	rd, err := translate.ShortRead(h.VFS.Read(ctx, r.Call, vfs.Anonymous(fh), off, buf.B))
	if err != nil {
		buf.Release()
		return read3Res{}, err
	}
	// decision: a READ whose attributes cannot be spelled answers its data
	// with none, since post_op_attr is optional and the bytes are already
	// read; the client then refreshes its attributes by GETATTR. WRITE's wcc
	// fails the call instead, as its reply has no data to keep.
	attrs, aerr := h.postOpAttr(ctx, rd.File)
	if aerr != nil {
		attrs = nil
	}
	return read3Res{FileAttributes: attrs, Ok: &read3ResOk{Count: uint32(rd.N), EOF: rd.EOF, Data: protocol.Lend(buf, rd.N)}}, nil
}

// Release drops the handler's reference to the data's buffer, which core
// calls once the request has its final answer.
func (res *read3Res) Release() {
	if res.Ok != nil && res.Ok.Data != nil {
		res.Ok.Data.Release()
	}
}
