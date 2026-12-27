package ops

// sessionSetupRequest is MS-SMB2 2.2.5's SESSION_SETUP request. Its security
// buffer is one token of the sign-in, of any length its two-byte field can say.
type sessionSetupRequest struct {
	_                 uint16 `smb2:"size=25"`
	Flags             uint8
	SecurityMode      uint8
	Capabilities      uint32
	_                 uint32 // Channel
	_                 uint16 `smb2:"name=SecurityBufferOffset"`
	_                 uint16 `smb2:"name=SecurityBufferLength"`
	PreviousSessionID uint64
	SecurityBuffer    []byte `smb2:"offset=SecurityBufferOffset,len=SecurityBufferLength,max=65535"`
}

// sessionSetupResponse is MS-SMB2 2.2.6's SESSION_SETUP response, whose token
// may be empty.
type sessionSetupResponse struct {
	_              uint16 `smb2:"size=9,empty"`
	SessionFlags   uint16
	_              uint16 `smb2:"name=SecurityBufferOffset"`
	_              uint16 `smb2:"name=SecurityBufferLength"`
	SecurityBuffer []byte `smb2:"offset=SecurityBufferOffset,len=SecurityBufferLength,max=65535"`
}
