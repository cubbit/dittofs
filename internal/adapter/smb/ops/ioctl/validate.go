package ioctl

//go:generate go run ../../wire/gen -o codec_gen.go validate.go

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// validateRequest is MS-SMB2 2.2.31.4's VALIDATE_NEGOTIATE_INFO request: what
// the client's NEGOTIATE said.
type validateRequest struct {
	Capabilities uint32
	GUID         [16]byte
	SecurityMode uint16
	_            uint16   `smb2:"name=DialectCount"`
	Dialects     []uint16 `smb2:"count=DialectCount,max=64"`
}

// validateResponse is MS-SMB2 2.2.32.6's VALIDATE_NEGOTIATE_INFO response:
// what the server answered it. The tag says what is so of every field here; the
// generator writes a codec only for a struct that has one.
type validateResponse struct {
	Capabilities uint32 `smb2:"since=0x210"`
	GUID         [16]byte
	SecurityMode uint16
	Dialect      uint16
}

// validateLen is the length of a validateResponse.
const validateLen = 24

// ErrValidate is a VALIDATE_NEGOTIATE_INFO that is not answered: it does not
// say what the connection's NEGOTIATE did, so one of the two was changed on
// its way, or its answer is not wanted or does not fit. The connection closes
// with nothing sent, and IOCTL's table maps this to a row with no reply.
var ErrValidate = errors.New("smb: a VALIDATE_NEGOTIATE_INFO refused")

// validate answers a client of 2.1, 3.0 or 3.0.2 what its NEGOTIATE was
// answered, and closes the connection where MS-SMB2 3.3.5.15.12 has it closed.
//
// decision: it does not ask whether the request was signed, though an answer
// that goes out unsigned proves its client nothing. Signing is the session's
// rule, judged before any handler runs, and no session can be set up until
// it is served. Ask it here if a session is ever set up that signs neither.
func (h *Handlers) validate(_ context.Context, r *core.Request, c Call) ([]byte, error) {
	if !c.File.AllOnes() {
		return nil, fmt.Errorf("%w: a VALIDATE_NEGOTIATE_INFO that names a file", core.ErrDecode) // MS-SMB2 3.3.5.15
	}
	n := r.State.(*protocol.State).Conn.Negotiated.Load()
	if err := refuses(r.Version, n, c); err != nil {
		r.Conn.Close(err)
		return nil, err
	}
	var out resources.Buf
	err := (&validateResponse{
		Capabilities: n.Capabilities(),
		GUID:         h.Installation,
		SecurityMode: protocol.SecurityMode,
		Dialect:      uint16(r.Version), //nolint:gosec // a dialect, which is 16 bits
	}).EncodeWire(r.Version, &out)
	return out.B, err
}

// refuses is why a connection of dialect that settled n closes on c, nil where
// it answers it. An input that does not decode does not repeat the NEGOTIATE.
func refuses(dialect core.Version, n *protocol.Negotiated, c Call) error {
	if dialect == wire.Dialect311 {
		return fmt.Errorf("%w: on 3.1.1, whose preauthentication hash covers the NEGOTIATE", ErrValidate)
	}
	if c.Room < validateLen {
		return fmt.Errorf("%w: the client takes %d bytes of a %d-byte answer", ErrValidate, c.Room, validateLen)
	}
	var a validateRequest
	if _, err := a.DecodeWire(c.Input, dialect); err != nil {
		return fmt.Errorf("%w: %v", ErrValidate, err)
	}
	said := protocol.Client{GUID: a.GUID, SecurityMode: a.SecurityMode, Capabilities: a.Capabilities, Dialects: a.Dialects}
	if !n.Client.Equal(said) {
		return fmt.Errorf("%w: it says %+v where the connection's NEGOTIATE said %+v", ErrValidate, said, n.Client)
	}
	return nil
}
