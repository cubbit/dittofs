package ops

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
