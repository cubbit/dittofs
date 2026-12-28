package smb

import (
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// NewCallbacks is what New hands the service to call the clients of sessions back
// through, whose requests h answers.
func NewCallbacks(sessions *protocol.Registry, h *ops.Handlers) vfs.Callbacks {
	return callbacks{sessions, h}
}
