package protocol

import (
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

var _ core.Security = security{}

// security is SMB's core.Security on one connection: it takes each request's
// message IDs from the connection's window, and a 3.1.1 connection's NEGOTIATE
// and the reply into its preauthentication hash. It checks and signs nothing
// yet.
type security struct{ conn *Conn }

// Unwrap takes h's message IDs from the window, and returns no header for a
// request outside it, which closes the connection. A CANCEL spends none: it
// carries its target's ID, or in the async form any (MS-SMB2 3.3.5.2.3). Every
// request that reaches the server is unwrapped once, a related one that is
// answered the failure before it included, so no ID is left behind for the
// window to wait on.
//
// A malformed header is refused here, once its ID is taken. A malformed CANCEL
// closes the connection: its answer would go out under its target's message ID.
//
// It hashes a record that a NEGOTIATE opens while the connection has no
// dialect, and keeps the hash with the request, whose reply Wrap adds. A second
// NEGOTIATE closes the connection, so its record is not hashed.
//
// decision: what follows the NEGOTIATE in its record is hashed with it, and the
// replies that follow its own: MS-SMB2 3.3.5.4 hashes to the last byte received.
// A NEGOTIATE later in a chain is not hashed, which bounds the work to the
// record's bytes, and leaves its 3.1.1 connection with no hash, so the keys of a
// session there never match its client's. Hash that one too if a client is seen
// to send it.
func (s security) Unwrap(h core.Header, rec *resources.Buf, _ core.Header) (core.Header, error) {
	v, ok := h.(*header)
	if !ok {
		return nil, errForeign
	}
	switch cancel := v.Op() == wire.CommandCancel; {
	case cancel && v.flaw != nil:
		return nil, v.flaw
	case !cancel && !s.conn.credits.take(v.h.MessageID(), v.charge()):
		return nil, errMessageID
	case v.flaw != nil:
		return v, fmt.Errorf("%w: %v", core.ErrDecode, v.flaw)
	}
	if v.off == 0 && v.Op() == wire.CommandNegotiate && s.conn.dialect() == 0 {
		v.preauth = Preauth{}.Add(rec.B)
	}
	return v, nil
}

// Wrap takes the reply to the NEGOTIATE that chose 3.1.1 into the connection's
// hash, before the reply is sent, so the hash is there for the client's next
// request.
func (s security) Wrap(h core.Header, reply *resources.Buf) error {
	if v, ok := h.(*header); ok && v.preauth != (Preauth{}) && s.conn.dialect() == wire.Dialect311 {
		sum := v.preauth.Add(reply.B)
		s.conn.preauth.Store(&sum)
	}
	return nil
}
