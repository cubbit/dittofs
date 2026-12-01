// Package nfs is the NFS adapter: New composes its protocol, its tables and
// core's server, which serves NFS, MOUNT, NLM and NSM on one TCP port (RFC 20
// sections 2.5 and 4.8, RFC 21 section 2.2).
package nfs

import (
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/mount"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nlm"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nsm"
	v3 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v3"
	v4 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v4"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/rpcclient"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// New builds the NFS adapter, configured: it validates s, refusing a TLS mode
// other than off until StartTLS among the rest, so no certificate file is
// loaded; refuses Deps missing VFS or Budgets, naming each missing, core
// refusing a nil Budgets.Conns itself; builds every table whatever s's range,
// since each connection's router serves its own (RFC 20 section 4.8); and
// opens nothing. Start binds the one TCP listener on s.Port. No listener reads
// UDP: core has no datagram listener, and NLM and NSM over UDP wait for it
// (RFC 21 section 2.2).
func New(d adapter.Deps, s settings.NFS) (*core.Server, error) {
	return build(d, s, wiring{clock: hostClock{}})
}

// wiring is what one adapter instance's NLM grants run on: the clock
// rpcclient keeps its hosts' back-off and proven records on, the host's but
// in a test, and a hook at the head of an NLM host's LockWaitOver, nil but in
// a test (callbacks.go).
type wiring struct {
	clock  rpcclient.Clock
	atWait func(*callbacks, vfs.LockWaiter)
}

// build is New over w.
func build(d adapter.Deps, s settings.NFS, w wiring) (*core.Server, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	var missing []string
	if d.VFS == nil {
		missing = append(missing, "Deps.VFS")
	}
	if d.Budgets == nil {
		missing = append(missing, "Deps.Budgets")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("nfs: %s required", strings.Join(missing, ", "))
	}

	h := handlers(d)

	return core.NewServer(d, s, core.Listener{
		Services: []string{"nfs", "mount", "nlm", "nsm"},
		Network:  "tcp",
		Port:     s.Port,
		Protocol: protocol.New(tablesWith(d, h, w), d.Budgets, h.Sessions, hostClock{}, protocol.SignIn(d.VFS)),
	})
}

// tables is the five tables RFC 20 section 4.8 names: NFSv4's and NFSv3's
// from their ops packages, labelled nfs4 and nfs3, and the auxiliary
// programs' under nfs3, the label of NFSv3 and its auxiliary programs (RFC 20
// section 10.1).
//
// The tables are built over the handlers h, whose sessions the protocol's slots
// share: a caller holds h and gives the same value to protocol.New. MOUNT's
// handlers call d's service and log to d's logger; NLM's call it too, and
// register each host they connect with a callbacks value that reaches them,
// over h's sessions, and send its grants through d's DialClient.
func tables(d adapter.Deps, h *v4.Handlers) protocol.Tables {
	return tablesWith(d, h, wiring{clock: hostClock{}})
}

// tablesWith is tables over w.
func tablesWith(d adapter.Deps, h *v4.Handlers, w wiring) protocol.Tables {
	var conns *resources.ConnLimit
	if d.Budgets != nil {
		conns = d.Budgets.Conns
	}
	nh := &nlm.Handlers{VFS: d.VFS, RPC: rpcclient.New(d.DialClient, w.clock, conns)}
	nh.Callbacks = func(cl vfs.ClientID, p vfs.Protocol) vfs.Callbacks {
		return &callbacks{client: cl, protocol: p, sessions: h.Sessions, nlm: nh, atWait: w.atWait}
	}
	return protocol.Tables{
		V3:    v3.Table(&v3.Handlers{VFS: h.VFS}),
		V4:    v4.Table(h),
		Mount: mount.Table(&mount.Handlers{VFS: d.VFS, Log: d.Logger}),
		NLM:   nlm.Table(nh),
		NSM:   nsm.Table(),
	}
}

// hostClock is the pending table's clock and the GSS contexts': the host's.
type hostClock struct{}

// Now is the host's time.
func (hostClock) Now() time.Time {
	return time.Now()
}

// handlers builds NFSv4's handlers: the service its operations call, the
// constructor of the callbacks value Connect registers per client (RFC 20
// section 3.3), the table of proposals EXCHANGE_ID holds until their confirm
// and the node's sessions, which that constructor's value ends at a lease's
// expiry, and what the node is called to a client.
//
// ponytail: nothing sweeps the proposals but the calls that touch the table,
// since core gives a protocol no hook at Stop to end a ticker with; an idle
// node keeps at most the 4 MiB its 4,096 proposals are charged until the next
// EXCHANGE_ID or CREATE_SESSION, and after a Stop the charges of the proposals
// still held never come back to the budget. Add the ticker and a release at
// Stop when core has that hook.
func handlers(d adapter.Deps) *v4.Handlers {
	sessions := protocol.NewSessions(d.Budgets, hostClock{}, rand.Reader)

	return &v4.Handlers{
		VFS:       d.VFS,
		Callbacks: newCallbacks(sessions),
		Sessions:  sessions,
		Server:    v4.Server(d.Server),
	}
}
