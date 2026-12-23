// Package ops is SMB's operations: the handlers every command's row calls,
// SMB's one table for every dialect and its error table (RFC 20 §2.5, §4.8).
package ops

import "github.com/cubbit/dittofs/pkg/vfs"

// Handlers is what SMB's handlers share: the service every command calls.
type Handlers struct {
	VFS vfs.Service
}
