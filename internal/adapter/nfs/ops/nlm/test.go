package nlm

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// test answers TEST: one TestLock of the request's range under the file's
// anonymous open, changing nothing. A lock that would refuse it is
// NLM4_DENIED with its holder.
func (h *Handlers) test(ctx context.Context, r *core.Request, a nlm4TestArgs) (testReply, error) {
	o, err := owner(a.Lock.Svid, a.Lock.OH)
	if err != nil {
		return testReply{}, err
	}
	rng, err := lockRange(a.Lock.Offset, a.Lock.Length)
	if err != nil {
		return testReply{}, err
	}
	var held *vfs.Lock
	err = h.asHost(ctx, r, a.Lock.CallerName, nil, false, func(cl vfs.ClientID) error {
		o.Client = cl
		held, err = h.VFS.TestLock(ctx, r.Call, vfs.Anonymous(a.Lock.FH), o, rng, a.Exclusive)
		return err
	})
	if err != nil || held == nil {
		return testReply{}, err
	}
	return testReply{Holder: holderOf(*held, r.Call.Client)}, vfs.ErrLocked
}

// holderOf is the nlm4_holder TEST reports for l to the host whose client is
// cl: its mode and range, a range reaching the last byte as length 0, and its
// owner's svid and oh only where the asking host holds it.
//
// decision: a lock of any other client, another NLM host's or an NFSv4 or
// SMB owner's, is reported svid 0 and an empty oh, so no owner is ever
// decoded from another client's bytes and an internal owner never reaches
// the wire (RFC 21 sections 5.5 and 6.1). Overturned if a client is shown to
// act on another host's svid.
func holderOf(l vfs.Lock, cl vfs.ClientID) *nlm4Holder {
	svid, oh := uint32(0), []byte{}
	if l.Owner.Client == cl {
		svid, oh = holder(l.Owner)
	}
	n := l.Range.Length
	if n == ^uint64(0) || n != 0 && l.Range.Offset+n-1 < l.Range.Offset {
		n = 0
	}
	return &nlm4Holder{Exclusive: l.Range.Exclusive, Svid: svid, OH: oh, Offset: l.Range.Offset, Length: n}
}
