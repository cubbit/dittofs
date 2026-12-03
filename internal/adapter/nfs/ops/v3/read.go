package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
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
// one byte of is not ok; a count of 0 stays 0.
//
// decision: room is the record's, which core hands a single NFSv3 call, not
// the reply pool's per-reply limit; a reply pool too small for 1 MiB meets
// ErrReplyTooBig at its reservation, answered NFS3ERR_IO, rather than a short
// read. Clamp to the pool's limit too once core folds it into room.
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
// bytes into a buffer lent to the reply as its data, at the window
// translate.ReadWindow gives its offset and count. The reply carries no
// post_op_attr, since Read answers no File.
//
// ponytail: the data's buffer is a fresh slice per READ, outside the pools;
// its bytes are charged once, by the reply reservation core takes at the
// row's Bound, which counts the data. Take it from the reply pool when core
// releases the handler's reference once the reply is encoded, and a profile
// shows the allocation.
func (h *Handlers) read(ctx context.Context, r *core.Request, a read3Args) (read3Res, error) {
	fh, _ := a.File.handle()
	off, count := translate.ReadWindow(a.Offset, a.Count)
	var dst []byte
	if count > 0 {
		dst = make([]byte, count)
	}
	n, eof, err := translate.ShortRead(h.VFS.Read(ctx, r.Call, vfs.Anonymous(fh), off, dst))
	if err != nil {
		return read3Res{}, err
	}
	ok := &read3ResOk{Count: uint32(n), EOF: eof}
	if n > 0 {
		ok.Data = &resources.Buf{B: dst[:n]}
	}
	return read3Res{Ok: ok}, nil
}
