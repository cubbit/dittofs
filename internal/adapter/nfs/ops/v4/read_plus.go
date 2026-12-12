package v4

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// READ_PLUS4args (RFC 7862 section 15.10.1) is READ4args: a stateid, an
// offset and a count, so READ_PLUS decodes readArgs.

// readPlusRes is READ_PLUS4res past its status: read_plus_res4 on a success,
// its fail arm void.
type readPlusRes struct {
	Ok *readPlusResOk `xdr:"arm"`
}

// readPlusResOk is read_plus_res4: whether the reply reaches the file's end,
// and its segments, of which this server answers at most one.
type readPlusResOk struct {
	EOF      bool
	Contents []readPlusContent `xdr:"max=1"`
}

// readPlusContent is read_plus_content: a segment of data or a hole, chosen
// by its data_content4; any other value carries nothing.
type readPlusContent struct {
	What uint32       `xdr:"union"`
	Data readPlusData `xdr:"case=0"` // NFS4_CONTENT_DATA
	Hole readPlusHole `xdr:"case=1"` // NFS4_CONTENT_HOLE
	_    struct{}     `xdr:"default"`
}

// readPlusData is data4: where the data starts, and the data, a segment of
// its own lent to the reply, never copied in (RFC 20 section 5.3).
type readPlusData struct {
	Offset uint64
	Data   *resources.Buf `xdr:"max=1048576"`
}

// readPlusHole is data_info4: where the hole starts and how long it is.
type readPlusHole struct {
	Offset uint64
	Length uint64
}

// readPlusFixed is a READ_PLUS reply's bytes but its data's: the codec's
// largest encoding, one data segment's header among them, less
// transferSize's.
var readPlusFixed = new(readPlusRes).MaxWire(0) - transferSize

// readPlusBound is READ_PLUS's Bound: READ's clamp, the count held to what
// room leaves past the reply's fixed bytes, which count one segment's header,
// and to the session's grant where SEQUENCE has set its budget. A hole
// segment is never larger than a data segment of one XDR unit, the least
// count the clamp leaves, so the bound holds either (RFC 21 section 2.3, RFC
// 20 sections 4.3 and 4.7).
func readPlusBound(r *core.Request, a *readArgs, room int) (int, bool) {
	return clampRead(r, &a.Count, room, readPlusFixed)
}

// readPlus answers READ_PLUS: the stateid read as openRef reads it for an
// operation that changes no data, then one Seek for a hole from the offset
// with the count as its limit, so the service looks no further than the reply
// can reach. Data before the hole is one Read of up to the hole, clamped to
// the count, answered as one data segment at Read's end of file, its read
// errors after verified bytes a short read as READ answers them. A hole at the
// offset is one more Seek, for data, whose answer ends the hole, clamped to
// the count; the hole's range is then read as data is, so it meets READ's lock
// judgement and recalls what READ recalls, and is answered one hole segment
// at that Read's end of file only where the Read answers every byte of it,
// each zero. Bytes a write made data after the Seeks, or a Read cut short, are
// answered as the data segment the Read filled; and data the second Seek
// finds at the offset, written there between the two Seeks, is read as data
// from the offset, so no reply is an empty hole. Holes come from Seek alone,
// so zeros written as data are read as data (RFC 7862 section 15.10, RFC 17
// section 5.2). An offset at or past the end is the service's ErrPastEnd,
// answered end of file with no segment; a count of 0, which ReadWindow
// answers for an offset at or past 2^63 - 1 as well, is one Read of no byte,
// answered its end of file with no segment.
//
// ponytail: one segment a reply, so a file of many small holes is read a
// segment a round trip: about 30 replies a MiB against READ's one on 64 KiB
// data runs between 4 KiB holes. Fill the count with a list of segments when
// the benchmark of 1 MiB data runs between 1 MiB holes shows READ_PLUS
// taking more than twice READ's round trips per byte.
func (h *Handlers) readPlus(ctx context.Context, r *core.Request, a readArgs) (readPlusRes, error) {
	ref, err := openRef(r, a.Stateid, false)
	if err != nil {
		return readPlusRes{}, err
	}
	off, count := translate.ReadWindow(a.Offset, a.Count)
	if count == 0 {
		rd, err := h.VFS.Read(ctx, r.Call, ref, off, nil)
		if err != nil {
			return readPlusRes{}, err
		}
		return readPlusRes{Ok: &readPlusResOk{EOF: rd.EOF}}, nil
	}
	end := off + int64(count)
	hole, _, err := h.VFS.Seek(ctx, r.Call, ref, off, vfs.SeekHole, int64(count))
	if err != nil {
		return pastEnd(err)
	}
	isHole := hole <= off
	if isHole {
		data, _, err := h.VFS.Seek(ctx, r.Call, ref, off, vfs.SeekData, int64(count))
		if err != nil {
			return pastEnd(err)
		}
		// Data the second Seek finds at the offset was written there after
		// the first: it is read as data, up to the count.
		hole, isHole = data, data > off
		if !isHole {
			hole = end
		}
	}
	buf := protocol.ReadBuffer(h.Reads, int(min(hole, end)-off))
	rd, err := translate.ShortRead(h.VFS.Read(ctx, r.Call, ref, off, buf.B))
	if err != nil {
		buf.Release()
		return readPlusRes{}, err
	}
	n := rd.N
	ok := &readPlusResOk{EOF: rd.EOF}
	if isHole && n == len(buf.B) && zeros(buf.B) {
		buf.Release()
		ok.Contents = []readPlusContent{{What: contentHole, Hole: readPlusHole{Offset: uint64(off), Length: uint64(n)}}}
	} else if data := protocol.Lend(buf, n); data != nil {
		ok.Contents = []readPlusContent{{What: contentData, Data: readPlusData{Offset: uint64(off), Data: data}}}
	}
	return readPlusRes{Ok: ok}, nil
}

// Release drops the handler's reference to the data segment's buffer, which
// core calls once the request has its final answer.
func (res *readPlusRes) Release() {
	if res.Ok == nil {
		return
	}
	for _, c := range res.Ok.Contents {
		if c.Data.Data != nil {
			c.Data.Data.Release()
		}
	}
}

// zeros is whether every byte of b is zero.
func zeros(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// pastEnd is a READ_PLUS's answer to a Seek's err: ErrPastEnd, an offset at
// or past the end, is end of file with no segment, as a READ there answers
// no data at end of file (RFC 7862 section 15.10.3); any other error is the
// error.
func pastEnd(err error) (readPlusRes, error) {
	if errors.Is(err, vfs.ErrPastEnd) {
		return readPlusRes{Ok: &readPlusResOk{EOF: true}}, nil
	}
	return readPlusRes{}, err
}
