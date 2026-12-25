package protocol

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

var _ core.Security = security{}

// security is SMB's core.Security on one connection: it takes each request's
// message IDs from the connection's window. It checks and signs nothing yet.
type security struct{ conn *Conn }

// Unwrap takes h's message IDs from the window, and returns no header for a
// request outside it, which closes the connection. A CANCEL spends none: it
// carries its target's ID, or in the async form any (MS-SMB2 3.3.5.2.3). Every
// request that reaches the server is unwrapped once, a related one that is
// answered the failure before it included, so no ID is left behind for the
// window to wait on.
func (s security) Unwrap(h core.Header, _ *resources.Buf, _ core.Header) (core.Header, error) {
	v, ok := h.(*header)
	if !ok {
		return nil, errForeign
	}
	if v.Op() != wire.CommandCancel && !s.conn.credits.take(v.h.MessageID(), v.charge()) {
		return nil, errMessageID
	}
	return h, nil
}

// Wrap leaves the reply as it is.
func (security) Wrap(core.Header, *resources.Buf) error { return nil }
