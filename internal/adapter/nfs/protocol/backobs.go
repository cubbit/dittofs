package protocol

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// quietLog writes nothing, for a channel built outside the sessions.
var quietLog = slog.New(slog.DiscardHandler)

// retireLocked retires slot idx, whose call reached its deadline: the call
// is dropped, its XID withdrawn from the connection it went out on, if any,
// and the slot takes no call again for the channel's life (RFC 24 section
// 5.1). No caller sees it, so it is counted, and logged at Debug. A held call is on no
// connection, its XID cleared, so it is logged as 0. The caller holds the
// channel's mutex.
func (b *BackChannel) retireLocked(idx int) {
	s := &b.tab[idx]
	xid := s.call.xid

	if s.call.w != nil {
		s.call.w.forget(xid)
	}

	s.busy, s.retired, s.call = false, true, nil
	b.count(core.CallbackSlotExpired)

	if b.log.Enabled(context.Background(), slog.LevelDebug) {
		b.log.Debug("nfs: retired a back channel slot past its deadline",
			"session", fmt.Sprintf("%x", b.ID), "slot", idx, "xid", xid)
	}
}

// unhandledLocked reports a CB_SEQUENCE reply under xid on slot idx whose
// status no case handles, counted, and logged at Debug. The caller holds the channel's
// mutex.
func (b *BackChannel) unhandledLocked(idx int, xid, status uint32) {
	b.count(core.CallbackStatusUnhandled)

	if b.log.Enabled(context.Background(), slog.LevelDebug) {
		b.log.Debug("nfs: back channel reply with an unhandled status",
			"session", fmt.Sprintf("%x", b.ID), "slot", idx, "xid", xid, "status", status)
	}
}

// refusedSlotLocked reports slot idx retired because the client answered the
// call under xid with status, a refusal of the slot's use, counted, and
// logged at Debug.
// The caller holds the channel's mutex.
func (b *BackChannel) refusedSlotLocked(idx int, xid, status uint32) {
	b.count(core.CallbackSlotRefused)

	if b.log.Enabled(context.Background(), slog.LevelDebug) {
		b.log.Debug("nfs: retired a back channel slot the client refused",
			"session", fmt.Sprintf("%x", b.ID), "slot", idx, "xid", xid, "status", status)
	}
}

// expiredLocked reports n calls on no slot dropped past their deadline, in one
// line at Debug, and nothing for none: from names the list that held them,
// "refused", "overtaken" or "carried". A carried call may have started on
// another session: the line names the one that found it expired. The caller
// holds the channel's mutex.
func (b *BackChannel) expiredLocked(from string, n int) {
	if n > 0 && b.log.Enabled(context.Background(), slog.LevelDebug) {
		b.log.Debug("nfs: dropped back channel calls past their deadline",
			"session", fmt.Sprintf("%x", b.ID), "from", from, "calls", n)
	}
}
