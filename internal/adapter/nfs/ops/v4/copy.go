package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// maxSourceServers is the most netloc4 entries a COPY's ca_source_server is
// read with, as fs_locations reads its servers: any entry at all is refused
// NFS4ERR_NOTSUPP, so the bound only caps what the decoder takes.
const maxSourceServers = 16

// copyArgs is COPY4args (RFC 7862 section 15.2.1): the source's stateid,
// under the saved filehandle, the destination's, under the current one, the
// two offsets and the count, what the client asks of the copy, and the
// servers an inter-server copy reads from.
type copyArgs struct {
	SrcStateid   stateid4
	DstStateid   stateid4
	SrcOffset    uint64
	DstOffset    uint64
	Count        uint64
	Consecutive  bool
	Synchronous  bool
	SourceServer []netloc4 `xdr:"max=16"`
}

// netloc4 is netloc4 (RFC 7862 section 3.3): a server by name, by URL or by
// network address. Any other type selects no arm and fails decoding.
type netloc4 struct {
	Type uint32    `xdr:"union"`
	Name component `xdr:"case=1"` // NL4_NAME
	URL  component `xdr:"case=2"` // NL4_URL
	Addr netaddr4  `xdr:"case=3"` // NL4_NETADDR
}

// netaddr4 is netaddr4 (RFC 5665 section 5.2.3.3): a network ID and a
// universal address.
type netaddr4 struct {
	Netid component
	Addr  component
}

// copyRes is COPY4res past its status: COPY4resok on a success, its fail arm
// void. NFS4ERR_OFFLOAD_NO_REQS, whose arm carries the requirements, is never
// answered, since every copy meets both.
type copyRes struct {
	Ok *copyResOk `xdr:"arm"`
}

// copyResOk is COPY4resok: write_response4, then copy_requirements4.
// CallbackIDs is wr_callback_id's count, always 0: no copy runs
// asynchronously, so no copy stateid is ever issued.
type copyResOk struct {
	CallbackIDs uint32
	Count       uint64
	Committed   stableHow
	Verf        [8]byte
	Consecutive bool
	Synchronous bool
}

// copy answers COPY: one Copy of the saved filehandle's file into the current
// one's, as copyCall builds it, answered synchronously with the bytes Copy
// reports, a short count at the caller's deadline included, UNSTABLE4 and the
// write verifier Copy answers, so the client's COMMIT of the destination
// compares its own with it (RFC 21 sections 9.1 and 9.3). A ca_source_server
// naming any server is an inter-server copy, NFS4ERR_NOTSUPP before any call.
//
// decision: every COPY is answered synchronously, ca_synchronous false
// included, which RFC 7862 section 15.2.3 lets a server do: the reply carries
// no callback ID and says the copy was consecutive and synchronous, and at
// the caller's deadline a short count gives the client the progress an
// asynchronous copy would, from which it continues. An asynchronous copy needs
// copy state at the destination's primary and a callback that may be lost
// with it. Offer it when a client is shown to stall on a long synchronous COPY
// that a short count does not unblock (RFC 21 section 9.4).
func (h *Handlers) copy(ctx context.Context, r *core.Request, a copyArgs) (copyRes, error) {
	if len(a.SourceServer) > 0 {
		return copyRes{}, errNotSupp
	}
	ca, err := h.copyCall(ctx, r, copySpan{a.SrcStateid, a.DstStateid, a.SrcOffset, a.DstOffset, a.Count})
	if err != nil {
		return copyRes{}, err
	}
	res, err := h.VFS.Copy(ctx, r.Call, ca)
	if err != nil {
		return copyRes{}, err
	}
	return copyRes{Ok: &copyResOk{
		Count:       uint64(res.N),
		Committed:   stableHow{How: unstable4},
		Verf:        res.Verifier,
		Consecutive: true,
		Synchronous: true,
	}}, nil
}

// copySpan is what COPY and CLONE share: the two stateids, the two offsets
// and the count, as the wire carries them.
type copySpan struct {
	src, dst       stateid4
	srcOff, dstOff uint64
	count          uint64
}

// copyCall is the CopyArgs a COPY or CLONE of s makes its one call with, from
// the saved filehandle's file into the current one's: one extent, or none for
// a copy from the source's size exactly, which only Copy answers. Its
// refusals come before any call: no saved filehandle errNoSavedFH; a source
// range wireRange refuses ErrInvalid,
// NFS4ERR_INVAL, as RFC 7862 sections 15.2.3 and 15.13.3 refuse a range past
// the source's size, and no size reaches 2^63; then a destination range it
// refuses errFBig (RFC 8881 section 15.1.4.4); then each stateid read as
// openRef reads it, the source's for a read and the destination's for a
// change of data. A count of 0, to the source's end, is resolved by one
// GetAttr of the source, which changes nothing: from below the size it is the
// bytes left, whose destination range wireRange judges again; from the size,
// no extent; from past it, one empty extent at the offset, which the service
// refuses ErrInvalid as RFC 7862 refuses an offset past the size. Overlap, the
// clone length bound, a range past the size and a namespace crossing are the
// service's to judge.
//
// decision: a count of 0 is the source's size as one GetAttr answers it, read
// before the call that copies: a source grown between the two is copied to the
// size the client saw, and one truncated between them ends the copy short or
// refused by the service, as any truncate racing a copy does. A CLONE from the
// size exactly is answered through Copy with no extent, since Clone takes
// exactly one and the service refuses an empty one: it judges the caller and
// both stateids and moves nothing. Overturned if the service's Extent gains a
// to-the-end length.
func (h *Handlers) copyCall(ctx context.Context, r *core.Request, s copySpan) (vfs.CopyArgs, error) {
	st := r.State.(*protocol.State)
	if st.Saved.FH == nil {
		return vfs.CopyArgs{}, errNoSavedFH
	}
	srcOff, n, ok := wireRange(s.srcOff, s.count)
	if !ok {
		return vfs.CopyArgs{}, vfs.ErrInvalid
	}
	dstOff, _, ok := wireRange(s.dstOff, s.count)
	if !ok {
		return vfs.CopyArgs{}, errFBig
	}
	src, err := stateRef(s.src, st.Saved.FH, false)
	if err != nil {
		return vfs.CopyArgs{}, err
	}
	dst, err := openRef(r, s.dst, true)
	if err != nil {
		return vfs.CopyArgs{}, err
	}
	ca := vfs.CopyArgs{Src: src, Dst: dst}
	if s.count == 0 {
		f, err := h.VFS.GetAttr(ctx, r.Call, st.Saved.FH)
		if err != nil {
			return vfs.CopyArgs{}, err
		}
		if srcOff == f.Size {
			return ca, nil
		}
		n = max(f.Size-srcOff, 0)
		if _, _, ok := wireRange(s.dstOff, uint64(n)); !ok {
			return vfs.CopyArgs{}, errFBig
		}
	}
	ca.Extents = []vfs.Extent{{SrcOff: srcOff, DstOff: dstOff, Len: n}}
	return ca, nil
}
