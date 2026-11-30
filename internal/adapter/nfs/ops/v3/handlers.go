package v3

import "github.com/cubbit/dittofs/pkg/vfs"

// Handlers is what NFSv3's handlers share: the service every procedure
// calls.
type Handlers struct {
	VFS vfs.Service
}
