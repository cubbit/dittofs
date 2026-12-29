package ops

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
)

// logoff ends the session it names, on every connection that holds it, and answers
// once every open of it is closed (MS-SMB2 3.3.5.6). One still in setup ends too
// (3.3.5.2.9). The related requests after it have no session.
func (h *Handlers) logoff(ctx context.Context, r *core.Request, _ logoffRequest) (logoffResponse, error) {
	st := r.State.(*protocol.State)
	if err := st.Conn.Sessions.End(ctx, st.SessionID(), true); err != nil {
		return logoffResponse{}, err
	}
	st.Session, st.Files, st.Tree, st.Current = nil, nil, nil, nil
	return logoffResponse{}, nil
}

// logoffRequest is MS-SMB2 2.2.7's LOGOFF request.
type logoffRequest struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}

// logoffResponse is MS-SMB2 2.2.8's LOGOFF response.
type logoffResponse struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}
