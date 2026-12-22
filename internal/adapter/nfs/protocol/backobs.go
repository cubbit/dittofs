package protocol

import (
	"context"
	"fmt"
	"log/slog"
)

// quietLog writes nothing, for a channel built outside the sessions.
var quietLog = slog.New(slog.DiscardHandler)

// retireLocked retires slot idx, whose call reached its deadline: the call
// is dropped, its XID withdrawn from the connection it went out on, if any,
// and the slot takes no call again for the channel's life (RFC 24 section
// 5.1). No caller sees it, so it is logged at Debug. A held call is on no
// connection, its XID cleared, so it is logged as 0. The caller holds the
// channel's mutex.
func (b *BackChannel) retireLocked(idx int) {
	s := &b.tab[idx]
	xid := s.call.xid

	if s.call.w != nil {
		s.call.w.forget(xid)
	}

	s.busy, s.retired, s.call = false, true, nil

	if b.log.Enabled(context.Background(), slog.LevelDebug) {
		b.log.Debug("nfs: retired a back channel slot past its deadline",
			"session", fmt.Sprintf("%x", b.ID), "slot", idx, "xid", xid)
	}
}

// unhandledLocked reports a CB_SEQUENCE reply under xid on slot idx whose
// status no case handles, logged at Debug. The caller holds the channel's
// mutex.
func (b *BackChannel) unhandledLocked(idx int, xid, status uint32) {
	if b.log.Enabled(context.Background(), slog.LevelDebug) {
		b.log.Debug("nfs: back channel reply with an unhandled status",
			"session", fmt.Sprintf("%x", b.ID), "slot", idx, "xid", xid, "status", status)
	}
}
