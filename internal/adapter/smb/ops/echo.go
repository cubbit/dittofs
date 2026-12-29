package ops

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// echoRequest is MS-SMB2 2.2.28's ECHO request.
type echoRequest struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}

// echoResponse is MS-SMB2 2.2.29's ECHO response.
type echoResponse struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}

// echo answers a client that asks whether its connection is alive.
func (*Handlers) echo(context.Context, *core.Request, echoRequest) (echoResponse, error) {
	return echoResponse{}, nil
}
