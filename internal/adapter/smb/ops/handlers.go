// Package ops is SMB's operations: the handlers every command's row calls,
// SMB's one table for every dialect and its error table (RFC 20 §2.5, §4.8).
package ops

import (
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what SMB's handlers share: the service every command calls, and
// what NEGOTIATE says of the node.
type Handlers struct {
	VFS vfs.Service
	// Clients is the client records the sessions are of.
	Clients *Clients
	// Installation is the installation's ID, the same on every node, which
	// NEGOTIATE answers as the server's GUID.
	Installation [16]byte
	// Now is the node's time.
	Now func() time.Time
}
