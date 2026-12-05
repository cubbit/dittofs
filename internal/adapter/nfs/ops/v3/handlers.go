package v3

import (
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what NFSv3's handlers share: the service every procedure
// calls, and the pool READ draws its data's buffers from (nil: a fresh one
// per READ).
type Handlers struct {
	VFS   vfs.Service
	Reads *resources.BufPool
}
