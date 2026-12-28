// Package smb builds the SMB adapter: the server that serves SMB's one table
// on one TCP listener (RFC 20 §2.5, §4.8).
package smb

import (
	"fmt"
	"strings"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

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
	t := ops.Table(&ops.Handlers{VFS: d.VFS, Installation: d.Server.Installation, Now: now, Reads: protocol.NewReadPool()})
	return core.NewServer(d, s, core.Listener{Services: []string{"smb"}, Network: "tcp", Port: s.Port, Protocol: protocol.New(t)})
}
