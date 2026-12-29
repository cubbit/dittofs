// Package ops is SMB's operations: the handlers every command's row calls,
// SMB's one table for every dialect and its error table (RFC 20 §2.5, §4.8).
package ops

import (
	"context"
	"fmt"
	"time"

	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what SMB's handlers share: the service every command calls,
// what NEGOTIATE says of the node, and READ's buffers.
type Handlers struct {
	VFS vfs.Service
	// Clients is the client records the sessions are of.
	Clients *Clients
	// Installation is the installation's ID, the same on every node, which
	// NEGOTIATE answers as the server's GUID.
	Installation [16]byte
	// Now is the node's time.
	Now func() time.Time
	// Reads is what READ draws its data's buffers from, protocol.NewReadPool's.
	Reads *resources.BufPool
	// Replies is the reply budget, which a handler charges with chargeBeside for
	// a long answer it builds beside its reply's own buffer.
	Replies *resources.WaitBudget

	// Settings is the adapter's settings now, which bound how long a request is
	// held.
	Settings func() settings.SMB
	// Changes is what the changes kept for the opens' next CHANGE_NOTIFYs are charged
	// to.
	Changes *resources.Budget

	waits   lockWaits
	watches watches
}

// chargeBeside charges the reply budget for n bytes a handler is about to hold
// beside its reply's buffer, until the reservation is released. It asks once and
// never waits, since the request holds its reply's reservation (RFC 24 §2.6): a
// budget with no room is a vfs.Delay of DelayResources.
func (h *Handlers) chargeBeside(ctx context.Context, c vfs.Call, n int64) (resources.Reservation, error) {
	once, cancel := context.WithCancel(ctx)
	cancel() // a Reserve under it does not wait
	cost, err := h.Replies.Reserve(once, c.Identity.Client, n)
	if err != nil {
		return resources.Reservation{}, fmt.Errorf("%w: %d bytes beside a reply: %v", &vfs.Delay{Cause: vfs.DelayResources}, n, err)
	}
	return cost, nil
}
