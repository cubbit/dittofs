package logger

import (
	"fmt"
	"log/slog"
)

// Standard field keys shared by the field helpers.
const (
	KeyHandle = "handle" // File handle (protocol-specific opaque identifier)
	KeyError  = "error"  // Error message
)

// Handle returns a slog.Attr for a file handle (formatted as hex)
func Handle(h []byte) slog.Attr {
	return slog.String(KeyHandle, fmt.Sprintf("%x", h))
}

// Err returns a slog.Attr for an error
func Err(err error) slog.Attr {
	if err == nil {
		return slog.Attr{}
	}
	return slog.String(KeyError, err.Error())
}
