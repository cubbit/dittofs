// Package smb builds the SMB adapter: the server that serves SMB's one table
// on one TCP listener (RFC 20 §2.5, §4.8).
package smb

import (
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

// sessionIDs counts the sessions of every adapter this process builds: a node that
// builds it again keeps its epoch, so a session of the new one must not take the
// name of one of the old, whose end the node may still be repeating (RFC 22 §4.3).
var sessionIDs atomic.Uint64

// New builds the SMB adapter, configured: it validates s, refuses Deps
// missing a required field, naming every one missing, and returns the server
// whose listener, smb over TCP, binds s.Port at Start. It opens nothing
// (RFC 20 §3.4, §3.6).
func New(d adapter.Deps, s settings.SMB) (*core.Server, error) {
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
		return nil, fmt.Errorf("smb: %s required", strings.Join(missing, ", "))
	}
	now := time.Now
	if d.Clock != nil {
		now = d.Clock.Now
	}
	epoch := d.NodeEpoch
	if epoch == nil {
		epoch = func() uint64 { return 0 }
	}
	log := d.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	clients := &ops.Clients{VFS: d.VFS, Node: d.Server.Node, Epoch: epoch, Retry: d.Retry, Room: d.Budgets.Connection, Log: log}
	sessions := protocol.NewRegistry(&sessionIDs, epoch, d.Budgets.Connection, clients.End)
	var srv *core.Server
	h := &ops.Handlers{
		VFS: d.VFS, Clients: clients, Installation: d.Server.Installation, Now: now, Reads: protocol.NewReadPool(),
		Settings: func() settings.SMB { return srv.Settings().(settings.SMB) }, // asked by a request, so once srv serves
	}
	clients.Callbacks = callbacks{sessions, h}
	srv, err := core.NewServer(d, s, core.Listener{Services: []string{"smb"}, Network: "tcp", Port: s.Port, Protocol: protocol.New(ops.Table(h), sessions)})
	if err != nil {
		return nil, err
	}
	clients.Stopped = func() bool { return srv.Health().State == adapter.StateStopped }
	return srv, nil
}
