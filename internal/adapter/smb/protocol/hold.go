package protocol

import (
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var _ core.HoldCodec = hold{}

// maxPending is the most requests of a connection put off at once, held and
// parked together: one fewer than its credit target (RFC 22 §3.3).
const maxPending = creditTarget - 1

// asyncIDOfZero stands for message ID 0, since an AsyncId is never 0 (MS-SMB2
// 3.3.4.2). No window reaches it as a message ID.
const asyncIDOfZero = 1 << 63

// hold is SMB's core.HoldCodec. A request put off is known by its message ID,
// which is also the AsyncId its interim and its final reply carry: a
// connection receives no message ID twice, so no two of its requests share
// one (MS-SMB2 3.3.4.2). A CANCEL thus names one request by either.
type hold struct{}

// asyncID is the AsyncId of the request h is the header of.
func asyncID(h *wire.Header) uint64 {
	if id := h.MessageID(); id != 0 {
		return id
	}
	return asyncIDOfZero
}

// Key is the request's AsyncId.
func (hold) Key(h core.Header) uint64 {
	v, ok := h.(*header)
	if !ok {
		return asyncIDOfZero
	}
	return asyncID(v.h)
}

// Interim appends the STATUS_PENDING reply that puts h's request off (MS-SMB2
// 3.3.4.2). It grants the credits a synchronous reply would where grant, and
// otherwise only what leaves the client one, the rest being its final reply's.
// The members in after are not run, so nothing else takes their message IDs or
// answers them: their IDs are taken here, and what they ask is granted too
// (RFC 22 §3.3, §16.5). A CANCEL among them is skipped: the ID it carries is its
// target's, and it spends no credit.
func (hold) Interim(h core.Header, grant bool, after []core.Header, out *resources.Buf) error {
	v, ok := h.(*header)
	if !ok {
		return errForeign
	}
	c := &v.conn.credits
	var now uint16
	if grant {
		ask := int(max(v.h.Credits(), 1))
		for _, a := range after {
			// One outside the window spent nothing, and is granted nothing.
			if m, ok := a.(*header); ok && m.Op() != wire.CommandCancel && c.take(m.h.MessageID(), m.charge()) {
				ask += int(max(m.h.Credits(), 1))
			}
		}
		now = c.grant(uint16(min(ask, creditTarget))) //nolint:gosec // at most creditTarget
	} else {
		now, v.owed = c.withhold(v.h.Credits())
	}
	at := len(out.B)
	out.B = wire.AppendAsyncReply(out.B, v.h, wire.StatusPending, now, asyncID(v.h))
	v.name(out.B[at:])
	out.B = wire.AppendError(out.B)
	return nil
}

// Final is h for the request's final reply: a copy that outlives its record,
// whose reply takes the async form and grants what the interim withheld. That
// is nothing after an interim that granted, so core's own word on it, the
// second argument, is not needed.
func (hold) Final(h core.Header, _ bool) core.Header {
	v, ok := h.(*header)
	if !ok {
		return h
	}
	f := &struct {
		header
		raw wire.Header
	}{*v, *v.h}
	f.h = &f.raw
	f.async = asyncID(v.h)
	return &f.header
}

// Cancels is every CANCEL, whether or not a request waits under the ID it
// names: its target's AsyncId in the async form, and its message ID in the sync
// form (MS-SMB2 3.3.5.16).
//
// decision: a CANCEL ends the request it names whatever session either is of,
// since MS-SMB2 3.3.5.16 looks for it among the connection's requests. Key would
// carry the session if one user of a connection is seen to end another's requests.
func (hold) Cancels(h core.Header) (key uint64, ok bool) {
	v, ok := h.(*header)
	if !ok || v.Op() != wire.CommandCancel {
		return 0, false
	}
	if v.h.Flags()&wire.FlagAsyncCommand != 0 {
		return v.h.AsyncID(), true
	}
	return asyncID(v.h), true
}

// Pends is true for a CREATE that waits on a lease or oplock break, the one
// request that may wait before its chain's last member (RFC 22 §16.5, MS-SMB2
// 3.3.5.2.7).
func (hold) Pends(h core.Header, err error) bool {
	return h.Op() == wire.CommandCreate && errors.Is(err, &vfs.Delay{Cause: vfs.DelayRecall})
}
