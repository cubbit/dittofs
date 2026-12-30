package smb

import (
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// NewCallbacks is what New hands the service to call the clients of sessions back
// through.
func NewCallbacks(sessions *protocol.Registry) vfs.Callbacks { return callbacks{sessions} }
